package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

const (
	modernVisionTTL           = 60 * time.Second
	legacyVisionTTL           = 2 * time.Hour
	legacyVisionRefreshBefore = time.Hour
	defaultDiscoveryTTL       = 60 * time.Second
)

// VisionProvider returns URL/token credentials for the device's vision endpoint.
// ExpiresAt is zero for static credentials that never need refreshing.
type VisionProvider func(ttl time.Duration) (url, token string, expiresAt time.Time, err error)

// DeviceOption configures optional DeviceClient behavior.
type DeviceOption func(*DeviceClient)

// WithVisionProvider installs a per-call/legacy initialize vision credential provider.
func WithVisionProvider(fn VisionProvider) DeviceOption {
	return func(d *DeviceClient) { d.visionProvider = fn }
}

// WithModernAllowed controls whether server/discover may be attempted first.
func WithModernAllowed(allow bool) DeviceOption {
	return func(d *DeviceClient) { d.allowModern = allow }
}

// WithCameraTimeout sets the per-call timeout for self.camera.take_photo.
func WithCameraTimeout(timeout time.Duration) DeviceOption {
	return func(d *DeviceClient) { d.cameraTimeout = timeout }
}

// WithCameraTimeoutFunc sets a dynamic provider for self.camera.take_photo timeout.
func WithCameraTimeoutFunc(fn func() time.Duration) DeviceOption {
	return func(d *DeviceClient) { d.cameraTimeoutFn = fn }
}

// WithRequestHost records the WebSocket request host for device-facing URL fallbacks.
func WithRequestHost(host string) DeviceOption {
	return func(d *DeviceClient) { d.requestHost = host }
}

// DeviceClient speaks MCP JSON-RPC 2.0 (legacy 2024-11-05 and modern 2026-07-28)
// with a single xiaozhi-esp32 device over the session's WebSocket or MQTT control channel.
type DeviceClient struct {
	sessionID   string // guarded by mu
	send        func(protocol.MCPMessage) error
	timeout     time.Duration
	logger      *slog.Logger
	requestHost string

	mu              sync.Mutex
	pending         map[int64]chan RPCResponse
	cached          []ToolInfo
	cachedExp       time.Time
	defaultTTL      time.Duration
	protocolVersion string
	visionCapable   bool
	legacyVisionExp time.Time
	closed          bool
	nextID          atomic.Int64

	visionProvider  VisionProvider
	allowModern     bool
	cameraTimeout   time.Duration
	cameraTimeoutFn func() time.Duration

	warmupMu        sync.Mutex
	refreshMu       sync.Mutex
	visionRefreshMu sync.Mutex
}

func (d *DeviceClient) cameraTimeoutValue() time.Duration {
	if d != nil && d.cameraTimeoutFn != nil {
		return d.cameraTimeoutFn()
	}
	if d == nil {
		return 0
	}
	return d.cameraTimeout
}

// NewDeviceClient constructs a device MCP client.
func NewDeviceClient(sessionID string, send func(protocol.MCPMessage) error, timeout time.Duration, logger *slog.Logger, opts ...DeviceOption) *DeviceClient {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	d := &DeviceClient{
		sessionID:   sessionID,
		send:        send,
		timeout:     timeout,
		logger:      logger,
		allowModern: true,
		pending:     make(map[int64]chan RPCResponse),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

// SetSessionID updates the outer session_id on outgoing MCP messages.
func (d *DeviceClient) SetSessionID(sid string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.sessionID = sid
	d.mu.Unlock()
}

// ClearSessionID clears the outer session_id only if it still equals expectedSID.
// This prevents a superseded session cleanup from clearing a newer session's ID.
func (d *DeviceClient) ClearSessionID(expectedSID string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.sessionID == expectedSID {
		d.sessionID = ""
	}
	d.mu.Unlock()
}

func (d *DeviceClient) getSessionID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessionID
}

// RequestHost returns the stored WebSocket request host (if any).
func (d *DeviceClient) RequestHost() string {
	if d == nil {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.requestHost
}

// ProtocolInfo returns the negotiated MCP revision and vision capability flag.
func (d *DeviceClient) ProtocolInfo() (string, bool) {
	if d == nil {
		return "", false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.protocolVersion, d.visionCapable
}

// Ready reports whether initial discovery/initialization and catalog warmup finished.
func (d *DeviceClient) Ready() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.protocolVersion != "" && !d.closed
}

// HandlePayload routes an inbound {"type":"mcp","payload":...} JSON-RPC response.
func (d *DeviceClient) HandlePayload(raw json.RawMessage) {
	if d == nil || len(raw) == 0 {
		return
	}
	var resp RPCResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		d.logger.Debug("device mcp invalid payload", "session_id", d.getSessionID(), "err", err)
		return
	}
	if len(resp.ID) == 0 {
		d.logger.Debug("device mcp message without id ignored", "session_id", d.getSessionID())
		return
	}
	id, ok := parseNumericID(resp.ID)
	if !ok {
		d.logger.Debug("device mcp non-numeric id ignored", "session_id", d.getSessionID())
		return
	}
	d.mu.Lock()
	ch, exists := d.pending[id]
	if exists {
		delete(d.pending, id)
	}
	d.mu.Unlock()
	if !exists {
		d.logger.Debug("device mcp unknown id ignored", "session_id", d.getSessionID(), "id", id)
		return
	}
	ch <- resp
	close(ch)
}

func (d *DeviceClient) call(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	id := d.nextID.Add(1)
	ch := make(chan RPCResponse, 1)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, errors.New("device mcp client closed")
	}
	d.pending[id] = ch
	sid := d.sessionID
	d.mu.Unlock()

	payload, err := json.Marshal(RPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		d.deletePending(id)
		return nil, err
	}
	if d.send == nil {
		d.deletePending(id)
		return nil, errors.New("device mcp send function unavailable")
	}
	if err := d.send(protocol.MCPMessage{
		Type:      "mcp",
		SessionID: sid,
		Payload:   payload,
	}); err != nil {
		d.deletePending(id)
		return nil, err
	}

	if timeout <= 0 {
		timeout = d.timeout
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case <-tctx.Done():
		d.deletePending(id)
		return nil, tctx.Err()
	case resp, ok := <-ch:
		if !ok {
			return nil, errors.New("device mcp client closed")
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	}
}

func (d *DeviceClient) deletePending(id int64) {
	d.mu.Lock()
	delete(d.pending, id)
	d.mu.Unlock()
}

func rpcErrorCode(err error) (int, bool) {
	var re *RPCError
	if errors.As(err, &re) {
		return re.Code, true
	}
	return 0, false
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func modernMeta(visionURL, visionToken string) map[string]any {
	caps := map[string]any{}
	if visionURL != "" {
		ext := map[string]any{"url": visionURL}
		if visionToken != "" {
			ext["token"] = visionToken
		}
		caps["extensions"] = map[string]any{VisionExtension: ext}
	}
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion": ProtocolVersionModern,
		"io.modelcontextprotocol/clientInfo": map[string]any{
			"name":    "xiaozhi-go",
			"version": "0.1.0",
		},
		"io.modelcontextprotocol/clientCapabilities": caps,
	}
}

func addModernMeta(params map[string]any, visionURL, visionToken string) {
	params["_meta"] = modernMeta(visionURL, visionToken)
}

// Warmup negotiates the protocol revision (modern discovery with legacy fallback)
// and caches model-facing tools (withUserTools=false).
func (d *DeviceClient) Warmup(ctx context.Context) error {
	if d == nil {
		return errors.New("device mcp client unavailable")
	}
	d.warmupMu.Lock()
	defer d.warmupMu.Unlock()
	return d.warmupLocked(ctx)
}

func (d *DeviceClient) warmupLocked(ctx context.Context) error {
	if d == nil {
		return errors.New("device mcp client unavailable")
	}
	version := d.protocolVersionLocked()
	if version != "" {
		if d.cacheExpired() {
			if err := d.refreshModelTools(ctx); err != nil {
				return err
			}
		}
		return nil
	}

	if d.allowModern {
		params := map[string]any{"_meta": modernMeta("", "")}
		raw, err := d.call(ctx, "server/discover", params, 0)
		if err != nil {
			code, isRPC := rpcErrorCode(err)
			if !isRPC || code != -32601 {
				return fmt.Errorf("device mcp discovery failed: %w", err)
			}
			// -32601 explicitly means server/discover is not implemented: legacy fallback.
		} else {
			var res DiscoverResult
			if err := json.Unmarshal(raw, &res); err != nil {
				return fmt.Errorf("device mcp discovery decode: %w", err)
			}
			if containsString(res.SupportedVersions, ProtocolVersionModern) {
				ttl := time.Duration(res.TTLMs) * time.Millisecond
				if ttl <= 0 {
					ttl = defaultDiscoveryTTL
				}
				_, hasVision := res.Capabilities.Extensions[VisionExtension]
				d.mu.Lock()
				d.protocolVersion = ProtocolVersionModern
				d.visionCapable = hasVision
				d.defaultTTL = ttl
				d.mu.Unlock()
				if err := d.fetchAndCacheTools(ctx, false, ttl); err != nil {
					d.mu.Lock()
					d.protocolVersion = ""
					d.visionCapable = false
					d.mu.Unlock()
					return err
				}
				d.logger.Info("device mcp initialized", "session_id", d.getSessionID(), "protocol", ProtocolVersionModern, "vision", hasVision)
				return nil
			}
			if !containsString(res.SupportedVersions, ProtocolVersion) {
				return fmt.Errorf("device mcp discovery: no compatible protocol version")
			}
			// Explicitly offers only legacy: continue to initialize below.
		}
	}

	if err := d.legacyInitialize(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	d.protocolVersion = ProtocolVersion
	d.mu.Unlock()
	if err := d.fetchAndCacheTools(ctx, false, 0); err != nil {
		d.mu.Lock()
		d.protocolVersion = ""
		d.mu.Unlock()
		return err
	}
	// Legacy has no discovery capabilities; infer camera support from the catalog.
	d.mu.Lock()
	d.visionCapable = hasCameraTool(d.cached)
	vision := d.visionCapable
	d.mu.Unlock()
	d.logger.Info("device mcp initialized", "session_id", d.getSessionID(), "protocol", ProtocolVersion, "vision", vision)
	return nil
}

func hasCameraTool(tools []ToolInfo) bool {
	for _, t := range tools {
		if t.Name == "self.camera.take_photo" {
			return true
		}
	}
	return false
}

func (d *DeviceClient) protocolVersionLocked() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.protocolVersion
}

func (d *DeviceClient) legacyInitialize(ctx context.Context) error {
	caps := map[string]any{}
	var exp time.Time
	if d.visionProvider != nil {
		url, token, e, err := d.visionProvider(legacyVisionTTL)
		if err != nil {
			d.logger.Debug("device mcp legacy vision unavailable", "session_id", d.getSessionID())
		} else if url != "" {
			v := map[string]any{"url": url}
			if token != "" {
				v["token"] = token
			}
			caps["vision"] = v
			exp = e
		}
	}
	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    caps,
		"clientInfo": map[string]any{
			"name":    "xiaozhi-go",
			"version": "0.1.0",
		},
	}
	if _, err := d.call(ctx, "initialize", params, 0); err != nil {
		return err
	}
	d.mu.Lock()
	d.legacyVisionExp = exp
	d.mu.Unlock()
	return nil
}

func (d *DeviceClient) cacheExpired() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.protocolVersion != ProtocolVersionModern {
		return false
	}
	return !d.cachedExp.IsZero() && !time.Now().Before(d.cachedExp)
}

func (d *DeviceClient) fetchTools(ctx context.Context, withUserTools bool) ([]ToolInfo, time.Duration, error) {
	version := d.protocolVersionLocked()
	if version == "" {
		return nil, 0, errors.New("device mcp not initialized")
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		var all []ToolInfo
		var ttl time.Duration
		cursor := ""
		restart := false
		ok := true
		for page := 0; page < 20; page++ {
			params := map[string]any{"withUserTools": withUserTools}
			if cursor != "" {
				params["cursor"] = cursor
			}
			if version == ProtocolVersionModern {
				addModernMeta(params, "", "")
			}
			raw, err := d.call(ctx, "tools/list", params, 0)
			if err != nil {
				if code, isRPC := rpcErrorCode(err); isRPC && code == -32602 {
					lastErr = err
					if attempt == 0 {
						restart = true
						ok = false
						break
					}
				}
				return nil, 0, err
			}
			var res ToolsListResult
			if err := json.Unmarshal(raw, &res); err != nil {
				return nil, 0, fmt.Errorf("device mcp tools/list decode: %w", err)
			}
			all = append(all, res.Tools...)
			if res.TTLMs > 0 {
				ttl = time.Duration(res.TTLMs) * time.Millisecond
			}
			if res.NextCursor == "" {
				return all, ttl, nil
			}
			cursor = res.NextCursor
		}
		if restart {
			continue
		}
		if ok {
			return nil, 0, errors.New("device mcp tools/list exceeded pagination limit")
		}
	}
	if lastErr != nil {
		return nil, 0, lastErr
	}
	return nil, 0, errors.New("device mcp tools/list failed")
}

func (d *DeviceClient) fetchAndCacheTools(ctx context.Context, withUserTools bool, fallbackTTL time.Duration) error {
	tools, ttl, err := d.fetchTools(ctx, withUserTools)
	if err != nil {
		return err
	}
	if !withUserTools {
		filtered := make([]ToolInfo, 0, len(tools))
		for _, t := range tools {
			if t.IsUserOnly() {
				continue
			}
			filtered = append(filtered, t)
		}
		tools = filtered
		if ttl <= 0 {
			if fallbackTTL > 0 {
				ttl = fallbackTTL
			} else {
				d.mu.Lock()
				fallbackTTL = d.defaultTTL
				d.mu.Unlock()
				ttl = fallbackTTL
			}
		}
	}
	d.mu.Lock()
	if withUserTools {
		// Admin list must never alter or widen the model-facing cache.
		d.mu.Unlock()
		return nil
	}
	d.cached = append([]ToolInfo(nil), tools...)
	if ttl > 0 {
		d.cachedExp = time.Now().Add(ttl)
	} else {
		d.cachedExp = time.Time{}
	}
	d.mu.Unlock()
	return nil
}

func (d *DeviceClient) refreshModelTools(ctx context.Context) error {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	if !d.cacheExpired() && len(d.cachedSnapshot()) > 0 {
		return nil
	}
	d.mu.Lock()
	defTTL := d.defaultTTL
	d.mu.Unlock()
	refreshCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	return d.fetchAndCacheTools(refreshCtx, false, defTTL)
}

func (d *DeviceClient) cachedSnapshot() []ToolInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]ToolInfo(nil), d.cached...)
}

func (d *DeviceClient) modelToolAllowed(name string) bool {
	for _, t := range d.cachedSnapshot() {
		if t.Name == name && !t.IsUserOnly() {
			return true
		}
	}
	return false
}

// List implements tools.Provider returning cached model-facing device tools marked SessionOnly.
func (d *DeviceClient) List(ctx context.Context) ([]tools.ToolDef, error) {
	if d == nil {
		return nil, nil
	}
	if d.cacheExpired() {
		if err := d.refreshModelTools(ctx); err != nil {
			d.logger.Debug("device mcp lazy catalog refresh failed", "session_id", d.getSessionID(), "err", err)
		}
	}
	cached := d.cachedSnapshot()
	out := make([]tools.ToolDef, 0, len(cached))
	for _, ti := range cached {
		if ti.IsUserOnly() {
			continue
		}
		def := tools.ToolDef{
			Name:        tools.NormalizeName("device", ti.Name),
			Original:    ti.Name,
			Provider:    "device",
			Description: ti.Description,
			Parameters:  ti.InputSchema,
			SessionOnly: true,
		}
		if ti.Name == "self.camera.take_photo" {
			if ct := d.cameraTimeoutValue(); ct > 0 {
				def.TimeoutOverride = ct
			}
		}
		out = append(out, def)
	}
	return out, nil
}

// ListAllTools fetches all tools including user-only entries in the negotiated protocol revision.
func (d *DeviceClient) ListAllTools(ctx context.Context) ([]ToolInfo, error) {
	if d == nil {
		return nil, errors.New("device mcp client unavailable")
	}
	if !d.Ready() {
		if err := d.Warmup(ctx); err != nil {
			return nil, err
		}
	}
	tools, _, err := d.fetchTools(ctx, true)
	if err != nil {
		return nil, err
	}
	return tools, nil
}

func parseToolArguments(args json.RawMessage) (map[string]any, error) {
	if len(args) == 0 || strings.TrimSpace(string(args)) == "null" {
		return map[string]any{}, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(args, &obj); err != nil || obj == nil {
		return nil, errors.New("invalid tool arguments: expected JSON object")
	}
	return obj, nil
}

// refreshLegacyVisionIfNeeded re-sends idempotent legacy initialize when the stored
// vision token is close to expiry. Firmware treats initialize as updating SetExplainUrl.
// RefreshLegacyVisionIfNeeded proactively refreshes a legacy vision token near expiry.
func (d *DeviceClient) RefreshLegacyVisionIfNeeded(ctx context.Context) error {
	return d.refreshLegacyVisionIfNeeded(ctx)
}

func (d *DeviceClient) refreshLegacyVisionIfNeeded(ctx context.Context) error {
	if d == nil || d.visionProvider == nil {
		return nil
	}
	d.visionRefreshMu.Lock()
	defer d.visionRefreshMu.Unlock()
	version := d.protocolVersionLocked()
	if version != ProtocolVersion {
		return nil
	}
	d.mu.Lock()
	exp := d.legacyVisionExp
	d.mu.Unlock()
	if exp.IsZero() || time.Until(exp) >= legacyVisionRefreshBefore {
		return nil
	}
	return d.legacyInitialize(ctx)
}

func (d *DeviceClient) callTool(ctx context.Context, name string, args map[string]any, timeoutOverride time.Duration, requireModelAccess bool) (CallToolResult, error) {
	if d == nil {
		return CallToolResult{}, errors.New("device mcp client unavailable")
	}
	if requireModelAccess {
		version := d.protocolVersionLocked()
		if version == "" {
			return CallToolResult{}, errors.New("device mcp not initialized")
		}
		if !d.modelToolAllowed(name) {
			if d.cacheExpired() {
				if err := d.refreshModelTools(ctx); err == nil && d.modelToolAllowed(name) {
					// refreshed catalog contains tool
				} else {
					return CallToolResult{}, tools.ErrNotFound
				}
			} else {
				return CallToolResult{}, tools.ErrNotFound
			}
		}
	}
	version := d.protocolVersionLocked()
	if version == "" {
		if err := d.Warmup(ctx); err != nil {
			return CallToolResult{}, err
		}
		version = d.protocolVersionLocked()
	}
	if version == ProtocolVersion && name == "self.camera.take_photo" {
		if err := d.refreshLegacyVisionIfNeeded(ctx); err != nil {
			return CallToolResult{}, fmt.Errorf("device vision refresh failed: %w", err)
		}
	}

	params := map[string]any{
		"name":      name,
		"arguments": args,
	}
	if version == ProtocolVersionModern {
		visionURL, visionToken := "", ""
		if name == "self.camera.take_photo" {
			if d.visionProvider == nil {
				return CallToolResult{}, errors.New("vision is not configured")
			}
			url, token, _, err := d.visionProvider(modernVisionTTL)
			if err != nil || url == "" {
				return CallToolResult{}, errors.New("vision is not configured")
			}
			visionURL, visionToken = url, token
		}
		addModernMeta(params, visionURL, visionToken)
	}

	timeout := timeoutOverride
	if timeout <= 0 && name == "self.camera.take_photo" {
		timeout = d.cameraTimeoutValue()
	}
	raw, err := d.call(ctx, "tools/call", params, timeout)
	if err != nil {
		return CallToolResult{}, err
	}
	var res CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return CallToolResult{}, fmt.Errorf("device mcp tools/call decode: %w", err)
	}
	return res, nil
}

// Call implements tools.Provider invoking a model-facing device tool via tools/call.
func (d *DeviceClient) Call(ctx context.Context, call tools.CallContext, name string, args json.RawMessage) (tools.Result, error) {
	if d == nil || call.Admin {
		return tools.Result{Content: "device mcp unavailable", IsError: true}, tools.ErrSessionRequired
	}
	argObj, err := parseToolArguments(args)
	if err != nil {
		return tools.Result{IsError: true}, err
	}
	res, err := d.callTool(ctx, name, argObj, 0, true)
	if err != nil {
		return tools.Result{IsError: true}, err
	}
	return tools.Result{
		Content: res.FormatText(),
		IsError: res.IsError,
	}, nil
}

// CallAdminTool invokes any device tool (including user-only) for the admin contour.
func (d *DeviceClient) CallAdminTool(ctx context.Context, name string, args json.RawMessage, timeoutOverride time.Duration) (CallToolResult, error) {
	argObj, err := parseToolArguments(args)
	if err != nil {
		return CallToolResult{}, err
	}
	return d.callTool(ctx, name, argObj, timeoutOverride, false)
}

// Close closes all pending waiters idempotently.
func (d *DeviceClient) Close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	for id, ch := range d.pending {
		close(ch)
		delete(d.pending, id)
	}
	d.mu.Unlock()
}

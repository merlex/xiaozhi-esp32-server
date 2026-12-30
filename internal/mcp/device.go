package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

// DeviceClient speaks legacy MCP JSON-RPC 2.0 (2024-11-05) with a single xiaozhi-esp32 device
// over the session's existing WebSocket or MQTT control channel (type:"mcp").
type DeviceClient struct {
	sessionID string
	send      func(protocol.MCPMessage) error
	timeout   time.Duration
	logger    *slog.Logger

	mu      sync.Mutex
	pending map[int64]chan RPCResponse
	cached  []ToolInfo
	closed  bool
	nextID  atomic.Int64
}

// NewDeviceClient constructs a per-session device MCP client.
func NewDeviceClient(sessionID string, send func(protocol.MCPMessage) error, timeout time.Duration, logger *slog.Logger) *DeviceClient {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &DeviceClient{
		sessionID: sessionID,
		send:      send,
		timeout:   timeout,
		logger:    logger,
		pending:   make(map[int64]chan RPCResponse),
	}
}

// HandlePayload routes an inbound {"type":"mcp","payload":...} JSON-RPC response.
func (d *DeviceClient) HandlePayload(raw json.RawMessage) {
	if d == nil || len(raw) == 0 {
		return
	}
	var resp RPCResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		d.logger.Debug("device mcp invalid payload", "session_id", d.sessionID, "err", err)
		return
	}
	if len(resp.ID) == 0 {
		d.logger.Debug("device mcp message without id ignored", "session_id", d.sessionID)
		return
	}
	id, ok := parseNumericID(resp.ID)
	if !ok {
		d.logger.Debug("device mcp non-numeric id ignored", "session_id", d.sessionID)
		return
	}
	d.mu.Lock()
	ch, exists := d.pending[id]
	if exists {
		delete(d.pending, id)
	}
	d.mu.Unlock()
	if !exists {
		d.logger.Debug("device mcp unknown id ignored", "session_id", d.sessionID, "id", id)
		return
	}
	ch <- resp
	close(ch)
}

func (d *DeviceClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := d.nextID.Add(1)
	ch := make(chan RPCResponse, 1)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, errors.New("device mcp client closed")
	}
	d.pending[id] = ch
	d.mu.Unlock()

	payload, err := json.Marshal(RPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		d.mu.Lock()
		delete(d.pending, id)
		d.mu.Unlock()
		return nil, err
	}
	if err := d.send(protocol.MCPMessage{
		Type:      "mcp",
		SessionID: d.sessionID,
		Payload:   payload,
	}); err != nil {
		d.mu.Lock()
		delete(d.pending, id)
		d.mu.Unlock()
		return nil, err
	}

	tctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	select {
	case <-tctx.Done():
		d.mu.Lock()
		delete(d.pending, id)
		d.mu.Unlock()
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

// Warmup runs initialize and tools/list (withUserTools=false) and caches discovered device tools.
func (d *DeviceClient) Warmup(ctx context.Context) error {
	if _, err := d.call(ctx, "initialize", initializeParams()); err != nil {
		return err
	}
	var all []ToolInfo
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{"withUserTools": false}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := d.call(ctx, "tools/list", params)
		if err != nil {
			return err
		}
		var res ToolsListResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return fmt.Errorf("device mcp tools/list decode: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	d.mu.Lock()
	d.cached = all
	d.mu.Unlock()
	d.logger.Info("device mcp initialized", "session_id", d.sessionID, "tools", len(all))
	return nil
}

// List implements tools.Provider returning cached device tools marked SessionOnly.
func (d *DeviceClient) List(_ context.Context) ([]tools.ToolDef, error) {
	if d == nil {
		return nil, nil
	}
	d.mu.Lock()
	cached := append([]ToolInfo(nil), d.cached...)
	d.mu.Unlock()
	out := make([]tools.ToolDef, 0, len(cached))
	for _, ti := range cached {
		out = append(out, tools.ToolDef{
			Name:        tools.NormalizeName("device", ti.Name),
			Original:    ti.Name,
			Provider:    "device",
			Description: ti.Description,
			Parameters:  ti.InputSchema,
			SessionOnly: true,
		})
	}
	return out, nil
}

// Call implements tools.Provider invoking a device tool via JSON-RPC tools/call.
func (d *DeviceClient) Call(ctx context.Context, call tools.CallContext, name string, args json.RawMessage) (tools.Result, error) {
	if d == nil || call.Admin {
		return tools.Result{Content: "device mcp unavailable", IsError: true}, tools.ErrSessionRequired
	}
	var argVal any = map[string]any{}
	if len(args) > 0 && string(args) != "null" {
		if err := json.Unmarshal(args, &argVal); err != nil {
			return tools.Result{IsError: true}, fmt.Errorf("invalid tool arguments json: %w", err)
		}
	}
	raw, err := d.call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": argVal,
	})
	if err != nil {
		return tools.Result{IsError: true}, err
	}
	var res CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return tools.Result{IsError: true}, fmt.Errorf("device mcp tools/call decode: %w", err)
	}
	return tools.Result{
		Content: res.FormatText(),
		IsError: res.IsError,
	}, nil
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

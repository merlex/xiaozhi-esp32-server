// Package admin provides the built-in tabbed admin UI and JSON API.
package admin

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	maxSettingsBodyBytes    = 256 * 1024
	maxTestBodyBytes        = 64 * 1024
	maxSnapshotBodyBytes    = 4 * 1024
	maxPreviewBodyBytes     = 2*1024*1024 + 64*1024
	maxConcurrentProbes     = 4
	maxConcurrentQueries    = 8
	maxConcurrentOTAUploads = 2
	maxHistoryRange         = 31 * 24 * time.Hour
	maxFilterLen            = 128
	maxKindLen              = 64
	maxCursorLen            = 512
)

// EventQuery carries parsed GET /admin/api/events filters.
type EventQuery struct {
	From      time.Time
	To        time.Time
	DeviceID  string
	SessionID string
	Level     string
	Kind      string
	Limit     int
	Cursor    string
}

// StatsQuery carries parsed GET /admin/api/statistics filters.
type StatsQuery struct {
	From     time.Time
	To       time.Time
	DeviceID string
	Bucket   string
}

// Backend is implemented by the application.
type Backend interface {
	Status() map[string]any
	Devices() any
	DeviceDetail(deviceID string) (any, bool)
	SendDeviceCommand(ctx context.Context, deviceID, action, reqHost string, body []byte) (any, int)
	Sessions() any
	DisconnectSession(sid string) bool
	DisconnectAllSessions() int
	MaskedConfig() any
	GetSettings() any
	ValidateSettings(ctx context.Context, body []byte) (any, int)
	PatchSettings(ctx context.Context, body []byte) (any, int)
	TestSetting(ctx context.Context, body []byte) (any, int)
	Events(ctx context.Context, q EventQuery) (any, int)
	Statistics(ctx context.Context, q StatsQuery) (any, int)
	TestProviders(ctx context.Context) map[string]any
	MCPServers() any
	MCPTools(ctx context.Context) any
	TestMCPTool(ctx context.Context, name string, args json.RawMessage, confirm bool) (any, int)
	DeviceMCPTools(ctx context.Context, deviceID string) (any, int)
	CallDeviceMCPTool(ctx context.Context, deviceID, reqHost string, body []byte) (any, int)
	DeviceMCPSnapshot(ctx context.Context, deviceID, reqHost string, body []byte) (any, int)
	DeviceMCPPreview(ctx context.Context, deviceID, reqHost, contentType string, body []byte) (any, int)
	OTAActivations() (any, int)
	BindOTAActivation(body []byte) (any, int)
	RevokeOTAActivation(deviceID string, disconnect bool) (any, int)
	OTAV2Keys() (any, int)
	SetOTAV2Key(body []byte) (any, int)
	DeleteOTAV2Key(serial string) (any, int)
	OTAFirmwareList() (any, int)
	OTAUploadLimit(kind string) int64
	UploadOTAFirmware(ctx context.Context, contentType string, body io.Reader) (any, int)
	PatchOTAFirmware(id string, body []byte) (any, int)
	DeleteOTAFirmware(id string, force bool) (any, int)
	OTAAssetsList() (any, int)
	UploadOTAAsset(ctx context.Context, contentType string, body io.Reader) (any, int)
	DeleteOTAAsset(id string) (any, int)
	SetDeviceOTATarget(deviceID string, body []byte) (any, int)
	PushDeviceOTAAsset(ctx context.Context, deviceID, reqHost string, body []byte) (any, int)
	Reload() error
}

// Handler serves /admin/, /admin/assets/*, and /admin/api/*.
type Handler struct {
	token     string
	backend   Backend
	logger    *slog.Logger
	probeSem  chan struct{}
	querySem  chan struct{}
	uploadSem chan struct{}

	rlMu  sync.Mutex
	fails map[string][]time.Time
}

func New(token string, b Backend, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		token:     token,
		backend:   b,
		logger:    logger,
		probeSem:  make(chan struct{}, maxConcurrentProbes),
		querySem:  make(chan struct{}, maxConcurrentQueries),
		uploadSem: make(chan struct{}, maxConcurrentOTAUploads),
		fails:     map[string][]time.Time{},
	}
}

// Register mounts admin routes on mux. The caller must only call it when the admin is enabled.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("/admin/", h.handleStatic)
	mux.HandleFunc("/admin/assets/", h.handleAssets)
	mux.HandleFunc("/admin/api/", h.handleAPI)
}

func (h *Handler) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/admin/" {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(webFS, "web/index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

func (h *Handler) handleAssets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/admin/assets/")
	if rel == "" || strings.Contains(rel, "..") || strings.Contains(rel, "\\") {
		http.NotFound(w, r)
		return
	}
	cleaned := path.Clean("web/assets/" + rel)
	if !strings.HasPrefix(cleaned, "web/assets/") {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(webFS, cleaned)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch {
	case strings.HasSuffix(cleaned, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case strings.HasSuffix(cleaned, ".js"):
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case strings.HasSuffix(cleaned, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

func readLimitedBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, int, error) {
	mr := http.MaxBytesReader(w, r.Body, maxBytes)
	b, err := io.ReadAll(mr)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, http.StatusRequestEntityTooLarge, errors.New("request body too large")
		}
		return nil, http.StatusBadRequest, errors.New("failed to read request body")
	}
	return b, 0, nil
}

func parseTimeParam(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.UnixMilli(ms).UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, errors.New("invalid timestamp (expected RFC3339 or unix ms)")
}

func (h *Handler) handleAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !h.authorized(r) {
		h.recordFailure(r)
		if h.tooManyFailures(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many attempts"})
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}

	if strings.HasPrefix(r.URL.Path, "/admin/api/devices/") {
		rest := strings.TrimPrefix(r.URL.Path, "/admin/api/devices/")
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			rawID := rest[:slash]
			action := rest[slash+1:]
			id, err := url.PathUnescape(rawID)
			if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid device id"})
				return
			}
			switch action {
			case "mcp/tools":
				if r.Method != http.MethodGet {
					writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
					return
				}
				out, status := h.backend.DeviceMCPTools(r.Context(), id)
				writeJSON(w, status, out)
				return
			case "mcp/call", "mcp/snapshot", "mcp/preview":
				if r.Method != http.MethodPost {
					writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
					return
				}
				limit := int64(maxTestBodyBytes)
				if action == "mcp/snapshot" {
					limit = maxSnapshotBodyBytes
				} else if action == "mcp/preview" {
					limit = maxPreviewBodyBytes
				}
				body, code, err := readLimitedBody(w, r, limit)
				if err != nil {
					writeJSON(w, code, map[string]any{"error": err.Error()})
					return
				}
				var out any
				var status int
				switch action {
				case "mcp/call":
					out, status = h.backend.CallDeviceMCPTool(r.Context(), id, r.Host, body)
				case "mcp/snapshot":
					out, status = h.backend.DeviceMCPSnapshot(r.Context(), id, r.Host, body)
				case "mcp/preview":
					out, status = h.backend.DeviceMCPPreview(r.Context(), id, r.Host, r.Header.Get("Content-Type"), body)
				}
				writeJSON(w, status, out)
				return
			case "notify", "alert", "system", "custom", "emotion":
				if r.Method != http.MethodPost {
					writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
					return
				}
				body, code, err := readLimitedBody(w, r, maxTestBodyBytes)
				if err != nil {
					writeJSON(w, code, map[string]any{"error": err.Error()})
					return
				}
				out, status := h.backend.SendDeviceCommand(r.Context(), id, action, r.Host, body)
				writeJSON(w, status, out)
				return
			case "ota/target", "ota/push-asset":
				if r.Method != http.MethodPost {
					writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
					return
				}
				body, code, err := readLimitedBody(w, r, maxTestBodyBytes)
				if err != nil {
					writeJSON(w, code, map[string]any{"error": err.Error()})
					return
				}
				var out any
				var status int
				if action == "ota/target" {
					out, status = h.backend.SetDeviceOTATarget(id, body)
				} else {
					out, status = h.backend.PushDeviceOTAAsset(r.Context(), id, r.Host, body)
				}
				writeJSON(w, status, out)
				return
			default:
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
				return
			}
		}
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		id, err := url.PathUnescape(rest)
		if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid device id"})
			return
		}
		detail, ok := h.backend.DeviceDetail(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "device not found"})
			return
		}
		writeJSON(w, http.StatusOK, detail)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/admin/api/ota/") {
		h.handleOTAAPI(w, r)
		return
	}

	if r.URL.Path != "/admin/api/sessions/disconnect" &&
		strings.HasPrefix(r.URL.Path, "/admin/api/sessions/") &&
		strings.HasSuffix(r.URL.Path, "/disconnect") {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		rawID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/api/sessions/"), "/disconnect")
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid session id"})
			return
		}
		if !h.backend.DisconnectSession(id) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	switch r.URL.Path {
	case "/admin/api/status":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, h.backend.Status())
	case "/admin/api/devices":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, h.backend.Devices())
	case "/admin/api/sessions":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, h.backend.Sessions())
	case "/admin/api/sessions/disconnect":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		n := h.backend.DisconnectAllSessions()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "disconnected": n})
	case "/admin/api/config":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, h.backend.MaskedConfig())
	case "/admin/api/settings":
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, h.backend.GetSettings())
		case http.MethodPatch:
			body, code, err := readLimitedBody(w, r, maxSettingsBodyBytes)
			if err != nil {
				writeJSON(w, code, map[string]any{"error": err.Error()})
				return
			}
			resp, status := h.backend.PatchSettings(r.Context(), body)
			writeJSON(w, status, resp)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
	case "/admin/api/settings/validate":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		body, code, err := readLimitedBody(w, r, maxSettingsBodyBytes)
		if err != nil {
			writeJSON(w, code, map[string]any{"error": err.Error()})
			return
		}
		resp, status := h.backend.ValidateSettings(r.Context(), body)
		writeJSON(w, status, resp)
	case "/admin/api/settings/test":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		body, code, err := readLimitedBody(w, r, maxTestBodyBytes)
		if err != nil {
			writeJSON(w, code, map[string]any{"error": err.Error()})
			return
		}
		select {
		case h.probeSem <- struct{}{}:
			defer func() { <-h.probeSem }()
		default:
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many concurrent setting tests"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		resp, status := h.backend.TestSetting(ctx, body)
		writeJSON(w, status, resp)
	case "/admin/api/events":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		qp := r.URL.Query()
		from, err := parseTimeParam(qp.Get("from"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid from: " + err.Error()})
			return
		}
		to, err := parseTimeParam(qp.Get("to"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid to: " + err.Error()})
			return
		}
		limit := 50
		if ls := strings.TrimSpace(qp.Get("limit")); ls != "" {
			n, err := strconv.Atoi(ls)
			if err != nil || n < 1 || n > 200 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "limit must be between 1 and 200"})
				return
			}
			limit = n
		}
		if err := validateTimeRange(from, to); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		devID := strings.TrimSpace(qp.Get("device_id"))
		sessID := strings.TrimSpace(qp.Get("session_id"))
		level := strings.ToLower(strings.TrimSpace(qp.Get("level")))
		kind := strings.TrimSpace(qp.Get("kind"))
		cursor := strings.TrimSpace(qp.Get("cursor"))
		if len(devID) > maxFilterLen || len(sessID) > maxFilterLen || len(kind) > maxKindLen || len(cursor) > maxCursorLen {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "filter or cursor parameter exceeds maximum length"})
			return
		}
		switch level {
		case "", "debug", "info", "warn", "error":
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid level (expected debug, info, warn, or error)"})
			return
		}
		select {
		case h.querySem <- struct{}{}:
			defer func() { <-h.querySem }()
		default:
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many concurrent history queries"})
			return
		}
		q := EventQuery{
			From:      from,
			To:        to,
			DeviceID:  devID,
			SessionID: sessID,
			Level:     level,
			Kind:      kind,
			Limit:     limit,
			Cursor:    cursor,
		}
		resp, status := h.backend.Events(r.Context(), q)
		writeJSON(w, status, resp)
	case "/admin/api/statistics":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		qp := r.URL.Query()
		from, err := parseTimeParam(qp.Get("from"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid from: " + err.Error()})
			return
		}
		to, err := parseTimeParam(qp.Get("to"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid to: " + err.Error()})
			return
		}
		if err := validateTimeRange(from, to); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		devID := strings.TrimSpace(qp.Get("device_id"))
		if len(devID) > maxFilterLen {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "device_id exceeds maximum length"})
			return
		}
		bucket := strings.TrimSpace(qp.Get("bucket"))
		if bucket != "" && bucket != "1h" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported bucket (only \"1h\" is supported)"})
			return
		}
		select {
		case h.querySem <- struct{}{}:
			defer func() { <-h.querySem }()
		default:
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many concurrent history queries"})
			return
		}
		q := StatsQuery{
			From:     from,
			To:       to,
			DeviceID: devID,
			Bucket:   "1h",
		}
		resp, status := h.backend.Statistics(r.Context(), q)
		writeJSON(w, status, resp)
	case "/admin/api/providers/test":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		writeJSON(w, http.StatusOK, h.backend.TestProviders(ctx))
	case "/admin/api/mcp/servers":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, h.backend.MCPServers())
	case "/admin/api/mcp/tools":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		writeJSON(w, http.StatusOK, h.backend.MCPTools(ctx))
	case "/admin/api/mcp/test":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		var req struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
			Confirm   bool            `json:"confirm"`
		}
		body, code, err := readLimitedBody(w, r, maxTestBodyBytes)
		if err != nil {
			writeJSON(w, code, map[string]any{"error": err.Error()})
			return
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "name is required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		respBody, status := h.backend.TestMCPTool(ctx, req.Name, req.Arguments, req.Confirm)
		writeJSON(w, status, respBody)
	case "/admin/api/reload":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		if err := h.backend.Reload(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "reload failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func (h *Handler) authorized(r *http.Request) bool {
	authz := r.Header.Get("Authorization")
	if !strings.HasPrefix(authz, "Bearer ") {
		return false
	}
	got := strings.TrimPrefix(authz, "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(h.token)) == 1
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (h *Handler) recordFailure(r *http.Request) {
	ip := clientIP(r)
	now := time.Now()
	h.rlMu.Lock()
	defer h.rlMu.Unlock()
	list := h.fails[ip]
	cut := now.Add(-time.Minute)
	kept := list[:0]
	for _, t := range list {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	h.fails[ip] = append(kept, now)
}

func (h *Handler) tooManyFailures(r *http.Request) bool {
	ip := clientIP(r)
	h.rlMu.Lock()
	defer h.rlMu.Unlock()
	return len(h.fails[ip]) > 10
}

func validateTimeRange(from, to time.Time) error {
	if !from.IsZero() && !to.IsZero() {
		if from.After(to) {
			return errors.New("from must be before or equal to to")
		}
		if to.Sub(from) > maxHistoryRange {
			return errors.New("time range exceeds maximum of 31 days")
		}
		return nil
	}
	if !from.IsZero() && time.Now().UTC().Sub(from) > maxHistoryRange {
		return errors.New("time range exceeds maximum of 31 days")
	}
	return nil
}

func (h *Handler) handleOTAAPI(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/admin/api/ota/activations":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		out, status := h.backend.OTAActivations()
		writeJSON(w, status, out)
	case p == "/admin/api/ota/activations/bind":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		body, code, err := readLimitedBody(w, r, maxTestBodyBytes)
		if err != nil {
			writeJSON(w, code, map[string]any{"error": err.Error()})
			return
		}
		out, status := h.backend.BindOTAActivation(body)
		writeJSON(w, status, out)
	case strings.HasPrefix(p, "/admin/api/ota/activations/"):
		if r.Method != http.MethodDelete {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		rawID := strings.TrimPrefix(p, "/admin/api/ota/activations/")
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid device id"})
			return
		}
		disconnect := r.URL.Query().Get("disconnect") == "1" || r.URL.Query().Get("disconnect") == "true"
		out, status := h.backend.RevokeOTAActivation(id, disconnect)
		writeJSON(w, status, out)
	case p == "/admin/api/ota/v2-keys":
		switch r.Method {
		case http.MethodGet:
			out, status := h.backend.OTAV2Keys()
			writeJSON(w, status, out)
		case http.MethodPost:
			body, code, err := readLimitedBody(w, r, maxTestBodyBytes)
			if err != nil {
				writeJSON(w, code, map[string]any{"error": err.Error()})
				return
			}
			out, status := h.backend.SetOTAV2Key(body)
			writeJSON(w, status, out)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
	case strings.HasPrefix(p, "/admin/api/ota/v2-keys/"):
		if r.Method != http.MethodDelete {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		rawSerial := strings.TrimPrefix(p, "/admin/api/ota/v2-keys/")
		serial, err := url.PathUnescape(rawSerial)
		if err != nil || strings.TrimSpace(serial) == "" || strings.Contains(serial, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid serial_number"})
			return
		}
		out, status := h.backend.DeleteOTAV2Key(serial)
		writeJSON(w, status, out)
	case p == "/admin/api/ota/firmware":
		switch r.Method {
		case http.MethodGet:
			out, status := h.backend.OTAFirmwareList()
			writeJSON(w, status, out)
		case http.MethodPost:
			select {
			case h.uploadSem <- struct{}{}:
				defer func() { <-h.uploadSem }()
			default:
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many concurrent uploads"})
				return
			}
			limit := h.backend.OTAUploadLimit("firmware")
			if limit <= 0 {
				limit = 8 * 1024 * 1024
			}
			// Stream multipart body directly to disk without buffering in RAM.
			limitedBody := http.MaxBytesReader(w, r.Body, limit+64*1024)
			out, status := h.backend.UploadOTAFirmware(r.Context(), r.Header.Get("Content-Type"), limitedBody)
			writeJSON(w, status, out)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
	case strings.HasPrefix(p, "/admin/api/ota/firmware/"):
		rawID := strings.TrimPrefix(p, "/admin/api/ota/firmware/")
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid firmware id"})
			return
		}
		switch r.Method {
		case http.MethodPatch:
			body, code, err := readLimitedBody(w, r, maxTestBodyBytes)
			if err != nil {
				writeJSON(w, code, map[string]any{"error": err.Error()})
				return
			}
			out, status := h.backend.PatchOTAFirmware(id, body)
			writeJSON(w, status, out)
		case http.MethodDelete:
			force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
			out, status := h.backend.DeleteOTAFirmware(id, force)
			writeJSON(w, status, out)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
	case p == "/admin/api/ota/assets":
		switch r.Method {
		case http.MethodGet:
			out, status := h.backend.OTAAssetsList()
			writeJSON(w, status, out)
		case http.MethodPost:
			select {
			case h.uploadSem <- struct{}{}:
				defer func() { <-h.uploadSem }()
			default:
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many concurrent uploads"})
				return
			}
			limit := h.backend.OTAUploadLimit("asset")
			if limit <= 0 {
				limit = 8 * 1024 * 1024
			}
			// Stream multipart body directly to disk without buffering in RAM.
			limitedBody := http.MaxBytesReader(w, r.Body, limit+64*1024)
			out, status := h.backend.UploadOTAAsset(r.Context(), r.Header.Get("Content-Type"), limitedBody)
			writeJSON(w, status, out)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
	case strings.HasPrefix(p, "/admin/api/ota/assets/"):
		if r.Method != http.MethodDelete {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		rawID := strings.TrimPrefix(p, "/admin/api/ota/assets/")
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid asset id"})
			return
		}
		out, status := h.backend.DeleteOTAAsset(id)
		writeJSON(w, status, out)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

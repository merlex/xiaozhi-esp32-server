package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeBackend struct {
	reloads         int
	reloadErr       error
	probeBlock      chan struct{}
	probeEnter      chan struct{}
	queryBlock      chan struct{}
	queryEnter      chan struct{}
	mu              sync.Mutex
	lastPatch       string
	lastTest        string
	lastCmdID       string
	lastCmdAction   string
	lastCmdHost     string
	lastCmdBody     string
	disconnectedID  string
	disconnectedAll int
}

func (f *fakeBackend) Status() map[string]any {
	return map[string]any{"version": "test", "active_sessions": 2}
}
func (f *fakeBackend) Devices() any {
	return []map[string]any{{"device_id": "dev1", "online": true, "active_sessions": 1}}
}
func (f *fakeBackend) DeviceDetail(id string) (any, bool) {
	if id == "dev1" {
		return map[string]any{"device": map[string]any{"device_id": "dev1"}, "online": true}, true
	}
	return nil, false
}
func (f *fakeBackend) SendDeviceCommand(_ context.Context, deviceID, action, reqHost string, body []byte) (any, int) {
	f.mu.Lock()
	f.lastCmdID = deviceID
	f.lastCmdAction = action
	f.lastCmdHost = reqHost
	f.lastCmdBody = string(body)
	f.mu.Unlock()
	return map[string]any{"ok": true, "delivered": true, "transport": "websocket"}, http.StatusOK
}
func (f *fakeBackend) Sessions() any { return []map[string]any{{"session_id": "s1"}} }
func (f *fakeBackend) DisconnectSession(sid string) bool {
	if sid == "s1" {
		f.disconnectedID = sid
		return true
	}
	return false
}
func (f *fakeBackend) DisconnectAllSessions() int {
	f.disconnectedAll++
	return 1
}
func (f *fakeBackend) MaskedConfig() any {
	return map[string]any{"llm": map[string]any{"api_key": "***"}}
}
func (f *fakeBackend) GetSettings() any {
	return map[string]any{"revision": "rev1", "editable_sections": []string{"mcp", "tools", "media"}}
}
func (f *fakeBackend) ValidateSettings(_ context.Context, body []byte) (any, int) {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return map[string]any{"ok": false, "error": "invalid json"}, http.StatusBadRequest
	}
	return map[string]any{"ok": true}, http.StatusOK
}
func (f *fakeBackend) PatchSettings(_ context.Context, body []byte) (any, int) {
	f.mu.Lock()
	f.lastPatch = string(body)
	f.mu.Unlock()
	if strings.Contains(string(body), "stale-rev") {
		return map[string]any{"ok": false, "error": "conflict", "current_revision": "rev1"}, http.StatusConflict
	}
	return map[string]any{"ok": true, "revision": "rev2"}, http.StatusOK
}
func (f *fakeBackend) TestSetting(ctx context.Context, body []byte) (any, int) {
	f.mu.Lock()
	f.lastTest = string(body)
	enter, block := f.probeEnter, f.probeBlock
	f.mu.Unlock()
	if enter != nil {
		select {
		case enter <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return map[string]any{"ok": false, "error": "canceled"}, http.StatusOK
		}
	}
	return map[string]any{"ok": true, "type": "draft"}, http.StatusOK
}
func (f *fakeBackend) Events(ctx context.Context, q EventQuery) (any, int) {
	f.mu.Lock()
	enter, block := f.queryEnter, f.queryBlock
	f.mu.Unlock()
	if enter != nil {
		select {
		case enter <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return map[string]any{"items": []any{}, "error": "canceled"}, http.StatusOK
		}
	}
	return map[string]any{"items": []any{}, "limit": q.Limit, "device_id": q.DeviceID}, http.StatusOK
}
func (f *fakeBackend) Statistics(_ context.Context, q StatsQuery) (any, int) {
	return map[string]any{"bucket": q.Bucket, "device_id": q.DeviceID}, http.StatusOK
}
func (f *fakeBackend) TestProviders(context.Context) map[string]any {
	return map[string]any{"llm": map[string]any{"ok": true}}
}
func (f *fakeBackend) MCPServers() any {
	return []map[string]any{{"name": "mock", "transport": "stdio", "enabled": true, "status": "connected", "tool_count": 1}}
}
func (f *fakeBackend) MCPTools(context.Context) any {
	return []map[string]any{{"name": "builtin__weather", "provider": "builtin", "confirm": false, "session_only": false}}
}
func (f *fakeBackend) TestMCPTool(_ context.Context, name string, _ json.RawMessage, confirm bool) (any, int) {
	switch name {
	case "builtin__play_radio":
		return map[string]any{"ok": false, "error": "tool requires an active device session"}, http.StatusConflict
	case "mcp__fs__write_file":
		if !confirm {
			return map[string]any{"ok": false, "error": "confirmation required"}, http.StatusConflict
		}
		return map[string]any{"ok": true, "content": "wrote"}, http.StatusOK
	case "builtin__weather":
		return map[string]any{"ok": true, "content": "+10C"}, http.StatusOK
	default:
		return map[string]any{"ok": false, "error": "not found"}, http.StatusNotFound
	}
}
func (f *fakeBackend) DeviceMCPTools(_ context.Context, deviceID string) (any, int) {
	if deviceID == "dev1" {
		return map[string]any{
			"ok":                   true,
			"transport":            "websocket",
			"protocol_version":     "2026-07-28",
			"vision_capable":       true,
			"allow_firmware_tools": false,
			"tools":                []map[string]any{{"name": "self.get_system_info", "user_only": true, "risk": "safe", "enabled": true}},
		}, http.StatusOK
	}
	return map[string]any{"ok": false, "error": "offline"}, http.StatusNotFound
}
func (f *fakeBackend) CallDeviceMCPTool(_ context.Context, deviceID, reqHost string, body []byte) (any, int) {
	f.mu.Lock()
	f.lastCmdID = deviceID
	f.lastCmdAction = "mcp/call"
	f.lastCmdHost = reqHost
	f.lastCmdBody = string(body)
	f.mu.Unlock()
	if deviceID != "dev1" {
		return map[string]any{"ok": false, "error": "offline"}, http.StatusNotFound
	}
	return map[string]any{"ok": true, "transport": "websocket", "content": "true", "is_error": false}, http.StatusOK
}
func (f *fakeBackend) DeviceMCPSnapshot(_ context.Context, deviceID, reqHost string, body []byte) (any, int) {
	f.mu.Lock()
	f.lastCmdID = deviceID
	f.lastCmdAction = "mcp/snapshot"
	f.lastCmdHost = reqHost
	f.lastCmdBody = string(body)
	f.mu.Unlock()
	if deviceID != "dev1" {
		return map[string]any{"ok": false, "error": "offline"}, http.StatusNotFound
	}
	return map[string]any{"ok": true, "transport": "websocket", "content_type": "image/jpeg", "bytes": 3, "data_base64": "/9j/"}, http.StatusOK
}
func (f *fakeBackend) DeviceMCPPreview(_ context.Context, deviceID, reqHost, contentType string, body []byte) (any, int) {
	f.mu.Lock()
	f.lastCmdID = deviceID
	f.lastCmdAction = "mcp/preview"
	f.lastCmdHost = reqHost
	f.lastCmdBody = string(body)
	f.mu.Unlock()
	if deviceID != "dev1" {
		return map[string]any{"ok": false, "error": "offline"}, http.StatusNotFound
	}
	return map[string]any{"ok": true, "transport": "websocket", "bytes": len(body)}, http.StatusOK
}
func (f *fakeBackend) OTAActivations() (any, int) {
	return map[string]any{"enabled": false, "mode": "code", "pending": []any{}, "activated": []any{}}, http.StatusOK
}
func (f *fakeBackend) BindOTAActivation(body []byte) (any, int) {
	return map[string]any{"ok": true, "device_id": "dev1"}, http.StatusOK
}
func (f *fakeBackend) RevokeOTAActivation(deviceID string, disconnect bool) (any, int) {
	return map[string]any{"ok": true}, http.StatusOK
}
func (f *fakeBackend) OTAV2Keys() (any, int) {
	return []map[string]any{{"serial_number": "SN1", "updated_at": 1}}, http.StatusOK
}
func (f *fakeBackend) SetOTAV2Key(body []byte) (any, int) {
	return map[string]any{"ok": true}, http.StatusOK
}
func (f *fakeBackend) DeleteOTAV2Key(serial string) (any, int) {
	return map[string]any{"ok": true}, http.StatusOK
}
func (f *fakeBackend) OTAFirmwareList() (any, int) {
	return []map[string]any{}, http.StatusOK
}
func (f *fakeBackend) OTAUploadLimit(kind string) int64 { return 8 * 1024 * 1024 }
func (f *fakeBackend) UploadOTAFirmware(_ context.Context, contentType string, body io.Reader) (any, int) {
	_, _ = io.Copy(io.Discard, body)
	return map[string]any{"id": "fw1", "version": "1.0.0"}, http.StatusCreated
}
func (f *fakeBackend) PatchOTAFirmware(id string, body []byte) (any, int) {
	return map[string]any{"id": id, "status": "active"}, http.StatusOK
}
func (f *fakeBackend) DeleteOTAFirmware(id string, force bool) (any, int) {
	if id == "fw-active" && !force {
		return map[string]any{"ok": false, "error": "active release requires force=1"}, http.StatusConflict
	}
	return map[string]any{"ok": true}, http.StatusOK
}
func (f *fakeBackend) OTAAssetsList() (any, int) {
	return []map[string]any{}, http.StatusOK
}
func (f *fakeBackend) UploadOTAAsset(_ context.Context, contentType string, body io.Reader) (any, int) {
	_, _ = io.Copy(io.Discard, body)
	return map[string]any{"id": "a1", "format": "lvgl"}, http.StatusCreated
}
func (f *fakeBackend) DeleteOTAAsset(id string) (any, int) {
	return map[string]any{"ok": true}, http.StatusOK
}
func (f *fakeBackend) SetDeviceOTATarget(deviceID string, body []byte) (any, int) {
	return map[string]any{"ok": true}, http.StatusOK
}
func (f *fakeBackend) PushDeviceOTAAsset(_ context.Context, deviceID, reqHost string, body []byte) (any, int) {
	return map[string]any{"ok": true, "transport": "websocket"}, http.StatusOK
}
func (f *fakeBackend) Reload() error {
	f.reloads++
	return f.reloadErr
}

func newAdminServer(t *testing.T, token string) (*httptest.Server, *fakeBackend) {
	t.Helper()
	b := &fakeBackend{}
	h := New(token, b, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, b
}

func TestAdminOTARoutes(t *testing.T) {
	srv, _ := newAdminServer(t, "secret-token")
	do := func(method, path, ct string, body io.Reader) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret-token")
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, raw
	}

	if code, _ := do(http.MethodGet, "/admin/api/ota/activations", "", nil); code != http.StatusOK {
		t.Fatalf("GET activations = %d", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/ota/activations", "", nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST activations = %d, want 405", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/ota/activations/bind", "application/json", strings.NewReader(`{"code":"123456"}`)); code != http.StatusOK {
		t.Fatalf("POST bind = %d", code)
	}
	if code, _ := do(http.MethodDelete, "/admin/api/ota/activations/dev1?disconnect=1", "", nil); code != http.StatusOK {
		t.Fatalf("DELETE activation = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/ota/v2-keys", "", nil); code != http.StatusOK {
		t.Fatalf("GET v2-keys = %d", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/ota/v2-keys", "application/json", strings.NewReader(`{"serial_number":"SN1","key_hex":"`+strings.Repeat("ab", 32)+`"}`)); code != http.StatusOK {
		t.Fatalf("POST v2-keys = %d", code)
	}
	if code, _ := do(http.MethodDelete, "/admin/api/ota/v2-keys/SN1", "", nil); code != http.StatusOK {
		t.Fatalf("DELETE v2-keys = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/ota/firmware", "", nil); code != http.StatusOK {
		t.Fatalf("GET firmware = %d", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/ota/firmware", "multipart/form-data; boundary=xyz", strings.NewReader("--xyz--")); code != http.StatusCreated {
		t.Fatalf("POST firmware = %d", code)
	}
	if code, _ := do(http.MethodPatch, "/admin/api/ota/firmware/fw1", "application/json", strings.NewReader(`{"status":"active"}`)); code != http.StatusOK {
		t.Fatalf("PATCH firmware = %d", code)
	}
	if code, _ := do(http.MethodDelete, "/admin/api/ota/firmware/fw-active", "", nil); code != http.StatusConflict {
		t.Fatalf("DELETE active firmware without force = %d, want 409", code)
	}
	if code, _ := do(http.MethodDelete, "/admin/api/ota/firmware/fw-active?force=1", "", nil); code != http.StatusOK {
		t.Fatalf("DELETE active firmware with force = %d, want 200", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/ota/assets", "", nil); code != http.StatusOK {
		t.Fatalf("GET assets = %d", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/ota/assets", "multipart/form-data; boundary=xyz", strings.NewReader("--xyz--")); code != http.StatusCreated {
		t.Fatalf("POST assets = %d", code)
	}
	if code, _ := do(http.MethodDelete, "/admin/api/ota/assets/a1", "", nil); code != http.StatusOK {
		t.Fatalf("DELETE assets = %d", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/devices/dev1/ota/target", "application/json", strings.NewReader(`{"firmware_id":"fw1","force":true}`)); code != http.StatusOK {
		t.Fatalf("POST ota/target = %d", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/devices/dev1/ota/push-asset", "application/json", strings.NewReader(`{"asset_id":"a1","confirm":true}`)); code != http.StatusOK {
		t.Fatalf("POST ota/push-asset = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/devices/dev1/ota/push-asset", "", nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET ota/push-asset = %d, want 405", code)
	}
}

func TestAdminDeviceMCPRoutes(t *testing.T) {
	srv, b := newAdminServer(t, "secret-token")
	auth := func(method, path, ct string, body io.Reader) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer secret-token")
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := auth(http.MethodGet, "/admin/api/devices/dev1/mcp/tools", "", nil)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"self.get_system_info"`) {
		t.Fatalf("GET mcp/tools = %d %s", resp.StatusCode, raw)
	}
	if resp := auth(http.MethodPost, "/admin/api/devices/dev1/mcp/tools", "", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		resp.Body.Close()
		t.Fatalf("POST mcp/tools = %d", resp.StatusCode)
	}
	jsonReq := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(b)
		}
		resp := auth(method, path, "application/json", rdr)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, raw
	}
	code, raw := jsonReq(http.MethodPost, "/admin/api/devices/dev1/mcp/call", map[string]any{"name": "self.reboot"})
	if code != http.StatusOK || !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("mcp/call = %d %s", code, raw)
	}
	b.mu.Lock()
	gotAction, gotBody := b.lastCmdAction, b.lastCmdBody
	b.mu.Unlock()
	if gotAction != "mcp/call" || !strings.Contains(gotBody, "self.reboot") {
		t.Fatalf("backend call not invoked: action=%q body=%q", gotAction, gotBody)
	}
	code, raw = jsonReq(http.MethodPost, "/admin/api/devices/dev1/mcp/snapshot", map[string]any{"quality": 80})
	if code != http.StatusOK || !strings.Contains(string(raw), `"data_base64"`) {
		t.Fatalf("mcp/snapshot = %d %s", code, raw)
	}
	big := map[string]any{"quality": 80, "padding": strings.Repeat("x", 5*1024)}
	code, _ = jsonReq(http.MethodPost, "/admin/api/devices/dev1/mcp/snapshot", big)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized snapshot body = %d", code)
	}
	code, raw = jsonReq(http.MethodPost, "/admin/api/devices/dev1/mcp/preview", map[string]any{"url": "https://example.com/a.png"})
	if code != http.StatusOK {
		t.Fatalf("mcp/preview = %d %s", code, raw)
	}
	code, raw = jsonReq(http.MethodGet, "/admin/api/devices/dev2/mcp/tools", nil)
	if code != http.StatusNotFound || !strings.Contains(string(raw), "offline") {
		t.Fatalf("offline mcp/tools = %d %s", code, raw)
	}
}

func TestAdminShellAndAuth(t *testing.T) {
	srv, b := newAdminServer(t, "secret-token")

	// HTML shell is public and contains no secrets.
	resp, err := http.Get(srv.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "xiaozhi-go") {
		t.Fatalf("shell: status=%d", resp.StatusCode)
	}
	if strings.Contains(string(body), "secret-token") {
		t.Fatal("admin token must not be embedded into HTML")
	}

	// Path traversal on assets must be rejected.
	resp, err = http.Get(srv.URL + "/admin/assets/../index.html")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("asset traversal status = %d", resp.StatusCode)
	}

	// All embedded UI assets must be served with expected MIME types and contain no secrets.
	assets := map[string]string{
		"/admin/assets/styles.css":      "text/css",
		"/admin/assets/api.js":          "application/javascript",
		"/admin/assets/app.js":          "application/javascript",
		"/admin/assets/i18n/index.js":   "application/javascript",
		"/admin/assets/i18n/ru.js":      "application/javascript",
		"/admin/assets/i18n/en.js":      "application/javascript",
		"/admin/assets/tab-overview.js": "application/javascript",
		"/admin/assets/tab-config.js":   "application/javascript",
		"/admin/assets/tab-skills.js":   "application/javascript",
		"/admin/assets/tab-devices.js":  "application/javascript",
		"/admin/assets/tab-events.js":   "application/javascript",
		"/admin/assets/tab-stats.js":    "application/javascript",
	}
	for p, wantCT := range assets {
		r, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		ab, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != 200 || !strings.Contains(r.Header.Get("Content-Type"), wantCT) {
			t.Fatalf("asset %s: status=%d ct=%q", p, r.StatusCode, r.Header.Get("Content-Type"))
		}
		if strings.Contains(string(ab), "secret-token") {
			t.Fatalf("asset %s leaked admin token", p)
		}
	}

	// API without token -> 401.
	for _, p := range []string{"/admin/api/status", "/admin/api/settings", "/admin/api/devices/dev1", "/admin/api/events", "/admin/api/statistics"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s without token = %d, want 401", p, resp.StatusCode)
		}
	}

	// API with wrong token -> 401.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/admin/api/status", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status with wrong token = %d, want 401", resp.StatusCode)
	}

	do := func(method, path string, payload string) (int, map[string]any) {
		var rdr io.Reader
		if payload != "" {
			rdr = strings.NewReader(payload)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rdr)
		req.Header.Set("Authorization", "Bearer secret-token")
		if payload != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return resp.StatusCode, m
	}

	if code, _ := do(http.MethodGet, "/admin/api/status", ""); code != 200 {
		t.Fatalf("status with token = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/devices", ""); code != 200 {
		t.Fatalf("devices = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/devices/dev1", ""); code != 200 {
		t.Fatalf("device detail dev1 = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/devices/missing", ""); code != 404 {
		t.Fatalf("device detail missing = %d, want 404", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/sessions", ""); code != 200 {
		t.Fatalf("sessions = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/sessions/disconnect", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET sessions/disconnect = %d, want 405", code)
	}
	if code, m := do(http.MethodPost, "/admin/api/sessions/disconnect", ""); code != 200 || m["disconnected"] != float64(1) || b.disconnectedAll != 1 {
		t.Fatalf("POST sessions/disconnect = %d %+v", code, m)
	}
	if code, _ := do(http.MethodGet, "/admin/api/sessions/s1/disconnect", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET sessions/s1/disconnect = %d, want 405", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/sessions/missing/disconnect", ""); code != http.StatusNotFound {
		t.Fatalf("POST sessions/missing/disconnect = %d, want 404", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/sessions/s1/disconnect", ""); code != 200 || b.disconnectedID != "s1" {
		t.Fatalf("POST sessions/s1/disconnect = %d id=%q", code, b.disconnectedID)
	}
	if code, _ := do(http.MethodGet, "/admin/api/config", ""); code != 200 {
		t.Fatalf("config = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/settings", ""); code != 200 {
		t.Fatalf("settings GET = %d", code)
	}
	if code, _ := do(http.MethodPatch, "/admin/api/settings", `{"expected_revision":"stale-rev"}`); code != 409 {
		t.Fatalf("settings PATCH stale = %d, want 409", code)
	}
	if code, _ := do(http.MethodPatch, "/admin/api/settings", `{"expected_revision":"rev1"}`); code != 200 {
		t.Fatalf("settings PATCH = %d, want 200", code)
	}
	if code, _ := do(http.MethodPatch, "/admin/api/settings", strings.Repeat("x", maxSettingsBodyBytes+10)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("settings PATCH oversized = %d, want 413", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/settings/validate", `{}`); code != 200 {
		t.Fatalf("settings validate = %d", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/settings/test", `{"type":"news","url":"https://example.com/rss"}`); code != 200 {
		t.Fatalf("settings test = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/events?limit=500", ""); code != 400 {
		t.Fatalf("events invalid limit = %d, want 400", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/events?limit=25&device_id=dev1", ""); code != 200 {
		t.Fatalf("events valid = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/statistics?bucket=5m", ""); code != 400 {
		t.Fatalf("stats invalid bucket = %d, want 400", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/statistics?bucket=1h&device_id=dev1", ""); code != 200 {
		t.Fatalf("stats valid = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/reload", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET reload = %d, want 405", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/reload", ""); code != 200 || b.reloads != 1 {
		t.Fatalf("POST reload code=%d reloads=%d", code, b.reloads)
	}
	if code, _ := do(http.MethodPost, "/admin/api/providers/test", ""); code != 200 {
		t.Fatalf("providers/test = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/nope", ""); code != 404 {
		t.Fatalf("unknown api = %d, want 404", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/mcp/servers", ""); code != 200 {
		t.Fatalf("mcp/servers = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/mcp/tools", ""); code != 200 {
		t.Fatalf("mcp/tools = %d", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/mcp/test", `{"name":"unknown"}`); code != 404 {
		t.Fatalf("unknown tool test = %d, want 404", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/mcp/test", `{"name":"builtin__play_radio"}`); code != 409 {
		t.Fatalf("session-only tool test = %d, want 409", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/mcp/test", `{"name":"mcp__fs__write_file","confirm":false}`); code != 409 {
		t.Fatalf("confirm missing tool test = %d, want 409", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/mcp/test", `{"name":"mcp__fs__write_file","confirm":true}`); code != 200 {
		t.Fatalf("confirm true tool test = %d, want 200", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/mcp/test", `{"name":"builtin__weather"}`); code != 200 {
		t.Fatalf("weather tool test = %d, want 200", code)
	}
}

func TestSettingsTestConcurrencyLimit(t *testing.T) {
	srv, b := newAdminServer(t, "secret-token")
	b.probeEnter = make(chan struct{}, maxConcurrentProbes+2)
	b.probeBlock = make(chan struct{})

	var wg sync.WaitGroup
	for i := 0; i < maxConcurrentProbes; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/api/settings/test", strings.NewReader(`{"type":"news"}`))
			req.Header.Set("Authorization", "Bearer secret-token")
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	for i := 0; i < maxConcurrentProbes; i++ {
		select {
		case <-b.probeEnter:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for probes to enter")
		}
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/api/settings/test", strings.NewReader(`{"type":"news"}`))
	req.Header.Set("Authorization", "Bearer secret-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("5th concurrent probe = %d, want 429", resp.StatusCode)
	}
	close(b.probeBlock)
	wg.Wait()
}

func TestAdminRateLimit(t *testing.T) {
	srv, _ := newAdminServer(t, "secret-token")
	var last int
	for i := 0; i < 12; i++ {
		resp, err := http.Get(srv.URL + "/admin/api/status")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		last = resp.StatusCode
		if i < 10 && last != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i+1, last)
		}
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("11th failed attempt: got %d, want 429", last)
	}
	// Valid token is still accepted after failures.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/admin/api/status", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("valid token after failures: %d", resp.StatusCode)
	}
}

func TestHistoryQueryLimitsAndConcurrency(t *testing.T) {
	srv, b := newAdminServer(t, "secret-token")
	doGet := func(path string) int {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer secret-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	cases := []string{
		"/admin/api/events?from=2026-12-31T10:00:00Z&to=2026-12-31T09:00:00Z",
		"/admin/api/events?from=2026-11-01T00:00:00Z&to=2026-12-31T00:00:00Z",
		"/admin/api/events?level=verbose",
		"/admin/api/events?device_id=" + strings.Repeat("d", maxFilterLen+1),
		"/admin/api/events?session_id=" + strings.Repeat("s", maxFilterLen+1),
		"/admin/api/events?kind=" + strings.Repeat("k", maxKindLen+1),
		"/admin/api/events?cursor=" + strings.Repeat("c", maxCursorLen+1),
		"/admin/api/statistics?from=2026-12-31T10:00:00Z&to=2026-12-31T09:00:00Z",
		"/admin/api/statistics?from=2026-11-01T00:00:00Z&to=2026-12-31T00:00:00Z",
		"/admin/api/statistics?device_id=" + strings.Repeat("d", maxFilterLen+1),
	}
	for _, p := range cases {
		if code := doGet(p); code != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400", p, code)
		}
	}

	// Concurrency cap (maxConcurrentQueries -> 429).
	b.queryEnter = make(chan struct{}, maxConcurrentQueries+2)
	b.queryBlock = make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < maxConcurrentQueries; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = doGet("/admin/api/events?limit=10")
		}()
	}
	for i := 0; i < maxConcurrentQueries; i++ {
		select {
		case <-b.queryEnter:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for history queries to enter")
		}
	}
	if code := doGet("/admin/api/events?limit=10"); code != http.StatusTooManyRequests {
		t.Fatalf("events over concurrency limit = %d, want 429", code)
	}
	if code := doGet("/admin/api/statistics?bucket=1h"); code != http.StatusTooManyRequests {
		t.Fatalf("statistics over concurrency limit = %d, want 429", code)
	}
	close(b.queryBlock)
	wg.Wait()
}

func TestDeviceCommandRoutes(t *testing.T) {
	srv, b := newAdminServer(t, "secret-token")
	doReq := func(method, path, body string) int {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	for _, action := range []string{"notify", "alert", "system", "custom", "emotion"} {
		if code := doReq(http.MethodPost, "/admin/api/devices/AA%3ABB/"+action, `{"x":1}`); code != http.StatusOK {
			t.Fatalf("POST %s = %d, want 200", action, code)
		}
		b.mu.Lock()
		gotID, gotAction, gotHost := b.lastCmdID, b.lastCmdAction, b.lastCmdHost
		b.mu.Unlock()
		if gotID != "AA:BB" || gotAction != action || gotHost == "" {
			t.Fatalf("action=%s got=(%q,%q,%q)", action, gotID, gotAction, gotHost)
		}
		if code := doReq(http.MethodGet, "/admin/api/devices/AA%3ABB/"+action, ""); code != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s = %d, want 405", action, code)
		}
	}
	if code := doReq(http.MethodPost, "/admin/api/devices/AA%3ABB/unknown", `{}`); code != http.StatusNotFound {
		t.Fatalf("unknown action = %d, want 404", code)
	}
	big := `{"payload":{"a":"` + strings.Repeat("x", maxTestBodyBytes+10) + `"}}`
	if code := doReq(http.MethodPost, "/admin/api/devices/AA%3ABB/custom", big); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", code)
	}
}

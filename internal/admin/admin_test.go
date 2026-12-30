package admin

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeBackend struct {
	reloads   int
	reloadErr error
}

func (f *fakeBackend) Status() map[string]any {
	return map[string]any{"version": "test", "active_sessions": 2}
}
func (f *fakeBackend) Devices() any  { return []map[string]any{{"device_id": "dev1"}} }
func (f *fakeBackend) Sessions() any { return []map[string]any{{"session_id": "s1"}} }
func (f *fakeBackend) MaskedConfig() any {
	return map[string]any{"llm": map[string]any{"api_key": "***"}}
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

	// API without token -> 401.
	resp, err = http.Get(srv.URL + "/admin/api/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without token = %d, want 401", resp.StatusCode)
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

	do := func(method, path string) (int, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer secret-token")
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

	if code, _ := do(http.MethodGet, "/admin/api/status"); code != 200 {
		t.Fatalf("status with token = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/devices"); code != 200 {
		t.Fatalf("devices = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/sessions"); code != 200 {
		t.Fatalf("sessions = %d", code)
	}
	code, cfg := do(http.MethodGet, "/admin/api/config")
	if code != 200 {
		t.Fatalf("config = %d", code)
	}
	if raw, _ := json.Marshal(cfg); strings.Contains(string(raw), "api-key") && strings.Contains(string(raw), "sk-") {
		t.Fatalf("config not masked: %s", raw)
	}
	if code, _ := do(http.MethodGet, "/admin/api/reload"); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET reload = %d, want 405", code)
	}
	if code, _ := do(http.MethodPost, "/admin/api/reload"); code != 200 || b.reloads != 1 {
		t.Fatalf("POST reload code=%d reloads=%d", code, b.reloads)
	}
	if code, _ := do(http.MethodPost, "/admin/api/providers/test"); code != 200 {
		t.Fatalf("providers/test = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/nope"); code != 404 {
		t.Fatalf("unknown api = %d, want 404", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/mcp/servers"); code != 200 {
		t.Fatalf("mcp/servers = %d", code)
	}
	if code, _ := do(http.MethodGet, "/admin/api/mcp/tools"); code != 200 {
		t.Fatalf("mcp/tools = %d", code)
	}
	postJSON := func(path, payload string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer secret-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := postJSON("/admin/api/mcp/test", `{"name":"unknown"}`); code != 404 {
		t.Fatalf("unknown tool test = %d, want 404", code)
	}
	if code := postJSON("/admin/api/mcp/test", `{"name":"builtin__play_radio"}`); code != 409 {
		t.Fatalf("session-only tool test = %d, want 409", code)
	}
	if code := postJSON("/admin/api/mcp/test", `{"name":"mcp__fs__write_file","confirm":false}`); code != 409 {
		t.Fatalf("confirm missing tool test = %d, want 409", code)
	}
	if code := postJSON("/admin/api/mcp/test", `{"name":"mcp__fs__write_file","confirm":true}`); code != 200 {
		t.Fatalf("confirm true tool test = %d, want 200", code)
	}
	if code := postJSON("/admin/api/mcp/test", `{"name":"builtin__weather"}`); code != 200 {
		t.Fatalf("weather tool test = %d, want 200", code)
	}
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

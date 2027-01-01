package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/settings"
)

func writeSettingsTestConfig(t *testing.T, dir, settingsPath, extra string) string {
	t.Helper()
	cfg := fmt.Sprintf(`
server:
  http_listen: "127.0.0.1:0"
  ws_listen: "127.0.0.1:0"
chat:
  history_dir: %q
  registry_file: %q
admin:
  enabled: true
  token: "tok"
  settings_file: %q
observability:
  enabled: true
  dir: %q
log:
  level: "error"
%s
`, filepath.Join(dir, "devices"), filepath.Join(dir, "devices", "registry.json"), settingsPath, filepath.Join(dir, "obs"), extra)
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPatchSettingsPersistFailureDoesNotStartMCP(t *testing.T) {
	dir := t.TempDir()
	adminDir := filepath.Join(dir, "admin")
	if err := os.MkdirAll(adminDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(adminDir, 0o755) })
	cfgPath := writeSettingsTestConfig(t, dir, filepath.Join(adminDir, "settings.yaml"), `
mcp:
  enabled: true
  allow_private_endpoints: true
`)
	a, err := New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.shutdown()

	var hit atomic.Int32
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer mcpSrv.Close()

	rev := a.loaded.Revision
	body := fmt.Sprintf(`{"expected_revision":%q,"mcp":{"servers":[{"op":"create","name":"probe","transport":"http","url":%q,"enabled":true}]}}`, rev, mcpSrv.URL)
	_, code := a.PatchSettings(context.Background(), []byte(body))
	if code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on persist failure, got %d", code)
	}
	time.Sleep(100 * time.Millisecond)
	if hit.Load() != 0 {
		t.Fatalf("MCP server must NOT be contacted when persist fails, got %d hits", hit.Load())
	}
	if a.loaded.Revision != rev {
		t.Fatalf("revision must remain unchanged on persist failure")
	}
}

func TestPatchSettingsOfflineMCPSucceedsAndReconnects(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "admin", "settings.yaml")
	cfgPath := writeSettingsTestConfig(t, dir, settingsPath, `
mcp:
  enabled: true
  tool_timeout: "500ms"
  allow_private_endpoints: true
`)
	a, err := New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.shutdown()

	// Closed local port simulates offline MCP server.
	var down atomic.Bool
	down.Store(true)
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-03-26"}}`, req.ID)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"echo","description":"e"}]}}`, req.ID)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer mcpSrv.Close()

	// Missing expected_revision -> 400.
	if _, code := a.PatchSettings(context.Background(), []byte(`{}`)); code != http.StatusBadRequest {
		t.Fatalf("missing expected_revision = %d, want 400", code)
	}

	rev := a.loaded.Revision
	body := fmt.Sprintf(`{"expected_revision":%q,"mcp":{"servers":[{"op":"create","name":"off1","transport":"http","url":%q,"enabled":true}]}}`, rev, mcpSrv.URL)
	resp, code := a.PatchSettings(context.Background(), []byte(body))
	if code != http.StatusOK {
		t.Fatalf("offline MCP save failed: code=%d resp=%+v", code, resp)
	}
	// Bring MCP server online and wait for background reconnect.
	down.Store(false)
	deadline := time.Now().Add(4 * time.Second)
	connected := false
	for time.Now().Before(deadline) {
		stRaw := a.MCPServers()
		b, _ := json.Marshal(stRaw)
		if strings.Contains(string(b), `"status":"connected"`) {
			connected = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !connected {
		t.Fatalf("expected offline MCP to reconnect once online; status=%+v", a.MCPServers())
	}

	// External edit to base YAML must cause 409 Conflict with stale revision.
	curRev := a.loaded.Revision
	baseBytes, _ := os.ReadFile(cfgPath)
	if err := os.WriteFile(cfgPath, append(baseBytes, []byte("\n# external edit\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	_, code = a.PatchSettings(context.Background(), []byte(fmt.Sprintf(`{"expected_revision":%q,"tools":{"weather":{"default_city":"Омск"}}}`, curRev)))
	if code != http.StatusConflict {
		t.Fatalf("expected 409 after external YAML edit, got %d", code)
	}

	// Reload picks up external YAML edit cleanly.
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}

	// Concurrent PatchSettings and Reload must stay race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = a.Reload()
		}()
		go func(idx int) {
			defer wg.Done()
			r := a.GetSettings()
			b, _ := json.Marshal(r)
			var m struct {
				Revision string `json:"revision"`
			}
			_ = json.Unmarshal(b, &m)
			_, _ = a.PatchSettings(context.Background(), []byte(fmt.Sprintf(`{"expected_revision":%q,"tools":{"weather":{"default_city":"City%d"}}}`, m.Revision, idx)))
		}(i)
	}
	wg.Wait()
}

func TestPatchSettingsKeyedCollectionOpsRebase(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "admin", "settings.yaml")
	cfgPath := writeSettingsTestConfig(t, dir, settingsPath, `
mcp:
  enabled: false
tools:
  news:
    feeds:
      - "https://a.example/rss"
      - "https://b.example/rss"
    max_items: 5
media:
  enabled: false
  stations:
    - id: "jazz"
      name: "Jazz FM"
      url: "https://a.example/jazz.mp3"
      aliases: ["джаз"]
      enabled: true
`)
	a, err := New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.shutdown()

	rev1 := a.loaded.Revision
	bodyA := fmt.Sprintf(`{"expected_revision":%q,"tools":{"news":{"feed_ops":[{"op":"add","url":"https://c.example/rss"}]}},"media":{"station_ops":[{"op":"update","id":"jazz","enabled":false}]}}`, rev1)
	if _, code := a.PatchSettings(context.Background(), []byte(bodyA)); code != http.StatusOK {
		t.Fatalf("first keyed patch = %d", code)
	}
	rev2 := a.loaded.Revision
	if rev2 == rev1 {
		t.Fatal("expected new revision after first patch")
	}

	// A second tab with the stale revision still gets 409.
	stale := fmt.Sprintf(`{"expected_revision":%q,"tools":{"news":{"feed_ops":[{"op":"add","url":"https://d.example/rss"}]}}}`, rev1)
	if _, code := a.PatchSettings(context.Background(), []byte(stale)); code != http.StatusConflict {
		t.Fatalf("stale patch = %d, want 409", code)
	}

	// After reloading fresh settings, keyed ops preserve changes from the first tab.
	rebased := fmt.Sprintf(`{"expected_revision":%q,"tools":{"news":{"feed_ops":[{"op":"add","url":"https://d.example/rss"},{"op":"remove","url":"https://a.example/rss"}]}},"media":{"station_ops":[{"op":"create","id":"rock","name":"Rock","url":"https://a.example/rock.mp3"},{"op":"update","id":"jazz","name":"Jazz FM 2"}]}}`, rev2)
	resp, code := a.PatchSettings(context.Background(), []byte(rebased))
	if code != http.StatusOK {
		t.Fatalf("rebased patch = %d: %+v", code, resp)
	}
	raw, _ := json.Marshal(a.GetSettings())
	var view struct {
		Tools struct {
			News struct {
				Feeds []string `json:"feeds"`
			} `json:"news"`
		} `json:"tools"`
		Media struct {
			Stations []struct {
				ID      string `json:"id"`
				Name    string `json:"name"`
				Enabled bool   `json:"enabled"`
			} `json:"stations"`
		} `json:"media"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	wantFeeds := []string{"https://b.example/rss", "https://c.example/rss", "https://d.example/rss"}
	if fmt.Sprint(view.Tools.News.Feeds) != fmt.Sprint(wantFeeds) {
		t.Fatalf("feeds = %v, want %v", view.Tools.News.Feeds, wantFeeds)
	}
	stations := map[string]struct {
		name    string
		enabled bool
	}{}
	for _, st := range view.Media.Stations {
		stations[st.ID] = struct {
			name    string
			enabled bool
		}{st.Name, st.Enabled}
	}
	if stations["jazz"].name != "Jazz FM 2" || stations["jazz"].enabled {
		t.Fatalf("first tab station change lost: %+v", stations["jazz"])
	}
	if stations["rock"].name != "Rock" || !stations["rock"].enabled {
		t.Fatalf("created station missing or wrong: %+v", stations["rock"])
	}
}

func TestSettingDraftDoesNotPersistOrLeakSecrets(t *testing.T) {
	// Test same-origin search draft that returns an error — secret must never appear in response.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusUnauthorized)
	}))
	defer badSrv.Close()

	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "admin", "settings.yaml")
	cfgPath := writeSettingsTestConfig(t, dir, settingsPath, fmt.Sprintf(`
tools:
  search:
    provider: tavily
    base_url: %q
    api_key: "super-secret-search-key"
    allow_private_endpoints: true
mcp:
  enabled: true
  allow_private_endpoints: true
  servers:
    - name: s1
      transport: http
      url: "https://example.com/mcp"
      headers:
        Authorization: "Bearer super-secret-hdr"
      enabled: false
`, badSrv.URL))
	a, err := New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.shutdown()

	resp, code := a.TestSetting(context.Background(), []byte(fmt.Sprintf(
		`{"type":"search","provider":"tavily","base_url":%q,"api_key":{"action":"keep"}}`, badSrv.URL,
	)))
	if code != http.StatusOK {
		t.Fatalf("draft search test code=%d", code)
	}
	raw, _ := json.Marshal(resp)
	if strings.Contains(string(raw), "super-secret-search-key") {
		t.Fatalf("secret leaked in test response: %s", raw)
	}
	// Ensure overlay file was NOT created by draft test.
	if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
		t.Fatalf("draft test must not persist settings overlay")
	}

	// Reject stdio test request.
	if _, code := a.TestSetting(context.Background(), []byte(`{"type":"mcp","transport":"stdio","url":"https://x.example"}`)); code != http.StatusBadRequest {
		t.Fatalf("stdio test = %d, want 400", code)
	}
}

func TestSettingDraftRejectsCrossOriginSecretReuse(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "admin", "settings.yaml")
	cfgPath := writeSettingsTestConfig(t, dir, settingsPath, `
tools:
  search:
    provider: tavily
    api_key: "super-secret-search-key"
    allow_private_endpoints: true
mcp:
  enabled: true
  allow_private_endpoints: true
  servers:
    - name: s1
      transport: http
      url: "https://origin-a.example/mcp"
      headers:
        Authorization: "Bearer super-secret-hdr"
      enabled: false
`)
	a, err := New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.shutdown()

	var otherHits atomic.Int32
	var sawSecret atomic.Bool
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		if strings.Contains(r.Header.Get("Authorization"), "super-secret") {
			sawSecret.Store(true)
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-03-26"}}`, req.ID)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[]}}`, req.ID)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer otherSrv.Close()

	// Search: keep stored key on different base_url origin -> 400, zero hits.
	if _, code := a.TestSetting(context.Background(), []byte(fmt.Sprintf(
		`{"type":"search","provider":"tavily","base_url":%q,"api_key":{"action":"keep"}}`, otherSrv.URL,
	))); code != http.StatusBadRequest {
		t.Fatalf("search cross-origin keep = %d, want 400", code)
	}
	// Search: keep stored key on different provider -> 400, zero hits.
	if _, code := a.TestSetting(context.Background(), []byte(
		`{"type":"search","provider":"yandex","folder_id":"f1","api_key":{"action":"keep"}}`,
	)); code != http.StatusBadRequest {
		t.Fatalf("search cross-provider keep = %d, want 400", code)
	}
	// MCP: omit stored header on different origin -> 400, zero hits.
	if _, code := a.TestSetting(context.Background(), []byte(fmt.Sprintf(
		`{"type":"mcp","name":"s1","transport":"http","url":%q}`, otherSrv.URL,
	))); code != http.StatusBadRequest {
		t.Fatalf("mcp cross-origin omitted header = %d, want 400", code)
	}
	// MCP: explicit keep of stored header on different origin -> 400, zero hits.
	if _, code := a.TestSetting(context.Background(), []byte(fmt.Sprintf(
		`{"type":"mcp","name":"s1","transport":"http","url":%q,"headers":{"Authorization":{"action":"keep"}}}`, otherSrv.URL,
	))); code != http.StatusBadRequest {
		t.Fatalf("mcp cross-origin keep header = %d, want 400", code)
	}
	if otherHits.Load() != 0 {
		t.Fatalf("expected 0 outbound hits on rejected cross-origin tests, got %d", otherHits.Load())
	}

	// MCP: explicit delete of stored header on different origin -> allowed, no secret sent.
	resp, code := a.TestSetting(context.Background(), []byte(fmt.Sprintf(
		`{"type":"mcp","name":"s1","transport":"http","url":%q,"headers":{"Authorization":{"action":"delete"}}}`, otherSrv.URL,
	)))
	if code != http.StatusOK {
		t.Fatalf("mcp cross-origin explicit delete = %d resp=%+v", code, resp)
	}
	if sawSecret.Load() {
		t.Fatal("stored secret leaked on cross-origin test after explicit delete")
	}
	// MCP: explicit set of stored header on different origin -> allowed, no stored secret sent.
	resp, code = a.TestSetting(context.Background(), []byte(fmt.Sprintf(
		`{"type":"mcp","name":"s1","transport":"http","url":%q,"headers":{"Authorization":{"action":"set","value":"Bearer new-draft-tok"}}}`, otherSrv.URL,
	)))
	if code != http.StatusOK {
		t.Fatalf("mcp cross-origin explicit set = %d resp=%+v", code, resp)
	}
	if sawSecret.Load() {
		t.Fatal("stored secret leaked on cross-origin test after explicit set")
	}
	// MCP: case-insensitive duplicate headers -> 400.
	if _, code = a.TestSetting(context.Background(), []byte(fmt.Sprintf(
		`{"type":"mcp","name":"s1","transport":"http","url":%q,"headers":{"Authorization":{"action":"set","value":"Bearer a"},"authorization":{"action":"set","value":"Bearer b"}}}`, otherSrv.URL,
	))); code != http.StatusBadRequest {
		t.Fatalf("mcp duplicate case-insensitive headers = %d, want 400", code)
	}
	// MCP: lowercase "authorization" replaces stored "Authorization" cleanly without leaking stored secret.
	resp, code = a.TestSetting(context.Background(), []byte(fmt.Sprintf(
		`{"type":"mcp","name":"s1","transport":"http","url":%q,"headers":{"authorization":{"action":"set","value":"Bearer new-draft-tok"}}}`, otherSrv.URL,
	)))
	if code != http.StatusOK {
		t.Fatalf("mcp lowercase replace on cross-origin = %d resp=%+v", code, resp)
	}
	if sawSecret.Load() {
		t.Fatal("stored secret leaked on cross-origin test after lowercase replace")
	}
}

func TestSettingSearchDraftClearsFolderID(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "admin", "settings.yaml")
	cfgPath := writeSettingsTestConfig(t, dir, settingsPath, `
tools:
  search:
    provider: yandex
    api_key: "secret-yandex-key"
    folder_id: "stored-folder"
`)
	a, err := New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.shutdown()

	resp, code := a.TestSetting(context.Background(), []byte(
		`{"type":"search","provider":"yandex","folder_id":"","api_key":{"action":"keep"}}`,
	))
	if code != http.StatusOK {
		t.Fatalf("expected 200 diagnostic response, got %d resp=%+v", code, resp)
	}
	raw, _ := json.Marshal(resp)
	s := string(raw)
	if !strings.Contains(s, `"ok":false`) || !strings.Contains(s, "folder_id") {
		t.Fatalf("expected validation error mentioning folder_id when cleared, got %s", s)
	}
}

func TestBuildLoadedFromMatchesLoad(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "admin", "settings.yaml")
	cfgPath := writeSettingsTestConfig(t, dir, settingsPath, `
tools:
  weather:
    default_city: "Москва"
mcp:
  servers:
    - name: y1
      transport: http
      url: "https://example.com/mcp"
      enabled: true
`)
	base, err := settings.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	patch := settings.PatchRequest{}
	city := "Казань"
	patch.Tools = &settings.ToolsPatch{Weather: &settings.WeatherPatch{DefaultCity: &city}}
	ov2, merged, _, fe, err := settings.ApplyPatch(base, patch)
	if err != nil || fe != nil {
		t.Fatalf("ApplyPatch failed: fe=%v err=%v", fe, err)
	}
	ovRaw, err := settings.WriteOverlayBytes(settingsPath, ov2)
	if err != nil {
		t.Fatal(err)
	}
	fromDisk, err := settings.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	fromMem := settings.BuildLoadedFrom(base, ov2, ovRaw, merged)
	if fromMem.Revision != fromDisk.Revision {
		t.Fatalf("revision mismatch: mem=%q disk=%q", fromMem.Revision, fromDisk.Revision)
	}
	if fromMem.Provenance["tools.weather.default_city"].Origin != "overlay" ||
		fromMem.Provenance["tools.weather.default_city"] != fromDisk.Provenance["tools.weather.default_city"] {
		t.Fatalf("provenance mismatch: mem=%+v disk=%+v", fromMem.Provenance["tools.weather.default_city"], fromDisk.Provenance["tools.weather.default_city"])
	}
}

func TestPatchSettingsPublishesConsistentPreparedSnapshot(t *testing.T) {
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "admin", "settings.yaml")
	cfgPath := writeSettingsTestConfig(t, dir, settingsPath, `
asr:
  provider: openai_http
  openai_http:
    model: "whisper-1"
tools:
  weather:
    default_city: "Москва"
`)
	a, err := New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.shutdown()

	rev1 := a.loaded.Revision
	body := fmt.Sprintf(`{"expected_revision":%q,"tools":{"weather":{"default_city":"Казань"}}}`, rev1)
	resp, code := a.PatchSettings(context.Background(), []byte(body))
	if code != http.StatusOK {
		t.Fatalf("PatchSettings failed: code=%d resp=%+v", code, resp)
	}
	if _, hasWarn := resp.(map[string]any)["warning"]; hasWarn {
		t.Fatalf("unexpected warning in normal publish: %+v", resp)
	}
	deps := a.prov.Get()
	raw, _ := json.Marshal(a.GetSettings())
	var view struct {
		Revision string `json:"revision"`
		Tools    struct {
			Weather struct {
				DefaultCity string `json:"default_city"`
			} `json:"weather"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	if deps.Revision != view.Revision || deps.Revision != a.loaded.Revision {
		t.Fatalf("revision mismatch: deps=%q view=%q loaded=%q", deps.Revision, view.Revision, a.loaded.Revision)
	}
	if deps.Cfg.Tools.Weather.DefaultCity != "Казань" || view.Tools.Weather.DefaultCity != "Казань" {
		t.Fatalf("weather city mismatch: deps=%q view=%q", deps.Cfg.Tools.Weather.DefaultCity, view.Tools.Weather.DefaultCity)
	}
	if deps.Cfg.ASR.OpenAIHTTP.Model != "whisper-1" || a.loaded.Cfg.ASR.OpenAIHTTP.Model != "whisper-1" {
		t.Fatalf("asr model mismatch: deps=%q loaded=%q", deps.Cfg.ASR.OpenAIHTTP.Model, a.loaded.Cfg.ASR.OpenAIHTTP.Model)
	}
}

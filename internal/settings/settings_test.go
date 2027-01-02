package settings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func setupBase(t *testing.T, extraYAML string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	ovPath := filepath.Join(dir, "settings.yaml")
	basePath := filepath.Join(dir, "config.yaml")
	content := fmt.Sprintf(`
admin:
  enabled: true
  token: "adm-tok"
  settings_file: %q
%s
`, ovPath, extraYAML)
	if err := os.WriteFile(basePath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return basePath, ovPath
}

func TestMissingAndCorruptOverlay(t *testing.T) {
	basePath, ovPath := setupBase(t, "")
	loaded, err := Load(basePath)
	if err != nil {
		t.Fatalf("missing overlay should load cleanly: %v", err)
	}
	if loaded.Revision == "" {
		t.Fatal("expected non-empty revision")
	}

	if err := os.WriteFile(ovPath, []byte("version: [broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Load(basePath)
	var corruptErr *CorruptOverlayError
	if !errors.As(err, &corruptErr) {
		t.Fatalf("expected CorruptOverlayError, got %v", err)
	}
	if !strings.Contains(err.Error(), "backup") {
		t.Fatalf("corrupt error should include recovery hint: %v", err)
	}
}

func TestPatchPersistResetAndSecrets(t *testing.T) {
	basePath, ovPath := setupBase(t, `
tools:
  weather:
    default_city: "Москва"
  search:
    provider: "tavily"
    api_key: "yaml-secret"
`)
	loaded, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	origRev := loaded.Revision

	// Masked placeholder "***" must be rejected.
	_, _, _, fe, err := ApplyPatch(loaded, PatchRequest{
		Tools: &ToolsPatch{Search: &SearchPatch{APIKey: &SecretPatch{Action: "set", Value: "***"}}},
	})
	if err == nil || fe == nil || fe.Fields["tools.search.api_key"] == "" {
		t.Fatalf("expected rejection of '***' secret value, got fe=%v err=%v", fe, err)
	}

	// Update city while keeping secret.
	city := "Казань"
	ov, cfg, changed, _, err := ApplyPatch(loaded, PatchRequest{
		Tools: &ToolsPatch{
			Weather: &WeatherPatch{DefaultCity: &city},
			Search:  &SearchPatch{APIKey: &SecretPatch{Action: "keep"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tools.Weather.DefaultCity != "Казань" || cfg.Tools.Search.APIKey != "yaml-secret" {
		t.Fatalf("unexpected merged cfg: city=%q key=%q", cfg.Tools.Weather.DefaultCity, cfg.Tools.Search.APIKey)
	}
	if len(changed) != 1 || changed[0] != "tools.weather.default_city" {
		t.Fatalf("unexpected changed fields: %v", changed)
	}
	if err := WriteOverlay(ovPath, ov); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(ovPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("overlay mode = %o, want 0600", info.Mode().Perm())
	}

	// Reload picks up overlay and updates revision.
	loaded2, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded2.Revision == origRev {
		t.Fatal("expected revision to change after overlay write")
	}
	if loaded2.Provenance["tools.weather.default_city"].Origin != "overlay" {
		t.Fatalf("expected overlay origin, got %+v", loaded2.Provenance["tools.weather.default_city"])
	}

	// Reset city back to YAML and delete secret.
	ov2, cfg2, _, _, err := ApplyPatch(loaded2, PatchRequest{
		ResetFields: []string{"tools.weather.default_city"},
		Tools:       &ToolsPatch{Search: &SearchPatch{APIKey: &SecretPatch{Action: "delete"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Tools.Weather.DefaultCity != "Москва" || cfg2.Tools.Search.APIKey != "" {
		t.Fatalf("reset/delete failed: city=%q key=%q", cfg2.Tools.Weather.DefaultCity, cfg2.Tools.Search.APIKey)
	}
	if err := WriteOverlay(ovPath, ov2); err != nil {
		t.Fatal(err)
	}

	// Ensure BuildView never exposes secrets.
	loaded3, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	view := BuildView(loaded3, map[string]any{"admin.enabled": true})
	if view.Tools.Search.APIKeySet {
		t.Fatal("expected api_key_set=false after delete")
	}
}

func TestEnvPrecedenceAndLock(t *testing.T) {
	t.Setenv("XIAOZHI_TOOLS_SEARCH_API_KEY", "env-key")
	basePath, _ := setupBase(t, `
tools:
  search:
    provider: "tavily"
    api_key: "yaml-key"
`)
	loaded, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Cfg.Tools.Search.APIKey != "env-key" {
		t.Fatalf("expected env precedence, got %q", loaded.Cfg.Tools.Search.APIKey)
	}
	if !loaded.Provenance["tools.search.api_key"].EnvLocked || loaded.Provenance["tools.search.api_key"].Origin != "env" {
		t.Fatalf("unexpected provenance: %+v", loaded.Provenance["tools.search.api_key"])
	}
	_, _, _, fe, err := ApplyPatch(loaded, PatchRequest{
		Tools: &ToolsPatch{Search: &SearchPatch{APIKey: &SecretPatch{Action: "set", Value: "new-key"}}},
	})
	if err == nil || fe == nil || fe.Fields["tools.search.api_key"] == "" {
		t.Fatalf("expected env-lock rejection, got fe=%v err=%v", fe, err)
	}
}

func TestQ3StdioProtectionAndMCPIdentityConflicts(t *testing.T) {
	basePath, ovPath := setupBase(t, `
mcp:
  enabled: true
  servers:
    - name: fs
      transport: stdio
      command: echo
      enabled: false
    - name: remote
      transport: http
      url: "https://mcp1.example/mcp"
      headers:
        Authorization: "Bearer orig-secret"
      enabled: true
`)
	loaded, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}

	// Attempt to create stdio server via API bypass.
	u := "https://x.example/mcp"
	_, _, _, fe, err := ApplyPatch(loaded, PatchRequest{
		MCP: &MCPPatch{Servers: []MCPServerPatch{{Op: "create", Name: "evil", Transport: "stdio", URL: &u}}},
	})
	if err == nil || fe == nil {
		t.Fatal("expected stdio creation to be rejected")
	}

	// Attempt to toggle/delete/patch existing stdio server.
	en := true
	for _, op := range []string{"patch", "delete"} {
		_, _, _, fe, err := ApplyPatch(loaded, PatchRequest{
			MCP: &MCPPatch{Servers: []MCPServerPatch{{Op: op, Name: "fs", Enabled: &en}}},
		})
		if err == nil || fe == nil {
			t.Fatalf("expected %s on stdio server to be rejected", op)
		}
	}

	// Attempt to switch HTTP server transport to stdio.
	_, _, _, fe, err = ApplyPatch(loaded, PatchRequest{
		MCP: &MCPPatch{Servers: []MCPServerPatch{{Op: "patch", Name: "remote", Transport: "stdio"}}},
	})
	if err == nil || fe == nil {
		t.Fatal("expected HTTP->stdio transport change to be rejected")
	}

	// Create a second HTTP server with its own secret header, and patch remote URL keeping secret.
	u2 := "https://mcp2.example/mcp"
	newURL := "https://mcp1-new.example/mcp"
	ov, cfg, _, _, err := ApplyPatch(loaded, PatchRequest{
		MCP: &MCPPatch{Servers: []MCPServerPatch{
			{Op: "patch", Name: "remote", URL: &newURL},
			{Op: "create", Name: "extra", Transport: "http", URL: &u2, Headers: map[string]SecretPatch{"X-Key": {Action: "set", Value: "extra-secret"}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteOverlay(ovPath, ov); err != nil {
		t.Fatal(err)
	}
	byName := map[string]config.MCPServerConfig{}
	for _, s := range cfg.MCP.Servers {
		byName[s.Name] = s
	}
	if byName["remote"].Headers["Authorization"] != "Bearer orig-secret" {
		t.Fatalf("remote secret lost: %+v", byName["remote"].Headers)
	}
	if byName["extra"].Headers["X-Key"] != "extra-secret" || byName["extra"].Headers["Authorization"] != "" {
		t.Fatalf("extra secret isolation broken: %+v", byName["extra"].Headers)
	}

	// Simulate deleting 'remote' in base YAML -> loader must report conflict instead of resurrecting/migrating secrets.
	if err := os.WriteFile(basePath, []byte(fmt.Sprintf(`
admin:
  enabled: true
  token: "adm-tok"
  settings_file: %q
mcp:
  enabled: true
  servers:
    - name: fs
      transport: stdio
      command: echo
      enabled: false
`, ovPath)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Load(basePath)
	var conflictErr *OverlayConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("expected OverlayConflictError when base server deleted, got %v", err)
	}
}

func TestMCPHeaderCaseInsensitiveReplaceDeleteAndDuplicateRejection(t *testing.T) {
	basePath, _ := setupBase(t, `
mcp:
  enabled: true
  servers:
    - name: remote
      transport: http
      url: "https://mcp1.example/mcp"
      headers:
        Authorization: "Bearer orig-secret"
      enabled: true
`)
	loaded, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}

	// Replace Authorization using lowercase "authorization".
	_, cfg, _, fe, err := ApplyPatch(loaded, PatchRequest{
		MCP: &MCPPatch{Servers: []MCPServerPatch{{
			Op:      "patch",
			Name:    "remote",
			Headers: map[string]SecretPatch{"authorization": {Action: "set", Value: "Bearer new-secret"}},
		}}},
	})
	if err != nil || fe != nil {
		t.Fatalf("replace header failed: fe=%v err=%v", fe, err)
	}
	if len(cfg.MCP.Servers[0].Headers) != 1 || cfg.MCP.Servers[0].Headers["Authorization"] != "Bearer new-secret" {
		t.Fatalf("expected single canonical Authorization header, got %+v", cfg.MCP.Servers[0].Headers)
	}

	// Delete Authorization using lowercase "authorization".
	_, cfgDel, _, fe, err := ApplyPatch(loaded, PatchRequest{
		MCP: &MCPPatch{Servers: []MCPServerPatch{{
			Op:      "patch",
			Name:    "remote",
			Headers: map[string]SecretPatch{"authorization": {Action: "delete"}},
		}}},
	})
	if err != nil || fe != nil {
		t.Fatalf("delete header failed: fe=%v err=%v", fe, err)
	}
	if len(cfgDel.MCP.Servers[0].Headers) != 0 {
		t.Fatalf("expected Authorization header deleted, got %+v", cfgDel.MCP.Servers[0].Headers)
	}

	// Reject duplicate case-insensitive headers in one patch.
	_, _, _, fe, err = ApplyPatch(loaded, PatchRequest{
		MCP: &MCPPatch{Servers: []MCPServerPatch{{
			Op:   "patch",
			Name: "remote",
			Headers: map[string]SecretPatch{
				"Authorization": {Action: "set", Value: "Bearer a"},
				"authorization": {Action: "set", Value: "Bearer b"},
			},
		}}},
	})
	if err == nil || fe == nil {
		t.Fatalf("expected duplicate case-insensitive header rejection, got fe=%v err=%v", fe, err)
	}
}

func TestFeedAndStationOpsPreserveConcurrentChanges(t *testing.T) {
	basePath, ovPath := setupBase(t, `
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
	loaded, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	c := "https://c.example/rss"
	ov, cfg, changed, fe, err := ApplyPatch(loaded, PatchRequest{
		Tools: &ToolsPatch{News: &NewsPatch{FeedOps: []NewsFeedOp{
			{Op: "remove", URL: "https://a.example/rss"},
			{Op: "add", URL: c},
		}}},
	})
	if err != nil || fe != nil {
		t.Fatalf("feed ops failed: fe=%v err=%v", fe, err)
	}
	if got := cfg.Tools.News.Feeds; len(got) != 2 || got[0] != "https://b.example/rss" || got[1] != c {
		t.Fatalf("unexpected feeds after ops: %v", got)
	}
	if len(changed) != 1 || changed[0] != "tools.news.feeds" {
		t.Fatalf("unexpected changed fields: %v", changed)
	}
	if err := WriteOverlay(ovPath, ov); err != nil {
		t.Fatal(err)
	}

	// Second saved operation must preserve the first change: add another feed on top.
	loaded2, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	d := "https://d.example/rss"
	ov2, cfg2, _, fe, err := ApplyPatch(loaded2, PatchRequest{
		Tools: &ToolsPatch{News: &NewsPatch{FeedOps: []NewsFeedOp{{Op: "add", URL: d}}}},
	})
	if err != nil || fe != nil {
		t.Fatalf("second feed ops failed: fe=%v err=%v", fe, err)
	}
	if got := cfg2.Tools.News.Feeds; len(got) != 3 || got[0] != "https://b.example/rss" || got[1] != c || got[2] != d {
		t.Fatalf("concurrent feed changed lost: %v", got)
	}
	if err := WriteOverlay(ovPath, ov2); err != nil {
		t.Fatal(err)
	}

	// Station ops: keyed update applies only supplied fields, create defaults enabled=true.
	rockURL := "https://a.example/rock.mp3"
	newName := "Jazz FM 2"
	rockName := "Rock"
	rockAliases := []string{"рок", "Рок"}
	no := false
	ov3, cfg3, _, fe, err := ApplyPatch(loaded2, PatchRequest{
		Media: &MediaPatch{StationOps: []RadioStationOp{
			{Op: "update", ID: "jazz", Name: &newName, Enabled: &no},
			{Op: "create", ID: "rock", Name: &rockName, URL: &rockURL, Aliases: &rockAliases},
		}},
	})
	if err != nil || fe != nil {
		t.Fatalf("station ops failed: fe=%v err=%v", fe, err)
	}
	byID := map[string]config.RadioStationConfig{}
	for _, st := range cfg3.Media.Stations {
		byID[st.ID] = st
	}
	if st := byID["jazz"]; st.Name != "Jazz FM 2" || st.Enabled || st.URL != "https://a.example/jazz.mp3" {
		t.Fatalf("partial station update failed: %+v", st)
	}
	if st := byID["rock"]; !st.Enabled || st.Name != "Rock" || len(st.Aliases) != 1 || st.Aliases[0] != "рок" {
		t.Fatalf("station create failed: %+v", st)
	}
	if err := WriteOverlay(ovPath, ov3); err != nil {
		t.Fatal(err)
	}

	// Invalid keyed operations fail with field errors and do not persist.
	bad := "ftp://bad.example/rss"
	_, _, _, fe, err = ApplyPatch(loaded2, PatchRequest{
		Tools: &ToolsPatch{News: &NewsPatch{FeedOps: []NewsFeedOp{
			{Op: "add", URL: c},
			{Op: "remove", URL: bad},
		}}},
		Media: &MediaPatch{StationOps: []RadioStationOp{
			{Op: "update", ID: "missing", Enabled: &no},
			{Op: "create", ID: "jazz", Name: &rockName, URL: &rockURL},
		}},
	})
	if err == nil || fe == nil {
		t.Fatal("expected field errors for duplicate/missing/invalid ops")
	}
	for _, key := range []string{
		"tools.news.feed_ops[0].url",
		"tools.news.feed_ops[1].url",
		"media.station_ops[0].id",
		"media.station_ops[1].id",
	} {
		if fe.Fields[key] == "" {
			t.Fatalf("missing expected field error %s: %+v", key, fe.Fields)
		}
	}
}

func TestRevisionChangesOnExternalYAMLUpdate(t *testing.T) {
	basePath, _ := setupBase(t, "tools:\n  weather:\n    default_city: Москва\n")
	l1, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(basePath)
	if err := os.WriteFile(basePath, []byte(strings.ReplaceAll(string(data), "Москва", "Тверь")), 0o644); err != nil {
		t.Fatal(err)
	}
	l2, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if l1.Revision == l2.Revision {
		t.Fatal("expected revision to detect external base YAML edit")
	}
}

func TestProvenanceIncludesAudioAndWSProtocolFields(t *testing.T) {
	basePath, _ := setupBase(t, `
server:
  ws_protocol_version: 2
audio:
  output_sample_rate: 24000
  frame_duration_ms: 40
  opus_bitrate: 32000
  aec:
    enabled: true
    filter_length_ms: 256
    step_size: 0.5
    suppress_db: 20
`)
	loaded, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Provenance["server.ws_protocol_version"]; got.Origin != "yaml" || got.Applicability != "new_sessions" {
		t.Fatalf("server.ws_protocol_version provenance=%+v", got)
	}
	for _, k := range []string{
		"audio.output_sample_rate", "audio.frame_duration_ms", "audio.opus_bitrate",
		"audio.aec.enabled", "audio.aec.filter_length_ms", "audio.aec.step_size", "audio.aec.suppress_db",
	} {
		got, ok := loaded.Provenance[k]
		if !ok {
			t.Fatalf("missing provenance for %s", k)
		}
		if got.Origin != "yaml" || got.Applicability != "new_sessions" {
			t.Fatalf("%s provenance=%+v", k, got)
		}
	}
	// Defaults still have default origin.
	base2, _ := setupBase(t, "")
	loaded2, err := Load(base2)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded2.Provenance["server.ws_protocol_version"]; got.Origin != "default" {
		t.Fatalf("default ws protocol provenance=%+v", got)
	}
	if got := loaded2.Provenance["audio.output_sample_rate"]; got.Origin != "default" {
		t.Fatalf("default audio provenance=%+v", got)
	}
}

func TestDeviceMessagesProvenance(t *testing.T) {
	basePath, _ := setupBase(t, "")
	loaded, err := Load(basePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{
		"server.public_http_url",
		"notify.enabled", "notify.ttl", "notify.max_clips", "notify.max_bytes", "notify.max_clip_bytes", "notify.sample_rate",
	} {
		got, ok := loaded.Provenance[k]
		if !ok || got.Applicability != "immediate_global" {
			t.Fatalf("%s provenance=%+v, want immediate_global", k, got)
		}
	}
	for _, k := range []string{
		"chat.emotions.enabled",
		"chat.wake_word.mode", "chat.wake_word.phrases", "chat.wake_word.reply_text", "chat.wake_word.emotion",
		"glyph_push.enabled", "glyph_push.manifests", "glyph_push.max_glyphs", "glyph_push.max_bitmap_bytes",
	} {
		got, ok := loaded.Provenance[k]
		if !ok || got.Applicability != "new_sessions" {
			t.Fatalf("%s provenance=%+v, want new_sessions", k, got)
		}
	}
}

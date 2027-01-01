package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/app"
	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
)

func adminReq(t *testing.T, baseURL, method, path string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, baseURL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer admintoken")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestE2EWebAdminReadOnlyYAMLOverlayDevicesAndObservability(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Привет.\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	mux.HandleFunc("/v1/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		pcm := make([]int16, 1440*2)
		for i := range pcm {
			pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/24000))
		}
		_, _ = w.Write(audio.Int16ToBytes(pcm))
	})
	mux.HandleFunc("/v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "секретная реплика пользователя"})
	})
	mock := httptest.NewServer(mux)
	defer mock.Close()

	dir := t.TempDir()
	httpPort, wsPort := freeTCP(t), freeTCP(t)
	settingsPath := filepath.Join(dir, "data", "admin", "settings.yaml")
	obsDir := filepath.Join(dir, "data", "obs")
	regFile := filepath.Join(dir, "data", "devices", "registry.json")

	cfgYAML := fmt.Sprintf(`
server:
  http_listen: "127.0.0.1:%d"
  ws_listen: "127.0.0.1:%d"
  public_ws_url: "ws://127.0.0.1:%d/xiaozhi/v1/"
admin:
  enabled: true
  token: "admintoken"
  settings_file: %q
observability:
  enabled: true
  dir: %q
  flush_interval: "200ms"
chat:
  system_prompt: "test"
  idle_timeout: "30s"
  history_dir: %q
  registry_file: %q
asr:
  provider: openai_http
  openai_http:
    base_url: "%s/v1"
    api_key: "asr-secret"
    model: "m"
llm:
  provider: openai
  openai:
    base_url: "%s/v1"
    api_key: "llm-secret"
    model: "m"
tts:
  provider: openai
  openai:
    base_url: "%s/v1"
    api_key: "tts-secret"
    model: "m"
    voice: "alloy"
    response_format: "pcm"
mcp:
  enabled: false
  servers:
    - name: local-stdio
      transport: stdio
      command: echo
      enabled: false
tools:
  weather:
    default_city: "Москва"
  news:
    feeds:
      - "https://habr.com/ru/rss/news/"
    max_items: 5
media:
  enabled: false
  radio_browser_enabled: true
log:
  level: error
`, httpPort, wsPort, wsPort, settingsPath, obsDir, filepath.Join(dir, "data", "devices"), regFile, mock.URL, mock.URL, mock.URL)

	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })

	start := func() (*app.App, context.CancelFunc, chan error) {
		a, err := app.New(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx) }()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if addr := a.HTTPAddr(); addr != "" {
				if resp, err := http.Get("http://" + addr + "/healthz"); err == nil {
					resp.Body.Close()
					if resp.StatusCode == 200 {
						return a, cancel, done
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		t.Fatal("app did not become healthy")
		return nil, nil, nil
	}

	a, cancel, done := start()
	httpURL := "http://" + a.HTTPAddr()
	wsURL := "ws://" + a.WSAddr() + "/xiaozhi/v1/"

	// 1. Read initial settings revision and ensure Q3 stdio is read-only.
	code, raw := adminReq(t, httpURL, http.MethodGet, "/admin/api/settings", nil)
	if code != 200 {
		t.Fatalf("GET settings = %d: %s", code, raw)
	}
	var stView struct {
		Revision string `json:"revision"`
		MCP      struct {
			Servers []struct {
				Name     string `json:"name"`
				ReadOnly bool   `json:"read_only"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal(raw, &stView); err != nil {
		t.Fatal(err)
	}
	if len(stView.MCP.Servers) != 1 || !stView.MCP.Servers[0].ReadOnly {
		t.Fatalf("expected stdio server read_only=true, got %+v", stView.MCP.Servers)
	}
	oldRev := stView.Revision

	// 2. Connect an active WS session under oldRev after OTA observation.
	otaReq, _ := http.NewRequest(http.MethodPost, httpURL+"/xiaozhi/ota/", strings.NewReader(`{"board":{"type":"esp32-s3-box"},"application":{"version":"2.1.0"}}`))
	otaReq.Header.Set("device-id", "dev-admin-1")
	otaResp, err := http.DefaultClient.Do(otaReq)
	if err != nil {
		t.Fatal(err)
	}
	otaResp.Body.Close()

	h := http.Header{}
	h.Set("device-id", "dev-admin-1")
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wsCancel()
	conn, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Write(wsCtx, websocket.MessageText, []byte(`{"type":"hello","version":1,"transport":"websocket","features":{"mcp":true,"aec":true},"audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60}}`))
	if _, _, err := conn.Read(wsCtx); err != nil {
		t.Fatal(err)
	}

	// Verify device detail shows online=true, board model, firmware version, old revision, and capabilities.
	code, detRaw := adminReq(t, httpURL, http.MethodGet, "/admin/api/devices/dev-admin-1", nil)
	if code != 200 {
		t.Fatalf("GET device detail = %d: %s", code, detRaw)
	}
	detStr := string(detRaw)
	if !strings.Contains(detStr, `"online":true`) || !strings.Contains(detStr, "esp32-s3-box") ||
		!strings.Contains(detStr, "2.1.0") || !strings.Contains(detStr, oldRev) || !strings.Contains(detStr, `"aec":true`) {
		t.Fatalf("unexpected device detail: %s", detStr)
	}

	// 3. PATCH settings while base config.yaml is chmod 0444 (Docker :ro simulation).
	code, patchRaw := adminReq(t, httpURL, http.MethodPatch, "/admin/api/settings", map[string]any{
		"expected_revision": oldRev,
		"tools": map[string]any{
			"weather": map[string]any{"default_city": "Новосибирск"},
		},
		"media": map[string]any{
			"enabled":               true,
			"radio_browser_enabled": false,
			"stations": []map[string]any{
				{"id": "local-jazz", "name": "Local Jazz", "url": "https://stream.example.com/jazz.mp3", "aliases": []string{"джаз"}, "enabled": true},
			},
		},
	})
	if code != 200 {
		t.Fatalf("PATCH settings on ro YAML = %d: %s", code, patchRaw)
	}
	var patchResp struct {
		Revision string `json:"revision"`
	}
	_ = json.Unmarshal(patchRaw, &patchResp)
	newRev := patchResp.Revision
	if newRev == "" || newRev == oldRev {
		t.Fatalf("expected new revision after PATCH, old=%q new=%q", oldRev, newRev)
	}

	// Active old session MUST still carry oldRev!
	_, detAfterPatch := adminReq(t, httpURL, http.MethodGet, "/admin/api/devices/dev-admin-1", nil)
	if !strings.Contains(string(detAfterPatch), `"config_revision":"`+oldRev+`"`) {
		t.Fatalf("active session must retain old revision %q: %s", oldRev, detAfterPatch)
	}

	// Run one utterance turn on active session, wait for tts stop, then disconnect.
	_ = conn.Write(wsCtx, websocket.MessageText, []byte(`{"type":"listen","state":"detect","text":"привет"}`))
	turnDone := false
	for !turnDone {
		typ, data, err := conn.Read(wsCtx)
		if err != nil {
			t.Fatal(err)
		}
		if typ == websocket.MessageText && strings.Contains(string(data), `"state":"stop"`) {
			turnDone = true
		}
	}

	// Run concurrent PATCH/reload/test reads to verify race-freedom.
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = adminReq(t, httpURL, http.MethodGet, "/admin/api/settings", nil)
		}()
		go func() {
			defer wg.Done()
			_, _ = adminReq(t, httpURL, http.MethodPost, "/admin/api/reload", nil)
		}()
	}
	wg.Wait()

	_ = conn.Close(websocket.StatusNormalClosure, "")
	time.Sleep(450 * time.Millisecond)

	// 4. Verify observability events and statistics (zero dialogue text / secrets).
	code, evRaw := adminReq(t, httpURL, http.MethodGet, "/admin/api/events?device_id=dev-admin-1&limit=50", nil)
	if code != 200 {
		t.Fatalf("GET events = %d: %s", code, evRaw)
	}
	if strings.Contains(string(evRaw), "секретная реплика") || strings.Contains(string(evRaw), "asr-secret") {
		t.Fatalf("dialogue or secret leaked into events: %s", evRaw)
	}
	if !strings.Contains(string(evRaw), "turn_finish") || !strings.Contains(string(evRaw), "session_connect") {
		t.Fatalf("expected lifecycle events for dev-admin-1, got: %s", evRaw)
	}

	code, stRaw := adminReq(t, httpURL, http.MethodGet, "/admin/api/statistics?device_id=dev-admin-1&bucket=1h", nil)
	if code != 200 {
		t.Fatalf("GET statistics = %d: %s", code, stRaw)
	}
	var stResp struct {
		Summary struct {
			Connections int64 `json:"connections"`
			TurnsOK     int64 `json:"turns_ok"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(stRaw, &stResp); err != nil {
		t.Fatal(err)
	}
	if stResp.Summary.Connections < 1 || stResp.Summary.TurnsOK < 1 {
		t.Fatalf("expected connections>=1 and turns_ok>=1, got %s", stRaw)
	}

	// Shutdown & restart -> verify persisted overlay survives restart!
	cancel()
	<-done

	a2, cancel2, done2 := start()
	defer func() {
		cancel2()
		<-done2
	}()
	httpURL2 := "http://" + a2.HTTPAddr()
	code, raw2 := adminReq(t, httpURL2, http.MethodGet, "/admin/api/settings", nil)
	if code != 200 || !strings.Contains(string(raw2), "Новосибирск") || !strings.Contains(string(raw2), "local-jazz") {
		t.Fatalf("overlay did not persist across restart: code=%d body=%s", code, raw2)
	}
}

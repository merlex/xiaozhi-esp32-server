package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
)

// mockProviders is a fake OpenAI-compatible provider server (LLM SSE, TTS pcm, ASR json).
type mockProviders struct {
	mu           sync.Mutex
	systemPrompt string
	transcript   string
}

func (m *mockProviders) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		m.mu.Lock()
		if len(body.Messages) > 0 && body.Messages[0].Role == "system" {
			m.systemPrompt = body.Messages[0].Content
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi. \"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done!\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	mux.HandleFunc("/v1/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		pcm := make([]int16, 2880) // 120ms @ 24k
		for i := range pcm {
			pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/24000))
		}
		_, _ = w.Write(audio.Int16ToBytes(pcm))
	})
	mux.HandleFunc("/v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		t := m.transcript
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": t})
	})
	return mux
}

func (m *mockProviders) system() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.systemPrompt
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

func writeAppConfig(t *testing.T, dir, mockURL, prompt string, httpPort, wsPort int) string {
	t.Helper()
	cfg := fmt.Sprintf(`
server:
  http_listen: "127.0.0.1:%d"
  ws_listen: "127.0.0.1:%d"
  public_ws_url: "ws://127.0.0.1:%d/xiaozhi/v1/"
chat:
  system_prompt: %q
  idle_timeout: "30s"
  history_dir: %q
  registry_file: %q
admin:
  enabled: true
  token: "admintoken"
  settings_file: %q
observability:
  enabled: true
  dir: %q
asr:
  provider: openai_http
  openai_http:
    base_url: "%s/v1"
    api_key: "k"
    model: "m"
llm:
  provider: openai
  openai:
    base_url: "%s/v1"
    api_key: "k"
    model: "m"
tts:
  provider: openai
  openai:
    base_url: "%s/v1"
    api_key: "k"
    model: "m"
    voice: "v"
    response_format: "pcm"
log:
  level: "error"
  format: "text"
`, httpPort, wsPort, wsPort, prompt, filepath.Join(dir, "devices"), filepath.Join(dir, "devices", "registry.json"), filepath.Join(dir, "admin", "settings.yaml"), filepath.Join(dir, "observability"), mockURL, mockURL, mockURL)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitAdmin(t *testing.T, a *App) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if addr := a.HTTPAddr(); addr != "" {
			if resp, err := http.Get("http://" + addr + "/healthz"); err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("http server did not start")
}

func TestAppE2EWebSocketAdminAndReload(t *testing.T) {
	mock := &mockProviders{transcript: "hello app"}
	provSrv := httptest.NewServer(mock.handler())
	defer provSrv.Close()

	dir := t.TempDir()
	httpPort, wsPort := freePort(t), freePort(t)
	cfgPath := writeAppConfig(t, dir, provSrv.URL, "sys prompt v1", httpPort, wsPort)

	application, err := New(cfgPath)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- application.Run(ctx) }()
	waitAdmin(t, application)
	httpURL := "http://" + application.HTTPAddr()

	// --- OTA ---
	otaReq, _ := http.NewRequest(http.MethodPost, httpURL+"/xiaozhi/ota/", strings.NewReader(`{"application":{"version":"1.0.0"}}`))
	otaReq.Header.Set("device-id", "aa:bb:cc:dd:ee:ff")
	otaReq.Header.Set("client-id", "cid-e2e")
	otaResp, err := http.DefaultClient.Do(otaReq)
	if err != nil {
		t.Fatalf("ota: %v", err)
	}
	var ota struct {
		Websocket *struct {
			URL   string `json:"url"`
			Token string `json:"token"`
		} `json:"websocket"`
	}
	_ = json.NewDecoder(otaResp.Body).Decode(&ota)
	otaResp.Body.Close()
	if ota.Websocket == nil || ota.Websocket.URL == "" {
		t.Fatalf("ota response missing websocket url")
	}

	// --- WebSocket session flow ---
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wsCancel()
	hdr := http.Header{}
	hdr.Set("device-id", "aa:bb:cc:dd:ee:ff")
	hdr.Set("client-id", "cid-e2e")
	conn, resp, err := websocket.Dial(wsCtx, ota.Websocket.URL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("ws dial: resp=%v err=%v", resp, err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello, _ := json.Marshal(map[string]any{
		"type": "hello", "version": 1, "transport": "websocket",
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
	})
	if err := conn.Write(wsCtx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	// Read hello reply.
	typ, data, err := conn.Read(wsCtx)
	if err != nil || typ != websocket.MessageText {
		t.Fatalf("hello reply: %v", err)
	}
	var helloReply map[string]any
	_ = json.Unmarshal(data, &helloReply)
	if helloReply["type"] != "hello" {
		t.Fatalf("unexpected hello reply: %#v", helloReply)
	}

	// Send speech + silence opus frames.
	enc, _ := audio.NewOpusEncoder()
	pcm := make([]int16, 960)
	for i := range pcm {
		pcm[i] = int16(12000 * math.Sin(2*math.Pi*440*float64(i)/16000))
	}
	speech, _ := enc.Encode(pcm)
	silence, _ := enc.Encode(make([]int16, 960))
	for i := 0; i < 5; i++ {
		if err := conn.Write(wsCtx, websocket.MessageBinary, speech); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 8; i++ {
		if err := conn.Write(wsCtx, websocket.MessageBinary, silence); err != nil {
			t.Fatal(err)
		}
	}

	var gotSTT, gotStop bool
	audioFrames := 0
	for !(gotSTT && gotStop && audioFrames > 0) {
		typ, data, err := conn.Read(wsCtx)
		if err != nil {
			t.Fatalf("read: %v (stt=%v stop=%v audio=%d)", err, gotSTT, gotStop, audioFrames)
		}
		if typ == websocket.MessageBinary {
			audioFrames++
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["type"] == "stt" && m["text"] == "hello app" {
			gotSTT = true
		}
		if m["type"] == "tts" && m["state"] == "stop" {
			gotStop = true
		}
	}
	if sys := mock.system(); sys != "sys prompt v1" {
		t.Fatalf("system prompt sent to llm = %q", sys)
	}

	// --- Admin API: auth + sessions + reload ---
	adminGet := func(path, token string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodGet, httpURL+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}
	if resp, _ := adminGet("/admin/api/status", ""); resp.StatusCode != 401 {
		t.Fatalf("admin without token = %d", resp.StatusCode)
	}
	resp, b := adminGet("/admin/api/status", "admintoken")
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"version"`) {
		t.Fatalf("admin status = %d %s", resp.StatusCode, b)
	}
	resp, b = adminGet("/admin/api/sessions", "admintoken")
	if resp.StatusCode != 200 || !strings.Contains(string(b), "aa:bb:cc:dd:ee:ff") {
		t.Fatalf("admin sessions = %d %s", resp.StatusCode, b)
	}
	resp, b = adminGet("/admin/api/config", "admintoken")
	if resp.StatusCode != 200 || strings.Contains(string(b), `"k"`+"\n") || strings.Contains(string(b), "admintoken") {
		t.Fatalf("admin config not masked: %d %s", resp.StatusCode, b)
	}

	// Reload config with a new system prompt.
	_ = writeAppConfig(t, dir, provSrv.URL, "sys prompt v2", httpPort, wsPort)
	reloadReq, _ := http.NewRequest(http.MethodPost, httpURL+"/admin/api/reload", nil)
	reloadReq.Header.Set("Authorization", "Bearer admintoken")
	reloadResp, err := http.DefaultClient.Do(reloadReq)
	if err != nil {
		t.Fatal(err)
	}
	reloadBody, _ := io.ReadAll(reloadResp.Body)
	reloadResp.Body.Close()
	if reloadResp.StatusCode != 200 {
		t.Fatalf("reload failed: %d %s", reloadResp.StatusCode, reloadBody)
	}

	// New session must use the new system prompt (old session keeps its snapshot).
	hdr2 := http.Header{}
	hdr2.Set("device-id", "dev-2")
	conn2, _, err := websocket.Dial(wsCtx, ota.Websocket.URL, &websocket.DialOptions{HTTPHeader: hdr2})
	if err != nil {
		t.Fatalf("ws dial 2: %v", err)
	}
	defer conn2.Close(websocket.StatusNormalClosure, "")
	if err := conn2.Write(wsCtx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn2.Read(wsCtx); err != nil {
		t.Fatalf("hello reply 2: %v", err)
	}
	detect, _ := json.Marshal(map[string]any{"type": "listen", "state": "detect", "text": "ping"})
	if err := conn2.Write(wsCtx, websocket.MessageText, detect); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if mock.system() == "sys prompt v2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("new session did not pick up reloaded config: %q", mock.system())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Shutdown.
	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("app did not shut down")
	}
}

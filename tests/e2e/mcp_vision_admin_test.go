package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/app"
	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
)

func e2eJPEG(n int) []byte {
	b := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	for len(b) < n {
		b = append(b, 0x42)
	}
	return b
}

func startVisionMCPApp(t *testing.T, llmHandler, vlmHandler http.HandlerFunc, allowFirmware, mqttEnabled bool) (*testApp, int, int) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", llmHandler)
	mux.HandleFunc("/vlm/chat/completions", vlmHandler)
	mux.HandleFunc("/v1/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		pcm := make([]int16, 1440*2)
		for i := range pcm {
			pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/24000))
		}
		_, _ = w.Write(audio.Int16ToBytes(pcm))
	})
	mux.HandleFunc("/v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "hi"})
	})
	mock := httptest.NewServer(mux)
	t.Cleanup(mock.Close)

	dir := t.TempDir()
	httpPort, wsPort := freeTCP(t), freeTCP(t)
	mqttPort, udpPort := 0, 0
	if mqttEnabled {
		mqttPort, udpPort = freeTCP(t), freeUDP(t)
	}
	cfg := fmt.Sprintf(`
server:
  http_listen: "127.0.0.1:%d"
  ws_listen: "127.0.0.1:%d"
  public_ws_url: "ws://127.0.0.1:%d/xiaozhi/v1/"
  public_http_url: "http://127.0.0.1:%d"
admin:
  enabled: true
  token: "admintoken"
  settings_file: %q
observability:
  enabled: true
  dir: %q
chat:
  system_prompt: "test"
  idle_timeout: "30s"
  history_dir: %q
  registry_file: %q
asr:
  provider: openai_http
  openai_http:
    base_url: "%s/v1"
    model: "m"
llm:
  provider: openai
  openai:
    base_url: "%s/v1"
    model: "m"
tts:
  provider: openai
  openai:
    base_url: "%s/v1"
    model: "m"
    voice: "alloy"
    response_format: "pcm"
vision:
  enabled: true
  provider: openai
  allow_private_endpoints: true
  max_image_bytes: 65536
  max_concurrency: 4
  timeout: "10s"
  openai:
    base_url: "%s/vlm"
    api_key: "vk"
    model: "vlm"
    max_tokens: 128
mcp:
  enabled: true
  max_rounds: 4
  tool_timeout: "5s"
  confirm_timeout: "10s"
  device:
    enabled: true
    timeout: "5s"
    allow_firmware_tools: %v
mqttudp:
  enabled: %v
  mqtt_listen: "127.0.0.1:%d"
  mqtt_external_host: "127.0.0.1"
  mqtt_external_port: %d
  udp_listen: "127.0.0.1:%d"
  udp_external_host: "127.0.0.1"
  udp_external_port: %d
  udp_probe:
    enabled: true
log:
  level: "error"
`, httpPort, wsPort, wsPort, httpPort,
		filepath.Join(dir, "settings.yaml"), filepath.Join(dir, "obs"), dir, filepath.Join(dir, "registry.json"),
		mock.URL, mock.URL, mock.URL, mock.URL,
		allowFirmware, mqttEnabled, mqttPort, mqttPort, udpPort, udpPort)
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	ta := &testApp{httpURL: fmt.Sprintf("http://127.0.0.1:%d", httpPort), wsPort: wsPort, app: a, cancel: cancel}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(ta.httpURL + "/healthz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return ta, mqttPort, udpPort
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("app did not become healthy")
	return nil, 0, 0
}

func e2eVisionMultipart(t *testing.T, question string, image []byte) (string, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if question != "" {
		_ = mw.WriteField("question", question)
	}
	fw, err := mw.CreateFormFile("file", "camera.jpg")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(image)
	_ = mw.Close()
	return mw.FormDataContentType(), &buf
}

type e2eToolsState struct {
	mu             sync.Mutex
	visionMetaSeen bool
	visionURL      string
	visionToken    string
	rebootCalls    int
	firmwareCalls  int
	snapshotOK     bool
	previewCLOK    bool
	previewBytes   int
	previewOnce    sync.Once
	previewErr     string
}

func (s *e2eToolsState) toolList(withUser bool) []map[string]any {
	userOnly := map[string]any{"audience": []string{"user"}}
	tools := []map[string]any{
		{"name": "self.camera.take_photo", "description": "camera", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"question": map[string]any{"type": "string"}}}},
		{"name": "self.get_system_info", "description": "system info", "annotations": userOnly},
		{"name": "self.reboot", "description": "reboot", "annotations": userOnly},
		{"name": "self.upgrade_firmware", "description": "firmware", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}}, "annotations": userOnly},
		{"name": "self.screen.snapshot", "description": "snapshot", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}, "quality": map[string]any{"type": "integer"}}}, "annotations": userOnly},
		{"name": "self.screen.preview_image", "description": "preview", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}}, "annotations": userOnly},
		{"name": "self.assets.set_download_url", "description": "assets url", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}}, "annotations": userOnly},
		{"name": "self.custom_diag", "description": "custom", "annotations": userOnly},
	}
	if withUser {
		return tools
	}
	// Intentionally include a user-only tool in the model-facing response to verify
	// the server's defensive filtering keeps it out of the LLM catalog.
	return []map[string]any{tools[0], tools[2]}
}

func (s *e2eToolsState) handleToolCall(t *testing.T, name string, args, params map[string]any) map[string]any {
	t.Helper()
	switch name {
	case "self.camera.take_photo":
		meta, _ := params["_meta"].(map[string]any)
		caps, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
		exts, _ := caps["extensions"].(map[string]any)
		vision, _ := exts["me.xiaozhi/vision"].(map[string]any)
		visionURL, _ := vision["url"].(string)
		token, _ := vision["token"].(string)
		if visionURL == "" || token == "" {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "missing vision"}}, "isError": true}
		}
		s.mu.Lock()
		s.visionMetaSeen = true
		s.visionURL = visionURL
		s.visionToken = token
		s.mu.Unlock()
		question, _ := args["question"].(string)
		ct, body := e2eVisionMultipart(t, question, e2eJPEG(512))
		req, _ := http.NewRequest(http.MethodPost, visionURL, body)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Device-Id", "AA:BB:CC:DD:EE:30")
		req.Header.Set("Client-Id", "ws-dev")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "upload failed"}}, "isError": true}
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "vision http " + strconv.Itoa(resp.StatusCode)}}, "isError": true}
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": string(raw)}}}
	case "self.screen.snapshot":
		u, _ := args["url"].(string)
		ct, body := e2eVisionMultipart(t, "", e2eJPEG(512))
		resp, err := http.Post(u, ct, body)
		if err != nil || resp.StatusCode != 200 {
			if resp != nil {
				resp.Body.Close()
			}
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "snapshot upload failed"}}, "isError": true}
		}
		resp.Body.Close()
		s.mu.Lock()
		s.snapshotOK = true
		s.mu.Unlock()
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "true"}}}
	case "self.screen.preview_image":
		u, _ := args["url"].(string)
		resp, err := http.Get(u)
		if err != nil {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "preview download failed"}}, "isError": true}
		}
		raw, _ := io.ReadAll(resp.Body)
		cl := resp.Header.Get("Content-Length")
		resp.Body.Close()
		ok := resp.StatusCode == 200 && cl != "" && cl == strconv.Itoa(len(raw)) && len(raw) > 0
		s.mu.Lock()
		s.previewCLOK = ok
		s.previewBytes = len(raw)
		s.mu.Unlock()
		if !ok {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "preview invalid"}}, "isError": true}
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "true"}}}
	case "self.get_system_info":
		return map[string]any{"content": []map[string]any{{"type": "text", "text": `{"model":"esp32"}`}}}
	case "self.reboot":
		s.mu.Lock()
		s.rebootCalls++
		s.mu.Unlock()
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "true"}}}
	case "self.upgrade_firmware", "self.assets.set_download_url":
		s.mu.Lock()
		s.firmwareCalls++
		s.mu.Unlock()
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "true"}}}
	case "self.custom_diag":
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "diag"}}}
	default:
		return map[string]any{"content": []map[string]any{{"type": "text", "text": "unknown"}}, "isError": true}
	}
}

func TestE2EMCPVisionAdminWebSocket(t *testing.T) {
	var llmCalls atomic.Int32
	var toolResult atomic.Value
	var toolDefsLeak atomic.Bool
	var vlmHits atomic.Int32
	var vlmHasImage atomic.Bool
	var vlmAuth atomic.Value
	state := &e2eToolsState{}

	llmHandler := func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools    []struct{ Function struct{ Name string } } `json:"tools"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		if llmCalls.Add(1) == 1 {
			for _, td := range body.Tools {
				if td.Function.Name == "device__self_reboot" || td.Function.Name == "device__self_get_system_info" || td.Function.Name == "device__self_custom_diag" {
					toolDefsLeak.Store(true)
				}
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"cam1\",\"type\":\"function\",\"function\":{\"name\":\"device__self_camera_take_photo\",\"arguments\":\"{\\\"question\\\":\\\"что передо мной?\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		for _, m := range body.Messages {
			if m.Role == "tool" {
				toolResult.Store(m.Content)
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Вижу красную кружку.\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
	vlmHandler := func(w http.ResponseWriter, r *http.Request) {
		vlmHits.Add(1)
		vlmAuth.Store(r.Header.Get("Authorization"))
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		if strings.Contains(string(raw), "data:image/jpeg;base64,") {
			vlmHasImage.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"red cup"}}]}`))
	}

	ta, _, _ := startVisionMCPApp(t, llmHandler, vlmHandler, false, false)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	deviceID := "AA:BB:CC:DD:EE:30"
	h := http.Header{}
	h.Set("device-id", deviceID)
	h.Set("client-id", "ws-dev")
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/xiaozhi/v1/", ta.wsPort), &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	var writeMu sync.Mutex
	writeJSON := func(v any) error {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.Write(ctx, websocket.MessageText, b)
	}
	if err := writeJSON(map[string]any{
		"type": "hello", "version": 1, "transport": "websocket",
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
		"features":     map[string]any{"mcp": true, "mcp_20260728": true},
	}); err != nil {
		t.Fatal(err)
	}
	warmupDone := make(chan struct{})
	var warmupOnce sync.Once
	go func() {
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			if msg["type"] != "mcp" {
				continue
			}
			payload, _ := msg["payload"].(map[string]any)
			id := payload["id"]
			method, _ := payload["method"].(string)
			params, _ := payload["params"].(map[string]any)
			sendErr := func(code int, message string) {
				_ = writeJSON(map[string]any{"type": "mcp", "payload": map[string]any{
					"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message},
				}})
			}
			sendResult := func(result any) {
				_ = writeJSON(map[string]any{"type": "mcp", "payload": map[string]any{"jsonrpc": "2.0", "id": id, "result": result}})
			}
			switch method {
			case "server/discover":
				sendResult(map[string]any{
					"resultType":        "complete",
					"supportedVersions": []string{"2026-07-28", "2024-11-05"},
					"capabilities": map[string]any{
						"tools":      map[string]any{},
						"extensions": map[string]any{"me.xiaozhi/vision": map[string]any{}},
					},
					"ttlMs":      60000,
					"cacheScope": "private",
				})
			case "tools/list":
				withUser, _ := params["withUserTools"].(bool)
				sendResult(map[string]any{"tools": state.toolList(withUser), "ttlMs": 60000, "cacheScope": "private"})
				if !withUser {
					warmupOnce.Do(func() { close(warmupDone) })
				}
			case "tools/call":
				name, _ := params["name"].(string)
				args, _ := params["arguments"].(map[string]any)
				if args == nil {
					args = map[string]any{}
				}
				sendResult(state.handleToolCall(t, name, args, params))
			default:
				sendErr(-32601, "Method not implemented")
			}
		}
	}()

	select {
	case <-warmupDone:
	case <-ctx.Done():
		t.Fatal("timeout waiting for warmup")
	}
	time.Sleep(80 * time.Millisecond)
	basePath := "/admin/api/devices/" + url.PathEscape(deviceID)

	// Admin tools list maps user-only/risk and exposes firmware policy.
	code, raw := adminReq(t, ta.httpURL, http.MethodGet, basePath+"/mcp/tools", nil)
	if code != http.StatusOK {
		t.Fatalf("mcp tools = %d %s", code, raw)
	}
	var toolsResp struct {
		OK                 bool   `json:"ok"`
		Transport          string `json:"transport"`
		ProtocolVersion    string `json:"protocol_version"`
		VisionCapable      bool   `json:"vision_capable"`
		AllowFirmwareTools bool   `json:"allow_firmware_tools"`
		Tools              []struct {
			Name     string `json:"name"`
			UserOnly bool   `json:"user_only"`
			Risk     string `json:"risk"`
			Enabled  bool   `json:"enabled"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &toolsResp); err != nil {
		t.Fatal(err)
	}
	if !toolsResp.OK || toolsResp.Transport != "websocket" || toolsResp.ProtocolVersion != "2026-07-28" || !toolsResp.VisionCapable || toolsResp.AllowFirmwareTools {
		t.Fatalf("unexpected mcp tools response: %s", raw)
	}
	risks := map[string]string{}
	enabled := map[string]bool{}
	for _, tool := range toolsResp.Tools {
		risks[tool.Name] = tool.Risk
		enabled[tool.Name] = tool.Enabled
	}
	if risks["self.get_system_info"] != "safe" || risks["self.reboot"] != "confirm" || risks["self.upgrade_firmware"] != "firmware" ||
		risks["self.screen.snapshot"] != "safe" || risks["self.custom_diag"] != "confirm" || enabled["self.upgrade_firmware"] {
		t.Fatalf("unexpected risk/enabled map: %+v enabled=%+v", risks, enabled)
	}

	// Safe call, confirm gate, firmware gate, URL validation.
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/call", map[string]any{
		"name": "self.get_system_info", "arguments": map[string]any{},
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "esp32") {
		t.Fatalf("get_system_info = %d %s", code, raw)
	}
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/call", map[string]any{
		"name": "self.reboot", "arguments": map[string]any{}, "confirm": false,
	})
	if code != http.StatusConflict {
		t.Fatalf("reboot without confirm = %d %s", code, raw)
	}
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/call", map[string]any{
		"name": "self.reboot", "arguments": map[string]any{}, "confirm": true,
	})
	if code != http.StatusOK {
		t.Fatalf("reboot with confirm = %d %s", code, raw)
	}
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/call", map[string]any{
		"name": "self.upgrade_firmware", "arguments": map[string]any{"url": "https://example.com/fw.bin"}, "confirm": true,
	})
	if code != http.StatusForbidden {
		t.Fatalf("firmware call disabled = %d %s", code, raw)
	}
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/call", map[string]any{
		"name": "self.screen.snapshot", "arguments": map[string]any{"url": "not a url"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid URL call = %d %s", code, raw)
	}
	state.mu.Lock()
	if state.rebootCalls != 1 || state.firmwareCalls != 0 {
		t.Fatalf("unexpected device calls reboot=%d firmware=%d", state.rebootCalls, state.firmwareCalls)
	}
	state.mu.Unlock()

	// Snapshot via devmedia upload + base64 response.
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/snapshot", map[string]any{"quality": 80})
	if code != http.StatusOK {
		t.Fatalf("snapshot = %d %s", code, raw)
	}
	var snapResp struct {
		OK         bool   `json:"ok"`
		Bytes      int    `json:"bytes"`
		DataBase64 string `json:"data_base64"`
	}
	if err := json.Unmarshal(raw, &snapResp); err != nil || !snapResp.OK || snapResp.Bytes != 512 {
		t.Fatalf("unexpected snapshot response: %s", raw)
	}
	if data, err := base64.StdEncoding.DecodeString(snapResp.DataBase64); err != nil || len(data) != 512 {
		t.Fatalf("snapshot base64 invalid: err=%v len=%d", err, len(data))
	}

	// Preview via multipart local file with explicit Content-Length on download.
	var previewBody bytes.Buffer
	mw := multipart.NewWriter(&previewBody)
	fw, _ := mw.CreateFormFile("file", "preview.jpg")
	_, _ = fw.Write(e2eJPEG(512))
	_ = mw.Close()
	previewReq, _ := http.NewRequest(http.MethodPost, ta.httpURL+basePath+"/mcp/preview", &previewBody)
	previewReq.Header.Set("Authorization", "Bearer admintoken")
	previewReq.Header.Set("Content-Type", mw.FormDataContentType())
	previewResp, err := http.DefaultClient.Do(previewReq)
	if err != nil {
		t.Fatal(err)
	}
	previewRaw, _ := io.ReadAll(previewResp.Body)
	previewResp.Body.Close()
	if previewResp.StatusCode != http.StatusOK || !strings.Contains(string(previewRaw), `"ok":true`) {
		t.Fatalf("preview = %d %s", previewResp.StatusCode, previewRaw)
	}
	state.mu.Lock()
	if !state.snapshotOK || !state.previewCLOK || state.previewBytes != 512 {
		t.Fatalf("device media state snapshot=%v previewCL=%v bytes=%d", state.snapshotOK, state.previewCLOK, state.previewBytes)
	}
	state.mu.Unlock()

	// Voice turn: LLM calls device camera through modern _meta vision -> local Vision endpoint -> VLM.
	if err := writeJSON(map[string]any{"type": "listen", "state": "detect", "text": "что передо мной?"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(8 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatal("timeout waiting for voice turn tool result and TTS stop")
		default:
		}
		if v, ok := toolResult.Load().(string); ok && strings.Contains(v, "red cup") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Wait for TTS stop to finish the turn.
	time.Sleep(200 * time.Millisecond)
	if toolDefsLeak.Load() {
		t.Fatal("user-only device tool leaked into LLM tool definitions")
	}
	state.mu.Lock()
	seenMeta := state.visionMetaSeen
	state.mu.Unlock()
	if !seenMeta || vlmHits.Load() == 0 || !vlmHasImage.Load() || vlmAuth.Load() != "Bearer vk" {
		t.Fatalf("vision pipeline failed: meta=%v vlmHits=%d image=%v auth=%v", seenMeta, vlmHits.Load(), vlmHasImage.Load(), vlmAuth.Load())
	}
	state.mu.Lock()
	oldVisionURL, oldVisionToken := state.visionURL, state.visionToken
	state.mu.Unlock()
	postWithOldToken := func(label string) {
		t.Helper()
		ct, body := e2eVisionMultipart(t, "still valid?", e2eJPEG(256))
		req, _ := http.NewRequest(http.MethodPost, oldVisionURL, body)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Device-Id", deviceID)
		req.Header.Set("Authorization", "Bearer "+oldVisionToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s vision request: %v", label, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"success":true`) {
			t.Fatalf("%s old token rejected: %d %s", label, resp.StatusCode, raw)
		}
	}

	// Reload and PATCH settings must not invalidate previously issued HMAC Vision tokens.
	if code, raw := adminReq(t, ta.httpURL, http.MethodPost, "/admin/api/reload", nil); code != http.StatusOK {
		t.Fatalf("reload = %d %s", code, raw)
	}
	postWithOldToken("after reload")
	code, settingsRaw := adminReq(t, ta.httpURL, http.MethodGet, "/admin/api/settings", nil)
	if code != http.StatusOK {
		t.Fatalf("get settings = %d %s", code, settingsRaw)
	}
	var settingsView struct {
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal(settingsRaw, &settingsView); err != nil || settingsView.Revision == "" {
		t.Fatalf("decode settings revision: %v %s", err, settingsRaw)
	}
	code, patchRaw := adminReq(t, ta.httpURL, http.MethodPatch, "/admin/api/settings", map[string]any{
		"expected_revision": settingsView.Revision,
		"tools":             map[string]any{"weather": map[string]any{"default_city": "Новосибирск"}},
	})
	if code != http.StatusOK {
		t.Fatalf("patch settings = %d %s", code, patchRaw)
	}
	postWithOldToken("after patch")
}

func TestE2EMCPIdleMQTTWarmupAdmin(t *testing.T) {
	llmHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
	vlmHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}
	ta, mqttPort, _ := startVisionMCPApp(t, llmHandler, vlmHandler, true, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	macSafe := "AA_BB_CC_DD_EE_70"
	username := base64.StdEncoding.EncodeToString([]byte(`{"ip":"127.0.0.1"}`))
	client, err := mqttclient.Dial(fmt.Sprintf("127.0.0.1:%d", mqttPort), mqttclient.Options{
		ClientID: "GID_test@@@" + macSafe + "@@@idle1",
		Username: username,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	state := &e2eToolsState{}
	warmupDone := make(chan struct{})
	helloReply := make(chan struct{}, 4)
	var warmupOnce sync.Once
	go func() {
		for {
			select {
			case msg, ok := <-client.Messages():
				if !ok {
					return
				}
				var m map[string]any
				if json.Unmarshal(msg.Payload, &m) != nil {
					continue
				}
				if m["type"] == "hello" {
					select {
					case helloReply <- struct{}{}:
					default:
					}
					continue
				}
				if m["type"] != "mcp" {
					continue
				}
				payload, _ := m["payload"].(map[string]any)
				id := payload["id"]
				method, _ := payload["method"].(string)
				params, _ := payload["params"].(map[string]any)
				send := func(inner map[string]any) {
					b, _ := json.Marshal(map[string]any{"type": "mcp", "payload": inner})
					_ = client.Publish("device-server", b, 1)
				}
				switch method {
				case "server/discover":
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
						"resultType":        "complete",
						"supportedVersions": []string{"2026-07-28", "2024-11-05"},
						"capabilities":      map[string]any{"tools": map[string]any{}, "extensions": map[string]any{"me.xiaozhi/vision": map[string]any{}}},
						"ttlMs":             60000,
						"cacheScope":        "private",
					}})
				case "tools/list":
					withUser, _ := params["withUserTools"].(bool)
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"tools": state.toolList(withUser), "ttlMs": 60000}})
					if !withUser {
						warmupOnce.Do(func() { close(warmupDone) })
					}
				case "tools/call":
					name, _ := params["name"].(string)
					args, _ := params["arguments"].(map[string]any)
					if args == nil {
						args = map[string]any{}
					}
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": state.handleToolCall(t, name, args, params)})
				default:
					send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "not implemented"}})
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	select {
	case <-warmupDone:
	case <-ctx.Done():
		t.Fatal("timeout waiting for idle MQTT MCP warmup")
	}
	time.Sleep(100 * time.Millisecond)
	basePath := "/admin/api/devices/" + url.PathEscape("AA:BB:CC:DD:EE:70")
	code, raw := adminReq(t, ta.httpURL, http.MethodGet, basePath+"/mcp/tools", nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"transport":"mqtt"`) || !strings.Contains(string(raw), `"protocol_version":"2026-07-28"`) {
		t.Fatalf("idle MQTT mcp tools = %d %s", code, raw)
	}
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/call", map[string]any{
		"name": "self.get_system_info", "arguments": map[string]any{},
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "esp32") {
		t.Fatalf("idle MQTT mcp call = %d %s", code, raw)
	}
	// Base-YAML allow_firmware_tools: true permits firmware tool after confirmation.
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/call", map[string]any{
		"name": "self.upgrade_firmware", "arguments": map[string]any{"url": "https://example.com/fw.bin"}, "confirm": true,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("allowed firmware call = %d %s", code, raw)
	}
	// External preview URL is fetched by the device itself with explicit Content-Length.
	extImg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(e2eJPEG(300))
	}))
	defer extImg.Close()
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/preview", map[string]any{"url": extImg.URL + "/img.jpg"})
	if code != http.StatusOK || !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("external preview = %d %s", code, raw)
	}
	state.mu.Lock()
	if state.firmwareCalls != 1 || !state.previewCLOK || state.previewBytes != 300 {
		t.Fatalf("idle MQTT admin state firmware=%d previewCL=%v previewBytes=%d", state.firmwareCalls, state.previewCLOK, state.previewBytes)
	}
	state.mu.Unlock()

	// Voice session borrows the same MQTT DeviceClient; session cleanup must not close it.
	helloPayload := []byte(`{"type":"hello","version":3,"transport":"udp","audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60},"features":{"mcp":true,"mcp_20260728":true}}`)
	if err := client.Publish("device-server", helloPayload, 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-helloReply:
	case <-ctx.Done():
		t.Fatal("timeout waiting for MQTT hello reply")
	}
	// Repeated hello on the same MQTT connection restarts the voice session without
	// closing the connection or its DeviceClient.
	if err := client.Publish("device-server", helloPayload, 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-helloReply:
	case <-ctx.Done():
		t.Fatal("timeout waiting for repeated MQTT hello reply")
	}
	time.Sleep(100 * time.Millisecond)
	if err := client.Publish("device-server", []byte(`{"type":"goodbye"}`), 1); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	code, raw = adminReq(t, ta.httpURL, http.MethodGet, basePath+"/mcp/tools", nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"transport":"mqtt"`) {
		t.Fatalf("admin MCP after borrowed session cleanup = %d %s", code, raw)
	}
	code, raw = adminReq(t, ta.httpURL, http.MethodPost, basePath+"/mcp/call", map[string]any{
		"name": "self.get_system_info", "arguments": map[string]any{},
	})
	if code != http.StatusOK || !strings.Contains(string(raw), "esp32") {
		t.Fatalf("admin MCP call after borrowed session cleanup = %d %s", code, raw)
	}
}

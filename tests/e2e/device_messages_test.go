package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/app"
	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
)

func TestE2EDeviceMessagesWSAndMQTT(t *testing.T) {
	ttsBlock := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		select {
		case <-ttsBlock:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Готово.\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	mux.HandleFunc("/v1/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		pcm := make([]int16, 24000/2) // 0.5s @ 24kHz
		for i := range pcm {
			pcm[i] = int16(6000 * math.Sin(2*math.Pi*440*float64(i)/24000))
		}
		_, _ = w.Write(audio.Int16ToBytes(pcm))
	})
	mock := httptest.NewServer(mux)
	defer mock.Close()

	dir := t.TempDir()
	httpPort, wsPort := freeTCP(t), freeTCP(t)
	mqttPort, udpPort := freeTCP(t), freeUDP(t)
	obsDir := filepath.Join(dir, "obs")
	cfgYAML := fmt.Sprintf(`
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
  flush_interval: "100ms"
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
notify:
  enabled: true
  ttl: "60s"
  max_clips: 8
  max_bytes: 1048576
  max_clip_bytes: 524288
  sample_rate: 16000
mcp:
  device:
    enabled: false
mqttudp:
  enabled: true
  mqtt_listen: "127.0.0.1:%d"
  mqtt_external_host: "127.0.0.1"
  mqtt_external_port: %d
  udp_listen: "127.0.0.1:%d"
  udp_external_host: "127.0.0.1"
  udp_external_port: %d
`, httpPort, wsPort, wsPort, httpPort,
		filepath.Join(dir, "settings.yaml"), obsDir, filepath.Join(dir, "hist"), filepath.Join(dir, "reg.json"),
		mock.URL, mock.URL, mock.URL,
		mqttPort, mqttPort, udpPort, udpPort)

	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", httpPort))
		if err == nil {
			r.Body.Close()
			if r.StatusCode == http.StatusOK {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/xiaozhi/v1/", wsPort)

	// 1. Offline device -> 404; unauthorized -> 401.
	resp, err := http.Post(baseURL+"/admin/api/devices/ff:ff:ff:ff:ff:ff/system", "application/json", strings.NewReader(`{"command":"reboot"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing auth = %d, want 401", resp.StatusCode)
	}
	if code, _ := adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/ff:ff:ff:ff:ff:ff/system", map[string]any{"command": "reboot"}); code != http.StatusNotFound {
		t.Fatalf("offline reboot = %d, want 404", code)
	}

	// 2. Connect WS device (idle) and verify notify TTS -> Ogg Opus + alert/system/custom/emotion + validation.
	wsHeader := http.Header{}
	wsHeader.Set("device-id", "AA:BB:CC:DD:EE:10")
	wsHeader.Set("client-id", "ws-dev-1")
	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: wsHeader})
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "")
	if err := wsConn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","version":1,"audio_params":{"format":"opus"}}`)); err != nil {
		t.Fatal(err)
	}
	// Read hello reply.
	if _, _, err := wsConn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	wsMsgs := make(chan map[string]any, 64)
	go func() {
		for {
			typ, data, err := wsConn.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				wsMsgs <- m
			}
		}
	}()

	// Validation checks (400 / 413).
	if code, _ := adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A10/system", map[string]any{"command": "wipe"}); code != http.StatusBadRequest {
		t.Fatalf("invalid system command = %d, want 400", code)
	}
	if code, _ := adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A10/custom", map[string]any{"payload": []int{1, 2}}); code != http.StatusBadRequest {
		t.Fatalf("non-object custom payload = %d, want 400", code)
	}
	if code, _ := adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A10/custom", map[string]any{"payload": map[string]any{"big": strings.Repeat("a", 17*1024)}}); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized custom payload = %d, want 413", code)
	}
	if code, _ := adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A10/notify", map[string]any{"text": "secret", "audio_url": "https://example.com/a.ogg"}); code != http.StatusBadRequest {
		t.Fatalf("both text+audio_url = %d, want 400", code)
	}

	// Idle WS notify with text -> 200 OK + fetchable valid Ogg Opus.
	code, raw := adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A10/notify", map[string]any{"text": "секретное уведомление"})
	if code != http.StatusOK {
		t.Fatalf("idle ws notify = %d body=%s", code, raw)
	}
	var notifyResp struct {
		OK        bool   `json:"ok"`
		Transport string `json:"transport"`
		AudioURL  string `json:"audio_url"`
	}
	if err := json.Unmarshal(raw, &notifyResp); err != nil || !notifyResp.OK || notifyResp.Transport != "websocket" || notifyResp.AudioURL == "" {
		t.Fatalf("unexpected notify response: %s", raw)
	}
	oggResp, err := http.Get(notifyResp.AudioURL)
	if err != nil {
		t.Fatal(err)
	}
	oggBytes, _ := io.ReadAll(oggResp.Body)
	oggResp.Body.Close()
	if oggResp.StatusCode != http.StatusOK || oggResp.Header.Get("Content-Type") != "audio/ogg" ||
		len(oggBytes) < 64 || string(oggBytes[:4]) != "OggS" || !strings.Contains(string(oggBytes), "OpusHead") || !strings.Contains(string(oggBytes), "OpusTags") {
		t.Fatalf("invalid generated ogg: status=%d ct=%q len=%d", oggResp.StatusCode, oggResp.Header.Get("Content-Type"), len(oggBytes))
	}

	// Verify custom payload and notify text do NOT leak into observability events.
	if code, raw = adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A10/custom", map[string]any{"payload": map[string]any{"secret_field": "top-secret-xyz"}}); code != http.StatusOK {
		t.Fatalf("custom command = %d %s", code, raw)
	}
	time.Sleep(250 * time.Millisecond)
	evCode, evRaw := adminReq(t, baseURL, http.MethodGet, "/admin/api/events?kind=device_command&limit=20", nil)
	if evCode != http.StatusOK || !strings.Contains(string(evRaw), `"device_command"`) {
		t.Fatalf("expected device_command events: %d %s", evCode, evRaw)
	}
	if strings.Contains(string(evRaw), "секретное уведомление") || strings.Contains(string(evRaw), "top-secret-xyz") {
		t.Fatalf("sensitive payload leaked into observability events: %s", evRaw)
	}

	// Busy WS notify -> 409 without force, 200 with force: true.
	if err := wsConn.Write(ctx, websocket.MessageText, []byte(`{"type":"listen","state":"detect","text":"подумай"}`)); err != nil {
		t.Fatal(err)
	}
	waitStart := time.After(2 * time.Second)
	for {
		select {
		case m := <-wsMsgs:
			if m["type"] == "tts" && m["state"] == "start" {
				goto turnActive
			}
		case <-waitStart:
			t.Fatal("timeout waiting for active turn")
		}
	}
turnActive:
	if code, raw = adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A10/notify", map[string]any{"audio_url": "https://example.com/a.ogg"}); code != http.StatusConflict {
		t.Fatalf("busy notify without force = %d body=%s, want 409", code, raw)
	}
	if code, raw = adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A10/notify", map[string]any{"audio_url": "https://example.com/a.ogg", "force": true}); code != http.StatusOK || !strings.Contains(string(raw), `"warning"`) {
		t.Fatalf("busy notify with force = %d body=%s", code, raw)
	}
	close(ttsBlock)

	// 3. Idle MQTT device (no UDP session, NO explicit SUBSCRIBE — matches xiaozhi-esp32 firmware)
	// -> online:false, mqtt_connected:true, receives notify via MQTT.
	macSafe := "AA_BB_CC_DD_EE_20"
	userB64 := base64.StdEncoding.EncodeToString([]byte(`{"ip":"127.0.0.1"}`))
	mc, err := mqttclient.Dial(fmt.Sprintf("127.0.0.1:%d", mqttPort), mqttclient.Options{
		ClientID: "GID_test@@@" + macSafe + "@@@cid1",
		Username: userB64,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	time.Sleep(100 * time.Millisecond)

	detCode, detRaw := adminReq(t, baseURL, http.MethodGet, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A20", nil)
	if detCode != http.StatusOK || !strings.Contains(string(detRaw), `"mqtt_connected":true`) || !strings.Contains(string(detRaw), `"online":false`) {
		t.Fatalf("expected mqtt_connected:true and online:false for idle MQTT: %d %s", detCode, detRaw)
	}

	code, raw = adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A20/notify", map[string]any{"audio_url": "https://example.com/m.ogg"})
	if code != http.StatusOK || !strings.Contains(string(raw), `"transport":"mqtt"`) {
		t.Fatalf("idle mqtt notify = %d %s", code, raw)
	}
	select {
	case msg := <-mc.Messages():
		if !strings.Contains(string(msg.Payload), `"type":"notify"`) || !strings.Contains(string(msg.Payload), "https://example.com/m.ogg") {
			t.Fatalf("unexpected mqtt notify payload: %s", msg.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for idle MQTT notify")
	}

	// 4. Deduplication: device connected via BOTH MQTT and WS receives push ONCE (MQTT preferred).
	wsHeader2 := http.Header{}
	wsHeader2.Set("device-id", "AA:BB:CC:DD:EE:20")
	wsHeader2.Set("client-id", "ws-dev-2")
	wsConn2, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: wsHeader2})
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn2.Close(websocket.StatusNormalClosure, "")
	_ = wsConn2.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","version":1,"audio_params":{"format":"opus"}}`))
	_, _, _ = wsConn2.Read(ctx) // hello reply

	wsGotDup := make(chan string, 4)
	go func() {
		for {
			typ, data, err := wsConn2.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageText {
				wsGotDup <- string(data)
			}
		}
	}()

	code, raw = adminReq(t, baseURL, http.MethodPost, "/admin/api/devices/AA%3ABB%3ACC%3ADD%3AEE%3A20/emotion", map[string]any{"emotion": "happy"})
	if code != http.StatusOK || !strings.Contains(string(raw), `"transport":"mqtt"`) {
		t.Fatalf("dedup emotion = %d %s", code, raw)
	}
	select {
	case msg := <-mc.Messages():
		if !strings.Contains(string(msg.Payload), `"emotion":"happy"`) {
			t.Fatalf("unexpected mqtt emotion payload: %s", msg.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for MQTT emotion")
	}
	select {
	case dup := <-wsGotDup:
		t.Fatalf("duplicate push delivered to WS when MQTT subscribed: %s", dup)
	case <-time.After(150 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown timeout")
	}
}

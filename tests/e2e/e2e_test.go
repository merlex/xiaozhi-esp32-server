package e2e

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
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

	"github.com/merlex/xiaozhi-esp32-server/internal/app"
	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/auth"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

type mockProviders struct {
	mu         sync.Mutex
	transcript string
	ttsFrames  int // 60ms frames per sentence (24 kHz source)
}

func (m *mockProviders) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi.\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	mux.HandleFunc("/v1/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		frames := m.ttsFrames
		if frames <= 0 {
			frames = 2
		}
		// 60ms @ 24 kHz = 1440 samples per frame.
		pcm := make([]int16, 1440*frames)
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

func freeTCP(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

func freeUDP(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := c.LocalAddr().(*net.UDPAddr).Port
	_ = c.Close()
	return p
}

type testApp struct {
	httpURL string
	wsPort  int
	app     *app.App
	cancel  context.CancelFunc
}

func startApp(t *testing.T, mockURL string, mqttEnabled bool, mqttPort, udpPort int) *testApp {
	t.Helper()
	dir := t.TempDir()
	httpPort, wsPort := freeTCP(t), freeTCP(t)
	cfg := fmt.Sprintf(`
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
chat:
  system_prompt: "test prompt"
  idle_timeout: "30s"
  history_dir: %q
  registry_file: %q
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
mcp:
  device:
    enabled: false
mqttudp:
  enabled: %v
  mqtt_listen: "127.0.0.1:%d"
  mqtt_external_host: "127.0.0.1"
  mqtt_external_port: %d
  udp_listen: "127.0.0.1:%d"
  udp_external_host: "127.0.0.1"
  udp_external_port: %d
  signature_key: "e2e-secret-key"
  udp_timeout: "15s"
  udp_probe:
    enabled: true
log:
  level: "error"
`, httpPort, wsPort, wsPort, filepath.Join(dir, "admin", "settings.yaml"), filepath.Join(dir, "obs"), filepath.Join(dir, "devices"), filepath.Join(dir, "devices", "registry.json"),
		mockURL, mockURL, mockURL, mqttEnabled, mqttPort, mqttPort, udpPort, udpPort)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(path)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if addr := a.HTTPAddr(); addr != "" {
			if resp, err := http.Get("http://" + addr + "/healthz"); err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("app did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	ta := &testApp{httpURL: "http://" + a.HTTPAddr(), wsPort: wsPort, app: a, cancel: cancel}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("app run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("app did not shut down")
		}
	})
	return ta
}

func (ta *testApp) ota(t *testing.T, deviceID, model string) protocol.OTAResponse {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, ta.httpURL+"/xiaozhi/ota/", strings.NewReader(`{"application":{"version":"1.0.0"}}`))
	req.Header.Set("device-id", deviceID)
	req.Header.Set("client-id", "cid")
	req.Header.Set("device-model", model)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("ota: %v", err)
	}
	defer resp.Body.Close()
	var out protocol.OTAResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("ota decode: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("ota status=%d", resp.StatusCode)
	}
	return out
}

func encryptCTR(t *testing.T, key, iv, payload []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, len(payload))
	cipher.NewCTR(block, iv).XORKeyStream(out, payload)
	return out
}

func opusUtterance(t *testing.T) [][]byte {
	t.Helper()
	enc, err := audio.NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, 960)
	for i := range pcm {
		pcm[i] = int16(12000 * math.Sin(2*math.Pi*440*float64(i)/16000))
	}
	speech, err := enc.Encode(pcm)
	if err != nil {
		t.Fatal(err)
	}
	silence, err := enc.Encode(make([]int16, 960))
	if err != nil {
		t.Fatal(err)
	}
	var frames [][]byte
	for i := 0; i < 5; i++ {
		frames = append(frames, speech)
	}
	for i := 0; i < 8; i++ {
		frames = append(frames, silence)
	}
	return frames
}

func TestE2EMQTTUDPFlow(t *testing.T) {
	mock := &mockProviders{transcript: "hello e2e"}
	provSrv := httptest.NewServer(mock.handler())
	defer provSrv.Close()
	mqttPort, udpPort := freeTCP(t), freeUDP(t)
	ta := startApp(t, provSrv.URL, true, mqttPort, udpPort)

	deviceID := "11:22:33:44:55:66"
	macSafe := "11_22_33_44_55_66"
	ota := ta.ota(t, deviceID, "devboard")
	if ota.MQTT == nil {
		t.Fatalf("expected mqtt block in OTA response: %+v", ota)
	}
	m := ota.MQTT
	if m.ClientID != "GID_devboard@@@"+macSafe+"@@@"+macSafe {
		t.Fatalf("client_id=%q", m.ClientID)
	}
	// Password must match the value computed independently from the signature key.
	wantPass := auth.SignMQTTPassword("e2e-secret-key", m.ClientID, m.Username)
	if m.Password != wantPass {
		t.Fatalf("password mismatch: got %q want %q", m.Password, wantPass)
	}
	if _, err := base64.StdEncoding.DecodeString(m.Username); err != nil {
		t.Fatalf("username is not base64: %v", err)
	}

	c, err := mqttclient.Dial(m.Endpoint, mqttclient.Options{ClientID: m.ClientID, Username: m.Username, Password: m.Password})
	if err != nil {
		t.Fatalf("mqtt dial: %v", err)
	}
	defer c.Close()
	if _, err := c.Subscribe(m.SubscribeTopic, 1); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	hello, _ := json.Marshal(map[string]any{
		"type": "hello", "version": 3, "transport": "udp",
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
		"features":     map[string]any{"udp_probe": true},
	})
	if err := c.Publish(m.PublishTopic, hello, 1); err != nil {
		t.Fatal(err)
	}

	// Wait hello reply.
	var udpInfo protocol.UDPInfo
	deadline := time.After(5 * time.Second)
	for udpInfo.Key == "" {
		select {
		case msg := <-c.Messages():
			var h protocol.Hello
			if err := json.Unmarshal(msg.Payload, &h); err == nil && h.Type == "hello" && h.UDP != nil {
				udpInfo = *h.UDP
			}
		case <-deadline:
			t.Fatal("timeout waiting for mqtt hello reply")
		}
	}
	if udpInfo.Encryption != "aes-128-ctr" || udpInfo.Key == "" || udpInfo.Nonce == "" {
		t.Fatalf("bad udp info: %+v", udpInfo)
	}
	key, _ := hex.DecodeString(udpInfo.Key)
	nonce, _ := hex.DecodeString(udpInfo.Nonce)
	connID := binary.BigEndian.Uint32(nonce[4:8])

	udpConn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: udpPort})
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()
	frames := opusUtterance(t)
	for i, f := range frames {
		hdr := protocol.UDPHeader{Type: protocol.UDPTypeAudio, PayloadLen: uint16(len(f)), ConnectionID: connID, Timestamp: uint32(time.Now().UnixMilli()), Sequence: uint32(i + 1)}
		hb := hdr.Marshal()
		ct := encryptCTR(t, key, hb, f)
		if _, err := udpConn.Write(append(append([]byte(nil), hb...), ct...)); err != nil {
			t.Fatalf("udp write: %v", err)
		}
	}

	// MQTT: stt + tts start + tts stop.
	gotSTT, gotStart, gotStop := false, false, false
	deadline = time.After(6 * time.Second)
	for !(gotSTT && gotStart && gotStop) {
		select {
		case msg := <-c.Messages():
			var obj map[string]any
			_ = json.Unmarshal(msg.Payload, &obj)
			if obj["type"] == "stt" && obj["text"] == "hello e2e" {
				gotSTT = true
			}
			if obj["type"] == "tts" && obj["state"] == "start" {
				gotStart = true
			}
			if obj["type"] == "tts" && obj["state"] == "stop" {
				if !gotStart {
					t.Fatal("tts stop received before tts start")
				}
				gotStop = true
			}
		case <-deadline:
			t.Fatalf("timeout: gotSTT=%v gotStart=%v gotStop=%v", gotSTT, gotStart, gotStop)
		}
	}

	// UDP: encrypted audio replies.
	dec, err := audio.NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	gotAudio := 0
	buf := make([]byte, 4096)
	for gotAudio < 2 {
		_ = udpConn.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, err := udpConn.Read(buf)
		if err != nil {
			t.Fatalf("udp read: %v (gotAudio=%d)", err, gotAudio)
		}
		hdr, err := protocol.ParseUDPHeader(buf[:n])
		if err != nil || hdr.Type != protocol.UDPTypeAudio || hdr.ConnectionID != connID {
			continue
		}
		if n != protocol.UDPHeaderSize+int(hdr.PayloadLen) {
			t.Fatalf("bad datagram length %d for payload %d", n, hdr.PayloadLen)
		}
		plain := encryptCTR(t, key, buf[:16], buf[16:n])
		pcm, err := dec.Decode(plain)
		if err != nil || len(pcm) != 960 {
			t.Fatalf("bad opus reply: len=%d err=%v", len(pcm), err)
		}
		gotAudio++
	}

	// Probe PING -> PONG.
	ping, err := protocol.BuildProbePacket(protocol.UDPTypeProbePing, key, connID, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := udpConn.Write(ping); err != nil {
		t.Fatal(err)
	}
	gotPong := false
	for i := 0; i < 30 && !gotPong; i++ {
		_ = udpConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, err := udpConn.Read(buf)
		if err != nil {
			break
		}
		if n != protocol.ProbePacketSize {
			continue
		}
		p, err := protocol.ParseProbePacket(buf[:n], key)
		if err == nil && p.Type == protocol.UDPTypeProbePong && p.SSRC == connID && p.Seq == 3 {
			gotPong = true
		}
	}
	if !gotPong {
		t.Fatal("no probe pong")
	}

	// Admin shows the udp session.
	req, _ := http.NewRequest(http.MethodGet, ta.httpURL+"/admin/api/sessions", nil)
	req.Header.Set("Authorization", "Bearer admintoken")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"transport":"udp"`) {
		t.Fatalf("sessions: %d %s", resp.StatusCode, b)
	}
}

func TestE2EWSSStillWorksWithMQTTUDPEnabled(t *testing.T) {
	mock := &mockProviders{transcript: "hello ws"}
	provSrv := httptest.NewServer(mock.handler())
	defer provSrv.Close()
	mqttPort, udpPort := freeTCP(t), freeUDP(t)
	ta := startApp(t, provSrv.URL, true, mqttPort, udpPort)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	h := http.Header{}
	h.Set("device-id", "dev-ws")
	h.Set("client-id", "cid-ws")
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/xiaozhi/v1/", ta.wsPort)
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello, _ := json.Marshal(map[string]any{
		"type": "hello", "version": 1, "transport": "websocket",
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
	})
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	if _, data, err := conn.Read(ctx); err != nil || !strings.Contains(string(data), `"type":"hello"`) {
		t.Fatalf("hello reply: %v %s", err, data)
	}
	for _, f := range opusUtterance(t) {
		if err := conn.Write(ctx, websocket.MessageBinary, f); err != nil {
			t.Fatal(err)
		}
	}
	gotSTT, gotStart, gotStop := false, false, false
	for !(gotSTT && gotStart && gotStop) {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read: %v (stt=%v start=%v stop=%v)", err, gotSTT, gotStart, gotStop)
		}
		if typ != websocket.MessageText {
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["type"] == "stt" && m["text"] == "hello ws" {
			gotSTT = true
		}
		if m["type"] == "tts" && m["state"] == "start" {
			gotStart = true
		}
		if m["type"] == "tts" && m["state"] == "stop" {
			if !gotStart {
				t.Fatal("tts stop received before tts start")
			}
			gotStop = true
		}
	}
}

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
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/app"
	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
	"github.com/merlex/xiaozhi-esp32-server/internal/mqttudp"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/server"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools/builtin"
)

func startMCPApp(t *testing.T, llmHandler http.HandlerFunc, mqttEnabled bool) (*testApp, int, int) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", llmHandler)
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
		mqttPort = freeTCP(t)
		udpPort = freeUDP(t)
	}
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
    voice: "alloy"
    response_format: "pcm"
mcp:
  enabled: true
  device:
    enabled: true
    timeout: "5s"
mqttudp:
  enabled: %v
  mqtt_listen: "127.0.0.1:%d"
  mqtt_external_host: "127.0.0.1"
  mqtt_external_port: %d
  udp_listen: "127.0.0.1:%d"
  udp_external_host: "127.0.0.1"
  udp_external_port: %d
  udp_timeout: "5s"
log:
  level: error
`, httpPort, wsPort, wsPort, filepath.Join(dir, "admin", "settings.yaml"), filepath.Join(dir, "obs"), dir, filepath.Join(dir, "registry.json"), mock.URL, mock.URL, mock.URL, mqttEnabled, mqttPort, mqttPort, udpPort, udpPort)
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

func TestE2EDeviceMCPWebSocket(t *testing.T) {
	var round atomic.Int32
	var toolResult string
	var mu sync.Mutex
	ta, _, _ := startMCPApp(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		if round.Add(1) == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"d1\",\"type\":\"function\",\"function\":{\"name\":\"device__self_audio_speaker_set_volume\",\"arguments\":\"{\\\"volume\\\":70}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		for _, m := range body.Messages {
			if m.Role == "tool" {
				mu.Lock()
				toolResult = m.Content
				mu.Unlock()
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Громкость установлена.\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}, false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h := http.Header{}
	h.Set("device-id", "dev-mcp-ws")
	h.Set("client-id", "cli-1")
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/xiaozhi/v1/", ta.wsPort), &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","version":1,"transport":"websocket","audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60},"features":{"mcp":true}}`))

	var called atomic.Bool
	sentTurn := false
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		if typ == websocket.MessageBinary {
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		switch m["type"] {
		case "mcp":
			payload := m["payload"].(map[string]any)
			id := payload["id"]
			var result any
			var rpcErr map[string]any
			switch payload["method"] {
			case "server/discover":
				rpcErr = map[string]any{"code": -32601, "message": "Method not implemented"}
			case "initialize":
				result = map[string]any{"protocolVersion": "2024-11-05"}
			case "tools/list":
				result = map[string]any{
					"tools": []map[string]any{{"name": "self.audio_speaker.set_volume", "description": "set vol"}},
				}
				if !sentTurn {
					sentTurn = true
					go func() {
						time.Sleep(80 * time.Millisecond)
						_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"listen","state":"detect","text":"громкость 70"}`))
					}()
				}
			case "tools/call":
				called.Store(true)
				result = map[string]any{"content": []map[string]any{{"type": "text", "text": "vol=70"}}}
			}
			inner := map[string]any{"jsonrpc": "2.0", "id": id}
			if rpcErr != nil {
				inner["error"] = rpcErr
			} else {
				inner["result"] = result
			}
			reply, _ := json.Marshal(map[string]any{"type": "mcp", "payload": inner})
			_ = conn.Write(ctx, websocket.MessageText, reply)
		case "tts":
			if m["state"] == "stop" {
				mu.Lock()
				tr := toolResult
				mu.Unlock()
				if !called.Load() || !strings.Contains(tr, "vol=70") {
					t.Fatalf("device MCP call failed: called=%v toolResult=%q", called.Load(), tr)
				}
				return
			}
		}
	}
}

func TestE2EDeviceMCPMQTT(t *testing.T) {
	var round atomic.Int32
	var toolResult string
	var mu sync.Mutex
	_, mqttPort, _ := startMCPApp(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		if round.Add(1) == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"m1\",\"type\":\"function\",\"function\":{\"name\":\"device__self_audio_speaker_set_volume\",\"arguments\":\"{\\\"volume\\\":40}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		for _, m := range body.Messages {
			if m.Role == "tool" {
				mu.Lock()
				toolResult = m.Content
				mu.Unlock()
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Готово.\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}, true)

	macSafe := "aa_bb_cc_dd_ee_01"
	cid := "GID_test@@@" + macSafe + "@@@dev1"
	username := base64.StdEncoding.EncodeToString([]byte(`{"ip":"127.0.0.1"}`))
	c, err := mqttclient.Dial(fmt.Sprintf("127.0.0.1:%d", mqttPort), mqttclient.Options{ClientID: cid, Username: username})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Subscribe("devices/p2p/"+macSafe, 1); err != nil {
		t.Fatal(err)
	}
	_ = c.Publish("device-server", []byte(`{"type":"hello","version":3,"transport":"udp","audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60},"features":{"mcp":true}}`), 1)

	var called atomic.Bool
	sentTurn := false
	timeout := time.After(10 * time.Second)
	for {
		select {
		case msg := <-c.Messages():
			var m map[string]any
			_ = json.Unmarshal(msg.Payload, &m)
			switch m["type"] {
			case "mcp":
				payload := m["payload"].(map[string]any)
				id := payload["id"]
				var result any
				var rpcErr map[string]any
				switch payload["method"] {
				case "server/discover":
					rpcErr = map[string]any{"code": -32601, "message": "Method not implemented"}
				case "initialize":
					result = map[string]any{"protocolVersion": "2024-11-05"}
				case "tools/list":
					result = map[string]any{
						"tools": []map[string]any{{"name": "self.audio_speaker.set_volume", "description": "set vol"}},
					}
					if !sentTurn {
						sentTurn = true
						go func() {
							time.Sleep(80 * time.Millisecond)
							_ = c.Publish("device-server", []byte(`{"type":"listen","state":"detect","text":"громкость 40"}`), 1)
						}()
					}
				case "tools/call":
					called.Store(true)
					result = map[string]any{"content": []map[string]any{{"type": "text", "text": "vol=40"}}}
				}
				inner := map[string]any{"jsonrpc": "2.0", "id": id}
				if rpcErr != nil {
					inner["error"] = rpcErr
				} else {
					inner["result"] = result
				}
				reply, _ := json.Marshal(map[string]any{"type": "mcp", "payload": inner})
				_ = c.Publish("device-server", reply, 1)
			case "tts":
				if m["state"] == "stop" {
					mu.Lock()
					tr := toolResult
					mu.Unlock()
					if !called.Load() || !strings.Contains(tr, "vol=40") {
						t.Fatalf("mqtt device MCP failed: called=%v toolResult=%q", called.Load(), tr)
					}
					return
				}
			}
		case <-timeout:
			t.Fatal("timeout waiting for MQTT device MCP turn")
		}
	}
}

func TestE2EConcurrentReloadWithAdminMCPTest(t *testing.T) {
	ta, _, _ := startMCPApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}, false)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 8; i++ {
			_ = ta.app.Reload()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 8; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, code := ta.app.TestMCPTool(ctx, "builtin__play_radio", nil, false)
			cancel()
			if code != http.StatusNotFound && code != http.StatusConflict {
				t.Errorf("unexpected status %d", code)
			}
		}
	}()
	wg.Wait()
}

func TestE2EOnlineRadioWSAndMQTT(t *testing.T) {
	mp3Data, err := os.ReadFile(filepath.Join("..", "..", "internal", "audio", "testdata", "sine_24k.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	var rbURL string
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/stations/search" {
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"name": "Test Jazz", "url_resolved": rbURL + "/live.mp3", "codec": "MP3",
			}})
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(mp3Data)
	}))
	defer mediaSrv.Close()
	rbURL = mediaSrv.URL

	for _, tc := range []struct {
		name      string
		transport string
		format    string
	}{
		{"ws_opus", "ws", "opus"},
		{"ws_pcm", "ws", "pcm"},
		{"mqtt_opus", "mqtt", "opus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var round atomic.Int32
			llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/chat/completions":
					w.Header().Set("Content-Type", "text/event-stream")
					if round.Add(1) == 1 {
						fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"r1\",\"type\":\"function\",\"function\":{\"name\":\"builtin__play_radio\",\"arguments\":\"{\\\"query\\\":\\\"jazz\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
					} else {
						fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Включаю радио.\"}}]}\n\n")
					}
					fmt.Fprint(w, "data: [DONE]\n\n")
				case "/v1/audio/speech":
					pcm := make([]int16, 1440)
					_, _ = w.Write(audio.Int16ToBytes(pcm))
				case "/v1/audio/transcriptions":
					_ = json.NewEncoder(w).Encode(map[string]string{"text": "радио"})
				}
			}))
			defer llmSrv.Close()

			cfg := config.Default()
			cfg.MCP.Enabled = true
			cfg.Media.Enabled = true
			cfg.Media.AllowPrivateStreams = true
			cfg.Media.StreamTimeout = config.Duration(5 * time.Second)
			cfg.ASR.Provider = "openai_http"
			cfg.ASR.OpenAIHTTP.BaseURL = llmSrv.URL + "/v1"
			cfg.LLM.OpenAI.BaseURL = llmSrv.URL + "/v1"
			cfg.LLM.OpenAI.Model = "m"
			cfg.TTS.Provider = "openai"
			cfg.TTS.OpenAI.BaseURL = llmSrv.URL + "/v1"
			cfg.TTS.OpenAI.Model = "m"
			cfg.TTS.OpenAI.Voice = "alloy"
			cfg.TTS.OpenAI.ResponseFormat = "pcm"
			cfg.Server.WSListen = "127.0.0.1:0"
			mqttPort := freeTCP(t)
			udpPort := freeUDP(t)
			cfg.MQTTUDP.Enabled = tc.transport == "mqtt"
			cfg.MQTTUDP.MQTTListen = fmt.Sprintf("127.0.0.1:%d", mqttPort)
			cfg.MQTTUDP.MQTTExternalHost = "127.0.0.1"
			cfg.MQTTUDP.MQTTExternalPort = mqttPort
			cfg.MQTTUDP.UDPListen = fmt.Sprintf("127.0.0.1:%d", udpPort)
			cfg.MQTTUDP.UDPExternalHost = "127.0.0.1"
			cfg.MQTTUDP.UDPExternalPort = udpPort
			cfg.Chat.HistoryDir = t.TempDir()
			cfg.Chat.RegistryFile = filepath.Join(t.TempDir(), "reg.json")

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			bp := builtin.NewProvider(cfg,
				builtin.WithRadioBrowserURL(mediaSrv.URL),
				builtin.WithHTTPClient(netguard.NewClient(netguard.Policy{AllowPrivate: true, DialTimeout: 5 * time.Second, ClientTimeout: 5 * time.Second})),
			)
			deps, err := xruntime.Build(cfg, logger, dialog.NewStore(cfg.Chat.HistoryDir), device.NewRegistry(cfg.Chat.RegistryFile), sessionreg.New(), metrics.New(), xruntime.WithToolProviders(bp))
			if err != nil {
				t.Fatal(err)
			}
			prov := xruntime.NewProvider(deps)
			defer prov.Close()

			if tc.transport == "ws" {
				ws := server.NewWS(prov, logger)
				if err := ws.Start(); err != nil {
					t.Fatal(err)
				}
				defer ws.Shutdown(context.Background())

				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				h := http.Header{}
				h.Set("device-id", "radio-ws-"+tc.format)
				conn, _, err := websocket.Dial(ctx, "ws://"+ws.Addr()+"/xiaozhi/v1/", &websocket.DialOptions{HTTPHeader: h})
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close(websocket.StatusNormalClosure, "")
				hello, _ := json.Marshal(map[string]any{
					"type": "hello", "version": 1, "transport": "websocket",
					"audio_params": map[string]any{"format": tc.format, "sample_rate": 16000, "channels": 1, "frame_duration": 60},
				})
				_ = conn.Write(ctx, websocket.MessageText, hello)
				_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"listen","state":"detect","text":"включи радио"}`))
				var sawStation bool
				var frames int
				for {
					typ, data, err := conn.Read(ctx)
					if err != nil {
						t.Fatalf("ws read: %v (frames=%d station=%v)", err, frames, sawStation)
					}
					if typ == websocket.MessageBinary {
						frames++
						continue
					}
					var m map[string]any
					_ = json.Unmarshal(data, &m)
					if m["type"] == "tts" && m["state"] == "sentence_start" && m["text"] == "Test Jazz" {
						sawStation = true
					}
					if m["type"] == "tts" && m["state"] == "stop" {
						if !sawStation || frames < 2 {
							t.Fatalf("radio ws %s failed: sawStation=%v frames=%d", tc.format, sawStation, frames)
						}
						return
					}
				}
			}

			// MQTT+UDP radio path.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			svc := mqttudp.New(prov, logger)
			if err := svc.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer svc.Close()

			macSafe := "aa_bb_cc_dd_ee_99"
			username := base64.StdEncoding.EncodeToString([]byte(`{"ip":"127.0.0.1"}`))
			c, err := mqttclient.Dial(fmt.Sprintf("127.0.0.1:%d", mqttPort), mqttclient.Options{
				ClientID: "GID_test@@@" + macSafe + "@@@r", Username: username,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_, _ = c.Subscribe("devices/p2p/"+macSafe, 1)
			_ = c.Publish("device-server", []byte(`{"type":"hello","version":3,"transport":"udp","audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60}}`), 1)

			var udpConn *net.UDPConn
			var connID uint32
			var key []byte
			var frames atomic.Int32
			var wg sync.WaitGroup
			defer func() {
				if udpConn != nil {
					_ = udpConn.Close()
				}
				wg.Wait()
			}()

			sawStation := false
			for {
				select {
				case msg := <-c.Messages():
					var m map[string]any
					_ = json.Unmarshal(msg.Payload, &m)
					if m["type"] == "hello" && m["udp"] != nil {
						u := m["udp"].(map[string]any)
						key, _ = hex.DecodeString(u["key"].(string))
						nonce, _ := hex.DecodeString(u["nonce"].(string))
						connID = binary.BigEndian.Uint32(nonce[4:8])
						addr, _ := net.ResolveUDPAddr("udp", net.JoinHostPort(u["server"].(string), fmt.Sprintf("%d", int(u["port"].(float64)))))
						udpConn, err = net.DialUDP("udp", nil, addr)
						if err != nil {
							t.Fatal(err)
						}
						// Send one silence UDP packet so server learns our remote addr.
						block, _ := aes.NewCipher(key)
						hdr := protocol.UDPHeader{Type: protocol.UDPTypeAudio, PayloadLen: 1, ConnectionID: connID, Timestamp: 1, Sequence: 1}.Marshal()
						ct := make([]byte, 1)
						cipher.NewCTR(block, hdr).XORKeyStream(ct, []byte{0})
						_, _ = udpConn.Write(append(append([]byte(nil), hdr...), ct...))
						wg.Add(1)
						go func() {
							defer wg.Done()
							buf := make([]byte, 4096)
							for {
								_ = udpConn.SetReadDeadline(time.Now().Add(3 * time.Second))
								n, err := udpConn.Read(buf)
								if err != nil {
									return
								}
								if n > protocol.UDPHeaderSize {
									frames.Add(1)
								}
							}
						}()
						_ = c.Publish("device-server", []byte(`{"type":"listen","state":"detect","text":"включи радио"}`), 1)
					}
					if m["type"] == "tts" && m["state"] == "sentence_start" && m["text"] == "Test Jazz" {
						sawStation = true
					}
					if m["type"] == "tts" && m["state"] == "stop" {
						time.Sleep(100 * time.Millisecond)
						if !sawStation || frames.Load() < 2 {
							t.Fatalf("radio mqtt failed: sawStation=%v frames=%d", sawStation, frames.Load())
						}
						return
					}
				case <-ctx.Done():
					t.Fatal("timeout waiting for MQTT radio")
				}
			}
		})
	}
}

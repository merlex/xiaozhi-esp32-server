package server

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/auth"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	xruntime "github.com/merlex/xiaozhi-esp32-server/internal/runtime"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
)

type wsFakeASR struct {
	mu    sync.Mutex
	calls int
}

func (f *wsFakeASR) Transcribe(context.Context, []int16, int) (string, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return "hello from asr", nil
}

type wsFakeLLM struct{}

func (wsFakeLLM) Stream(ctx context.Context, _ []llm.Message, _ []llm.ToolDef, onDelta func(string)) (llm.StreamResult, error) {
	if onDelta != nil {
		onDelta("Hi there. Nice to meet you!")
	}
	return llm.StreamResult{Content: "Hi there. Nice to meet you!"}, nil
}

type wsFakeTTS struct{}

func (wsFakeTTS) Synthesize(ctx context.Context, _ string) (tts.Result, error) {
	pcm := make([]int16, 2880)
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/24000))
	}
	return tts.Result{PCM: pcm, SampleRate: 24000}, nil
}

func newWSForTest(t *testing.T, mutate func(*config.Config)) (*WS, *xruntime.Deps, *httptest.Server) {
	t.Helper()
	cfg := config.Default()
	cfg.Chat.IdleTimeout = 0
	cfg.Chat.HistoryDir = t.TempDir()
	cfg.Chat.RegistryFile = t.TempDir() + "/registry.json"
	cfg.Server.WSListen = "127.0.0.1:0"
	if mutate != nil {
		mutate(cfg)
	}
	logger := discardLogger()
	deps := &xruntime.Deps{
		Cfg: cfg, ASR: &wsFakeASR{}, LLM: wsFakeLLM{}, TTS: wsFakeTTS{},
		History: dialog.NewStore(cfg.Chat.HistoryDir), Devices: device.NewRegistry(cfg.Chat.RegistryFile),
		Sessions: sessionreg.New(), Metrics: metrics.New(), Logger: logger,
	}
	prov := xruntime.NewProvider(deps)
	ws := NewWS(prov, logger)
	srv := httptest.NewServer(ws.Handler())
	t.Cleanup(func() {
		srv.Close()
		deps.Devices.Flush()
	})
	return ws, deps, srv
}

func wsURL(httpURL string) string {
	return "ws" + strings.TrimPrefix(httpURL, "http") + "/xiaozhi/v1/"
}

func dialWS(t *testing.T, srv *httptest.Server, headers http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, wsURL(srv.URL), &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		return nil, resp, err
	}
	conn.SetReadLimit(256 * 1024)
	return conn, resp, nil
}

func TestWSMissingDeviceID(t *testing.T) {
	_, _, srv := newWSForTest(t, nil)
	resp, err := http.Get(srv.URL + "/xiaozhi/v1/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing device-id status=%d, want 400", resp.StatusCode)
	}
}

func TestWSAuth(t *testing.T) {
	const secret = "ws-secret"
	_, _, srv := newWSForTest(t, func(c *config.Config) {
		c.Server.Auth.Enabled = true
		c.Server.Auth.Secret = secret
		c.Server.Auth.AllowedDevices = []string{"dev-allowed"}
	})
	mgr := auth.NewManager(secret, 30*24*time.Hour)

	// 1. No token, not whitelisted -> 401.
	h := http.Header{}
	h.Set("device-id", "dev-x")
	h.Set("client-id", "cid")
	if conn, resp, err := dialWS(t, srv, h); err == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		t.Fatal("unauthenticated connection accepted")
	} else if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got resp=%v err=%v", resp, err)
	}

	// 2. Bad token -> 401.
	h2 := http.Header{}
	h2.Set("device-id", "dev-x")
	h2.Set("client-id", "cid")
	h2.Set("Authorization", "Bearer bogus.token")
	if conn, resp, err := dialWS(t, srv, h2); err == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		t.Fatal("bad token accepted")
	} else if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad token, got resp=%v err=%v", resp, err)
	}

	// 3. Valid token -> accepted, hello works.
	h3 := http.Header{}
	h3.Set("device-id", "dev-x")
	h3.Set("client-id", "cid")
	h3.Set("Authorization", "Bearer "+mgr.GenerateToken("cid", "dev-x"))
	conn, resp, err := dialWS(t, srv, h3)
	if err != nil {
		t.Fatalf("valid token rejected: resp=%v err=%v", resp, err)
	}
	sendHello(t, conn, "opus")
	reply := readHelloReply(t, conn)
	if reply["type"] != "hello" {
		t.Fatalf("unexpected reply %#v", reply)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	// 4. Whitelisted device: no token required.
	h4 := http.Header{}
	h4.Set("device-id", "dev-allowed")
	conn2, resp, err := dialWS(t, srv, h4)
	if err != nil {
		t.Fatalf("whitelisted device rejected: resp=%v err=%v", resp, err)
	}
	sendHello(t, conn2, "opus")
	if reply := readHelloReply(t, conn2); reply["type"] != "hello" {
		t.Fatalf("unexpected reply %#v", reply)
	}
	_ = conn2.Close(websocket.StatusNormalClosure, "")
}

func sendHello(t *testing.T, conn *websocket.Conn, format string) {
	t.Helper()
	msg := map[string]any{
		"type": "hello", "version": 1, "transport": "websocket",
		"audio_params": map[string]any{"format": format, "sample_rate": 16000, "channels": 1, "frame_duration": 60},
	}
	b, _ := json.Marshal(msg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("write hello: %v", err)
	}
}

func readHelloReply(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageText {
		t.Fatalf("read hello reply: typ=%v err=%v", typ, err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("hello reply not json: %v", err)
	}
	return m
}

func TestWSE2EFlow(t *testing.T) {
	_, deps, srv := newWSForTest(t, nil)
	h := http.Header{}
	h.Set("device-id", "dev-e2e")
	h.Set("client-id", "cid-e2e")
	conn, resp, err := dialWS(t, srv, h)
	if err != nil {
		t.Fatalf("dial: resp=%v err=%v", resp, err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	sendHello(t, conn, "opus")
	reply := readHelloReply(t, conn)
	if reply["version"].(float64) != 1 || reply["transport"] != "websocket" {
		t.Fatalf("unexpected hello: %#v", reply)
	}
	if reply["audio_params"].(map[string]any)["sample_rate"].(float64) != 16000 {
		t.Fatalf("unexpected audio_params: %#v", reply["audio_params"])
	}

	// Send speech + silence opus frames.
	enc, err := audio.NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, 960)
	for i := range pcm {
		pcm[i] = int16(12000 * math.Sin(2*math.Pi*440*float64(i)/16000))
	}
	speech, _ := enc.Encode(pcm)
	silence, _ := enc.Encode(make([]int16, 960))
	wctx, wcancel := context.WithTimeout(context.Background(), 3*time.Second)
	for i := 0; i < 5; i++ {
		if err := conn.Write(wctx, websocket.MessageBinary, speech); err != nil {
			t.Fatalf("write speech: %v", err)
		}
	}
	for i := 0; i < 8; i++ {
		if err := conn.Write(wctx, websocket.MessageBinary, silence); err != nil {
			t.Fatalf("write silence: %v", err)
		}
	}
	wcancel()

	// Read until tts stop.
	dec, err := audio.NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	var gotSTT bool
	var gotSentence bool
	var gotStop bool
	audioFrames := 0
	deadline := time.Now().Add(5 * time.Second)
	for !(gotSTT && gotSentence && gotStop && audioFrames > 0) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout: stt=%v sentence=%v stop=%v audioFrames=%d", gotSTT, gotSentence, gotStop, audioFrames)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Until(deadline))
		typ, data, err := conn.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("read failed before completion (%v): stt=%v sentence=%v stop=%v audio=%d", err, gotSTT, gotSentence, gotStop, audioFrames)
		}
		switch typ {
		case websocket.MessageText:
			var m map[string]any
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatalf("bad json: %v", err)
			}
			switch m["type"] {
			case "stt":
				if m["text"] == "hello from asr" {
					gotSTT = true
				}
			case "tts":
				if m["state"] == "sentence_start" {
					gotSentence = true
				}
				if m["state"] == "stop" {
					gotStop = true
				}
			}
		case websocket.MessageBinary:
			p, err := dec.Decode(data)
			if err != nil || len(p) != 960 {
				t.Fatalf("invalid audio frame: len=%d err=%v", len(p), err)
			}
			audioFrames++
		}
	}
	if len(deps.Sessions.List()) != 1 {
		t.Fatalf("expected 1 active session, got %+v", deps.Sessions.List())
	}
	_ = errors.New("")
	_ = protocol.WSHelloVersion
}

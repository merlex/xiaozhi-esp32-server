package asr

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func TestOpenAIHTTPTranscribe(t *testing.T) {
	var gotPath, gotAuth, gotModel string
	var gotFileLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			http.Error(w, "bad form", 400)
			return
		}
		gotModel = r.FormValue("model")
		f, _, err := r.FormFile("file")
		if err != nil {
			t.Errorf("missing file: %v", err)
			http.Error(w, "no file", 400)
			return
		}
		b, _ := io.ReadAll(f)
		gotFileLen = len(b)
		if len(b) < 44 || string(b[:4]) != "RIFF" {
			t.Errorf("file is not wav")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"  hello world  "}`))
	}))
	defer srv.Close()

	rec, err := New(config.ASRConfig{
		Provider:   "openai_http",
		OpenAIHTTP: config.OpenAIASRConfig{BaseURL: srv.URL, APIKey: "k1", Model: "whisper-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := rec.Transcribe(context.Background(), make([]int16, 1600), 16000)
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if text != "hello world" {
		t.Fatalf("text=%q", text)
	}
	if gotPath != "/audio/transcriptions" || gotAuth != "Bearer k1" || gotModel != "whisper-1" || gotFileLen != 44+3200 {
		t.Fatalf("path=%q auth=%q model=%q fileLen=%d", gotPath, gotAuth, gotModel, gotFileLen)
	}
}

func TestOpenAIHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	rec, _ := New(config.ASRConfig{Provider: "openai_http", OpenAIHTTP: config.OpenAIASRConfig{BaseURL: srv.URL, Model: "m"}})
	if _, err := rec.Transcribe(context.Background(), make([]int16, 1600), 16000); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected http error, got %v", err)
	}
}

func TestFunASRWebSocketContract(t *testing.T) {
	var mu sync.Mutex
	var authHeader, subproto string
	var gotConfig map[string]any
	var gotPCMBytes int
	var gotStop bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeader = r.Header.Get("Authorization")
		mu.Unlock()
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"binary"}})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		mu.Lock()
		subproto = conn.Subprotocol()
		mu.Unlock()

		ctx := r.Context()
		// 1. JSON config
		typ, data, err := conn.Read(ctx)
		if err != nil || typ != websocket.MessageText {
			return
		}
		_ = json.Unmarshal(data, &gotConfig)
		// 2. binary PCM
		typ, data, err = conn.Read(ctx)
		if err != nil || typ != websocket.MessageBinary {
			return
		}
		gotPCMBytes = len(data)
		// 3. stop JSON
		typ, data, err = conn.Read(ctx)
		if err != nil || typ != websocket.MessageText {
			return
		}
		var stop struct {
			IsSpeaking *bool `json:"is_speaking"`
		}
		_ = json.Unmarshal(data, &stop)
		if stop.IsSpeaking != nil && !*stop.IsSpeaking {
			gotStop = true
		}
		// replies: partial + final
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"text":"hel","is_final":false}`))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"text":"lo ","is_final":true}`))
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	rec, err := New(config.ASRConfig{Provider: "funasr_ws", FunASRWS: config.FunASRWSConfig{URL: wsURL, APIKey: "secret-key"}})
	if err != nil {
		t.Fatal(err)
	}
	text, err := rec.Transcribe(context.Background(), make([]int16, 1600), 16000)
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if text != "hello" {
		t.Fatalf("text=%q", text)
	}
	mu.Lock()
	defer mu.Unlock()
	if authHeader != "Bearer; secret-key" {
		t.Errorf("auth header=%q", authHeader)
	}
	if subproto != "binary" {
		t.Errorf("subprotocol=%q", subproto)
	}
	if gotPCMBytes != 3200 {
		t.Errorf("pcm bytes=%d", gotPCMBytes)
	}
	if !gotStop {
		t.Errorf("is_speaking:false stop not received")
	}
	if gotConfig["mode"] != "offline" || gotConfig["is_speaking"] != true {
		t.Errorf("config=%v", gotConfig)
	}
	if _, ok := gotConfig["chunk_size"]; !ok {
		t.Errorf("config missing chunk_size: %v", gotConfig)
	}
}

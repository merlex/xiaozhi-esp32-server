package tts

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func TestOpenAITTS(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		// 2400 bytes = 1200 samples of PCM16
		out := make([]byte, 2400)
		for i := 0; i < 1200; i++ {
			binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(1000)))
		}
		_, _ = w.Write(out)
	}))
	defer srv.Close()

	syn, err := New(config.TTSConfig{Provider: "openai", OpenAI: config.OpenAITTSConfig{
		BaseURL: srv.URL, APIKey: "k", Model: "tts-1", Voice: "alloy",
	}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := syn.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	if len(res.PCM) != 1200 || res.SampleRate != 24000 || res.PCM[10] != 1000 {
		t.Fatalf("unexpected result len=%d sr=%d", len(res.PCM), res.SampleRate)
	}
	if gotPath != "/audio/speech" || gotAuth != "Bearer k" {
		t.Fatalf("path=%q auth=%q", gotPath, gotAuth)
	}
	if gotBody["model"] != "tts-1" || gotBody["voice"] != "alloy" || gotBody["input"] != "hello" || gotBody["response_format"] != "pcm" {
		t.Fatalf("body=%v", gotBody)
	}
}

func TestOpenAITTSError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad voice", http.StatusBadRequest)
	}))
	defer srv.Close()
	syn, _ := New(config.TTSConfig{Provider: "openai", OpenAI: config.OpenAITTSConfig{BaseURL: srv.URL, Model: "m", Voice: "v"}})
	if _, err := syn.Synthesize(context.Background(), "x"); err == nil {
		t.Fatal("expected error")
	}
}

func TestOpenAITTSEmptyText(t *testing.T) {
	syn, _ := New(config.TTSConfig{Provider: "openai", OpenAI: config.OpenAITTSConfig{BaseURL: "http://127.0.0.1:1", Model: "m", Voice: "v"}})
	res, err := syn.Synthesize(context.Background(), "   ")
	if err != nil || len(res.PCM) != 0 {
		t.Fatalf("empty text: res=%+v err=%v", res, err)
	}
}

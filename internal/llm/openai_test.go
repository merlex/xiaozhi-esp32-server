package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func TestOpenAIStream(t *testing.T) {
	var gotPath, gotAuth, gotModel string
	var gotStream bool
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotBody = body
		gotModel, _ = body["model"].(string)
		gotStream, _ = body["stream"].(bool)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ch, err := New(config.LLMConfig{Provider: "openai", OpenAI: config.OpenAIConfig{
		BaseURL: srv.URL, APIKey: "k", Model: "m1", Temperature: 0.5, MaxTokens: 32,
	}})
	if err != nil {
		t.Fatal(err)
	}
	var deltas []string
	full, err := ch.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, func(d string) { deltas = append(deltas, d) })
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if full != "Hello" || strings.Join(deltas, "") != "Hello" {
		t.Fatalf("full=%q deltas=%v", full, deltas)
	}
	if gotPath != "/chat/completions" || gotAuth != "Bearer k" || gotModel != "m1" || !gotStream {
		t.Fatalf("path=%q auth=%q model=%q stream=%v", gotPath, gotAuth, gotModel, gotStream)
	}
	if _, ok := gotBody["reasoning_effort"]; ok {
		t.Fatalf("reasoning_effort must be omitted when empty: %v", gotBody["reasoning_effort"])
	}
}

func TestOpenAIStreamReasoningEffort(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	ch, err := New(config.LLMConfig{Provider: "openai", OpenAI: config.OpenAIConfig{
		BaseURL: srv.URL, Model: "qwen/qwen3.7-flash", ReasoningEffort: " Minimal ",
	}})
	if err != nil {
		t.Fatal(err)
	}
	full, err := ch.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil || full != "ok" {
		t.Fatalf("stream: full=%q err=%v", full, err)
	}
	if gotBody["reasoning_effort"] != "minimal" {
		t.Fatalf("reasoning_effort = %v, want minimal (body %v)", gotBody["reasoning_effort"], gotBody)
	}
}

func TestOpenAIStreamHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	ch, _ := New(config.LLMConfig{Provider: "openai", OpenAI: config.OpenAIConfig{BaseURL: srv.URL, Model: "m"}})
	if _, err := ch.Stream(context.Background(), nil, nil); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("expected 429 error, got %v", err)
	}
}

func TestOpenAIStreamContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for i := 0; i < 100; i++ {
			if _, err := fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			default:
			}
		}
	}))
	defer srv.Close()
	ch, _ := New(config.LLMConfig{Provider: "openai", OpenAI: config.OpenAIConfig{BaseURL: srv.URL, Model: "m"}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ch.Stream(ctx, nil, nil); err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

func TestOpenAIStreamErrorChunk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"quota exceeded\"}}\n\n")
	}))
	defer srv.Close()
	ch, _ := New(config.LLMConfig{Provider: "openai", OpenAI: config.OpenAIConfig{BaseURL: srv.URL, Model: "m"}})
	if _, err := ch.Stream(context.Background(), nil, nil); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("expected stream error, got %v", err)
	}
}

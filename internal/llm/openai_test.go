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
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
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
	res, err := ch.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, func(d string) { deltas = append(deltas, d) })
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if res.Content != "Hello" || strings.Join(deltas, "") != "Hello" || res.FinishReason != "stop" || len(res.ToolCalls) != 0 {
		t.Fatalf("res=%+v deltas=%v", res, deltas)
	}
	if gotPath != "/chat/completions" || gotAuth != "Bearer k" || gotModel != "m1" || !gotStream {
		t.Fatalf("path=%q auth=%q model=%q stream=%v", gotPath, gotAuth, gotModel, gotStream)
	}
	if _, ok := gotBody["reasoning_effort"]; ok {
		t.Fatalf("reasoning_effort must be omitted when empty: %v", gotBody["reasoning_effort"])
	}
	if _, ok := gotBody["tools"]; ok {
		t.Fatalf("tools must be omitted when empty: %v", gotBody["tools"])
	}
	if _, ok := gotBody["tool_choice"]; ok {
		t.Fatalf("tool_choice must be omitted when empty: %v", gotBody["tool_choice"])
	}
}

func TestOpenAIStreamToolCalls(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"builtin__weather\",\"arguments\":\"{\\\"city\\\":\\\"\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"Moscow\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_2\",\"type\":\"function\",\"function\":{\"name\":\"builtin__news\",\"arguments\":\"{\\\"limit\\\":3}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ch, err := New(config.LLMConfig{Provider: "openai", OpenAI: config.OpenAIConfig{
		BaseURL: srv.URL, Model: "qwen/qwen3.7-flash",
	}})
	if err != nil {
		t.Fatal(err)
	}
	tools := []ToolDef{{
		Type: "function",
		Function: ToolDefFunction{
			Name:        "builtin__weather",
			Description: "Get weather",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		},
	}}
	res, err := ch.Stream(context.Background(), []Message{{Role: "user", Content: "weather?"}}, tools, nil)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if res.FinishReason != "tool_calls" {
		t.Fatalf("finish_reason=%q, want tool_calls", res.FinishReason)
	}
	if res.Content != "" {
		t.Fatalf("content=%q, want empty", res.Content)
	}
	if len(res.ToolCalls) != 2 {
		t.Fatalf("tool_calls=%+v, want 2", res.ToolCalls)
	}
	if res.ToolCalls[0].ID != "call_1" || res.ToolCalls[0].Type != "function" ||
		res.ToolCalls[0].Function.Name != "builtin__weather" || res.ToolCalls[0].Function.Arguments != `{"city":"Moscow"}` {
		t.Fatalf("tc[0]=%+v", res.ToolCalls[0])
	}
	if res.ToolCalls[1].ID != "call_2" || res.ToolCalls[1].Function.Name != "builtin__news" ||
		res.ToolCalls[1].Function.Arguments != `{"limit":3}` {
		t.Fatalf("tc[1]=%+v", res.ToolCalls[1])
	}
	if gotBody["tool_choice"] != "auto" {
		t.Fatalf("tool_choice=%v, want auto", gotBody["tool_choice"])
	}
	if gotTools, ok := gotBody["tools"].([]any); !ok || len(gotTools) != 1 {
		t.Fatalf("tools=%#v, want 1 item", gotBody["tools"])
	}
}

func TestOpenAIStreamMessageToolCallsFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"message\":{\"content\":\"\",\"tool_calls\":[{\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"fn\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ch, err := New(config.LLMConfig{Provider: "openai", OpenAI: config.OpenAIConfig{BaseURL: srv.URL, Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ch.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].ID != "c1" || res.ToolCalls[0].Function.Name != "fn" {
		t.Fatalf("res=%+v", res)
	}
}

func TestMessageMarshalJSON(t *testing.T) {
	// Assistant with tool_calls and empty content omits content.
	am := Message{
		Role: "assistant",
		ToolCalls: []ToolCall{{
			ID:       "call_1",
			Type:     "function",
			Function: ToolFunction{Name: "w", Arguments: "{}"},
		}},
	}
	raw, err := json.Marshal(am)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["content"]; ok {
		t.Fatalf("assistant tool_calls message with empty content must omit content: %s", string(raw))
	}

	// Tool message always includes content (even empty).
	tm := Message{Role: "tool", ToolCallID: "call_1", Content: ""}
	raw, err = json.Marshal(tm)
	if err != nil {
		t.Fatal(err)
	}
	m = nil
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if v, ok := m["content"]; !ok || v != "" {
		t.Fatalf("tool message must include content key: %s", string(raw))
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
	res, err := ch.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil || res.Content != "ok" {
		t.Fatalf("stream: res=%+v err=%v", res, err)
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
	if _, err := ch.Stream(context.Background(), nil, nil, nil); err == nil || !strings.Contains(err.Error(), "429") {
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
	if _, err := ch.Stream(ctx, nil, nil, nil); err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

func TestOpenAIStreamErrorChunk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"quota exceeded\"}}\n\n")
	}))
	defer srv.Close()
	ch, _ := New(config.LLMConfig{Provider: "openai", OpenAI: config.OpenAIConfig{BaseURL: srv.URL, Model: "m"}})
	if _, err := ch.Stream(context.Background(), nil, nil, nil); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("expected stream error, got %v", err)
	}
}

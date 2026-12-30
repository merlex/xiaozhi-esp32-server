package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func TestToolActionReminderRequestBoundary(t *testing.T) {
	defs := []ToolDef{{Type: "function", Function: ToolDefFunction{
		Name: "set_volume", Parameters: json.RawMessage(`{"type":"object"}`),
	}}}
	for _, tc := range []struct {
		name     string
		messages []Message
		tools    []ToolDef
		wantHint bool
	}{
		{
			name: "new request after unverified action claim", tools: defs, wantHint: true,
			messages: []Message{
				{Role: "system", Content: "Use the user's language."},
				{Role: "assistant", Content: "Volume set to 20%."},
				{Role: "user", Content: "Set the volume to 30%."},
			},
		},
		{
			name: "tool results stay last", tools: defs,
			messages: []Message{
				{Role: "user", Content: "Set the volume to 30%."},
				{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Type: "function", Function: ToolFunction{Name: "set_volume", Arguments: `{"volume":30}`}}}},
				{Role: "tool", ToolCallID: "c1", Content: "Volume set to 30%."},
			},
		},
		{name: "tools disabled", messages: []Message{{Role: "user", Content: "Hello"}}},
		{name: "empty conversation", tools: defs},
		{name: "existing trailing instruction", tools: defs, messages: []Message{{Role: "system", Content: "Continue."}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan []Message, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Messages []Message `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				requests <- body.Messages
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()
			client, err := New(config.LLMConfig{Provider: "openai", OpenAI: config.OpenAIConfig{BaseURL: srv.URL, Model: "mock"}})
			if err != nil {
				t.Fatal(err)
			}
			// The caller may reuse spare capacity for the next turn. Do not write there.
			storage := make([]Message, len(tc.messages)+1)
			copy(storage, tc.messages)
			canary := Message{Role: "assistant", Content: "caller-owned spare capacity"}
			storage[len(tc.messages)] = canary
			input := storage[:len(tc.messages)]
			before := append([]Message{}, input...)
			if _, err := client.Stream(context.Background(), input, tc.tools, nil); err != nil {
				t.Fatal(err)
			}
			got := <-requests
			wantLen := len(input)
			if tc.wantHint {
				wantLen++
			}
			if len(got) != wantLen {
				t.Fatalf("got %d wire messages, want %d", len(got), wantLen)
			}
			if len(input) > 0 && !reflect.DeepEqual(got[:len(input)], input) {
				t.Fatalf("caller message order/content changed: %+v", got)
			}
			if tc.wantHint {
				hint := got[len(input)]
				if hint.Role != "system" || !strings.Contains(hint.Content, "tool_call") || !strings.Contains(hint.Content, "tool result") {
					t.Fatalf("missing action/result guidance: %+v", hint)
				}
			}
			if !reflect.DeepEqual(before, input) || !reflect.DeepEqual(storage[len(input)], canary) {
				t.Fatal("Stream mutated the caller's messages or spare capacity")
			}
		})
	}
}

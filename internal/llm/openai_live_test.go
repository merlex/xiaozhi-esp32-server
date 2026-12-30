package llm

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

// TestLiveToolCalling is an opt-in smoke test (XIAOZHI_LIVE_LLM_TEST=1).
// Reads config from XIAOZHI_CONFIG or ../../configs/config.yaml.
func TestLiveToolCalling(t *testing.T) {
	if os.Getenv("XIAOZHI_LIVE_LLM_TEST") != "1" {
		t.Skip("set XIAOZHI_LIVE_LLM_TEST=1 to run live LLM tool-calling smoke test")
	}
	cfgPath := os.Getenv("XIAOZHI_CONFIG")
	if cfgPath == "" {
		cfgPath = "../../configs/config.yaml"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config %s: %v", cfgPath, err)
	}
	ch, err := New(cfg.LLM)
	if err != nil {
		t.Fatalf("llm.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tools := []ToolDef{{
		Type: "function",
		Function: ToolDefFunction{
			Name:        "builtin__weather",
			Description: "Get current weather for a city.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
		},
	}}
	res, err := ch.Stream(ctx, []Message{{Role: "user", Content: "Какая сейчас погода в Москве? Вызови инструмент."}}, tools, nil)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(res.ToolCalls) == 0 {
		t.Fatalf("expected tool_calls, got content=%q finish_reason=%q", res.Content, res.FinishReason)
	}
	t.Logf("got tool_call: %s(%s)", res.ToolCalls[0].Function.Name, res.ToolCalls[0].Function.Arguments)
}

package session

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/media"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

func TestRadioWakeAbortAllowsNextCommandWithoutASRBargeIn(t *testing.T) {
	checkNoLeaks(t)
	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "play_radio", Provider: "builtin", SessionOnly: true}},
		fn: func(_ context.Context, call tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			err := call.Media.SetPending(call.MediaToken, media.PlaybackRequest{StationName: "Test radio"})
			return tools.Result{Content: "prepared"}, err
		},
	}
	env := newToolTestEnv(t, prov, func(c *config.Config) { c.Chat.BargeIn = "none" })
	attachTools(env, prov)
	started := make(chan struct{})
	stopped := make(chan struct{})
	env.sess.opts.MediaStreamFn = func(ctx context.Context, _ media.PlaybackRequest, _, _ int, _ func([]int16) bool) error {
		close(started)
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}
	var rounds atomic.Int32
	env.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		switch rounds.Add(1) {
		case 1:
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{
				ID: "radio", Type: "function",
				Function: llm.ToolFunction{Name: "builtin__play_radio", Arguments: "{}"},
			}}}, nil
		case 2:
			return llm.StreamResult{Content: "Включаю радио."}, nil
		default:
			return llm.StreamResult{Content: "Радио остановлено."}, nil
		}
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "включи радио"})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("radio did not start")
	}
	// This is the existing control message sent by the firmware on local Hi ESP.
	env.sendJSON(map[string]any{"type": "abort", "reason": "wake_word_detected"})
	waitFor(t, env.out.jsonCh, "radio stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("wake abort did not cancel radio")
	}
	env.waitTurnIdle(t)
	// After the firmware's popup, the recognized command is a new ordinary turn.
	env.sendJSON(map[string]any{"type": "listen", "state": "start", "mode": "auto"})
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "останови радио"})
	waitFor(t, env.out.jsonCh, "command reply", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start" && m["text"] == "Радио остановлено."
	})
	waitFor(t, env.out.jsonCh, "command stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	env.waitTurnIdle(t)
	if env.met.Turns.Load() != 2 || rounds.Load() != 3 {
		t.Fatalf("expected one radio turn and one command: turns=%d llm=%d", env.met.Turns.Load(), rounds.Load())
	}
}

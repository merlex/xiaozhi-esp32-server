package session

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
)

func TestTTSFailureDeterminesTurnOutcome(t *testing.T) {
	for _, toolLoop := range []bool{false, true} {
		for _, failure := range []string{"error", "timeout", "then-success"} {
			t.Run(failure+map[bool]string{false: "/stream", true: "/tools"}[toolLoop], func(t *testing.T) {
				e := newObservedTestEnv(t, func(c *config.Config) {
					c.Chat.TTSTimeout = config.Duration(5 * time.Millisecond)
					c.MCP.Enabled = toolLoop
				})
				if toolLoop {
					attachTools(e, &fakeToolProvider{defs: []tools.ToolDef{{Name: "unused", Provider: "builtin"}}})
				}
				e.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, onDelta func(string)) (llm.StreamResult, error) {
					text := "First sentence. Second sentence."
					if onDelta != nil {
						onDelta(text)
					}
					return llm.StreamResult{Content: text}, nil
				})
				var calls atomic.Int32
				e.tts.set(func(ctx context.Context, _ string) (tts.Result, error) {
					call := calls.Add(1)
					if failure == "then-success" && call > 1 {
						return tts.Result{PCM: make([]int16, 960), SampleRate: 16000}, nil
					}
					if failure == "timeout" {
						<-ctx.Done()
						return tts.Result{}, ctx.Err()
					}
					return tts.Result{}, errors.New("provider unavailable")
				})
				e.hello("pcm")
				waitFor(t, e.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
				e.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "test"})
				waitFor(t, e.out.jsonCh, "tts stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
				e.waitTurnIdle(t)
				assertTTSOutcome(t, e, failure == "timeout")
				if calls.Load() != 2 {
					t.Fatalf("expected both sentences to be processed, got %d", calls.Load())
				}
			})
		}
	}
}

func TestTTSFailureSurvivesConfirmResume(t *testing.T) {
	var toolCalls atomic.Int32
	e := newObservedToolTestEnv(t, nil)
	attachTools(e, newConfirmDangerProvider(&toolCalls))
	var rounds atomic.Int32
	e.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		if rounds.Add(1) == 1 {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{
				ID: "d1", Type: "function", Function: llm.ToolFunction{Name: "builtin__danger", Arguments: "{}"},
			}}}, nil
		}
		return llm.StreamResult{Content: "Done."}, nil
	})
	var synths atomic.Int32
	e.tts.set(func(context.Context, string) (tts.Result, error) {
		if synths.Add(1) == 1 {
			return tts.Result{}, errors.New("confirmation synthesis failed")
		}
		return tts.Result{PCM: make([]int16, 960), SampleRate: 16000}, nil
	})
	startConfirmTurn(t, e)
	e.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "да"})
	waitFor(t, e.out.jsonCh, "resume stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	e.waitTurnIdle(t)
	assertTTSOutcome(t, e, false)
	if toolCalls.Load() != 1 {
		t.Fatalf("confirmed tool calls=%d, want 1", toolCalls.Load())
	}
}

func assertTTSOutcome(t *testing.T, e *testEnv, timeout bool) {
	t.Helper()
	e.obs.FlushNow()
	s := e.obs.QueryStatistics(observability.StatsFilter{DeviceID: "dev1"}).Summary
	wantErrors, wantTimeouts := int64(1), int64(0)
	kind, outcome, code := "turn_finish", "error", "tts_error"
	if timeout {
		wantErrors, wantTimeouts = 0, 1
		kind, outcome, code = "turn_abort", "timeout", "tts_timeout"
	}
	if s.TurnsOK != 0 || s.TurnsError != wantErrors || s.TurnsTimeout != wantTimeouts || s.TurnsAborted != 0 {
		t.Fatalf("unexpected TTS failure outcome: %+v", s)
	}
	events := observedEvents(e, kind)
	if len(events) != 1 || events[0].Outcome != outcome || events[0].ErrorCode != code {
		t.Fatalf("unexpected terminal events: %+v", events)
	}
	if starts := observedEvents(e, "turn_start"); len(starts) != 1 || starts[0].TurnID != events[0].TurnID {
		t.Fatalf("unexpected logical turn identity: %+v", starts)
	}
}

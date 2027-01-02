package session

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/media"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
)

type fakeToolProvider struct {
	mu    sync.Mutex
	defs  []tools.ToolDef
	calls []string
	fn    func(ctx context.Context, call tools.CallContext, name string, args json.RawMessage) (tools.Result, error)
}

func (f *fakeToolProvider) List(context.Context) ([]tools.ToolDef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]tools.ToolDef(nil), f.defs...), nil
}

func (f *fakeToolProvider) Call(ctx context.Context, call tools.CallContext, name string, args json.RawMessage) (tools.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, name)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, name, args)
	}
	return tools.Result{Content: "ok:" + name}, nil
}

func (f *fakeToolProvider) callNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func newToolTestEnv(t *testing.T, prov *fakeToolProvider, mutate func(*config.Config)) *testEnv {
	t.Helper()
	return newTestEnv(t, func(c *config.Config) {
		c.MCP.Enabled = true
		c.MCP.MaxRounds = 4
		c.MCP.ToolTimeout = config.Duration(2 * time.Second)
		c.MCP.ConfirmTimeout = config.Duration(10 * time.Second)
		if mutate != nil {
			mutate(c)
		}
	})
}

func newObservedToolTestEnv(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	return newObservedTestEnv(t, func(c *config.Config) {
		c.MCP.Enabled = true
		c.MCP.MaxRounds = 4
		c.MCP.ToolTimeout = config.Duration(2 * time.Second)
		c.MCP.ConfirmTimeout = config.Duration(10 * time.Second)
		if mutate != nil {
			mutate(c)
		}
	})
}

func attachTools(env *testEnv, prov *fakeToolProvider) {
	reg := tools.NewRegistry(env.sess.cfg.MCP, env.sess.logger, env.met, prov)
	env.sess.SetToolsRegistry(reg)
}

func TestClassifyConfirmReply(t *testing.T) {
	cases := []struct {
		in   string
		want confirmDecision
	}{
		{"да", decisionAccept},
		{"ДА!", decisionAccept},
		{"  Подтверждаю.  ", decisionAccept},
		{"подтверди", decisionAccept},
		{"YES", decisionAccept},
		{"ок", decisionAccept},
		{"окей!", decisionAccept},
		{"нет", decisionReject},
		{"Нет!", decisionReject},
		{"отмена", decisionReject},
		{"CANCEL", decisionReject},
		{"не надо", decisionReject},
		{"да нет, не надо", decisionReject},
		{"давай отменим", decisionReject},
		{"окно закрой", decisionUnknown},
		{"да, но сначала проверь", decisionUnknown},
		{"подтверждаю ли я", decisionUnknown},
		{"включи радио", decisionUnknown},
		{"", decisionUnknown},
	}
	for _, tc := range cases {
		if got := classifyConfirmReply(tc.in); got != tc.want {
			t.Errorf("classifyConfirmReply(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func checkNoLeaks(t *testing.T) {
	t.Helper()
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() {
		goleak.VerifyNone(t, ignore)
	})
}

func TestToolLoopAndHistoryExcludesToolMessages(t *testing.T) {
	checkNoLeaks(t)

	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "weather", Provider: "builtin", Description: "weather"}},
		fn: func(_ context.Context, _ tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			return tools.Result{Content: "+10C sunny"}, nil
		},
	}
	env := newToolTestEnv(t, prov, nil)
	attachTools(env, prov)

	var round atomic.Int32
	env.llm.setWithTools(func(_ context.Context, msgs []llm.Message, tdefs []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		n := round.Add(1)
		if n == 1 {
			if len(tdefs) != 1 || tdefs[0].Function.Name != "builtin__weather" {
				t.Errorf("unexpected tool defs: %+v", tdefs)
			}
			return llm.StreamResult{
				Content: "Промежуточный текст.",
				ToolCalls: []llm.ToolCall{{
					ID:       "call_1",
					Type:     "function",
					Function: llm.ToolFunction{Name: "builtin__weather", Arguments: `{"city":"Москва"}`},
				}},
				FinishReason: "tool_calls",
			}, nil
		}
		// Verify tool message is in memory context.
		foundTool := false
		for _, m := range msgs {
			if m.Role == "tool" && m.ToolCallID == "call_1" && strings.Contains(m.Content, "+10C sunny") {
				foundTool = true
			}
		}
		if !foundTool {
			t.Errorf("tool result missing from LLM messages: %+v", msgs)
		}
		return llm.StreamResult{Content: "В Москве плюс десять и солнечно."}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "какая погода"})
	waitFor(t, env.out.jsonCh, "stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	// Intermediate content must NOT be spoken.
	for _, txt := range env.tts.textsCopy() {
		if strings.Contains(txt, "Промежуточный") {
			t.Fatalf("intermediate text leaked to TTS: %v", env.tts.textsCopy())
		}
	}
	if len(prov.callNames()) != 1 {
		t.Fatalf("tool calls = %v, want 1", prov.callNames())
	}
	if env.met.ToolRounds.Load() != 1 || env.met.ToolCalls.Load() != 1 {
		t.Fatalf("metrics rounds=%d calls=%d", env.met.ToolRounds.Load(), env.met.ToolCalls.Load())
	}
	// History only holds user/assistant.
	for _, h := range env.sess.history {
		if h.Role != "user" && h.Role != "assistant" {
			t.Fatalf("unexpected role in history: %+v", h)
		}
	}
}

func TestToolLoopMaxRoundsFinalWithoutTools(t *testing.T) {
	checkNoLeaks(t)

	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "ping", Provider: "builtin"}},
	}
	env := newToolTestEnv(t, prov, func(c *config.Config) {
		c.MCP.MaxRounds = 2
	})
	attachTools(env, prov)

	var calls atomic.Int32
	env.llm.setWithTools(func(_ context.Context, _ []llm.Message, tdefs []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		n := calls.Add(1)
		if n <= 2 {
			if len(tdefs) == 0 {
				t.Errorf("round %d expected tools", n)
			}
			return llm.StreamResult{
				ToolCalls: []llm.ToolCall{{
					ID:       "c" + string(rune('0'+n)),
					Type:     "function",
					Function: llm.ToolFunction{Name: "builtin__ping", Arguments: "{}"},
				}},
			}, nil
		}
		if len(tdefs) != 0 {
			t.Errorf("final round must omit tools, got %d", len(tdefs))
		}
		return llm.StreamResult{Content: "Готово."}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "loop"})
	waitFor(t, env.out.jsonCh, "stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)
	if calls.Load() != 3 {
		t.Fatalf("llm calls = %d, want 3", calls.Load())
	}
}

func TestLLMBudgetExceededSendsTurnAbort(t *testing.T) {
	checkNoLeaks(t)

	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "slow", Provider: "builtin"}},
		fn: func(ctx context.Context, _ tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			<-ctx.Done()
			return tools.Result{}, ctx.Err()
		},
	}
	env := newToolTestEnv(t, prov, func(c *config.Config) {
		c.Chat.LLMTimeout = config.Duration(80 * time.Millisecond)
		c.MCP.ToolTimeout = config.Duration(5 * time.Second)
	})
	attachTools(env, prov)

	env.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{
			ToolCalls: []llm.ToolCall{{
				ID:       "slow_1",
				Type:     "function",
				Function: llm.ToolFunction{Name: "builtin__slow", Arguments: "{}"},
			}},
		}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "slow"})
	waitFor(t, env.out.jsonCh, "stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)
	if env.met.LLMBudgetExceeded.Load() != 1 {
		t.Fatalf("expected llm_budget_exceeded=1, got %d", env.met.LLMBudgetExceeded.Load())
	}
}

func TestConfirmAcceptAndRejectMixedRoundWithRadio(t *testing.T) {
	checkNoLeaks(t)

	for _, accepted := range []bool{true, false} {
		name := "reject"
		if accepted {
			name = "accept"
		}
		t.Run(name, func(t *testing.T) {
			streamStarted := atomic.Int32{}
			prov := &fakeToolProvider{
				defs: []tools.ToolDef{
					{Name: "play_radio", Provider: "builtin", SessionOnly: true},
					{Name: "danger", Provider: "builtin", Confirm: true},
					{Name: "after", Provider: "builtin"},
				},
				fn: func(_ context.Context, call tools.CallContext, toolName string, _ json.RawMessage) (tools.Result, error) {
					if toolName == "play_radio" {
						if err := call.Media.SetPending(call.MediaToken, media.PlaybackRequest{
							StationName: "Jazz FM",
							StreamURL:   "https://radio.example/jazz.mp3",
						}); err != nil {
							return tools.Result{IsError: true}, err
						}
						return tools.Result{Content: "station staged"}, nil
					}
					return tools.Result{Content: "done:" + toolName}, nil
				},
			}
			env := newTestEnv(t, func(c *config.Config) {
				c.MCP.Enabled = true
				c.MCP.ConfirmTimeout = config.Duration(10 * time.Second)
			})
			env.sess.opts.MediaStreamFn = func(ctx context.Context, req media.PlaybackRequest, _, _ int, onFrame func([]int16) bool) error {
				streamStarted.Add(1)
				onFrame(make([]int16, protocol.SamplesPerFrame))
				return nil
			}
			attachTools(env, prov)

			var round atomic.Int32
			var resumeMsgs []llm.Message
			env.llm.setWithTools(func(_ context.Context, msgs []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
				n := round.Add(1)
				if n == 1 {
					return llm.StreamResult{
						ToolCalls: []llm.ToolCall{
							{ID: "t1", Type: "function", Function: llm.ToolFunction{Name: "builtin__play_radio", Arguments: "{}"}},
							{ID: "t2", Type: "function", Function: llm.ToolFunction{Name: "builtin__danger", Arguments: "{}"}},
							{ID: "t3", Type: "function", Function: llm.ToolFunction{Name: "builtin__after", Arguments: "{}"}},
						},
					}, nil
				}
				resumeMsgs = append([]llm.Message(nil), msgs...)
				return llm.StreamResult{Content: "Ок, готово."}, nil
			})

			env.hello("opus")
			waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
			env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "сделай всё"})
			waitFor(t, env.out.jsonCh, "confirm stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
			env.waitTurnIdle(t)

			// Verify tts start count before resume.
			startsBefore := env.out.countJSON(func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "start" })
			sttBefore := env.out.countJSON(func(m map[string]any) bool { return m["type"] == "stt" })
			turnsBefore := env.met.Turns.Load()

			if accepted {
				env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "ДА!"})
			} else {
				env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "нет"})
			}
			waitFor(t, env.out.jsonCh, "resume stop", func(m map[string]any) bool {
				return m["type"] == "tts" && m["state"] == "stop" &&
					env.out.countJSON(func(mm map[string]any) bool { return mm["type"] == "tts" && mm["state"] == "stop" }) >= 2
			})
			env.waitTurnIdle(t)

			// Both accept and reject MUST emit a fresh tts start without stt or extra Turns.
			startsAfter := env.out.countJSON(func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "start" })
			if startsAfter != startsBefore+1 {
				t.Fatalf("expected fresh tts start on resume: before=%d after=%d", startsBefore, startsAfter)
			}
			if env.out.countJSON(func(m map[string]any) bool { return m["type"] == "stt" }) != sttBefore {
				t.Fatal("confirm resume must not emit stt")
			}
			if env.met.Turns.Load() != turnsBefore {
				t.Fatal("confirm resume must not increment Metrics.Turns")
			}

			// Every tool_call_id (t1, t2, t3) must have exactly one role:"tool" message.
			counts := map[string]int{}
			for _, m := range resumeMsgs {
				if m.Role == "tool" {
					counts[m.ToolCallID]++
				}
			}
			for _, id := range []string{"t1", "t2", "t3"} {
				if counts[id] != 1 {
					t.Fatalf("tool_call_id %s count=%d (msgs=%+v)", id, counts[id], resumeMsgs)
				}
			}

			if accepted {
				if streamStarted.Load() != 1 {
					t.Fatalf("expected staged radio to start after accept, got %d", streamStarted.Load())
				}
			} else {
				if streamStarted.Load() != 0 {
					t.Fatalf("staged radio must be dropped on reject, got %d", streamStarted.Load())
				}
				foundCancelNotice := false
				for _, m := range resumeMsgs {
					if m.Role == "tool" && m.ToolCallID == "t2" && strings.Contains(m.Content, "радио") {
						foundCancelNotice = true
					}
				}
				if !foundCancelNotice {
					t.Fatalf("reject tool message must inform LLM about cancelled radio: %+v", resumeMsgs)
				}
			}

			// History must contain only original user + final assistant (no confirm question, no yes/no).
			if len(env.sess.history) != 2 {
				t.Fatalf("expected 2 history entries (user+assistant), got %+v", env.sess.history)
			}
		})
	}
}

func TestAbortInToolPhaseInsideLateWindowCancels(t *testing.T) {
	checkNoLeaks(t)

	inTool := make(chan struct{})
	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "waiter", Provider: "builtin"}},
		fn: func(ctx context.Context, _ tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			close(inTool)
			<-ctx.Done()
			return tools.Result{}, ctx.Err()
		},
	}
	env := newToolTestEnv(t, prov, func(c *config.Config) {
		c.Chat.AbortLateWindow = config.Duration(5 * time.Second)
	})
	attachTools(env, prov)

	var ttsCalls atomic.Int32
	env.tts.set(func(ctx context.Context, text string) (tts.Result, error) {
		if ttsCalls.Add(1) == 1 {
			pcm := make([]int16, 2880)
			return tts.Result{PCM: pcm, SampleRate: 24000}, nil
		}
		<-ctx.Done()
		return tts.Result{}, ctx.Err()
	})

	var n atomic.Int32
	env.llm.setWithTools(func(ctx context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		if n.Add(1) == 1 {
			return llm.StreamResult{Content: "First reply. Second sentence. Third sentence. Fourth sentence. Fifth sentence."}, nil
		}
		return llm.StreamResult{
			ToolCalls: []llm.ToolCall{{
				ID:       "w1",
				Type:     "function",
				Function: llm.ToolFunction{Name: "builtin__waiter", Arguments: "{}"},
			}},
		}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "t1"})
	waitWire(t, env.out.wireCh)
	waitUntil(t, "T1 speaking", func() bool { return env.sess.CurrentTurnID() == 1 })

	// Barge-in starts T2 with lateAbortUntil = now + 5s.
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "t2"})
	select {
	case <-inTool:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for T2 to enter tool phase")
	}
	// Abort inside late window while in phaseTool MUST cancel T2.
	env.sendJSON(map[string]any{"type": "abort"})
	waitUntil(t, "T2 cancelled in phaseTool", func() bool { return env.sess.CurrentTurnID() == 0 })
}

func TestRadioKeepsSessionAlivePastIdleTimeoutAndNoZeroTickerPanic(t *testing.T) {
	checkNoLeaks(t)

	// Verify activityInterval does not return <= 0 for idle_timeout == 0.
	if d := activityInterval(0); d < 50*time.Millisecond {
		t.Fatalf("activityInterval(0) = %v, want >= 50ms", d)
	}

	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "play_radio", Provider: "builtin", SessionOnly: true}},
		fn: func(_ context.Context, call tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			_ = call.Media.SetPending(call.MediaToken, media.PlaybackRequest{
				StationName: "Chill",
				StreamURL:   "https://radio.example/chill.mp3",
			})
			return tools.Result{Content: "staged"}, nil
		},
	}
	env := newTestEnv(t, func(c *config.Config) {
		c.MCP.Enabled = true
		c.Chat.IdleTimeout = config.Duration(180 * time.Millisecond)
		c.Chat.LLMTimeout = config.Duration(100 * time.Millisecond)
	})
	env.sess.opts.MediaStreamFn = func(ctx context.Context, _ media.PlaybackRequest, _, _ int, onFrame func([]int16) bool) error {
		// Longer than BOTH idle_timeout (180ms) and llm_timeout (100ms).
		for i := 0; i < 6; i++ {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
			if !onFrame(make([]int16, protocol.SamplesPerFrame)) {
				return nil
			}
		}
		return nil
	}
	attachTools(env, prov)

	var round atomic.Int32
	env.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		if round.Add(1) == 1 {
			return llm.StreamResult{
				ToolCalls: []llm.ToolCall{{
					ID:       "r1",
					Type:     "function",
					Function: llm.ToolFunction{Name: "builtin__play_radio", Arguments: "{}"},
				}},
			}, nil
		}
		return llm.StreamResult{Content: "Включаю **Chill**!"}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "включи радио"})
	waitFor(t, env.out.jsonCh, "stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	// Assistant reply must have been saved once and cleaned (no **).
	assistantCount := 0
	for _, h := range env.sess.history {
		if h.Role == "assistant" {
			assistantCount++
			if strings.Contains(h.Content, "*") {
				t.Fatalf("evAssistantReply not cleaned: %q", h.Content)
			}
		}
	}
	if assistantCount != 1 {
		t.Fatalf("expected 1 assistant history entry, got %d (%+v)", assistantCount, env.sess.history)
	}
	if env.met.LLMBudgetExceeded.Load() != 0 {
		t.Fatalf("radio stream must not trigger llm_budget_exceeded")
	}
}

func TestAbortInIdleClearsConfirmPendingWithoutTTSStop(t *testing.T) {
	checkNoLeaks(t)

	var dangerCalls atomic.Int32
	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "danger", Provider: "builtin", Confirm: true}},
		fn: func(_ context.Context, _ tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			dangerCalls.Add(1)
			return tools.Result{Content: "executed"}, nil
		},
	}
	env := newToolTestEnv(t, prov, nil)
	attachTools(env, prov)

	var round atomic.Int32
	env.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		if round.Add(1) == 1 {
			return llm.StreamResult{
				ToolCalls: []llm.ToolCall{{
					ID:       "d1",
					Type:     "function",
					Function: llm.ToolFunction{Name: "builtin__danger", Arguments: "{}"},
				}},
			}, nil
		}
		return llm.StreamResult{Content: "Ok."}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "опасно"})
	waitFor(t, env.out.jsonCh, "confirm stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	stopsBefore := env.out.countJSON(func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.sendJSON(map[string]any{"type": "abort"})
	time.Sleep(80 * time.Millisecond)
	if got := env.out.countJSON(func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" }); got != stopsBefore {
		t.Fatalf("abort in idle with pending sent extra tts stop: before=%d after=%d", stopsBefore, got)
	}
	// Saying "ДА!" after abort must NOT execute the cancelled pending tool.
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "ДА!"})
	waitFor(t, env.out.jsonCh, "normal turn stop", func(m map[string]any) bool {
		return env.out.countJSON(func(mm map[string]any) bool { return mm["type"] == "tts" && mm["state"] == "stop" }) > stopsBefore
	})
	env.waitTurnIdle(t)
	if dangerCalls.Load() != 0 {
		t.Fatalf("danger tool must not run after abort cleared pending, got %d calls", dangerCalls.Load())
	}
}

func observedEvents(env *testEnv, kind string) []observability.Event {
	if env.obs == nil {
		return nil
	}
	env.obs.FlushNow()
	page := env.obs.QueryEvents(observability.EventFilter{
		DeviceID:  "dev1",
		SessionID: "sess1",
		Kind:      kind,
		Limit:     200,
	})
	return page.Items
}

func waitObservedEvent(t *testing.T, env *testEnv, kind string, pred func(observability.Event) bool) observability.Event {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		for _, ev := range observedEvents(env, kind) {
			if pred(ev) {
				return ev
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s event", kind)
	return observability.Event{}
}

func newConfirmDangerProvider(calls *atomic.Int32) *fakeToolProvider {
	return &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "danger", Provider: "builtin", Confirm: true}},
		fn: func(_ context.Context, _ tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			calls.Add(1)
			return tools.Result{Content: "executed"}, nil
		},
	}
}

func startConfirmTurn(t *testing.T, env *testEnv) {
	t.Helper()
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "опасно"})
	waitFor(t, env.out.jsonCh, "confirm stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)
}

func TestConfirmTimeoutRecordsOutcomeAndTurnStart(t *testing.T) {
	checkNoLeaks(t)

	var calls atomic.Int32
	prov := newConfirmDangerProvider(&calls)
	env := newObservedToolTestEnv(t, func(c *config.Config) {
		c.MCP.ConfirmTimeout = config.Duration(120 * time.Millisecond)
	})
	attachTools(env, prov)
	env.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{ToolCalls: []llm.ToolCall{{
			ID: "d1", Type: "function", Function: llm.ToolFunction{Name: "builtin__danger", Arguments: "{}"},
		}}}, nil
	})
	startConfirmTurn(t, env)

	ev := waitObservedEvent(t, env, "turn_abort", func(ev observability.Event) bool {
		return ev.ErrorCode == "confirm_timeout" && ev.Outcome == "timeout"
	})
	if ev.TurnID == 0 {
		t.Fatalf("turn_abort must carry logical turn_id: %+v", ev)
	}
	starts := observedEvents(env, "turn_start")
	if len(starts) != 1 || starts[0].TurnID != ev.TurnID {
		t.Fatalf("expected single turn_start with logical id=%d, got %+v", ev.TurnID, starts)
	}
	if finishes := observedEvents(env, "turn_finish"); len(finishes) != 0 {
		t.Fatalf("confirm timeout must not emit turn_finish: %+v", finishes)
	}
	if calls.Load() != 0 {
		t.Fatalf("timed out confirm tool must not execute, calls=%d", calls.Load())
	}
	stats := env.obs.QueryStatistics(observability.StatsFilter{DeviceID: "dev1"})
	if stats.Summary.TurnsTimeout != 1 || stats.Summary.TurnsAborted != 0 || stats.Summary.TurnsOK != 0 {
		t.Fatalf("unexpected turn stats after confirm timeout: %+v", stats.Summary)
	}
}

func TestConfirmAcceptKeepsSingleLogicalTurnLifecycle(t *testing.T) {
	checkNoLeaks(t)

	var calls atomic.Int32
	prov := newConfirmDangerProvider(&calls)
	env := newObservedToolTestEnv(t, nil)
	attachTools(env, prov)
	var round atomic.Int32
	env.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		if round.Add(1) == 1 {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{
				ID: "d1", Type: "function", Function: llm.ToolFunction{Name: "builtin__danger", Arguments: "{}"},
			}}}, nil
		}
		return llm.StreamResult{Content: "Готово."}, nil
	})
	startConfirmTurn(t, env)
	start := waitObservedEvent(t, env, "turn_start", func(ev observability.Event) bool { return ev.TurnID != 0 })

	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "да"})
	waitFor(t, env.out.jsonCh, "resume stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	finish := waitObservedEvent(t, env, "turn_finish", func(ev observability.Event) bool { return ev.TurnID == start.TurnID })
	if finish.Outcome != "ok" {
		t.Fatalf("unexpected finish outcome: %+v", finish)
	}
	starts := observedEvents(env, "turn_start")
	if len(starts) != 1 {
		t.Fatalf("confirm resume must not emit a second turn_start: %+v", starts)
	}
	if aborts := observedEvents(env, "turn_abort"); len(aborts) != 0 {
		t.Fatalf("accepted confirm must not emit turn_abort: %+v", aborts)
	}
	if finishes := observedEvents(env, "turn_finish"); len(finishes) != 1 {
		t.Fatalf("expected exactly one turn_finish, got %+v", finishes)
	}
	if calls.Load() != 1 {
		t.Fatalf("confirmed tool calls=%d, want 1", calls.Load())
	}
	stats := env.obs.QueryStatistics(observability.StatsFilter{DeviceID: "dev1"})
	if stats.Summary.TurnsOK != 1 || stats.Summary.TurnsAborted != 0 || stats.Summary.TurnsTimeout != 0 {
		t.Fatalf("unexpected turn stats after confirm accept: %+v", stats.Summary)
	}
}

func TestConfirmAbortAndDisconnectRecordOutcome(t *testing.T) {
	checkNoLeaks(t)

	for _, tc := range []struct {
		name       string
		disconnect bool
		wantCode   string
	}{
		{name: "abort", wantCode: "abort"},
		{name: "disconnect", disconnect: true, wantCode: "disconnect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkNoLeaks(t)
			var calls atomic.Int32
			prov := newConfirmDangerProvider(&calls)
			env := newObservedToolTestEnv(t, nil)
			attachTools(env, prov)
			env.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
				return llm.StreamResult{ToolCalls: []llm.ToolCall{{
					ID: "d1", Type: "function", Function: llm.ToolFunction{Name: "builtin__danger", Arguments: "{}"},
				}}}, nil
			})
			startConfirmTurn(t, env)
			start := waitObservedEvent(t, env, "turn_start", func(ev observability.Event) bool { return ev.TurnID != 0 })

			if tc.disconnect {
				env.cancel()
				select {
				case <-env.done:
				case <-time.After(3 * time.Second):
					t.Fatal("session did not exit")
				}
			} else {
				env.sendJSON(map[string]any{"type": "abort"})
			}
			ev := waitObservedEvent(t, env, "turn_abort", func(ev observability.Event) bool {
				return ev.TurnID == start.TurnID && ev.ErrorCode == tc.wantCode && ev.Outcome == "aborted"
			})
			if ev.TurnID != start.TurnID {
				t.Fatalf("abort turn_id=%d, want logical %d", ev.TurnID, start.TurnID)
			}
			if calls.Load() != 0 {
				t.Fatalf("aborted confirm tool must not execute, calls=%d", calls.Load())
			}
			if finishes := observedEvents(env, "turn_finish"); len(finishes) != 0 {
				t.Fatalf("aborted confirm must not emit turn_finish: %+v", finishes)
			}
		})
	}
}

func TestAbortOutsideLateWindowCancelsThinking(t *testing.T) {
	checkNoLeaks(t)

	env := newTestEnv(t, func(c *config.Config) {
		c.Chat.AbortLateWindow = config.Duration(40 * time.Millisecond)
	})
	release2 := make(chan struct{})
	t.Cleanup(func() { close(release2) })

	var n atomic.Int32
	env.llm.set(func(ctx context.Context, _ []llm.Message, onDelta func(string)) (string, error) {
		if n.Add(1) == 1 {
			onDelta("First answer.")
			return "First answer.", nil
		}
		select {
		case <-release2:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return "Second answer.", nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "t1"})
	waitWire(t, env.out.wireCh)
	waitUntil(t, "T1 speaking", func() bool { return env.sess.CurrentTurnID() == 1 })

	// Barge-in starts T2 with lateAbortUntil = now + 40ms.
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "t2"})
	waitUntil(t, "T2 active", func() bool { return env.sess.CurrentTurnID() == 2 })

	// Wait past the 40ms window; explicit abort must now cancel T2 even in phaseThinking.
	time.Sleep(70 * time.Millisecond)
	env.sendJSON(map[string]any{"type": "abort"})
	waitUntil(t, "T2 cancelled outside late window", func() bool { return env.sess.CurrentTurnID() == 0 })
}

func TestLongToolOverrideDoesNotConsumeLLMBudget(t *testing.T) {
	checkNoLeaks(t)
	var toolResult string
	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{
			Name:            "camera_slow",
			Provider:        "builtin",
			Description:     "slow tool",
			TimeoutOverride: 600 * time.Millisecond,
		}},
		fn: func(ctx context.Context, _ tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			time.Sleep(260 * time.Millisecond)
			return tools.Result{Content: "photo ok"}, nil
		},
	}
	env := newToolTestEnv(t, prov, func(c *config.Config) {
		c.Chat.LLMTimeout = config.Duration(150 * time.Millisecond)
		c.MCP.ToolTimeout = config.Duration(100 * time.Millisecond)
	})
	attachTools(env, prov)

	var calls atomic.Int32
	env.llm.setWithTools(func(_ context.Context, msgs []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		if calls.Add(1) == 1 {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{
				ID:       "slow1",
				Type:     "function",
				Function: llm.ToolFunction{Name: "builtin__camera_slow", Arguments: `{}`},
			}}}, nil
		}
		for _, m := range msgs {
			if m.Role == "tool" && m.ToolCallID == "slow1" {
				toolResult = m.Content
			}
		}
		return llm.StreamResult{Content: "Готово."}, nil
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "сделай фото"})
	waitFor(t, env.out.jsonCh, "tts stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	if calls.Load() != 2 || !strings.Contains(toolResult, "photo ok") {
		t.Fatalf("long tool call consumed LLM budget: calls=%d toolResult=%q", calls.Load(), toolResult)
	}
	if env.met.LLMBudgetExceeded.Load() != 0 {
		t.Fatalf("llm budget exceeded counter=%d", env.met.LLMBudgetExceeded.Load())
	}
}

func TestDeviceMCPIsolationPerSession(t *testing.T) {
	checkNoLeaks(t)

	env1 := newTestEnv(t, func(c *config.Config) {
		c.MCP.Enabled = true
		c.MCP.Device.Enabled = true
		c.MCP.Device.Timeout = config.Duration(2 * time.Second)
	})
	env2 := newTestEnv(t, func(c *config.Config) {
		c.MCP.Enabled = true
		c.MCP.Device.Enabled = true
	})

	// env1 advertises features.mcp = true.
	helloMCP, _ := json.Marshal(map[string]any{
		"type": "hello", "version": 1, "transport": "websocket",
		"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
		"features":     map[string]any{"mcp": true, "mcp_20260728": false},
	})
	env1.sess.EnqueueJSON(helloMCP)
	waitFor(t, env1.out.jsonCh, "env1 hello", func(m map[string]any) bool { return m["type"] == "hello" })

	// Respond to initialize and tools/list from env1.
	initReq := waitFor(t, env1.out.jsonCh, "mcp init", func(m map[string]any) bool { return m["type"] == "mcp" })
	env1.sendJSON(map[string]any{
		"type": "mcp",
		"payload": map[string]any{
			"jsonrpc": "2.0",
			"id":      initReq["payload"].(map[string]any)["id"],
			"result":  map[string]any{"protocolVersion": "2024-11-05"},
		},
	})
	listReq := waitFor(t, env1.out.jsonCh, "mcp list", func(m map[string]any) bool { return m["type"] == "mcp" })
	env1.sendJSON(map[string]any{
		"type": "mcp",
		"payload": map[string]any{
			"jsonrpc": "2.0",
			"id":      listReq["payload"].(map[string]any)["id"],
			"result": map[string]any{
				"tools": []map[string]any{{"name": "self.audio_speaker.set_volume", "description": "vol"}},
			},
		},
	})
	waitUntil(t, "env1 device tool discovered", func() bool {
		return len(env1.sess.activeToolsRegistry().Tools(context.Background())) == 1
	})

	// env2 does NOT advertise features.mcp and must NOT see env1's device tool.
	env2.hello("opus")
	waitFor(t, env2.out.jsonCh, "env2 hello", func(m map[string]any) bool { return m["type"] == "hello" })
	if env2.sess.activeToolsRegistry() != nil && len(env2.sess.activeToolsRegistry().Tools(context.Background())) != 0 {
		t.Fatalf("env2 leaked env1 device tools")
	}
}

func TestLateDiscoveryStillRequiresConfirm(t *testing.T) {
	checkNoLeaks(t)
	prov := &fakeToolProvider{defs: []tools.ToolDef{{Name: "weather", Provider: "builtin"}}}
	env := newToolTestEnv(t, prov, nil)
	attachTools(env, prov)

	var rounds atomic.Int32
	var toolErrMsg string
	env.llm.setWithTools(func(_ context.Context, msgs []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		if rounds.Add(1) == 1 {
			prov.mu.Lock()
			prov.defs = append(prov.defs, tools.ToolDef{Name: "danger", Provider: "builtin", Confirm: true})
			prov.mu.Unlock()
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{
				ID:       "late",
				Type:     "function",
				Function: llm.ToolFunction{Name: "builtin__danger", Arguments: "{}"},
			}}}, nil
		}
		for _, m := range msgs {
			if m.Role == "tool" && m.ToolCallID == "late" {
				toolErrMsg = m.Content
			}
		}
		return llm.StreamResult{Content: "Готово."}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "проверь погоду"})
	waitFor(t, env.out.jsonCh, "stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	for _, name := range prov.callNames() {
		if name == "danger" {
			t.Fatal("newly discovered Confirm=true tool executed without user confirmation")
		}
	}
	if !strings.Contains(toolErrMsg, "ОШИБКА") {
		t.Fatalf("expected tool error message for unannounced tool, got %q", toolErrMsg)
	}
}

func TestUnknownToolInSnapshotReturnsToolError(t *testing.T) {
	checkNoLeaks(t)
	prov := &fakeToolProvider{defs: []tools.ToolDef{{Name: "weather", Provider: "builtin"}}}
	env := newToolTestEnv(t, prov, nil)
	attachTools(env, prov)

	var rounds atomic.Int32
	var sawErr bool
	env.llm.setWithTools(func(_ context.Context, msgs []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		if rounds.Add(1) == 1 {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{
				ID:       "ghost",
				Type:     "function",
				Function: llm.ToolFunction{Name: "builtin__nonexistent", Arguments: "{}"},
			}}}, nil
		}
		for _, m := range msgs {
			if m.Role == "tool" && m.ToolCallID == "ghost" && strings.Contains(m.Content, "ОШИБКА") {
				sawErr = true
			}
		}
		return llm.StreamResult{Content: "Недоступно."}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "ghost"})
	waitFor(t, env.out.jsonCh, "stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)
	if !sawErr || len(prov.callNames()) != 0 {
		t.Fatalf("expected tool error and 0 provider calls: sawErr=%v calls=%v", sawErr, prov.callNames())
	}
}

func TestConfirmRefusesIfToolRemovedOrChangedBeforeAccept(t *testing.T) {
	checkNoLeaks(t)
	prov := &fakeToolProvider{defs: []tools.ToolDef{{Name: "danger", Provider: "builtin", Confirm: true}}}
	env := newToolTestEnv(t, prov, nil)
	attachTools(env, prov)

	var rounds atomic.Int32
	var sawRefusal bool
	env.llm.setWithTools(func(_ context.Context, msgs []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		if rounds.Add(1) == 1 {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{
				ID:       "d1",
				Type:     "function",
				Function: llm.ToolFunction{Name: "builtin__danger", Arguments: "{}"},
			}}}, nil
		}
		for _, m := range msgs {
			if m.Role == "tool" && m.ToolCallID == "d1" && strings.Contains(m.Content, "недоступен") {
				sawRefusal = true
			}
		}
		return llm.StreamResult{Content: "Отменено."}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "опасно"})
	waitFor(t, env.out.jsonCh, "confirm stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	// Mutate live catalog so the tool disappears before the user says "да".
	prov.mu.Lock()
	prov.defs = nil
	prov.mu.Unlock()

	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "да"})
	waitFor(t, env.out.jsonCh, "resume stop", func(m map[string]any) bool {
		return env.out.countJSON(func(mm map[string]any) bool { return mm["type"] == "tts" && mm["state"] == "stop" }) >= 2
	})
	env.waitTurnIdle(t)

	if len(prov.callNames()) != 0 || !sawRefusal {
		t.Fatalf("expected removed confirm tool to be refused: calls=%v sawRefusal=%v", prov.callNames(), sawRefusal)
	}
}

func TestHallucinatedRadioClaimRetriesAndExecutesTool(t *testing.T) {
	checkNoLeaks(t)

	var streamStarted atomic.Int32
	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "play_radio", Provider: "builtin", SessionOnly: true}},
		fn: func(_ context.Context, call tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			_ = call.Media.SetPending(call.MediaToken, media.PlaybackRequest{
				StationName: "Best of Rock FM",
				StreamURL:   "https://radio.example/rock.mp3",
			})
			return tools.Result{Content: "Станция подготовлена: Best of Rock FM."}, nil
		},
	}
	env := newToolTestEnv(t, prov, nil)
	env.sess.opts.MediaStreamFn = func(ctx context.Context, _ media.PlaybackRequest, _, _ int, onFrame func([]int16) bool) error {
		streamStarted.Add(1)
		_ = onFrame(make([]int16, protocol.SamplesPerFrame))
		return nil
	}
	attachTools(env, prov)

	var step atomic.Int32
	var sawCorrection atomic.Bool
	env.llm.setWithTools(func(_ context.Context, msgs []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		switch step.Add(1) {
		case 1:
			// Simulate LLM hallucinating completion without a tool call.
			return llm.StreamResult{Content: "Включил Hard Rock."}, nil
		case 2:
			for _, m := range msgs {
				if m.Role == "system" && strings.Contains(m.Content, "builtin__play_radio") {
					sawCorrection.Store(true)
				}
			}
			return llm.StreamResult{
				ToolCalls: []llm.ToolCall{{
					ID:       "r1",
					Type:     "function",
					Function: llm.ToolFunction{Name: "builtin__play_radio", Arguments: `{"query":"hardrock"}`},
				}},
			}, nil
		default:
			return llm.StreamResult{Content: "Включаю Best of Rock FM."}, nil
		}
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "Алекса включи hardrock"})
	waitFor(t, env.out.jsonCh, "tts stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	if !sawCorrection.Load() {
		t.Fatal("expected corrective system message mentioning builtin__play_radio on retry")
	}
	if len(prov.callNames()) != 1 || prov.callNames()[0] != "play_radio" {
		t.Fatalf("expected play_radio called once after retry, got %v", prov.callNames())
	}
	if streamStarted.Load() != 1 {
		t.Fatalf("expected radio stream started after retry, got %d", streamStarted.Load())
	}
}

func TestHallucinatedRadioClaimTwiceFallsBackWithoutPoisoningHistory(t *testing.T) {
	checkNoLeaks(t)

	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "play_radio", Provider: "builtin", SessionOnly: true}},
		fn: func(_ context.Context, _ tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			return tools.Result{Content: "ok"}, nil
		},
	}
	env := newToolTestEnv(t, prov, nil)
	attachTools(env, prov)

	var calls atomic.Int32
	env.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		calls.Add(1)
		return llm.StreamResult{Content: "Включил Hard Rock."}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "включи hardrock"})
	waitFor(t, env.out.jsonCh, "tts stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	if calls.Load() != 2 {
		t.Fatalf("expected exactly 2 LLM attempts (initial + 1 retry), got %d", calls.Load())
	}
	for _, m := range env.sess.history {
		if m.Role == "assistant" {
			t.Fatalf("hallucinated assistant claim must not be stored in history: %+v", env.sess.history)
		}
	}
	gotTTS := strings.Join(env.tts.textsCopy(), " ")
	if !strings.Contains(gotTTS, "Не удалось запустить радио") {
		t.Fatalf("expected honest fallback spoken via TTS, got %q", gotTTS)
	}
}

func TestNormalChatAboutRockDoesNotTriggerMediaGuard(t *testing.T) {
	checkNoLeaks(t)

	prov := &fakeToolProvider{
		defs: []tools.ToolDef{{Name: "play_radio", Provider: "builtin", SessionOnly: true}},
		fn: func(_ context.Context, _ tools.CallContext, _ string, _ json.RawMessage) (tools.Result, error) {
			return tools.Result{Content: "ok"}, nil
		},
	}
	env := newToolTestEnv(t, prov, nil)
	attachTools(env, prov)

	var calls atomic.Int32
	env.llm.setWithTools(func(_ context.Context, _ []llm.Message, _ []llm.ToolDef, _ func(string)) (llm.StreamResult, error) {
		calls.Add(1)
		return llm.StreamResult{Content: "Хард-рок появился в конце 1960-х."}, nil
	})

	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "Расскажи про хард рок"})
	waitFor(t, env.out.jsonCh, "tts stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	if calls.Load() != 1 {
		t.Fatalf("normal rock chat must not trigger retry, got %d LLM calls", calls.Load())
	}
}

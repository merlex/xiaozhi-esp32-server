package session

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/glyphs"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
)

func waitForJSON(t *testing.T, out *fakeOutput, match func(map[string]any) bool, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out.mu.Lock()
		for _, m := range out.allJSON {
			if match(m) {
				out.mu.Unlock()
				return m
			}
		}
		out.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for matching JSON message")
	return nil
}

func TestEmotionsEnabledAndStripUnconditional(t *testing.T) {
	cfg := config.Default()
	cfg.Chat.Emotions.Enabled = true
	cfg.Chat.CleanTTSText = false // [emotion:...] MUST still be stripped!

	out := newFakeOutput()
	var ttsGot atomic.Value
	var llmMsgs atomic.Value
	syn := &fakeTTS{fn: func(_ context.Context, text string) (tts.Result, error) {
		ttsGot.Store(text)
		return tts.Result{PCM: make([]int16, 960), SampleRate: 16000}, nil
	}}
	ch := &fakeLLM{fn: func(_ context.Context, msgs []llm.Message, onDelta func(string)) (llm.StreamResult, error) {
		llmMsgs.Store(append([]llm.Message(nil), msgs...))
		if onDelta != nil {
			onDelta("[emotion:happy] Привет друг!")
		}
		return llm.StreamResult{Content: "[emotion:happy] Привет друг!"}, nil
	}}
	reg := sessionreg.New()
	hist := dialog.NewStore(t.TempDir())
	s := New(Options{
		SessionID: "s-em",
		DeviceID:  "AA:BB:CC:DD:EE:01",
		Cfg:       cfg,
		Output:    out,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
		LLM:       ch,
		TTS:       syn,
		History:   hist,
		Registry:  reg,
		Metrics:   metrics.New(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()

	// SendControlJSON before hello must return error safely without race.
	if err := s.SendControlJSON(context.Background(), protocol.LLMMessage{Type: "llm", Emotion: "happy"}); err == nil {
		t.Fatal("expected error calling SendControlJSON before hello")
	}

	s.EnqueueJSON([]byte(`{"type":"hello","version":1,"audio_params":{"format":"opus"}}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)

	// SendControlJSON after hello succeeds.
	if err := s.SendControlJSON(context.Background(), protocol.AlertMessage{Type: "alert", Status: "ok", Message: "hi", Emotion: "happy"}); err != nil {
		t.Fatalf("SendControlJSON after hello failed: %v", err)
	}

	s.EnqueueJSON([]byte(`{"type":"listen","state":"detect","text":"привет"}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "llm" && m["emotion"] == "thinking" }, 2*time.Second)
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "llm" && m["emotion"] == "happy" }, 2*time.Second)
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" }, 3*time.Second)

	gotTTS, _ := ttsGot.Load().(string)
	if strings.Contains(strings.ToLower(gotTTS), "[emotion") {
		t.Fatalf("emotion tag leaked to TTS when clean_tts_text=false: %q", gotTTS)
	}
	gotMsgs, _ := llmMsgs.Load().([]llm.Message)
	if len(gotMsgs) == 0 || !strings.Contains(gotMsgs[0].Content, "[emotion:happy]") {
		t.Fatalf("missing emotion instruction in system prompt: %+v", gotMsgs)
	}
	cancel()
	<-done
	for _, m := range hist.Load("AA:BB:CC:DD:EE:01") {
		if m.Role == "assistant" && strings.Contains(strings.ToLower(m.Content), "[emotion") {
			t.Fatalf("emotion tag leaked to history: %q", m.Content)
		}
	}
}

func TestWakeWordReplyAndIgnoreModes(t *testing.T) {
	cfg := config.Default()
	cfg.Chat.WakeWord = config.WakeWordConfig{
		Mode:      "reply",
		Phrases:   []string{"привет джарвис"},
		ReplyText: "Слушаю!",
		Emotion:   "winking",
	}

	out := newFakeOutput()
	var llmCalls atomic.Int32
	ch := &fakeLLM{fn: func(_ context.Context, _ []llm.Message, _ func(string)) (llm.StreamResult, error) {
		llmCalls.Add(1)
		return llm.StreamResult{Content: "from llm"}, nil
	}}
	var ttsGot atomic.Value
	syn := &fakeTTS{fn: func(_ context.Context, text string) (tts.Result, error) {
		ttsGot.Store(text)
		return tts.Result{PCM: make([]int16, 960), SampleRate: 16000}, nil
	}}
	hist := dialog.NewStore(t.TempDir())
	obs := observability.New(config.ObservabilityConfig{Enabled: true, Dir: t.TempDir()})
	defer obs.Close(context.Background())

	s := New(Options{
		SessionID: "s-wake",
		DeviceID:  "AA:BB:CC:DD:EE:02",
		Cfg:       cfg,
		Output:    out,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
		LLM:       ch,
		TTS:       syn,
		History:   hist,
		Metrics:   metrics.New(),
		Obs:       obs,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()

	s.EnqueueJSON([]byte(`{"type":"hello","version":1,"audio_params":{"format":"opus"}}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)

	// Matching wake phrase -> TTS reply without LLM or history.
	s.EnqueueJSON([]byte(`{"type":"listen","state":"detect","text":"Привет джарвис"}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "llm" && m["emotion"] == "winking" }, 2*time.Second)
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" }, 3*time.Second)
	if llmCalls.Load() != 0 {
		t.Fatalf("LLM must not be called on wake word reply, calls=%d", llmCalls.Load())
	}
	if got, _ := ttsGot.Load().(string); got != "Слушаю!" {
		t.Fatalf("unexpected wake reply TTS text: %q", got)
	}
	cancel()
	<-done
	if msgs := hist.Load("AA:BB:CC:DD:EE:02"); len(msgs) != 0 {
		t.Fatalf("wake word reply must not enter history, got %+v", msgs)
	}
}

func TestAbortWakeWordDetectedBypassesLateWindow(t *testing.T) {
	cfg := config.Default()
	cfg.Chat.AbortLateWindow = config.Duration(5 * time.Second)
	out := newFakeOutput()
	block := make(chan struct{})
	ch := &fakeLLM{fn: func(ctx context.Context, _ []llm.Message, _ func(string)) (llm.StreamResult, error) {
		select {
		case <-ctx.Done():
			return llm.StreamResult{}, ctx.Err()
		case <-block:
			return llm.StreamResult{Content: "late"}, nil
		}
	}}
	syn := &fakeTTS{fn: func(_ context.Context, _ string) (tts.Result, error) {
		return tts.Result{PCM: make([]int16, 960), SampleRate: 16000}, nil
	}}
	s := New(Options{
		SessionID: "s-abort",
		DeviceID:  "AA:BB:CC:DD:EE:03",
		Cfg:       cfg,
		Output:    out,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
		LLM:       ch,
		TTS:       syn,
		Metrics:   metrics.New(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()

	s.EnqueueJSON([]byte(`{"type":"hello","version":1,"audio_params":{"format":"opus"}}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)

	// Start a turn, simulate barge-in late window, then send abort with wake_word_detected.
	s.EnqueueJSON([]byte(`{"type":"listen","state":"detect","text":"вопрос 1"}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "start" }, 2*time.Second)
	s.EnqueueJSON([]byte(`{"type":"listen","state":"detect","text":"вопрос 2"}`))
	time.Sleep(50 * time.Millisecond)

	s.EnqueueJSON([]byte(`{"type":"abort","reason":"wake_word_detected"}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" }, 2*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && s.currentTurnID.Load() != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if s.currentTurnID.Load() != 0 {
		t.Fatal("wake_word_detected abort must cancel active turn inside late window")
	}
	close(block)
	cancel()
	<-done
}

func TestHelloGlyphPushRegistryClear(t *testing.T) {
	cfg := config.Default()
	out := newFakeOutput()
	devs := device.NewRegistry("")
	s := New(Options{
		SessionID: "s-gp",
		DeviceID:  "AA:BB:CC:DD:EE:04",
		Cfg:       cfg,
		Output:    out,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
		Devices:   devs,
		Metrics:   metrics.New(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()

	s.EnqueueJSON([]byte(`{"type":"hello","version":1,"features":{"glyph_push":true},"text_font":{"bundle":"noto-v1","charset":"common","size":20,"bpp":4},"audio_params":{"format":"opus"}}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)
	cancel()
	<-done

	info, ok := devs.Get("aa_bb_cc_dd_ee_04")
	if !ok || info.Capabilities == nil || !info.Capabilities.GlyphPush || info.TextFont == nil || info.TextFont.Bundle != "noto-v1" {
		b, _ := json.Marshal(info)
		t.Fatalf("expected glyph_push/text_font in registry, got %s", b)
	}

	// Simulate OTA rollback sending features.glyph_push: false -> clears TextFont.
	out2 := newFakeOutput()
	s2 := New(Options{
		SessionID: "s-gp2",
		DeviceID:  "AA:BB:CC:DD:EE:04",
		Cfg:       cfg,
		Output:    out2,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
		Devices:   devs,
		Metrics:   metrics.New(),
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan struct{})
	go func() { defer close(done2); s2.Run(ctx2) }()
	s2.EnqueueJSON([]byte(`{"type":"hello","version":1,"features":{"glyph_push":false},"audio_params":{"format":"opus"}}`))
	waitForJSON(t, out2, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)
	cancel2()
	<-done2

	info2, _ := devs.Get("AA:BB:CC:DD:EE:04")
	if info2.Capabilities.GlyphPush || info2.TextFont != nil {
		t.Fatalf("expected TextFont cleared on glyph_push:false, got %+v", info2)
	}
}

func TestWakeWordIgnoreMode(t *testing.T) {
	cfg := config.Default()
	cfg.Chat.WakeWord = config.WakeWordConfig{
		Mode:    "ignore",
		Emotion: "thinking",
	}
	out := newFakeOutput()
	var llmCalls atomic.Int32
	ch := &fakeLLM{fn: func(_ context.Context, _ []llm.Message, _ func(string)) (llm.StreamResult, error) {
		llmCalls.Add(1)
		return llm.StreamResult{Content: "nope"}, nil
	}}
	obs := observability.New(config.ObservabilityConfig{Enabled: true, Dir: t.TempDir()})
	defer obs.Close(context.Background())

	s := New(Options{
		SessionID: "s-ignore",
		DeviceID:  "AA:BB:CC:DD:EE:05",
		Cfg:       cfg,
		Output:    out,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
		LLM:       ch,
		Obs:       obs,
		Metrics:   metrics.New(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()

	s.EnqueueJSON([]byte(`{"type":"hello","version":1,"audio_params":{"format":"opus"}}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)

	s.EnqueueJSON([]byte(`{"type":"listen","state":"detect","text":"hey"}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "llm" && m["emotion"] == "thinking" }, 2*time.Second)
	time.Sleep(50 * time.Millisecond)
	if llmCalls.Load() != 0 {
		t.Fatalf("ignore mode must not call LLM, calls=%d", llmCalls.Load())
	}
	cancel()
	<-done
	obs.FlushNow()
	page := obs.QueryEvents(observability.EventFilter{Kind: "wake_word", Limit: 10})
	if len(page.Items) == 0 {
		t.Fatalf("expected wake_word event in observability, got %+v", page)
	}
}

func TestEmotionsOnlyUnknownAndPreserve(t *testing.T) {
	cfg := config.Default()
	cfg.Chat.Emotions.Enabled = true
	out := newFakeOutput()
	syn := &fakeTTS{fn: func(_ context.Context, _ string) (tts.Result, error) {
		return tts.Result{PCM: make([]int16, 960), SampleRate: 16000}, nil
	}}
	ch := &fakeLLM{fn: func(_ context.Context, _ []llm.Message, onDelta func(string)) (llm.StreamResult, error) {
		if onDelta != nil {
			onDelta("[emotion:happy]. ")
			onDelta("Первое предложение. ")
			onDelta("[emotion:mystery] Второе предложение.")
		}
		return llm.StreamResult{Content: "[emotion:happy]. Первое предложение. [emotion:mystery] Второе предложение."}, nil
	}}
	s := New(Options{
		SessionID: "s-em-edge",
		DeviceID:  "AA:BB:CC:DD:EE:06",
		Cfg:       cfg,
		Output:    out,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
		LLM:       ch,
		TTS:       syn,
		Metrics:   metrics.New(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()

	s.EnqueueJSON([]byte(`{"type":"hello","version":1,"audio_params":{"format":"opus"}}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)
	s.EnqueueJSON([]byte(`{"type":"listen","state":"detect","text":"тест"}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" }, 3*time.Second)

	var emotions []string
	out.mu.Lock()
	for _, m := range out.allJSON {
		if m["type"] == "llm" {
			if e, ok := m["emotion"].(string); ok {
				emotions = append(emotions, e)
			}
		}
	}
	out.mu.Unlock()
	// Expect: thinking -> happy -> neutral (unknown tag fallback), no duplicate happy.
	want := []string{"thinking", "happy", "neutral"}
	if len(emotions) != len(want) {
		t.Fatalf("emotions=%v, want %v", emotions, want)
	}
	for i := range want {
		if emotions[i] != want[i] {
			t.Fatalf("emotions=%v, want %v", emotions, want)
		}
	}
	cancel()
	<-done
}

func writeTestGlyphProvider(t *testing.T) *glyphs.Provider {
	t.Helper()
	dir := t.TempDir()
	// Build minimal valid CBIN v1 with glyph_id 1 for codepoint U+20BB7 (𠮷), 4bpp 2x2 (2 bytes bitmap).
	var buf []byte
	buf = append(buf, make([]byte, 28)...)
	dscOff := uint32(len(buf))
	binary.LittleEndian.PutUint32(buf[24:28], dscOff)
	buf = append(buf, make([]byte, 24)...)
	bitmapOff := uint32(len(buf)) - dscOff
	buf = append(buf, 0x12, 0x34) // glyph_id 1 bitmap at index 0
	glyphDscOff := uint32(len(buf)) - dscOff
	buf = append(buf, make([]byte, 16)...) // glyph_id 0 reserved
	gd := make([]byte, 16)
	binary.LittleEndian.PutUint32(gd[0:4], 0)
	binary.LittleEndian.PutUint32(gd[4:8], 16)
	binary.LittleEndian.PutUint16(gd[8:10], 2)
	binary.LittleEndian.PutUint16(gd[10:12], 2)
	buf = append(buf, gd...)
	cmapOff := uint32(len(buf)) - dscOff
	cm := make([]byte, 20)
	binary.LittleEndian.PutUint32(cm[0:4], 0x20BB7)
	binary.LittleEndian.PutUint16(cm[4:6], 1)
	binary.LittleEndian.PutUint16(cm[6:8], 1)
	cm[18] = 2 // CMAP_FORMAT0_TINY
	buf = append(buf, cm...)
	binary.LittleEndian.PutUint32(buf[dscOff:dscOff+4], bitmapOff)
	binary.LittleEndian.PutUint32(buf[dscOff+4:dscOff+8], glyphDscOff)
	binary.LittleEndian.PutUint32(buf[dscOff+8:dscOff+12], cmapOff)
	binary.LittleEndian.PutUint16(buf[dscOff+18:dscOff+20], uint16(1)|uint16(4<<9))

	if err := os.WriteFile(filepath.Join(dir, "s.bin"), buf, 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"bundle_id": "noto-v1",
		"charsets":  map[string]any{"common": map[string]any{"codepoints": []uint32{0x0041}}},
		"profiles":  []map[string]any{{"size": 20, "bpp": 4}},
		"shards": []map[string]any{
			{"id": "s1", "ranges": [][2]uint32{{0x20BB7, 0x20BB7}}, "profiles": map[string]string{"20_4": "s.bin"}},
		},
	}
	mb, _ := json.Marshal(manifest)
	mp := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(mp, mb, 0o644); err != nil {
		t.Fatal(err)
	}
	return glyphs.NewProvider([]string{mp}, 64, 65536, nil)
}

func TestGlyphPushAttachedToSTTAndTTS(t *testing.T) {
	cfg := config.Default()
	gp := writeTestGlyphProvider(t)
	syn := &fakeTTS{fn: func(_ context.Context, _ string) (tts.Result, error) {
		return tts.Result{PCM: make([]int16, 960), SampleRate: 16000}, nil
	}}
	ch := &fakeLLM{fn: func(_ context.Context, _ []llm.Message, onDelta func(string)) (llm.StreamResult, error) {
		if onDelta != nil {
			onDelta("Ответ \U00020BB7.")
		}
		return llm.StreamResult{Content: "Ответ \U00020BB7."}, nil
	}}

	// Enabled + matching profile -> glyph_push attached to both stt and tts.sentence_start.
	out := newFakeOutput()
	s := New(Options{
		SessionID: "s-gp-on",
		DeviceID:  "AA:BB:CC:DD:EE:07",
		Cfg:       cfg,
		Output:    out,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
		LLM:       ch,
		TTS:       syn,
		Glyphs:    gp,
		Metrics:   metrics.New(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()

	s.EnqueueJSON([]byte(`{"type":"hello","version":1,"features":{"glyph_push":true},"text_font":{"bundle":"noto-v1","charset":"common","size":20,"bpp":4},"audio_params":{"format":"opus"}}`))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)
	s.EnqueueJSON([]byte("{\"type\":\"listen\",\"state\":\"detect\",\"text\":\"Запрос \U00020BB7\"}"))
	waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" }, 3*time.Second)

	sttMsg := waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "stt" }, time.Second)
	if sttMsg["glyph_push"] == nil {
		t.Fatalf("expected glyph_push on stt, got %+v", sttMsg)
	}
	ttsMsg := waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "sentence_start" }, time.Second)
	if ttsMsg["glyph_push"] == nil {
		t.Fatalf("expected glyph_push on tts.sentence_start, got %+v", ttsMsg)
	}
	cancel()
	<-done

	// Disabled or mismatched bundle -> glyph_push omitted.
	out2 := newFakeOutput()
	s2 := New(Options{
		SessionID: "s-gp-off",
		DeviceID:  "AA:BB:CC:DD:EE:08",
		Cfg:       cfg,
		Output:    out2,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
		LLM:       ch,
		TTS:       syn,
		Glyphs:    gp,
		Metrics:   metrics.New(),
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan struct{})
	go func() { defer close(done2); s2.Run(ctx2) }()

	s2.EnqueueJSON([]byte(`{"type":"hello","version":1,"features":{"glyph_push":false},"text_font":{"bundle":"noto-v1","charset":"common","size":20,"bpp":4},"audio_params":{"format":"opus"}}`))
	waitForJSON(t, out2, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)
	s2.EnqueueJSON([]byte("{\"type\":\"listen\",\"state\":\"detect\",\"text\":\"Запрос \U00020BB7\"}"))
	waitForJSON(t, out2, func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" }, 3*time.Second)

	stt2 := waitForJSON(t, out2, func(m map[string]any) bool { return m["type"] == "stt" }, time.Second)
	if stt2["glyph_push"] != nil {
		t.Fatalf("expected no glyph_push when disabled, got %+v", stt2)
	}
	cancel2()
	<-done2
}

func TestAbortIdleWithConfirmPending(t *testing.T) {
	for _, tc := range []struct {
		name       string
		abortJSON  string
		wantReason string
	}{
		{"plain_abort", `{"type":"abort"}`, "abort"},
		{"wake_word_abort", `{"type":"abort","reason":"wake_word_detected"}`, "wake_word_detected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			out := newFakeOutput()
			obs := observability.New(config.ObservabilityConfig{Enabled: true, Dir: t.TempDir()})
			defer obs.Close(context.Background())

			s := New(Options{
				SessionID: "s-idle-" + tc.name,
				DeviceID:  "AA:BB:CC:DD:EE:11",
				Cfg:       cfg,
				Output:    out,
				Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus"}},
				Obs:       obs,
				Metrics:   metrics.New(),
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); s.Run(ctx) }()

			s.EnqueueJSON([]byte(`{"type":"hello","version":1,"audio_params":{"format":"opus"}}`))
			waitForJSON(t, out, func(m map[string]any) bool { return m["type"] == "hello" }, 2*time.Second)
			cancel()
			<-done

			// Exercise handleAbort directly after loop exit (single-threaded, race-free).
			s.confirmPending = &pendingConfirm{logicalTurnID: 42, turnStartedAt: time.Now(), toolName: "test_tool"}
			s.turnReported = false
			out.reset()
			s.handleAbort(func() string {
				var m protocol.AbortMessage
				_ = json.Unmarshal([]byte(tc.abortJSON), &m)
				return m.Reason
			}())
			if s.confirmPending != nil {
				t.Fatal("confirmPending must be cleared by idle abort")
			}
			if out.countJSON(func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" }) != 0 {
				t.Fatal("idle abort must not emit tts stop")
			}
			obs.FlushNow()
			page := obs.QueryEvents(observability.EventFilter{Kind: "turn_abort", Limit: 5})
			if len(page.Items) == 0 || page.Items[0].ErrorCode != tc.wantReason {
				t.Fatalf("expected turn_abort reason=%q, got %+v", tc.wantReason, page.Items)
			}
		})
	}
}

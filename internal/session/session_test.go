package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/merlex/xiaozhi-esp32-server/internal/asr"
	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/device"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// --- fakes ---

type fakeOutput struct {
	mu      sync.Mutex
	jsonCh  chan map[string]any
	wireCh  chan []byte
	wireTS  chan uint32
	allJSON []map[string]any
	closed  atomic.Bool
}

func newFakeOutput() *fakeOutput {
	return &fakeOutput{jsonCh: make(chan map[string]any, 512), wireCh: make(chan []byte, 2048), wireTS: make(chan uint32, 2048)}
}

func (o *fakeOutput) SendJSON(_ context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	o.mu.Lock()
	o.allJSON = append(o.allJSON, m)
	o.mu.Unlock()
	select {
	case o.jsonCh <- m:
	default:
	}
	return nil
}

func (o *fakeOutput) SendWire(_ context.Context, data []byte, ts uint32) error {
	cp := append([]byte(nil), data...)
	o.wireCh <- cp
	select {
	case o.wireTS <- ts:
	default:
	}
	return nil
}

func (o *fakeOutput) Close() error {
	o.closed.Store(true)
	return nil
}

func (o *fakeOutput) Transport() string { return "websocket" }

func (o *fakeOutput) reset() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.allJSON = nil
	for {
		select {
		case <-o.jsonCh:
		default:
			goto drainedJSON
		}
	}
drainedJSON:
	for {
		select {
		case <-o.wireCh:
		default:
			goto drainedWire
		}
	}
drainedWire:
	for {
		select {
		case <-o.wireTS:
		default:
			return
		}
	}
}

func (o *fakeOutput) countJSON(pred func(map[string]any) bool) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, m := range o.allJSON {
		if pred(m) {
			n++
		}
	}
	return n
}

func (o *fakeOutput) snapshotJSON() []map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]map[string]any, len(o.allJSON))
	copy(out, o.allJSON)
	return out
}

func waitFor(t *testing.T, ch <-chan map[string]any, what string, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case m := <-ch:
			if pred(m) {
				return m
			}
		case <-deadline:
			t.Fatalf("timeout waiting for %s", what)
		}
	}
}

func waitWire(t *testing.T, ch <-chan []byte) []byte {
	t.Helper()
	select {
	case b := <-ch:
		return b
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for wire frame")
		return nil
	}
}

type fakeASR struct {
	mu    sync.Mutex
	calls int
	fn    func(pcm []int16) (string, error)
}

func (f *fakeASR) Transcribe(_ context.Context, pcm []int16, _ int) (string, error) {
	f.mu.Lock()
	f.calls++
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(pcm)
	}
	return "hello", nil
}

func (f *fakeASR) set(fn func(pcm []int16) (string, error)) {
	f.mu.Lock()
	f.fn = fn
	f.mu.Unlock()
}

func (f *fakeASR) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeLLM struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (llm.StreamResult, error)
	fnT   func(ctx context.Context, msgs []llm.Message, tools []llm.ToolDef, onDelta func(string)) (llm.StreamResult, error)
	last  []llm.Message
}

func (f *fakeLLM) Stream(ctx context.Context, msgs []llm.Message, tools []llm.ToolDef, onDelta func(string)) (llm.StreamResult, error) {
	f.mu.Lock()
	f.calls++
	fn := f.fn
	fnT := f.fnT
	f.last = append([]llm.Message(nil), msgs...)
	f.mu.Unlock()
	if fnT != nil {
		return fnT(ctx, msgs, tools, onDelta)
	}
	if fn != nil {
		return fn(ctx, msgs, onDelta)
	}
	if onDelta != nil {
		onDelta("Hello there. ")
		onDelta("How are you?")
	}
	return llm.StreamResult{Content: "Hello there. How are you?"}, nil
}

func (f *fakeLLM) set(fn func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error)) {
	f.mu.Lock()
	f.fnT = nil
	if fn == nil {
		f.fn = nil
	} else {
		f.fn = func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (llm.StreamResult, error) {
			s, err := fn(ctx, msgs, onDelta)
			return llm.StreamResult{Content: s}, err
		}
	}
	f.mu.Unlock()
}

func (f *fakeLLM) setWithTools(fn func(ctx context.Context, msgs []llm.Message, tools []llm.ToolDef, onDelta func(string)) (llm.StreamResult, error)) {
	f.mu.Lock()
	f.fn = nil
	f.fnT = fn
	f.mu.Unlock()
}

func (f *fakeLLM) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeLLM) lastMessages() []llm.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llm.Message(nil), f.last...)
}

type fakeTTS struct {
	mu    sync.Mutex
	calls int
	texts []string
	fn    func(ctx context.Context, text string) (tts.Result, error)
}

func (f *fakeTTS) Synthesize(ctx context.Context, text string) (tts.Result, error) {
	f.mu.Lock()
	f.calls++
	f.texts = append(f.texts, text)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, text)
	}
	// 24 kHz, 120 ms = 2880 samples (after resample to 16 kHz -> 1920 = 2 frames).
	pcm := make([]int16, 2880)
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/24000))
	}
	return tts.Result{PCM: pcm, SampleRate: 24000}, nil
}

func (f *fakeTTS) set(fn func(ctx context.Context, text string) (tts.Result, error)) {
	f.mu.Lock()
	f.fn = fn
	f.mu.Unlock()
}

func (f *fakeTTS) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeTTS) textsCopy() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.texts))
	copy(out, f.texts)
	return out
}

type testEnv struct {
	sess   *Session
	out    *fakeOutput
	cancel context.CancelFunc
	done   chan struct{}
	asr    *fakeASR
	llm    *fakeLLM
	tts    *fakeTTS
	reg    *sessionreg.Registry
	met    *metrics.Metrics
	obs    *observability.Collector
}

func newTestEnv(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	return newTestEnvInternal(t, mutate, false)
}

func newObservedTestEnv(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	return newTestEnvInternal(t, mutate, true)
}

func newTestEnvInternal(t *testing.T, mutate func(*config.Config), withObs bool) *testEnv {
	t.Helper()
	cfg := config.Default()
	cfg.Chat.SystemPrompt = "sys prompt"
	cfg.Chat.IdleTimeout = 0
	cfg.Chat.HistoryDir = t.TempDir()
	if mutate != nil {
		mutate(cfg)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	out := newFakeOutput()
	fa := &fakeASR{}
	fl := &fakeLLM{}
	ft := &fakeTTS{}
	reg := sessionreg.New()
	met := metrics.New()
	var obs *observability.Collector
	if withObs {
		obs = observability.New(config.ObservabilityConfig{
			Enabled:       true,
			Dir:           t.TempDir(),
			RetentionDays: 7,
			MaxBytes:      10 * 1024 * 1024,
			FlushInterval: config.Duration(100 * time.Millisecond),
			QueueSize:     128,
		})
	}
	sess := New(Options{
		SessionID: "sess1",
		DeviceID:  "dev1",
		Cfg:       cfg,
		Output:    out,
		Hello:     TransportHello{Transport: "websocket", AllowedFormats: []string{"opus", "pcm"}},
		ASR:       fa,
		LLM:       fl,
		TTS:       ft,
		Registry:  reg,
		Metrics:   met,
		Obs:       obs,
		Logger:    logger,
	})
	reg.Add("sess1", "dev1", "websocket")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sess.Run(ctx)
		close(done)
	}()
	env := &testEnv{sess: sess, out: out, cancel: cancel, done: done, asr: fa, llm: fl, tts: ft, reg: reg, met: met, obs: obs}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("session Run did not exit")
		}
		if obs != nil {
			obs.FlushNow()
			obs.Close(context.Background())
		}
	})
	return env
}

func (e *testEnv) sendJSON(v any) {
	b, _ := json.Marshal(v)
	e.sess.EnqueueJSON(b)
}

func (e *testEnv) hello(format string) {
	e.sendJSON(map[string]any{
		"type": "hello", "version": 1, "transport": "websocket",
		"audio_params": map[string]any{"format": format, "sample_rate": 16000, "channels": 1, "frame_duration": 60},
		"features":     map[string]any{"aec": false},
	})
}

func (e *testEnv) waitTurnIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if e.sess.CurrentTurnID() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("turn did not finish, currentTurnID=%d", e.sess.CurrentTurnID())
}

func waitUntil(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func speechFrames(t *testing.T, n int) [][]byte {
	t.Helper()
	enc, err := audio.NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, 960)
	for i := range pcm {
		pcm[i] = int16(12000 * math.Sin(2*math.Pi*440*float64(i)/16000))
	}
	var out [][]byte
	for i := 0; i < n; i++ {
		b, err := enc.Encode(pcm)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func silenceFrames(t *testing.T, n int) [][]byte {
	t.Helper()
	enc, err := audio.NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	zero := make([]int16, 960)
	var out [][]byte
	for i := 0; i < n; i++ {
		b, err := enc.Encode(zero)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func (e *testEnv) sendSpeechUtterance(t *testing.T) {
	t.Helper()
	for _, f := range speechFrames(t, 5) {
		e.sess.EnqueueAudio(f)
	}
	for _, f := range silenceFrames(t, 8) {
		e.sess.EnqueueAudio(f)
	}
}

// --- tests ---

func TestWSHelloReplyAndPreHelloIgnored(t *testing.T) {
	env := newTestEnv(t, nil)
	env.sendJSON(map[string]any{"type": "ping"})
	env.hello("opus")
	reply := waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool {
		return m["type"] == "hello"
	})
	if reply["version"].(float64) != 1 || reply["transport"] != "websocket" || reply["session_id"] != "sess1" {
		t.Fatalf("unexpected hello reply: %#v", reply)
	}
	ap := reply["audio_params"].(map[string]any)
	if ap["format"] != "opus" || ap["sample_rate"].(float64) != 16000 || ap["channels"].(float64) != 1 || ap["frame_duration"].(float64) != 60 {
		t.Fatalf("unexpected audio_params: %#v", ap)
	}
	if n := env.out.countJSON(func(m map[string]any) bool { return m["type"] == "pong" }); n != 0 {
		t.Fatalf("ping before hello must be ignored, got %d pongs", n)
	}
}

func TestUnsupportedFormatRejected(t *testing.T) {
	env := newTestEnv(t, nil)
	env.hello("mp3")
	waitFor(t, env.out.jsonCh, "error message", func(m map[string]any) bool { return m["type"] == "error" })
	select {
	case <-env.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session must close after unsupported format")
	}
	if !env.out.closed.Load() {
		t.Fatal("output must be closed")
	}
}

func TestPipelineOpusHappyPath(t *testing.T) {
	env := newTestEnv(t, nil)
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendSpeechUtterance(t)

	stt := waitFor(t, env.out.jsonCh, "stt", func(m map[string]any) bool { return m["type"] == "stt" })
	if stt["text"] != "hello" || stt["session_id"] != "sess1" {
		t.Fatalf("unexpected stt: %#v", stt)
	}
	stop := waitFor(t, env.out.jsonCh, "tts stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	if stop["session_id"] != "sess1" {
		t.Fatalf("bad stop: %#v", stop)
	}
	if n := env.out.countJSON(func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "sentence_start" }); n != 2 {
		t.Fatalf("sentence_start count = %d, want 2", n)
	}
	// Firmware requires tts "start" after stt and before the first sentence/audio.
	if n := env.out.countJSON(func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "start" && m["session_id"] == "sess1"
	}); n != 1 {
		t.Fatalf("tts start count = %d, want 1", n)
	}
	outMsgs := env.out.snapshotJSON()
	sttIdx, startIdx, firstSentenceIdx := -1, -1, -1
	for i, m := range outMsgs {
		if m["type"] == "stt" && sttIdx == -1 {
			sttIdx = i
		}
		if m["type"] == "tts" && m["state"] == "start" && startIdx == -1 {
			startIdx = i
		}
		if m["type"] == "tts" && m["state"] == "sentence_start" && firstSentenceIdx == -1 {
			firstSentenceIdx = i
		}
	}
	if sttIdx == -1 || startIdx == -1 || firstSentenceIdx == -1 || !(sttIdx < startIdx && startIdx < firstSentenceIdx) {
		t.Fatalf("expected order stt < tts start < sentence_start, got indexes stt=%d start=%d sentence=%d", sttIdx, startIdx, firstSentenceIdx)
	}
	if env.asr.callCount() != 1 || env.llm.callCount() != 1 || env.tts.callCount() != 2 {
		t.Fatalf("calls asr=%d llm=%d tts=%d", env.asr.callCount(), env.llm.callCount(), env.tts.callCount())
	}
	// Check LLM messages: system + user.
	msgs := env.llm.lastMessages()
	if len(msgs) != 2 || msgs[0].Role != "system" || msgs[0].Content != "sys prompt" || msgs[1].Role != "user" || msgs[1].Content != "hello" {
		t.Fatalf("unexpected llm messages: %#v", msgs)
	}
	// Wire frames must be decodable Opus 60 ms @16 kHz.
	dec, err := audio.NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	gotFrames := 0
	for gotFrames < 4 {
		f := waitWire(t, env.out.wireCh)
		pcm, err := dec.Decode(f)
		if err != nil {
			t.Fatalf("wire frame is not valid opus: %v", err)
		}
		if len(pcm) != 960 {
			t.Fatalf("decoded frame samples = %d, want 960", len(pcm))
		}
		gotFrames++
	}
	env.waitTurnIdle(t)
	if env.met.ActiveSessions.Load() != 1 {
		t.Fatalf("active sessions metric = %d", env.met.ActiveSessions.Load())
	}
}

func TestPCMPath(t *testing.T) {
	env := newTestEnv(t, nil)
	env.hello("pcm")
	reply := waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	if reply["audio_params"].(map[string]any)["format"] != "pcm" {
		t.Fatalf("hello must echo pcm: %#v", reply)
	}
	// Oversized frame (32002 bytes) must be dropped silently; odd-length frame trimmed.
	env.sess.EnqueueAudio(make([]byte, 32002))
	one := make([]byte, 1919)
	env.sess.EnqueueAudio(one)
	// Speech: 5 frames of 960 samples sine + 8 frames of silence.
	for i := 0; i < 5; i++ {
		pcm := make([]int16, 960)
		for j := range pcm {
			pcm[j] = int16(12000 * math.Sin(2*math.Pi*440*float64(j)/16000))
		}
		env.sess.EnqueueAudio(audio.Int16ToBytes(pcm))
	}
	for i := 0; i < 8; i++ {
		env.sess.EnqueueAudio(make([]byte, 1920))
	}
	waitFor(t, env.out.jsonCh, "stt", func(m map[string]any) bool { return m["type"] == "stt" })
	waitFor(t, env.out.jsonCh, "tts stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	frame := waitWire(t, env.out.wireCh)
	if len(frame) != 1920 {
		t.Fatalf("pcm wire frame len = %d, want 1920", len(frame))
	}
	env.waitTurnIdle(t)
}

func TestAbortRulesAndASRBargeIn(t *testing.T) {
	env := newTestEnv(t, nil)
	release1 := make(chan struct{})
	release2 := make(chan struct{})
	release3 := make(chan struct{})
	var started int32
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		n := atomic.AddInt32(&started, 1)
		switch n {
		case 1:
			onDelta("First answer.")
			<-release1
			return "First answer.", nil
		case 2:
			<-release2
			onDelta("Second answer.")
			return "Second answer.", nil
		case 3:
			onDelta("Third answer.")
			<-ctx.Done()
			// Late delta after cancellation must be ignored.
			onDelta("Late text.")
			return "", ctx.Err()
		default:
			onDelta("Fourth answer.")
			return "Fourth answer.", nil
		}
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })

	// T1: starts and reaches speaking (audio started).
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "first question"})
	waitFor(t, env.out.jsonCh, "T1 sentence_start", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start" && m["text"] == "First answer."
	})
	waitWire(t, env.out.wireCh)
	waitUntil(t, "T1 speaking", func() bool { return env.sess.CurrentTurnID() == 1 })

	// ASR-barge-in: new recognized utterance cancels T1 and starts T2 (thinking, no audio yet).
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "second question"})
	waitUntil(t, "T2 active", func() bool { return env.sess.CurrentTurnID() == 2 })
	// Wait a bit to let T1 frames drain.
	time.Sleep(80 * time.Millisecond)

	// Late device abort from T1 while T2 is thinking: lastPlaying(T1) != current(T2) -> ignored.
	env.sendJSON(map[string]any{"type": "abort"})
	time.Sleep(100 * time.Millisecond)
	if env.sess.CurrentTurnID() != 2 {
		t.Fatalf("late abort must be ignored, currentTurnID=%d", env.sess.CurrentTurnID())
	}
	// T2 still works: release LLM -> audio -> completes.
	close(release2)
	waitFor(t, env.out.jsonCh, "T2 stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	env.waitTurnIdle(t)

	// T3: speaking; then real abort cancels it.
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "third question"})
	waitFor(t, env.out.jsonCh, "T3 sentence_start", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start" && m["text"] == "Third answer."
	})
	waitWire(t, env.out.wireCh)
	// Wait until lastPlaying == 3 by checking abort works: send abort now.
	env.sendJSON(map[string]any{"type": "abort"})
	waitUntil(t, "T3 aborted", func() bool { return env.sess.CurrentTurnID() == 0 })

	// Abort in idle must be ignored (no extra tts stop).
	before := env.out.countJSON(func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.sendJSON(map[string]any{"type": "abort"})
	time.Sleep(120 * time.Millisecond)
	after := env.out.countJSON(func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	if after != before {
		t.Fatalf("abort in idle produced tts stop: before=%d after=%d", before, after)
	}

	// New turn after abort works.
	close(release1)
	close(release3)
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "fourth question"})
	waitFor(t, env.out.jsonCh, "T4 stt", func(m map[string]any) bool {
		return m["type"] == "stt" && m["text"] == "fourth question"
	})
	waitFor(t, env.out.jsonCh, "T4 stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	env.waitTurnIdle(t)
	if n := env.out.countJSON(func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start" && m["text"] == "Late text."
	}); n != 0 {
		t.Fatalf("late delta after abort produced %d audio sentences", n)
	}
	if env.llm.callCount() != 4 {
		t.Fatalf("llm calls = %d, want 4", env.llm.callCount())
	}
}

func TestAbortFirstTurnInThinkingWorks(t *testing.T) {
	env := newTestEnv(t, nil)
	started := make(chan struct{})
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "q1"})
	<-started
	// lastPlaying is 0 (no audio ever sent) -> abort cancels the thinking turn.
	env.sendJSON(map[string]any{"type": "abort"})
	waitUntil(t, "turn aborted", func() bool { return env.sess.CurrentTurnID() == 0 })
}

func TestManualModeIgnoresBargeIn(t *testing.T) {
	env := newTestEnv(t, nil)
	release := make(chan struct{})
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		onDelta("Manual answer.")
		select {
		case <-release:
			return "Manual answer.", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "start", "mode": "manual"})
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "first"})
	waitFor(t, env.out.jsonCh, "sentence_start", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start"
	})
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "second during manual"})
	time.Sleep(120 * time.Millisecond)
	if env.llm.callCount() != 1 {
		t.Fatalf("manual mode must not barge-in: llm calls=%d", env.llm.callCount())
	}
	close(release)
	waitFor(t, env.out.jsonCh, "stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	env.waitTurnIdle(t)
}

func TestBargeInNone(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Chat.BargeIn = "none" })
	release := make(chan struct{})
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		onDelta("Answer.")
		select {
		case <-release:
			return "Answer.", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "first"})
	waitFor(t, env.out.jsonCh, "sentence_start", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start"
	})
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "second"})
	time.Sleep(120 * time.Millisecond)
	if env.llm.callCount() != 1 {
		t.Fatalf("barge_in=none must not interrupt: llm calls=%d", env.llm.callCount())
	}
	close(release)
	waitFor(t, env.out.jsonCh, "stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	env.waitTurnIdle(t)
}

func TestNextSendTimestampSnapAndStall(t *testing.T) {
	var ts uint32
	base := uint32(1000)
	ts = nextSendTimestamp(base, ts, 60)
	if ts != base {
		t.Fatalf("first ts=%d want %d", ts, base)
	}
	// Small jitter 5 ms snaps to grid.
	ts2 := nextSendTimestamp(base+65, ts, 60)
	if ts2 != base+60 {
		t.Fatalf("jitter ts=%d want %d", ts2, base+60)
	}
	// Stall > 20 ms jumps to wall clock.
	ts3 := nextSendTimestamp(base+200, ts2, 60)
	if ts3 != base+200 {
		t.Fatalf("stall ts=%d want %d", ts3, base+200)
	}
	// Zero timestamp is replaced by 1.
	if got := nextSendTimestamp(0, 0, 60); got != 1 {
		t.Fatalf("zero ts=%d want 1", got)
	}
}

func TestBargeInVadInAutoAndManual(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Chat.BargeIn = "vad" })
	release := make(chan struct{})
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		onDelta("Answer.")
		select {
		case <-release:
			return "Answer.", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "first"})
	waitFor(t, env.out.jsonCh, "sentence_start", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start"
	})
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "second"})
	waitUntil(t, "second turn active", func() bool { return env.llm.callCount() == 2 })
	if env.sess.CurrentTurnID() != 2 {
		t.Fatalf("currentTurnID=%d want 2", env.sess.CurrentTurnID())
	}
	close(release)
	env.waitTurnIdle(t)

	// Manual mode ignores barge-in even with vad.
	env2 := newTestEnv(t, func(c *config.Config) { c.Chat.BargeIn = "vad" })
	rel2 := make(chan struct{})
	env2.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		onDelta("Manual answer.")
		select {
		case <-rel2:
			return "Manual answer.", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	env2.hello("opus")
	waitFor(t, env2.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env2.sendJSON(map[string]any{"type": "listen", "state": "start", "mode": "manual"})
	env2.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "first"})
	waitFor(t, env2.out.jsonCh, "sentence_start", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "sentence_start"
	})
	env2.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "second"})
	time.Sleep(100 * time.Millisecond)
	if env2.llm.callCount() != 1 {
		t.Fatalf("manual must ignore vad barge-in, calls=%d", env2.llm.callCount())
	}
	close(rel2)
	env2.waitTurnIdle(t)
}

func TestVADShortPCMFramesNotTruncated(t *testing.T) {
	env := newTestEnv(t, nil)
	env.hello("pcm")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	// 8-sample voiced frames (<16 samples would truncate durMS to 0 with ms math).
	loud := make([]int16, 8)
	for i := range loud {
		loud[i] = 12000
	}
	loudBytes := audio.Int16ToBytes(loud)
	for i := 0; i < 400; i++ { // 3200 samples > 3*960
		env.sess.EnqueueAudio(loudBytes)
		if i%8 == 7 {
			time.Sleep(time.Millisecond)
		}
	}
	silence := audio.Int16ToBytes(make([]int16, 960))
	for i := 0; i < 10; i++ {
		env.sess.EnqueueAudio(silence)
		time.Sleep(time.Millisecond)
	}
	waitUntil(t, "asr called for short frames", func() bool { return env.asr.callCount() >= 1 })
}

func TestServerAECNotActivatedWithoutTimestamp(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Audio.AEC.Enabled = true })
	env.hello("opus") // WS v1, aec feature false -> not active
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	if env.sess.serverAECActive {
		t.Fatal("AEC must not activate without timestamp transport and features.aec")
	}
}

func TestProviderErrorsDegrade(t *testing.T) {
	env := newTestEnv(t, nil)
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })

	// 1) ASR fails: no turn started; session stays alive.
	env.asr.set(func([]int16) (string, error) { return "", errors.New("asr boom") })
	env.sendSpeechUtterance(t)
	waitUntil(t, "asr call", func() bool { return env.asr.callCount() >= 1 })
	time.Sleep(50 * time.Millisecond)
	if env.llm.callCount() != 0 {
		t.Fatal("llm must not be called when asr fails")
	}
	// Recovery: ASR works.
	env.asr.set(nil)
	env.sendSpeechUtterance(t)
	waitFor(t, env.out.jsonCh, "stt", func(m map[string]any) bool { return m["type"] == "stt" })
	waitFor(t, env.out.jsonCh, "stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	// 2) LLM fails.
	env.out.reset()
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		return "", errors.New("llm boom")
	})
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "q-llm-error"})
	waitFor(t, env.out.jsonCh, "stop after llm error", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)

	// 3) TTS fails for first sentence, succeeds for second.
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		onDelta("Bad sentence. Good sentence.")
		return "Bad sentence. Good sentence.", nil
	})
	ttsCalls := 0
	env.tts.set(func(ctx context.Context, text string) (tts.Result, error) {
		ttsCalls++
		if ttsCalls == 1 {
			return tts.Result{}, errors.New("tts boom")
		}
		pcm := make([]int16, 3200)
		return tts.Result{PCM: pcm, SampleRate: 16000}, nil
	})
	// Use a fresh output recorder so channels don't hold old messages.
	env.out.reset()
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "q-tts-error"})
	waitFor(t, env.out.jsonCh, "stop after tts error", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	waitWire(t, env.out.wireCh)
	env.waitTurnIdle(t)

	// Session still alive: another turn works.
	env.tts.set(nil)
	env.llm.set(nil)
	env.out.reset()
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "final"})
	waitFor(t, env.out.jsonCh, "final stop", func(m map[string]any) bool { return m["type"] == "tts" && m["state"] == "stop" })
	env.waitTurnIdle(t)
}

func TestIdleTimeoutClosesSession(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Chat.IdleTimeout = config.Duration(50 * time.Millisecond) })
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	select {
	case <-env.done:
	case <-time.After(3 * time.Second):
		t.Fatal("idle session did not close")
	}
	if !env.out.closed.Load() {
		t.Fatal("output not closed on idle timeout")
	}
	waitUntil(t, "active sessions metric decremented", func() bool { return env.met.ActiveSessions.Load() == 0 })
	if len(env.reg.List()) != 0 {
		t.Fatalf("session not removed from registry: %+v", env.reg.List())
	}
}

func TestGoodbyeClosesSession(t *testing.T) {
	env := newTestEnv(t, nil)
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "goodbye"})
	select {
	case <-env.done:
	case <-time.After(2 * time.Second):
		t.Fatal("goodbye did not close session")
	}
}

func TestPingPong(t *testing.T) {
	env := newTestEnv(t, nil)
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "ping"})
	pong := waitFor(t, env.out.jsonCh, "pong", func(m map[string]any) bool { return m["type"] == "pong" })
	if pong["timestamp"] == "" {
		t.Fatalf("pong without timestamp: %#v", pong)
	}
}

func TestTTSCleanupRemovesEmojiMarkdownAndStageDirections(t *testing.T) {
	env := newTestEnv(t, nil)
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		onDelta("😄. **Привет**! *улыбается* (смеётся) Как дела?")
		return "😄. **Привет**! *улыбается* (смеётся) Как дела?", nil
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "привет"})
	waitFor(t, env.out.jsonCh, "tts stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	env.waitTurnIdle(t)

	want := []string{"Привет!", "Как дела?"}
	got := env.tts.textsCopy()
	if len(got) != len(want) {
		t.Fatalf("tts texts = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tts text[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	for _, m := range env.out.snapshotJSON() {
		if m["type"] == "tts" && m["state"] == "sentence_start" {
			txt, _ := m["text"].(string)
			if strings.ContainsAny(txt, "*😄()") {
				t.Fatalf("sentence_start text not cleaned: %q", txt)
			}
		}
	}
	// The assistant reply stored for the next LLM turn is cleaned as well.
	foundHistory := false
	for _, m := range env.sess.history {
		if m.Role != "assistant" {
			continue
		}
		foundHistory = true
		if strings.ContainsAny(m.Content, "*😄()") {
			t.Fatalf("assistant history not cleaned: %q", m.Content)
		}
	}
	if !foundHistory {
		t.Fatal("assistant reply missing from history")
	}
}

func TestTTSCleanupSkipsNonSpeakableSentence(t *testing.T) {
	env := newTestEnv(t, nil)
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		onDelta("😄. Только текст!")
		return "😄. Только текст!", nil
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "привет"})
	waitFor(t, env.out.jsonCh, "tts stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	env.waitTurnIdle(t)

	got := env.tts.textsCopy()
	if len(got) != 1 || got[0] != "Только текст!" {
		t.Fatalf("tts texts = %#v, want [\"Только текст!\"]", got)
	}
}

func TestTTSCleanupCanBeDisabled(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Chat.CleanTTSText = false })
	raw := "Привет! 😄 *улыбается* Как дела?"
	env.llm.set(func(ctx context.Context, msgs []llm.Message, onDelta func(string)) (string, error) {
		onDelta(raw)
		return raw, nil
	})
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sendJSON(map[string]any{"type": "listen", "state": "detect", "text": "привет"})
	waitFor(t, env.out.jsonCh, "tts stop", func(m map[string]any) bool {
		return m["type"] == "tts" && m["state"] == "stop"
	})
	env.waitTurnIdle(t)

	want := []string{"Привет!", "😄 *улыбается* Как дела?"}
	got := env.tts.textsCopy()
	if len(got) != len(want) {
		t.Fatalf("tts texts = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tts text[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	foundRawSentence := false
	for _, m := range env.out.snapshotJSON() {
		if m["type"] == "tts" && m["state"] == "sentence_start" && m["text"] == want[1] {
			foundRawSentence = true
		}
	}
	if !foundRawSentence {
		t.Fatal("sentence_start must keep raw text when clean_tts_text is false")
	}
	foundHistory := false
	for _, m := range env.sess.history {
		if m.Role == "assistant" {
			foundHistory = true
			if m.Content != raw {
				t.Fatalf("assistant history = %q, want raw %q", m.Content, raw)
			}
		}
	}
	if !foundHistory {
		t.Fatal("assistant reply missing from history")
	}
}

func TestOversizedOpusFrameDropped(t *testing.T) {
	env := newTestEnv(t, nil)
	env.hello("opus")
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	env.sess.EnqueueAudio(make([]byte, protocol.OpusMaxFrameBytes+1))
	env.sess.EnqueueAudio([]byte{0x01, 0x02, 0x03}) // invalid opus packet
	time.Sleep(50 * time.Millisecond)
	// Session still processes valid audio afterwards.
	env.sendSpeechUtterance(t)
	waitFor(t, env.out.jsonCh, "stt", func(m map[string]any) bool { return m["type"] == "stt" })
	env.waitTurnIdle(t)
}

func TestHelloStoresNegotiatedAudioParams(t *testing.T) {
	env := newTestEnv(t, nil)
	reg := device.NewRegistry("")
	env.sess.opts.Devices = reg
	env.sendJSON(map[string]any{
		"type":      "hello",
		"version":   1,
		"transport": "websocket",
		"audio_params": map[string]any{
			"format":         "opus",
			"sample_rate":    48000,
			"channels":       2,
			"frame_duration": 20,
		},
	})
	waitFor(t, env.out.jsonCh, "hello reply", func(m map[string]any) bool { return m["type"] == "hello" })
	waitUntil(t, "device audio params stored", func() bool {
		info, ok := reg.Get(env.sess.opts.DeviceID)
		return ok && info.AudioParams != nil
	})
	info, _ := reg.Get(env.sess.opts.DeviceID)
	if info.AudioParams.Format != "opus" || info.AudioParams.SampleRate != protocol.SampleRate ||
		info.AudioParams.Channels != protocol.Channels || info.AudioParams.FrameDuration != protocol.FrameDurationMS {
		t.Fatalf("device audio params = %+v, want negotiated %s/%dHz/%dch/%dms",
			info.AudioParams, "opus", protocol.SampleRate, protocol.Channels, protocol.FrameDurationMS)
	}
}

// Ensure interfaces are satisfied at compile time.
var _ asr.Recognizer = (*fakeASR)(nil)
var _ llm.Chatter = (*fakeLLM)(nil)
var _ tts.Synthesizer = (*fakeTTS)(nil)

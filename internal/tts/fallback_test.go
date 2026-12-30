package tts

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
)

type fakeSynth struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, text string) (Result, error)
}

func (f *fakeSynth) Synthesize(ctx context.Context, text string) (Result, error) {
	f.mu.Lock()
	f.calls++
	fn := f.fn
	f.mu.Unlock()
	if fn == nil {
		return Result{PCM: []int16{1}, SampleRate: 24000}, nil
	}
	return fn(ctx, text)
}

func (f *fakeSynth) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func stageStat(m *metrics.Metrics, stage string) (map[string]any, bool) {
	snap := m.Snapshot()
	stages, _ := snap["stages"].(map[string]any)
	st, ok := stages[stage].(map[string]any)
	return st, ok
}

func TestFallbackUsedOnPrimaryFailure(t *testing.T) {
	primary := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		return Result{}, errors.New("edge tts stream: websocket: bad handshake")
	}}
	fallback := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		return Result{PCM: []int16{4, 5, 6}, SampleRate: 24000}, nil
	}}
	m := metrics.New()
	fb := &fallbackTTS{primary: primary, fallback: fallback, metrics: m}
	res, err := fb.Synthesize(context.Background(), "привет")
	if err != nil {
		t.Fatalf("expected fallback result, got %v", err)
	}
	if len(res.PCM) != 3 || res.PCM[0] != 4 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if primary.callCount() != 1 || fallback.callCount() != 1 {
		t.Fatalf("calls primary=%d fallback=%d, want 1/1", primary.callCount(), fallback.callCount())
	}
	st, ok := stageStat(m, "tts_fallback")
	if !ok {
		t.Fatalf("tts_fallback metric not recorded: %v", m.Snapshot())
	}
	if st["count"].(int64) != 1 {
		t.Fatalf("tts_fallback count = %v, want 1", st["count"])
	}
}

func TestFallbackNotUsedOnSuccess(t *testing.T) {
	primary := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		return Result{PCM: []int16{7}, SampleRate: 24000}, nil
	}}
	fallback := &fakeSynth{}
	m := metrics.New()
	fb := &fallbackTTS{primary: primary, fallback: fallback, metrics: m}
	res, err := fb.Synthesize(context.Background(), "привет")
	if err != nil || len(res.PCM) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if fallback.callCount() != 0 {
		t.Fatalf("fallback called %d times, want 0", fallback.callCount())
	}
	if _, ok := stageStat(m, "tts_fallback"); ok {
		t.Fatal("tts_fallback metric must not be recorded when primary succeeds")
	}
}

func TestFallbackBothFail(t *testing.T) {
	primary := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		return Result{}, errors.New("edge down")
	}}
	fallback := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		return Result{}, errors.New("openai down")
	}}
	m := metrics.New()
	fb := &fallbackTTS{primary: primary, fallback: fallback, metrics: m}
	_, err := fb.Synthesize(context.Background(), "привет")
	if err == nil {
		t.Fatal("expected error when both providers fail")
	}
	msg := err.Error()
	if !strings.Contains(msg, "primary tts failed") || !strings.Contains(msg, "edge down") ||
		!strings.Contains(msg, "fallback tts failed") || !strings.Contains(msg, "openai down") {
		t.Fatalf("unexpected error: %v", err)
	}
	if st, ok := stageStat(m, "tts_fallback"); !ok || st["count"].(int64) != 1 {
		t.Fatalf("tts_fallback metric not recorded: ok=%v st=%v", ok, st)
	}
}

func TestFallbackSkippedOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	primary := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		cancel()
		return Result{}, context.Canceled
	}}
	fallback := &fakeSynth{}
	fb := &fallbackTTS{primary: primary, fallback: fallback, metrics: metrics.New()}
	_, err := fb.Synthesize(ctx, "привет")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if fallback.callCount() != 0 {
		t.Fatalf("fallback called on canceled context %d times", fallback.callCount())
	}
}

func TestFallbackOnEmptyPrimaryAudio(t *testing.T) {
	primary := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		return Result{}, nil // empty audio, no explicit error
	}}
	fallback := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		return Result{PCM: []int16{9}, SampleRate: 24000}, nil
	}}
	fb := &fallbackTTS{primary: primary, fallback: fallback, metrics: metrics.New()}
	res, err := fb.Synthesize(context.Background(), "привет")
	if err != nil || len(res.PCM) != 1 || res.PCM[0] != 9 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if fallback.callCount() != 1 {
		t.Fatalf("fallback calls=%d, want 1", fallback.callCount())
	}
}

func TestFallbackEmptyAudioFromBothFails(t *testing.T) {
	primary := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		return Result{}, nil
	}}
	fallback := &fakeSynth{fn: func(ctx context.Context, text string) (Result, error) {
		return Result{}, nil
	}}
	fb := &fallbackTTS{primary: primary, fallback: fallback, metrics: metrics.New()}
	if _, err := fb.Synthesize(context.Background(), "привет"); err == nil || !strings.Contains(err.Error(), "empty audio from fallback provider") {
		t.Fatalf("expected empty fallback audio error, got %v", err)
	}
}

func TestFallbackEmptyTextSkipsProviders(t *testing.T) {
	primary := &fakeSynth{}
	fallback := &fakeSynth{}
	fb := &fallbackTTS{primary: primary, fallback: fallback}
	res, err := fb.Synthesize(context.Background(), "   ")
	if err != nil || len(res.PCM) != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if primary.callCount() != 0 || fallback.callCount() != 0 {
		t.Fatalf("providers called for empty text: primary=%d fallback=%d", primary.callCount(), fallback.callCount())
	}
}

func TestNewBuildsFallbackChain(t *testing.T) {
	base := config.TTSConfig{
		Provider:         "edge",
		FallbackProvider: "openai",
		Edge:             config.EdgeTTSConfig{Voice: "v", MaxConcurrency: 2, MaxRetries: 1, RetryBackoff: config.Duration(time.Millisecond)},
		OpenAI:           config.OpenAITTSConfig{BaseURL: "http://127.0.0.1:1", Model: "m", Voice: "v"},
	}
	p, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	fb, ok := p.(*fallbackTTS)
	if !ok {
		t.Fatalf("expected *fallbackTTS, got %T", p)
	}
	if _, ok := fb.primary.(*edgeTTS); !ok {
		t.Fatalf("primary = %T, want *edgeTTS", fb.primary)
	}
	if _, ok := fb.fallback.(*openAITTS); !ok {
		t.Fatalf("fallback = %T, want *openAITTS", fb.fallback)
	}
	// Without fallback the provider is returned directly.
	base.FallbackProvider = ""
	p2, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p2.(*edgeTTS); !ok {
		t.Fatalf("expected *edgeTTS without fallback, got %T", p2)
	}
	// Fallback identical to primary is ignored (config validation rejects it too).
	base.FallbackProvider = "edge"
	p3, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p3.(*edgeTTS); !ok {
		t.Fatalf("expected *edgeTTS for same fallback, got %T", p3)
	}
}

func TestEdgeSemaphoreWaitMetric(t *testing.T) {
	m := metrics.New()
	et := newTestEdgeTTS(func(ctx context.Context, text string) (Result, error) {
		return Result{PCM: []int16{1}, SampleRate: 24000}, nil
	}, 1, 0, 0)
	et.metrics = m
	et.sem <- struct{}{} // hold the only slot so the next call has to wait
	done := make(chan error, 1)
	go func() {
		_, err := et.Synthesize(context.Background(), "t")
		done <- err
	}()
	time.Sleep(40 * time.Millisecond)
	<-et.sem // release the slot
	if err := <-done; err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	st, ok := stageStat(m, "edge_tts_semaphore_wait")
	if !ok {
		t.Fatalf("edge_tts_semaphore_wait metric not recorded: %v", m.Snapshot())
	}
	if st["count"].(int64) != 1 {
		t.Fatalf("count = %v, want 1", st["count"])
	}
	if maxMs := st["max_ms"].(float64); maxMs < 15 {
		t.Fatalf("max wait %.1fms, expected >= 15ms", maxMs)
	}
}

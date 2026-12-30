package tts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func newTestEdgeTTS(streamFn func(ctx context.Context, text string) (Result, error), maxConc, maxRetries int, backoff time.Duration) *edgeTTS {
	return &edgeTTS{
		voice:        "test-voice",
		sem:          make(chan struct{}, maxConc),
		maxRetries:   maxRetries,
		retryBackoff: backoff,
		streamFn:     streamFn,
	}
}

func TestEdgeRetryRecovers(t *testing.T) {
	var calls int32
	et := newTestEdgeTTS(func(ctx context.Context, text string) (Result, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			return Result{}, fmt.Errorf("edge tts stream: %w", errors.New("websocket: bad handshake"))
		}
		return Result{PCM: []int16{1, 2, 3}, SampleRate: 24000}, nil
	}, 2, 2, time.Millisecond)
	res, err := et.Synthesize(context.Background(), "привет")
	if err != nil {
		t.Fatalf("expected recovery, got %v", err)
	}
	if len(res.PCM) != 3 || calls != 2 {
		t.Fatalf("len=%d calls=%d, want 3 and 2", len(res.PCM), calls)
	}
}

func TestEdgeRetryExhausted(t *testing.T) {
	var calls int32
	et := newTestEdgeTTS(func(ctx context.Context, text string) (Result, error) {
		atomic.AddInt32(&calls, 1)
		return Result{}, fmt.Errorf("edge tts stream: %w", errors.New("websocket: bad handshake"))
	}, 1, 2, time.Millisecond)
	_, err := et.Synthesize(context.Background(), "привет")
	if err == nil || !strings.Contains(err.Error(), "bad handshake") {
		t.Fatalf("expected bad handshake error, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls=%d, want 3 (1 attempt + 2 retries)", calls)
	}
}

func TestEdgePermanentErrorNotRetried(t *testing.T) {
	var calls int32
	et := newTestEdgeTTS(func(ctx context.Context, text string) (Result, error) {
		atomic.AddInt32(&calls, 1)
		return Result{}, fmt.Errorf("edge tts init: invalid voice")
	}, 1, 3, time.Millisecond)
	if _, err := et.Synthesize(context.Background(), "привет"); err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1 (permanent errors are not retried)", calls)
	}
}

func TestEdgeZeroRetries(t *testing.T) {
	var calls int32
	et := newTestEdgeTTS(func(ctx context.Context, text string) (Result, error) {
		atomic.AddInt32(&calls, 1)
		return Result{}, errors.New("websocket: bad handshake")
	}, 1, 0, time.Millisecond)
	if _, err := et.Synthesize(context.Background(), "привет"); err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}

func TestEdgeRetryCanceledDuringBackoff(t *testing.T) {
	var calls int32
	et := newTestEdgeTTS(func(ctx context.Context, text string) (Result, error) {
		atomic.AddInt32(&calls, 1)
		return Result{}, errors.New("websocket: bad handshake")
	}, 1, 2, 5*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := et.Synthesize(ctx, "привет")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cancel did not interrupt backoff: took %v", time.Since(start))
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}

func TestEdgeSemaphoreLimit(t *testing.T) {
	const limit = 2
	var active, maxActive, calls int32
	et := newTestEdgeTTS(func(ctx context.Context, text string) (Result, error) {
		cur := atomic.AddInt32(&active, 1)
		for {
			m := atomic.LoadInt32(&maxActive)
			if cur <= m || atomic.CompareAndSwapInt32(&maxActive, m, cur) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		atomic.AddInt32(&active, -1)
		atomic.AddInt32(&calls, 1)
		return Result{PCM: []int16{1}, SampleRate: 24000}, nil
	}, limit, 0, 0)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := et.Synthesize(context.Background(), "t"); err != nil {
				t.Errorf("synthesize: %v", err)
			}
		}()
	}
	wg.Wait()
	if calls != 6 {
		t.Fatalf("calls=%d, want 6", calls)
	}
	if maxActive > limit {
		t.Fatalf("max active=%d exceeds limit %d", maxActive, limit)
	}
	if maxActive < 2 {
		t.Fatalf("expected concurrency to reach limit 2, got %d", maxActive)
	}
}

func TestEdgeEmptyTextSkipsSemaphore(t *testing.T) {
	var calls int32
	et := newTestEdgeTTS(func(ctx context.Context, text string) (Result, error) {
		atomic.AddInt32(&calls, 1)
		return Result{}, nil
	}, 1, 0, 0)
	et.sem <- struct{}{} // occupy the only slot; empty text must not wait for it
	done := make(chan struct{})
	var res Result
	var err error
	go func() {
		res, err = et.Synthesize(context.Background(), "   ")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("empty text blocked on semaphore")
	}
	if err != nil || len(res.PCM) != 0 || calls != 0 {
		t.Fatalf("res=%+v err=%v calls=%d", res, err, calls)
	}
}

func TestEdgeSemaphoreWaitRespectsContext(t *testing.T) {
	et := newTestEdgeTTS(func(ctx context.Context, text string) (Result, error) {
		return Result{}, nil
	}, 1, 0, 0)
	et.sem <- struct{}{} // hold the only slot
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := et.Synthesize(ctx, "привет")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded while waiting for semaphore, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("wait did not respect context: %v", time.Since(start))
	}
}

func TestNewEdgeSemaphoreFromConfig(t *testing.T) {
	p, err := New(config.TTSConfig{Provider: "edge", Edge: config.EdgeTTSConfig{
		Voice: "v", MaxConcurrency: 3, MaxRetries: 1, RetryBackoff: config.Duration(10 * time.Millisecond),
	}})
	if err != nil {
		t.Fatal(err)
	}
	et, ok := p.(*edgeTTS)
	if !ok {
		t.Fatalf("unexpected type %T", p)
	}
	if cap(et.sem) != 3 || et.maxRetries != 1 || et.retryBackoff != 10*time.Millisecond {
		t.Fatalf("edge config not applied: cap=%d retries=%d backoff=%v", cap(et.sem), et.maxRetries, et.retryBackoff)
	}
	// Zero concurrency clamps to 1 instead of deadlocking.
	p2, err := New(config.TTSConfig{Provider: "edge", Edge: config.EdgeTTSConfig{Voice: "v"}})
	if err != nil {
		t.Fatal(err)
	}
	if cap(p2.(*edgeTTS).sem) != 1 {
		t.Fatalf("zero max_concurrency should clamp to 1, cap=%d", cap(p2.(*edgeTTS).sem))
	}
}

func TestIsRetryableEdgeError(t *testing.T) {
	retryable := []string{
		"edge tts stream: websocket: bad handshake",
		"edge tts: no audio received",
		"edge tts stream: i/o timeout",
		"skew adjustment: no server date",
		"too many requests (429)",
		"503 service unavailable",
	}
	for _, s := range retryable {
		if !isRetryableEdgeError(errors.New(s)) {
			t.Errorf("expected retryable: %q", s)
		}
	}
	nonRetryable := []error{
		nil,
		context.Canceled,
		context.DeadlineExceeded,
		errors.New("edge tts init: invalid voice"),
		errors.New("invalid SSML"),
	}
	for _, err := range nonRetryable {
		if isRetryableEdgeError(err) {
			t.Errorf("expected non-retryable: %v", err)
		}
	}
}

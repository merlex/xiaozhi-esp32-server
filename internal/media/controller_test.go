package media

import (
	"errors"
	"sync"
	"testing"
)

func TestControllerLifecycleAndStaleTokens(t *testing.T) {
	c := NewController()

	tokA := c.StartTurn(1)
	if !tokA.Valid() || tokA.TurnID() != 1 {
		t.Fatalf("unexpected tokA: %+v", tokA)
	}
	if err := c.SetPending(tokA, PlaybackRequest{StationName: "Radio A", StreamURL: "https://a.example/s.mp3"}); err != nil {
		t.Fatalf("SetPending(A): %v", err)
	}

	// Starting turn B invalidates token A and clears A's pending request.
	tokB := c.StartTurn(2)
	if err := c.SetPending(tokA, PlaybackRequest{StationName: "Late A", StreamURL: "https://late.example/s.mp3"}); !errors.Is(err, ErrStaleToken) {
		t.Fatalf("expected ErrStaleToken for late SetPending(A), got %v", err)
	}
	if err := c.SetPending(tokB, PlaybackRequest{StationName: "Radio B", StreamURL: "https://b.example/s.mp3"}); err != nil {
		t.Fatalf("SetPending(B): %v", err)
	}

	// Stale Cancel(A), Stop(A), Pause(A), TakePending(A) must not touch B.
	if c.Cancel(tokA) {
		t.Fatal("Cancel(A) must return false")
	}
	if c.Stop(tokA) {
		t.Fatal("Stop(A) must return false")
	}
	if _, ok := c.Pause(tokA); ok {
		t.Fatal("Pause(A) must return false")
	}
	if _, ok := c.TakePending(tokA); ok {
		t.Fatal("TakePending(A) must return false")
	}

	req, ok := c.TakePending(tokB)
	if !ok || req.StationName != "Radio B" {
		t.Fatalf("TakePending(B) = (%+v, %v), want Radio B", req, ok)
	}
}

func TestControllerStopThenPlaySameRound(t *testing.T) {
	c := NewController()
	tok := c.StartTurn(1)
	if err := c.SetPending(tok, PlaybackRequest{StationName: "Old", StreamURL: "https://old.example/s.mp3"}); err != nil {
		t.Fatal(err)
	}
	if !c.Stop(tok) {
		t.Fatal("Stop(tok) must return true for active token")
	}
	if _, ok := c.TakePending(tok); ok {
		t.Fatal("pending must be cleared after Stop")
	}
	// Token remains valid so a follow-up play_radio in the same round works.
	if err := c.SetPending(tok, PlaybackRequest{StationName: "New", StreamURL: "https://new.example/s.mp3"}); err != nil {
		t.Fatalf("SetPending after Stop failed: %v", err)
	}
	req, ok := c.TakePending(tok)
	if !ok || req.StationName != "New" {
		t.Fatalf("got (%+v, %v), want New", req, ok)
	}
}

func TestControllerPauseAndClose(t *testing.T) {
	c := NewController()
	tok := c.StartTurn(10)
	_ = c.SetPending(tok, PlaybackRequest{StationName: "Jazz", StreamURL: "https://jazz.example/s.mp3"})
	req, ok := c.Pause(tok)
	if !ok || req.StationName != "Jazz" {
		t.Fatalf("Pause = (%+v, %v), want Jazz", req, ok)
	}
	// Token is invalidated after Pause.
	if err := c.SetPending(tok, PlaybackRequest{StationName: "Again"}); !errors.Is(err, ErrStaleToken) {
		t.Fatalf("expected ErrStaleToken after Pause, got %v", err)
	}
	if c.Cancel(tok) {
		t.Fatal("Cancel after Pause must return false")
	}

	c.Close()
	if tok2 := c.StartTurn(11); tok2.Valid() {
		t.Fatalf("StartTurn after Close must return zero token, got %+v", tok2)
	}
	if err := c.SetPending(tok, PlaybackRequest{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed, got %v", err)
	}
}

func TestControllerConcurrentBarrierRace(t *testing.T) {
	c := NewController()
	tokA := c.StartTurn(1)
	ready := make(chan struct{})
	goStartB := make(chan struct{})
	done := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		close(ready)
		<-goStartB
		// Late A cleanup & writes after B has started.
		_ = c.SetPending(tokA, PlaybackRequest{StationName: "A"})
		_ = c.Stop(tokA)
		_ = c.Cancel(tokA)
		close(done)
	}()

	var tokB TurnToken
	go func() {
		defer wg.Done()
		<-ready
		tokB = c.StartTurn(2)
		_ = c.SetPending(tokB, PlaybackRequest{StationName: "B", StreamURL: "https://b.example/live.mp3"})
		close(goStartB)
		<-done
	}()
	wg.Wait()

	req, ok := c.TakePending(tokB)
	if !ok || req.StationName != "B" {
		t.Fatalf("B state corrupted: (%+v, %v)", req, ok)
	}
}

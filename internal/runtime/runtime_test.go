package runtime

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestProviderIdleSwapClosesImmediately(t *testing.T) {
	var closed atomic.Int32
	d1 := &Deps{onClose: func() { closed.Add(1) }}
	d2 := &Deps{onClose: func() { closed.Add(1) }}
	p := NewProvider(d1)

	p.Swap(d2)
	if closed.Load() != 1 {
		t.Fatalf("expected old Deps to close immediately on idle Swap, got %d", closed.Load())
	}
	p.Close()
	if closed.Load() != 2 {
		t.Fatalf("expected new Deps to close on Provider.Close, got %d", closed.Load())
	}
}

func TestProviderAcquireHoldsOldSnapshotAcrossSwap(t *testing.T) {
	var closed1, closed2 atomic.Int32
	d1 := &Deps{onClose: func() { closed1.Add(1) }}
	d2 := &Deps{onClose: func() { closed2.Add(1) }}
	p := NewProvider(d1)

	got1, rel1 := p.Acquire()
	if got1 != d1 {
		t.Fatal("expected d1")
	}
	p.Swap(d2)
	if closed1.Load() != 0 {
		t.Fatal("d1 must stay open while held by Acquire")
	}
	rel1()
	rel1() // idempotent
	if closed1.Load() != 1 {
		t.Fatalf("d1 must close once released, got %d", closed1.Load())
	}
	p.Close()
	if closed2.Load() != 1 {
		t.Fatalf("d2 must close on Provider.Close, got %d", closed2.Load())
	}
}

func TestProviderConcurrentAcquireSwapRace(t *testing.T) {
	p := NewProvider(&Deps{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, rel := p.Acquire()
				rel()
			}
		}()
	}
	for i := 0; i < 10; i++ {
		p.Swap(&Deps{})
	}
	wg.Wait()
	p.Close()
}

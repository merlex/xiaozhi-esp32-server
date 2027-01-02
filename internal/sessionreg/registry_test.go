package sessionreg

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

func TestRegistryNormalizationAndSender(t *testing.T) {
	r := New()
	r.AddWithRevision("s1", "AA:BB:CC:DD:EE:01", "websocket", "rev1")
	r.AddWithRevision("s2", "aa_bb_cc_dd_ee_01", "udp", "rev1")

	if got := r.ByDevice("AA_BB_CC_DD_EE_01"); len(got) != 2 {
		t.Fatalf("ByDevice normalized got %d, want 2", len(got))
	}
	if r.HasSender("aa:bb:cc:dd:ee:01") {
		t.Fatal("HasSender must be false before SetSender")
	}

	var sent atomic.Int32
	r.SetSender("s1", func(_ context.Context, _ any) error {
		sent.Add(1)
		return nil
	})
	if !r.HasSender("AA_BB_CC_DD_EE_01") {
		t.Fatal("HasSender must be true after SetSender on normalized match")
	}
	if r.HasSender("ff:ff:ff:ff:ff:ff") {
		t.Fatal("HasSender must be false for unknown device")
	}

	n, err := r.SendToDevice(context.Background(), "aa_bb_cc_dd_ee_01", map[string]string{"type": "ping"})
	if err != nil || n != 1 || sent.Load() != 1 {
		t.Fatalf("SendToDevice = (%d, %v), sent=%d", n, err, sent.Load())
	}

	// Failing sender returns error and 0 delivered.
	r.SetSender("s1", func(_ context.Context, _ any) error { return errors.New("boom") })
	if n, err = r.SendToDevice(context.Background(), "AA:BB:CC:DD:EE:01", "x"); n != 0 || err == nil {
		t.Fatalf("expected (0, err), got (%d, %v)", n, err)
	}

	// Disconnect triggers closer once; Remove drops sender.
	var closed atomic.Int32
	r.SetCloser("s1", func() { closed.Add(1) })
	if !r.Disconnect("s1") || closed.Load() != 1 {
		t.Fatal("Disconnect failed")
	}
	if r.Disconnect("s1") {
		t.Fatal("second Disconnect must return false")
	}
	r.Remove("s1")
	if r.HasSender("AA:BB:CC:DD:EE:01") {
		t.Fatal("HasSender must be false after Remove")
	}
	if got := r.ByDevice("AA:BB:CC:DD:EE:01"); len(got) != 1 || got[0].SessionID != "s2" {
		t.Fatalf("unexpected remaining sessions: %+v", got)
	}
}

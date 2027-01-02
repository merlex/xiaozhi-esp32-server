package notify

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestStoreTTLEvictionAndValidation(t *testing.T) {
	now := time.Unix(1000, 0)
	lim := Limits{TTL: 10 * time.Second, MaxClips: 2, MaxBytes: 10}
	s := NewStore(func() Limits { return lim })
	s.nowFn = func() time.Time { return now }

	if _, ok := s.Get("not-a-token"); ok {
		t.Fatal("invalid token must return false")
	}
	if IsValidToken(strings.Repeat("A", 64)) {
		t.Fatal("uppercase hex must be rejected")
	}

	t1, _, err := s.Put([]byte("12345"))
	if err != nil {
		t.Fatal(err)
	}
	if !IsValidToken(t1) {
		t.Fatalf("generated token invalid: %q", t1)
	}
	if got, ok := s.Get(t1); !ok || !bytes.Equal(got, []byte("12345")) {
		t.Fatalf("Get(t1) = %q, %v", got, ok)
	}

	// Byte-cap eviction: 5 + 6 > 10 evicts t1.
	t2, _, err := s.Put([]byte("abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get(t1); ok {
		t.Fatal("t1 should be evicted by max_bytes")
	}
	if _, ok := s.Get(t2); !ok {
		t.Fatal("t2 should exist")
	}

	// Count-cap eviction.
	lim.MaxBytes = 100
	t3, _, err := s.Put([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	t4, _, err := s.Put([]byte("y"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get(t2); ok {
		t.Fatal("t2 should be evicted by max_clips")
	}
	if _, ok := s.Get(t3); !ok {
		t.Fatal("t3 should exist")
	}
	if _, ok := s.Get(t4); !ok {
		t.Fatal("t4 should exist")
	}

	// TTL expiration.
	now = now.Add(11 * time.Second)
	if _, ok := s.Get(t3); ok {
		t.Fatal("t3 should be expired")
	}
	if _, ok := s.Get(t4); ok {
		t.Fatal("t4 should be expired")
	}
}

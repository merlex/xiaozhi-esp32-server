package notify

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

const (
	// TokenHexLen is the length of a 256-bit hex token.
	TokenHexLen = 64
)

// Limits defines runtime limits for Store.Put.
type Limits struct {
	TTL      time.Duration
	MaxClips int
	MaxBytes int64
}

type entry struct {
	token     string
	data      []byte
	createdAt time.Time
	expiresAt time.Time
}

// Store is a bounded, in-memory TTL store for generated Ogg Opus notify clips.
// It uses lazy eviction with zero background goroutines.
type Store struct {
	mu      sync.Mutex
	entries map[string]*entry
	order   []string
	bytes   int64
	nowFn   func() time.Time
	limits  func() Limits
}

// NewStore creates a Store that reads its limits dynamically on each Put.
func NewStore(limits func() Limits) *Store {
	if limits == nil {
		limits = func() Limits {
			return Limits{TTL: 120 * time.Second, MaxClips: 16, MaxBytes: 8 * 1024 * 1024}
		}
	}
	return &Store{
		entries: make(map[string]*entry),
		nowFn:   time.Now,
		limits:  limits,
	}
}

// IsValidToken reports whether token is exactly 64 lowercase hex characters.
func IsValidToken(token string) bool {
	if len(token) != TokenHexLen {
		return false
	}
	for i := range len(token) {
		c := token[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// Put stores a copy of data under a fresh 256-bit random token and returns (token, expiresAt).
func (s *Store) Put(data []byte) (string, time.Time, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", time.Time{}, err
	}
	token := hex.EncodeToString(raw[:])
	copied := append([]byte(nil), data...)

	lim := s.limits()
	if lim.TTL <= 0 {
		lim.TTL = 120 * time.Second
	}
	if lim.MaxClips < 1 {
		lim.MaxClips = 16
	}
	if lim.MaxBytes < int64(len(copied)) {
		lim.MaxBytes = int64(len(copied))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowFn()
	s.pruneLocked(now)
	for len(s.order) >= lim.MaxClips || (s.bytes+int64(len(copied)) > lim.MaxBytes && len(s.order) > 0) {
		s.evictOldestLocked()
	}
	exp := now.Add(lim.TTL)
	s.entries[token] = &entry{
		token:     token,
		data:      copied,
		createdAt: now,
		expiresAt: exp,
	}
	s.order = append(s.order, token)
	s.bytes += int64(len(copied))
	return token, exp, nil
}

// Get returns a copy of the stored clip if token is valid and not expired.
func (s *Store) Get(token string) ([]byte, bool) {
	if !IsValidToken(token) {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowFn()
	s.pruneLocked(now)
	e, ok := s.entries[token]
	if !ok {
		return nil, false
	}
	out := make([]byte, len(e.data))
	copy(out, e.data)
	return out, true
}

func (s *Store) pruneLocked(now time.Time) {
	kept := s.order[:0]
	for _, tok := range s.order {
		e, ok := s.entries[tok]
		if !ok {
			continue
		}
		if !now.Before(e.expiresAt) {
			s.bytes -= int64(len(e.data))
			delete(s.entries, tok)
			continue
		}
		kept = append(kept, tok)
	}
	s.order = kept
}

func (s *Store) evictOldestLocked() {
	if len(s.order) == 0 {
		return
	}
	oldest := s.order[0]
	s.order = s.order[1:]
	if e, ok := s.entries[oldest]; ok {
		s.bytes -= int64(len(e.data))
		delete(s.entries, oldest)
	}
}

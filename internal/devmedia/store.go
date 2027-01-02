// Package devmedia implements a bounded in-memory TTL buffer for temporary
// device media transfer (screen snapshot upload and preview image download).
package devmedia

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

const (
	// TokenHexLen is the length of a 256-bit lowercase hex token.
	TokenHexLen = 64
)

// Limits defines runtime limits for Store.
type Limits struct {
	TTL             time.Duration
	MaxSlots        int
	MaxBytes        int64
	MaxUploadBytes  int64
	MaxPreviewBytes int64
}

// DefaultLimits returns the production limits from the plan.
func DefaultLimits() Limits {
	return Limits{
		TTL:             60 * time.Second,
		MaxSlots:        16,
		MaxBytes:        16 * 1024 * 1024,
		MaxUploadBytes:  2 * 1024 * 1024,
		MaxPreviewBytes: 2 * 1024 * 1024,
	}
}

type slot struct {
	token       string
	upload      bool
	ready       bool
	data        []byte
	contentType string
	ext         string
	expiresAt   time.Time
}

// Store is a bounded in-memory TTL store with lazy eviction and no background goroutines.
type Store struct {
	mu     sync.Mutex
	slots  map[string]*slot
	order  []string
	bytes  int64
	nowFn  func() time.Time
	limits func() Limits
}

// NewStore creates a Store that reads limits dynamically.
func NewStore(limits func() Limits) *Store {
	if limits == nil {
		limits = DefaultLimits
	}
	return &Store{
		slots:  make(map[string]*slot),
		nowFn:  time.Now,
		limits: limits,
	}
}

// IsValidToken reports whether token is exactly 64 lowercase hex chars.
func IsValidToken(token string) bool {
	if len(token) != TokenHexLen {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func newToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// Limits returns the current limits snapshot.
func (s *Store) Limits() Limits {
	lim := s.limits()
	if lim.TTL <= 0 {
		lim.TTL = 60 * time.Second
	}
	if lim.MaxSlots < 1 {
		lim.MaxSlots = 16
	}
	if lim.MaxBytes < 1 {
		lim.MaxBytes = 16 * 1024 * 1024
	}
	if lim.MaxUploadBytes < 1 {
		lim.MaxUploadBytes = 2 * 1024 * 1024
	}
	if lim.MaxPreviewBytes < 1 {
		lim.MaxPreviewBytes = 2 * 1024 * 1024
	}
	return lim
}

// DetectImage returns the content type and extension for supported preview images.
func DetectImage(data []byte) (contentType, ext string, ok bool) {
	switch {
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "image/jpeg", "jpg", true
	case len(data) >= 4 && bytes.Equal(data[:4], []byte{0x89, 'P', 'N', 'G'}):
		return "image/png", "png", true
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif", "gif", true
	case len(data) >= 2 && data[0] == 'B' && data[1] == 'M':
		return "image/bmp", "bmp", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp", "webp", true
	default:
		return "", "", false
	}
}

func (s *Store) pruneLocked(now time.Time) {
	kept := s.order[:0]
	for _, tok := range s.order {
		e, ok := s.slots[tok]
		if !ok {
			continue
		}
		if !now.Before(e.expiresAt) {
			s.bytes -= int64(len(e.data))
			delete(s.slots, tok)
			continue
		}
		kept = append(kept, tok)
	}
	s.order = kept
	if s.bytes < 0 {
		s.bytes = 0
	}
}

func (s *Store) evictOldestLocked() bool {
	if len(s.order) == 0 {
		return false
	}
	oldest := s.order[0]
	s.order = s.order[1:]
	if e, ok := s.slots[oldest]; ok {
		s.bytes -= int64(len(e.data))
		delete(s.slots, oldest)
	}
	if s.bytes < 0 {
		s.bytes = 0
	}
	return true
}

func (s *Store) evictOldestExceptLocked(keepToken string) bool {
	for i, tok := range s.order {
		if tok == keepToken {
			continue
		}
		s.order = append(s.order[:i], s.order[i+1:]...)
		if e, ok := s.slots[tok]; ok {
			s.bytes -= int64(len(e.data))
			delete(s.slots, tok)
		}
		if s.bytes < 0 {
			s.bytes = 0
		}
		return true
	}
	return false
}

func (s *Store) makeRoomLocked(lim Limits, addBytes int64) bool {
	for len(s.order) >= lim.MaxSlots {
		if !s.evictOldestLocked() {
			return false
		}
	}
	for s.bytes+addBytes > lim.MaxBytes && len(s.order) > 0 {
		if !s.evictOldestLocked() {
			break
		}
	}
	return s.bytes+addBytes <= lim.MaxBytes
}

// CreateUploadSlot creates an empty one-shot upload slot and returns its token.
func (s *Store) CreateUploadSlot() (string, time.Time, error) {
	tok, err := newToken()
	if err != nil {
		return "", time.Time{}, err
	}
	lim := s.Limits()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowFn()
	s.pruneLocked(now)
	if !s.makeRoomLocked(lim, 0) {
		return "", time.Time{}, errors.New("devmedia storage is full")
	}
	exp := now.Add(lim.TTL)
	s.slots[tok] = &slot{token: tok, upload: true, expiresAt: exp}
	s.order = append(s.order, tok)
	return tok, exp, nil
}

// HasUploadSlot reports whether token names a live upload slot.
func (s *Store) HasUploadSlot(token string) bool {
	if !IsValidToken(token) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.nowFn())
	e, ok := s.slots[token]
	return ok && e.upload
}

// PutUpload fills a one-shot upload slot exactly once.
func (s *Store) PutUpload(token string, data []byte) bool {
	if !IsValidToken(token) {
		return false
	}
	lim := s.Limits()
	if int64(len(data)) == 0 || int64(len(data)) > lim.MaxUploadBytes {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowFn()
	s.pruneLocked(now)
	e, ok := s.slots[token]
	if !ok || !e.upload || e.ready {
		return false
	}
	for s.bytes+int64(len(data)) > lim.MaxBytes && len(s.order) > 1 {
		if !s.evictOldestExceptLocked(token) {
			break
		}
	}
	if s.bytes+int64(len(data)) > lim.MaxBytes {
		return false
	}
	e.data = append([]byte(nil), data...)
	e.contentType = "image/jpeg"
	e.ext = "jpg"
	e.ready = true
	s.bytes += int64(len(e.data))
	return true
}

// TakeUpload removes an upload slot and returns its data if it was filled.
func (s *Store) TakeUpload(token string) ([]byte, bool) {
	if !IsValidToken(token) {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.nowFn())
	e, ok := s.slots[token]
	if !ok || !e.upload {
		return nil, false
	}
	delete(s.slots, token)
	s.bytes -= int64(len(e.data))
	if s.bytes < 0 {
		s.bytes = 0
	}
	for i, tok := range s.order {
		if tok == token {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	if !e.ready || len(e.data) == 0 {
		return nil, false
	}
	return append([]byte(nil), e.data...), true
}

// PutPreview stores a preview image and returns its token, content type, and extension.
func (s *Store) PutPreview(data []byte) (token, contentType, ext string, expiresAt time.Time, err error) {
	lim := s.Limits()
	if int64(len(data)) == 0 || int64(len(data)) > lim.MaxPreviewBytes {
		return "", "", "", time.Time{}, errors.New("image exceeds preview size limit")
	}
	ct, ext, ok := DetectImage(data)
	if !ok {
		return "", "", "", time.Time{}, errors.New("unsupported image format")
	}
	tok, err := newToken()
	if err != nil {
		return "", "", "", time.Time{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowFn()
	s.pruneLocked(now)
	if !s.makeRoomLocked(lim, int64(len(data))) {
		return "", "", "", time.Time{}, errors.New("devmedia storage is full")
	}
	exp := now.Add(lim.TTL)
	s.slots[tok] = &slot{
		token:       tok,
		ready:       true,
		data:        append([]byte(nil), data...),
		contentType: ct,
		ext:         ext,
		expiresAt:   exp,
	}
	s.order = append(s.order, tok)
	s.bytes += int64(len(data))
	return tok, ct, ext, exp, nil
}

// GetPreview returns a copy of a live preview image.
func (s *Store) GetPreview(token string) ([]byte, string, bool) {
	if !IsValidToken(token) {
		return nil, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.nowFn())
	e, ok := s.slots[token]
	if !ok || e.upload || !e.ready || len(e.data) == 0 {
		return nil, "", false
	}
	return append([]byte(nil), e.data...), e.contentType, true
}

// DeletePreview removes a preview slot early.
func (s *Store) DeletePreview(token string) {
	if !IsValidToken(token) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.slots[token]
	if !ok || e.upload {
		return
	}
	s.bytes -= int64(len(e.data))
	delete(s.slots, token)
	for i, tok := range s.order {
		if tok == token {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	if s.bytes < 0 {
		s.bytes = 0
	}
}

package devmedia

import (
	"bytes"
	"testing"
	"time"
)

func jpegBytes(n int) []byte {
	b := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	for len(b) < n {
		b = append(b, 0x00)
	}
	return b
}

func TestStoreUploadOneShot(t *testing.T) {
	s := NewStore(DefaultLimits)
	tok, _, err := s.CreateUploadSlot()
	if err != nil || !IsValidToken(tok) {
		t.Fatalf("CreateUploadSlot: %q %v", tok, err)
	}
	if !s.HasUploadSlot(tok) {
		t.Fatal("slot missing after create")
	}
	if data, ok := s.TakeUpload(tok); ok || len(data) != 0 {
		t.Fatal("empty slot must not return data")
	}
	// TakeUpload deletes the pending slot; create a fresh one.
	tok, _, err = s.CreateUploadSlot()
	if err != nil {
		t.Fatal(err)
	}
	img := jpegBytes(128)
	if !s.PutUpload(tok, img) {
		t.Fatal("PutUpload failed")
	}
	if s.PutUpload(tok, img) {
		t.Fatal("second PutUpload must fail")
	}
	got, ok := s.TakeUpload(tok)
	if !ok || !bytes.Equal(got, img) {
		t.Fatalf("TakeUpload=%d ok=%v", len(got), ok)
	}
	if _, ok := s.TakeUpload(tok); ok {
		t.Fatal("upload must be one-shot")
	}
}

func TestStoreUploadLimitsAndExpiry(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxUploadBytes = 1024
	lim.TTL = time.Second
	now := time.Unix(1000, 0)
	s := NewStore(func() Limits { return lim })
	s.nowFn = func() time.Time { return now }
	tok, exp, err := s.CreateUploadSlot()
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Equal(now.Add(time.Second)) {
		t.Fatalf("exp=%v", exp)
	}
	if s.PutUpload(tok, jpegBytes(2048)) {
		t.Fatal("oversized upload must fail")
	}
	now = now.Add(2 * time.Second)
	if s.HasUploadSlot(tok) {
		t.Fatal("expired upload slot must be pruned")
	}
}

func TestStorePreviewAndMagicBytes(t *testing.T) {
	s := NewStore(DefaultLimits)
	for _, tc := range []struct {
		data []byte
		ct   string
		ext  string
	}{
		{[]byte{0xFF, 0xD8, 0xFF, 0x00}, "image/jpeg", "jpg"},
		{[]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, "image/png", "png"},
		{[]byte("GIF89a"), "image/gif", "gif"},
		{[]byte("BM"), "image/bmp", "bmp"},
		{[]byte("RIFF\x00\x00\x00\x00WEBP"), "image/webp", "webp"},
	} {
		ct, ext, ok := DetectImage(tc.data)
		if !ok || ct != tc.ct || ext != tc.ext {
			t.Fatalf("DetectImage(%x)=%q,%q,%v", tc.data, ct, ext, ok)
		}
	}
	if _, _, ok := DetectImage([]byte("not an image")); ok {
		t.Fatal("invalid image accepted")
	}
	img := jpegBytes(256)
	tok, ct, ext, exp, err := s.PutPreview(img)
	if err != nil || ct != "image/jpeg" || ext != "jpg" || exp.IsZero() {
		t.Fatalf("PutPreview: tok=%q ct=%q ext=%q err=%v", tok, ct, ext, err)
	}
	got, gotCT, ok := s.GetPreview(tok)
	if !ok || gotCT != "image/jpeg" || !bytes.Equal(got, img) {
		t.Fatalf("GetPreview failed: len=%d ct=%q ok=%v", len(got), gotCT, ok)
	}
	s.DeletePreview(tok)
	if _, _, ok := s.GetPreview(tok); ok {
		t.Fatal("deleted preview still present")
	}
}

func TestPutUploadEvictsNewerSlotsWhenTargetIsOldest(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxSlots = 4
	lim.MaxBytes = 1024
	lim.MaxUploadBytes = 1024
	lim.MaxPreviewBytes = 1024
	s := NewStore(func() Limits { return lim })
	uploadTok, _, err := s.CreateUploadSlot()
	if err != nil {
		t.Fatal(err)
	}
	p1, _, _, _, err := s.PutPreview(jpegBytes(400))
	if err != nil {
		t.Fatal(err)
	}
	p2, _, _, _, err := s.PutPreview(jpegBytes(400))
	if err != nil {
		t.Fatal(err)
	}
	if !s.PutUpload(uploadTok, jpegBytes(500)) {
		t.Fatal("PutUpload must evict another slot even when target is oldest")
	}
	if _, _, ok := s.GetPreview(p1); ok {
		t.Fatal("oldest preview should have been evicted")
	}
	if _, _, ok := s.GetPreview(p2); !ok {
		t.Fatal("newer preview should remain")
	}
	got, ok := s.TakeUpload(uploadTok)
	if !ok || len(got) != 500 {
		t.Fatalf("upload slot data lost: ok=%v len=%d", ok, len(got))
	}
}

func TestStoreMaxSlotsEvictsOldest(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxSlots = 2
	lim.MaxBytes = 1024 * 1024
	s := NewStore(func() Limits { return lim })
	t1, _, _ := s.CreateUploadSlot()
	t2, _, _ := s.CreateUploadSlot()
	t3, _, _ := s.CreateUploadSlot()
	if s.HasUploadSlot(t1) {
		t.Fatal("oldest slot should be evicted")
	}
	if !s.HasUploadSlot(t2) || !s.HasUploadSlot(t3) {
		t.Fatal("newer slots should remain")
	}
}

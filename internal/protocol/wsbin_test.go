package protocol

import (
	"bytes"
	"testing"
)

func TestWSBinaryV2RoundTrip(t *testing.T) {
	payload := []byte{1, 2, 3, 4, 5}
	frame, err := EncodeWSBinaryV2(WSBinaryTypeOpus, 0x11223344, payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(frame) != WSBinaryHeaderV2Size+len(payload) {
		t.Fatalf("frame len=%d", len(frame))
	}
	got, err := DecodeWSBinaryV2(frame)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 || got.Type != WSBinaryTypeOpus || got.Timestamp != 0x11223344 || !bytes.Equal(got.Payload, payload) {
		t.Fatalf("unexpected %+v", got)
	}
	empty, err := EncodeWSBinaryV2(WSBinaryTypeJSON, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err = DecodeWSBinaryV2(empty)
	if err != nil || len(got.Payload) != 0 || got.Type != WSBinaryTypeJSON {
		t.Fatalf("empty payload: %+v err=%v", got, err)
	}
}

func TestWSBinaryV2RejectsInvalid(t *testing.T) {
	valid, _ := EncodeWSBinaryV2(WSBinaryTypeOpus, 10, []byte{1, 2, 3})
	cases := map[string][]byte{
		"short":       valid[:10],
		"truncated":   valid[:len(valid)-1],
		"trailing":    append(append([]byte(nil), valid...), 9),
		"bad_version": func() []byte { b := append([]byte(nil), valid...); b[1] = 3; return b }(),
		"overflow_hdr": func() []byte {
			b := append([]byte(nil), valid...)
			b[12], b[13], b[14], b[15] = 0xff, 0xff, 0xff, 0xff
			return b
		}(),
	}
	for name, b := range cases {
		if _, err := DecodeWSBinaryV2(b); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestWSBinaryV3RoundTrip(t *testing.T) {
	payload := []byte("hello")
	frame, err := EncodeWSBinaryV3(WSBinaryTypeJSON, payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(frame) != WSBinaryHeaderV3Size+len(payload) {
		t.Fatalf("frame len=%d", len(frame))
	}
	got, err := DecodeWSBinaryV3(frame)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 3 || got.Type != WSBinaryTypeJSON || !bytes.Equal(got.Payload, payload) {
		t.Fatalf("unexpected %+v", got)
	}
}

func TestWSBinaryV3RejectsInvalid(t *testing.T) {
	valid, _ := EncodeWSBinaryV3(WSBinaryTypeOpus, []byte{1, 2, 3})
	cases := map[string][]byte{
		"short":     {1, 2},
		"truncated": valid[:len(valid)-1],
		"trailing":  append(append([]byte(nil), valid...), 0),
		"reserved":  func() []byte { b := append([]byte(nil), valid...); b[1] = 1; return b }(),
	}
	for name, b := range cases {
		if _, err := DecodeWSBinaryV3(b); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := EncodeWSBinaryV3(WSBinaryTypeOpus, make([]byte, 0x10000)); err == nil {
		t.Fatal("expected error for too-large v3 payload")
	}
}

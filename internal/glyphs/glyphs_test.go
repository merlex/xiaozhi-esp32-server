package glyphs

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

type synthGlyph struct {
	boxW, boxH uint16
	ofsX, ofsY int16
	advW       uint32
	bitmap     []byte
}

type synthCmap struct {
	kind       uint8
	start      uint32
	length     uint16
	glyphStart uint16
	unicodes   []uint16
	glyphOff8  []uint8
	glyphOff16 []uint16
}

// buildSynthCBIN builds a minimal valid LVGL CBIN v1 binary for tests.
func buildSynthCBIN(bpp int, glyphs []synthGlyph, cmaps []synthCmap) []byte {
	var buf []byte
	buf = append(buf, make([]byte, 28)...) // header
	dscOff := uint32(len(buf))
	binary.LittleEndian.PutUint32(buf[24:28], dscOff)
	buf = append(buf, make([]byte, 24)...) // dsc struct

	// Bitmaps section
	bitmapOff := uint32(len(buf)) - dscOff
	bitmapIdxs := make([]uint32, len(glyphs))
	for i, g := range glyphs {
		bitmapIdxs[i] = uint32(len(buf)) - (dscOff + bitmapOff)
		buf = append(buf, g.bitmap...)
	}

	// Glyph descriptors (16 bytes each)
	glyphDscOff := uint32(len(buf)) - dscOff
	for i, g := range glyphs {
		dsc := make([]byte, 16)
		binary.LittleEndian.PutUint32(dsc[0:4], bitmapIdxs[i])
		binary.LittleEndian.PutUint32(dsc[4:8], g.advW)
		binary.LittleEndian.PutUint16(dsc[8:10], g.boxW)
		binary.LittleEndian.PutUint16(dsc[10:12], g.boxH)
		binary.LittleEndian.PutUint16(dsc[12:14], uint16(g.ofsX))
		binary.LittleEndian.PutUint16(dsc[14:16], uint16(g.ofsY))
		buf = append(buf, dsc...)
	}

	// Cmap headers (20 bytes each) + trailing arrays
	cmapOff := uint32(len(buf)) - dscOff
	cmapBase := len(buf)
	buf = append(buf, make([]byte, len(cmaps)*20)...)
	for i, cm := range cmaps {
		var unicodeRel, glyphRel uint32
		if len(cm.unicodes) > 0 {
			unicodeRel = uint32(len(buf) - cmapBase)
			for _, u := range cm.unicodes {
				b := make([]byte, 2)
				binary.LittleEndian.PutUint16(b, u)
				buf = append(buf, b...)
			}
		}
		if len(cm.glyphOff8) > 0 {
			glyphRel = uint32(len(buf) - cmapBase)
			buf = append(buf, cm.glyphOff8...)
		} else if len(cm.glyphOff16) > 0 {
			glyphRel = uint32(len(buf) - cmapBase)
			for _, goff := range cm.glyphOff16 {
				b := make([]byte, 2)
				binary.LittleEndian.PutUint16(b, goff)
				buf = append(buf, b...)
			}
		}
		p := cmapBase + i*20
		binary.LittleEndian.PutUint32(buf[p:p+4], cm.start)
		binary.LittleEndian.PutUint16(buf[p+4:p+6], cm.length)
		binary.LittleEndian.PutUint16(buf[p+6:p+8], cm.glyphStart)
		binary.LittleEndian.PutUint32(buf[p+8:p+12], unicodeRel)
		binary.LittleEndian.PutUint32(buf[p+12:p+16], glyphRel)
		binary.LittleEndian.PutUint16(buf[p+16:p+18], uint16(len(cm.unicodes)))
		buf[p+18] = cm.kind
	}

	binary.LittleEndian.PutUint32(buf[dscOff:dscOff+4], bitmapOff)
	binary.LittleEndian.PutUint32(buf[dscOff+4:dscOff+8], glyphDscOff)
	binary.LittleEndian.PutUint32(buf[dscOff+8:dscOff+12], cmapOff)
	bitfield := uint16(len(cmaps)&0x1FF) | uint16((bpp&0xF)<<9)
	binary.LittleEndian.PutUint16(buf[dscOff+18:dscOff+20], bitfield)
	buf[dscOff+20] = 0 // stride
	return buf
}

func TestCbinAllFourCmapFormats(t *testing.T) {
	glyphs := []synthGlyph{
		{}, // glyph_id 0 reserved
		{boxW: 2, boxH: 2, advW: 16, bitmap: []byte{0x12, 0x34}},
		{boxW: 2, boxH: 2, advW: 16, bitmap: []byte{0x56, 0x78}},
		{boxW: 2, boxH: 2, advW: 16, bitmap: []byte{0x9A, 0xBC}},
		{boxW: 2, boxH: 2, advW: 16, bitmap: []byte{0xDE, 0xF0}},
	}
	cmaps := []synthCmap{
		{kind: cmapFormat0Tiny, start: 0x0041, length: 1, glyphStart: 1},
		{kind: cmapFormat0Full, start: 0x0042, length: 2, glyphStart: 1, glyphOff8: []uint8{0, 1}},
		{kind: cmapSparseTiny, start: 0x4E00, length: 100, glyphStart: 3, unicodes: []uint16{5, 20}},
		{kind: cmapSparseFull, start: 0x20000, length: 100, glyphStart: 1, unicodes: []uint16{10, 11}, glyphOff16: []uint16{2, 3}},
	}
	raw := buildSynthCBIN(4, glyphs, cmaps)
	font, err := ParseCbinFont(raw)
	if err != nil {
		t.Fatal(err)
	}
	if gid := font.GlyphID(0x0041); gid != 1 {
		t.Fatalf("format0_tiny gid=%d, want 1", gid)
	}
	if gid := font.GlyphID(0x0043); gid != 2 {
		t.Fatalf("format0_full gid=%d, want 2", gid)
	}
	if gid := font.GlyphID(0x4E05); gid != 3 {
		t.Fatalf("sparse_tiny gid=%d, want 3", gid)
	}
	if gid := font.GlyphID(0x2000B); gid != 4 {
		t.Fatalf("sparse_full gid=%d, want 4", gid)
	}
	if gid := font.GlyphID(0x2000C); gid != 0 {
		t.Fatalf("missing codepoint gid=%d, want 0", gid)
	}
	item, n, ok := font.Glyph(0x2000B)
	if !ok || n != 2 {
		t.Fatalf("Glyph failed: ok=%v n=%d", ok, n)
	}
	dec, err := base64.StdEncoding.DecodeString(item.Bitmap)
	if err != nil || len(dec) != 2 || dec[0] != 0xDE || dec[1] != 0xF0 {
		t.Fatalf("bad bitmap: %x err=%v", dec, err)
	}
}

func TestProviderBuildPayloadLimitsAndSecurity(t *testing.T) {
	dir := t.TempDir()
	glyphs := []synthGlyph{
		{},
		{boxW: 4, boxH: 4, advW: 16, bitmap: make([]byte, 8)}, // 8 bytes at 4bpp
		{boxW: 4, boxH: 4, advW: 16, bitmap: make([]byte, 8)},
		{boxW: 65, boxH: 4, advW: 16, bitmap: make([]byte, 130)}, // invalid boxW > 64
	}
	cmaps := []synthCmap{
		{kind: cmapFormat0Tiny, start: 0x20BB7, length: 3, glyphStart: 1}, // 𠮷, 𠮸, invalid
	}
	shardPath := filepath.Join(dir, "s1.bin")
	if err := os.WriteFile(shardPath, buildSynthCBIN(4, glyphs, cmaps), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink escaping root must be rejected.
	outside := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(outside, buildSynthCBIN(4, glyphs, cmaps), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape.bin")); err != nil {
		t.Fatal(err)
	}

	manifest := map[string]any{
		"bundle_id": "noto-v1",
		"charsets": map[string]any{
			"basic":  nil, // nullable charset must be skipped cleanly
			"common": map[string]any{"codepoints": []uint32{0x0041}},
		},
		"profiles": []map[string]any{{"size": 20, "bpp": 4}},
		"shards": []map[string]any{
			{"id": "s1", "ranges": [][2]uint32{{0x20BB7, 0x20BB9}}, "profiles": map[string]string{"20_4": "s1.bin"}},
			{"id": "esc", "ranges": [][2]uint32{{0x20BC0, 0x20BC0}}, "profiles": map[string]string{"20_4": "escape.bin"}},
			{"id": "trav", "ranges": [][2]uint32{{0x20BC1, 0x20BC1}}, "profiles": map[string]string{"20_4": "../outside.bin"}},
		},
	}
	mb, _ := json.Marshal(manifest)
	mp := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(mp, mb, 0o644); err != nil {
		t.Fatal(err)
	}

	prov := NewProvider([]string{mp}, 64, 10, nil) // bitmap cap=10 fits only 1 glyph of 8 bytes
	tf := &protocol.TextFont{Bundle: "noto-v1", Charset: "common", Size: 20, BPP: 4}
	if !prov.Supports(tf) {
		t.Fatal("expected bundle/profile to be supported")
	}
	// Built-in 'A' and control chars ignored; second glyph skipped by bitmap cap.
	gp := prov.BuildPayload(tf, "\x01A\U00020BB7\U00020BB8\U00020BB9")
	if gp == nil || gp.V != 1 || len(gp.Glyphs) != 1 || gp.Glyphs[0].Codepoint != 0x20BB7 {
		t.Fatalf("unexpected glyph payload: %+v", gp)
	}
	// Traversal & symlink escape shards return nil without panic.
	if got := prov.BuildPayload(tf, "\U00020BC0\U00020BC1"); got != nil {
		t.Fatalf("expected nil for escaped shards, got %+v", got)
	}
	// Corrupt CBIN must fail cleanly without panic.
	if _, err := ParseCbinFont([]byte("bad")); err == nil {
		t.Fatal("expected error for truncated CBIN")
	}
}

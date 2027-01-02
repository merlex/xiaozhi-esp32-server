package glyphs

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

const (
	cmapFormat0Full   = 0
	cmapSparseFull    = 1
	cmapFormat0Tiny   = 2
	cmapSparseTiny    = 3
	bitmapFormatPlain = 0

	// MaxShardBytes bounds how large a single CBIN shard file may be loaded.
	MaxShardBytes = 64 * 1024 * 1024
)

type cbinCmap struct {
	start       uint32
	length      uint32
	glyphStart  uint32
	unicodeAbs  uint64
	glyphOffAbs uint64
	count       uint16
	kind        uint8
}

// CbinFont is a read-only, bounds-checked parser for LVGL CBIN v1 fonts.
type CbinFont struct {
	data        []byte
	bitmapAbs   uint64
	glyphDscAbs uint64
	cmapAbs     uint64
	bpp         int
	bitmapFmt   int
	stride      uint8
	cmaps       []cbinCmap
}

// ParseCbinFont parses and validates a CBIN v1 byte slice.
func ParseCbinFont(data []byte) (*CbinFont, error) {
	if len(data) < 28 {
		return nil, fmt.Errorf("cbin truncated: len=%d", len(data))
	}
	dsc := uint64(binary.LittleEndian.Uint32(data[24:28]))
	if dsc+21 > uint64(len(data)) {
		return nil, fmt.Errorf("cbin dsc out of bounds: dsc=%d len=%d", dsc, len(data))
	}
	bitmapOff := uint64(binary.LittleEndian.Uint32(data[dsc : dsc+4]))
	glyphDscOff := uint64(binary.LittleEndian.Uint32(data[dsc+4 : dsc+8]))
	cmapOff := uint64(binary.LittleEndian.Uint32(data[dsc+8 : dsc+12]))
	bitfield := binary.LittleEndian.Uint16(data[dsc+18 : dsc+20])
	stride := data[dsc+20]

	f := &CbinFont{
		data:        data,
		bitmapAbs:   dsc + bitmapOff,
		glyphDscAbs: dsc + glyphDscOff,
		cmapAbs:     dsc + cmapOff,
		bpp:         int((bitfield >> 9) & 0x0F),
		bitmapFmt:   int((bitfield >> 14) & 0x03),
		stride:      stride,
	}
	if f.bpp != 1 && f.bpp != 4 {
		return nil, fmt.Errorf("unsupported cbin bpp=%d", f.bpp)
	}
	if f.bitmapFmt != bitmapFormatPlain {
		return nil, fmt.Errorf("unsupported cbin bitmap_format=%d", f.bitmapFmt)
	}
	if f.stride != 0 {
		return nil, fmt.Errorf("unsupported cbin stride=%d", f.stride)
	}

	cmapCount := int(bitfield & 0x1FF)
	if f.bitmapAbs > uint64(len(data)) || f.glyphDscAbs > uint64(len(data)) || f.cmapAbs > uint64(len(data)) {
		return nil, fmt.Errorf("cbin section offset out of bounds")
	}
	tableEnd := f.cmapAbs + uint64(cmapCount)*20
	if tableEnd < f.cmapAbs || tableEnd > uint64(len(data)) {
		return nil, fmt.Errorf("cbin cmap table out of bounds")
	}

	f.cmaps = make([]cbinCmap, 0, cmapCount)
	ptr := f.cmapAbs
	for range cmapCount {
		start := binary.LittleEndian.Uint32(data[ptr : ptr+4])
		length := uint32(binary.LittleEndian.Uint16(data[ptr+4 : ptr+6]))
		glyphStart := uint32(binary.LittleEndian.Uint16(data[ptr+6 : ptr+8]))
		unicodeOff := uint64(binary.LittleEndian.Uint32(data[ptr+8 : ptr+12]))
		glyphOff := uint64(binary.LittleEndian.Uint32(data[ptr+12 : ptr+16]))
		count := binary.LittleEndian.Uint16(data[ptr+16 : ptr+18])
		kind := data[ptr+18]
		ptr += 20

		if kind > cmapSparseTiny {
			return nil, fmt.Errorf("unsupported cbin cmap kind=%d", kind)
		}
		var unicodeAbs, glyphOffAbs uint64
		if unicodeOff != 0 {
			unicodeAbs = f.cmapAbs + unicodeOff
			if unicodeAbs < f.cmapAbs || unicodeAbs+uint64(count)*2 > uint64(len(data)) {
				return nil, fmt.Errorf("cbin cmap unicode list out of bounds")
			}
		}
		if glyphOff != 0 {
			glyphOffAbs = f.cmapAbs + glyphOff
			var need uint64
			switch kind {
			case cmapFormat0Full:
				need = uint64(length)
			case cmapSparseFull:
				need = uint64(count) * 2
			}
			if glyphOffAbs < f.cmapAbs || glyphOffAbs+need > uint64(len(data)) {
				return nil, fmt.Errorf("cbin cmap glyph offset table out of bounds")
			}
		}
		f.cmaps = append(f.cmaps, cbinCmap{
			start:       start,
			length:      length,
			glyphStart:  glyphStart,
			unicodeAbs:  unicodeAbs,
			glyphOffAbs: glyphOffAbs,
			count:       count,
			kind:        kind,
		})
	}
	return f, nil
}

// BPP returns the font bits-per-pixel (1 or 4).
func (f *CbinFont) BPP() int { return f.bpp }

func (f *CbinFont) sparseIndex(cm cbinCmap, rel uint32) int {
	if cm.unicodeAbs == 0 || cm.count == 0 || rel > 0xFFFF {
		return -1
	}
	target := uint16(rel)
	n := int(cm.count)
	idx := sort.Search(n, func(i int) bool {
		off := cm.unicodeAbs + uint64(i)*2
		return binary.LittleEndian.Uint16(f.data[off:off+2]) >= target
	})
	if idx < n {
		off := cm.unicodeAbs + uint64(idx)*2
		if binary.LittleEndian.Uint16(f.data[off:off+2]) == target {
			return idx
		}
	}
	return -1
}

// GlyphID looks up the CBIN glyph id for codepoint (0 if missing).
func (f *CbinFont) GlyphID(codepoint uint32) uint32 {
	for _, cm := range f.cmaps {
		if codepoint < cm.start {
			continue
		}
		rel := codepoint - cm.start
		if rel >= cm.length {
			continue
		}
		switch cm.kind {
		case cmapFormat0Tiny:
			return cm.glyphStart + rel
		case cmapFormat0Full:
			if cm.glyphOffAbs != 0 {
				off := uint64(f.data[cm.glyphOffAbs+uint64(rel)])
				return cm.glyphStart + uint32(off)
			}
			return cm.glyphStart + rel
		case cmapSparseTiny:
			idx := f.sparseIndex(cm, rel)
			if idx >= 0 {
				return cm.glyphStart + uint32(idx)
			}
		case cmapSparseFull:
			idx := f.sparseIndex(cm, rel)
			if idx >= 0 {
				if cm.glyphOffAbs != 0 {
					p := cm.glyphOffAbs + uint64(idx)*2
					return cm.glyphStart + uint32(binary.LittleEndian.Uint16(f.data[p:p+2]))
				}
				return cm.glyphStart + uint32(idx)
			}
		}
	}
	return 0
}

// Glyph returns a wire-ready protocol.GlyphItem for codepoint, or (item, 0, false) if missing/invalid.
func (f *CbinFont) Glyph(codepoint uint32) (protocol.GlyphItem, int, bool) {
	gid := f.GlyphID(codepoint)
	if gid == 0 {
		return protocol.GlyphItem{}, 0, false
	}
	off := f.glyphDscAbs + uint64(gid)*16
	if off < f.glyphDscAbs || off+16 > uint64(len(f.data)) {
		return protocol.GlyphItem{}, 0, false
	}
	bitmapIdx := uint64(binary.LittleEndian.Uint32(f.data[off : off+4]))
	advW := binary.LittleEndian.Uint32(f.data[off+4 : off+8])
	boxW := binary.LittleEndian.Uint16(f.data[off+8 : off+10])
	boxH := binary.LittleEndian.Uint16(f.data[off+10 : off+12])
	ofsX := int16(binary.LittleEndian.Uint16(f.data[off+12 : off+14]))
	ofsY := int16(binary.LittleEndian.Uint16(f.data[off+14 : off+16]))
	if boxW > 64 || boxH > 64 {
		return protocol.GlyphItem{}, 0, false
	}
	byteCount := (int(boxW)*int(boxH)*f.bpp + 7) / 8
	start := f.bitmapAbs + bitmapIdx
	end := start + uint64(byteCount)
	if start < f.bitmapAbs || end < start || end > uint64(len(f.data)) {
		return protocol.GlyphItem{}, 0, false
	}
	bitmap := ""
	if byteCount > 0 {
		bitmap = base64.StdEncoding.EncodeToString(f.data[start:end])
	}
	return protocol.GlyphItem{
		Codepoint: codepoint,
		AdvW:      advW,
		BoxW:      boxW,
		BoxH:      boxH,
		OfsX:      ofsX,
		OfsY:      ofsY,
		Bitmap:    bitmap,
	}, byteCount, true
}

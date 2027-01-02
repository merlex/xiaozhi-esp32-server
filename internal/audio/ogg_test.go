package audio

import (
	"bytes"
	"encoding/binary"
	"testing"
)

type parsedOggPage struct {
	headerType byte
	granulePos uint64
	serial     uint32
	seq        uint32
	segs       []byte
	packet     []byte
}

func parseOggPages(t *testing.T, data []byte) []parsedOggPage {
	t.Helper()
	var pages []parsedOggPage
	off := 0
	for off < len(data) {
		if off+27 > len(data) {
			t.Fatalf("truncated ogg header at %d", off)
		}
		if string(data[off:off+4]) != "OggS" {
			t.Fatalf("missing OggS magic at %d", off)
		}
		if data[off+4] != 0 {
			t.Fatalf("invalid ogg version %d", data[off+4])
		}
		segCount := int(data[off+26])
		if off+27+segCount > len(data) {
			t.Fatalf("truncated seg table at %d", off)
		}
		segs := data[off+27 : off+27+segCount]
		bodyLen := 0
		for _, s := range segs {
			bodyLen += int(s)
		}
		end := off + 27 + segCount + bodyLen
		if end > len(data) {
			t.Fatalf("truncated page body at %d", off)
		}
		// Verify CRC-32.
		rawCopy := append([]byte(nil), data[off:end]...)
		gotCRC := binary.LittleEndian.Uint32(rawCopy[22:26])
		rawCopy[22], rawCopy[23], rawCopy[24], rawCopy[25] = 0, 0, 0, 0
		if wantCRC := oggCRC32(rawCopy); gotCRC != wantCRC {
			t.Fatalf("page %d CRC mismatch: got %08x want %08x", len(pages), gotCRC, wantCRC)
		}
		pages = append(pages, parsedOggPage{
			headerType: data[off+5],
			granulePos: binary.LittleEndian.Uint64(data[off+6 : off+14]),
			serial:     binary.LittleEndian.Uint32(data[off+14 : off+18]),
			seq:        binary.LittleEndian.Uint32(data[off+18 : off+22]),
			segs:       segs,
			packet:     data[off+27+segCount : end],
		})
		off = end
	}
	return pages
}

func TestOggOpusWriterStructureAndLacing(t *testing.T) {
	w := NewOggOpusWriter(16000)
	pkt1 := bytes.Repeat([]byte{0x78}, 255) // exact multiple of 255 -> trailing 0 segment
	pkt2 := bytes.Repeat([]byte{0x79}, 300) // 255 + 45
	if err := w.WritePacket(pkt1, 60); err != nil {
		t.Fatal(err)
	}
	if err := w.WritePacket(pkt2, 60); err != nil {
		t.Fatal(err)
	}
	out, err := w.Close()
	if err != nil {
		t.Fatal(err)
	}

	pages := parseOggPages(t, out)
	if len(pages) != 4 {
		t.Fatalf("got %d pages, want 4", len(pages))
	}
	// Page 0: OpusHead (BOS, granule=0, mono, 16kHz, pre-skip=312)
	if pages[0].headerType != oggHeaderFlagBOS || pages[0].granulePos != 0 {
		t.Fatalf("bad OpusHead flags/granule: %+v", pages[0])
	}
	if len(pages[0].packet) != 19 || string(pages[0].packet[0:8]) != "OpusHead" {
		t.Fatalf("bad OpusHead packet: %q", pages[0].packet)
	}
	if pages[0].packet[9] != 1 {
		t.Fatalf("OpusHead must be mono, got %d", pages[0].packet[9])
	}
	if sr := binary.LittleEndian.Uint32(pages[0].packet[12:16]); sr != 16000 {
		t.Fatalf("OpusHead sample rate = %d, want 16000", sr)
	}
	if preSkip := binary.LittleEndian.Uint16(pages[0].packet[10:12]); preSkip != 312 {
		t.Fatalf("OpusHead pre-skip = %d, want 312", preSkip)
	}
	// Page 1: OpusTags (granule=0)
	if pages[1].granulePos != 0 || string(pages[1].packet[0:8]) != "OpusTags" {
		t.Fatalf("bad OpusTags page: %+v", pages[1])
	}
	// Page 2: exact 255-byte packet must have [255, 0] lacing.
	if !bytes.Equal(pages[2].segs, []byte{255, 0}) {
		t.Fatalf("255-byte lacing = %v, want [255 0]", pages[2].segs)
	}
	if pages[2].granulePos != 60*48 {
		t.Fatalf("page 2 granule = %d, want %d", pages[2].granulePos, 60*48)
	}
	// Page 3: EOS, 300-byte packet lacing [255, 45], granule = 120*48.
	if pages[3].headerType != oggHeaderFlagEOS {
		t.Fatalf("last page missing EOS: %d", pages[3].headerType)
	}
	if !bytes.Equal(pages[3].segs, []byte{255, 45}) {
		t.Fatalf("300-byte lacing = %v, want [255 45]", pages[3].segs)
	}
	if pages[3].granulePos != 120*48 {
		t.Fatalf("page 3 granule = %d, want %d", pages[3].granulePos, 120*48)
	}
}

func TestOggOpusWriterValidation(t *testing.T) {
	w := NewOggOpusWriter(16000)
	if _, err := w.Close(); err == nil {
		t.Fatal("closing empty stream must fail")
	}
	if err := w.WritePacket(nil, 60); err == nil {
		t.Fatal("empty packet must fail")
	}
	if err := w.WritePacket(make([]byte, MaxOggOpusPacketBytes+1), 60); err == nil {
		t.Fatal("oversized packet must fail")
	}
	if err := w.WritePacket([]byte{0x78}, 0); err == nil {
		t.Fatal("zero duration must fail")
	}
}

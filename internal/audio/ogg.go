package audio

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
)

const (
	// MaxOggOpusPacketBytes matches ogg_demuxer.cc packet buffer limit.
	MaxOggOpusPacketBytes = 2048
	opusPreSkipSamples48k = 312
	oggHeaderFlagCont     = 0x01
	oggHeaderFlagBOS      = 0x02
	oggHeaderFlagEOS      = 0x04
	oggVendorString       = "xiaozhi-go"
)

// oggCRC32Table is the non-reflected MSB-first CRC-32 table with polynomial 0x04c11db7 (RFC 3533).
var oggCRC32Table = func() [256]uint32 {
	var t [256]uint32
	for i := range 256 {
		r := uint32(i) << 24
		for range 8 {
			if r&0x80000000 != 0 {
				r = (r << 1) ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		t[i] = r
	}
	return t
}()

func oggCRC32(data []byte) uint32 {
	var crc uint32
	for _, b := range data {
		crc = (crc << 8) ^ oggCRC32Table[byte(crc>>24)^b]
	}
	return crc
}

// OggOpusWriter muxes mono Opus packets into a single logical Ogg Opus stream
// compliant with RFC 3533/7845 and xiaozhi-esp32's ogg_demuxer.cc.
type OggOpusWriter struct {
	buf          bytes.Buffer
	serial       uint32
	pageSeq      uint32
	granulePos   uint64
	inputSR      uint32
	packets      int
	headersWrote bool
	closed       bool
	pending      []byte
	pendingDurMS int
	hasPending   bool
}

// NewOggOpusWriter creates a writer for mono Opus frames with the given input sample rate (16000 or 24000).
func NewOggOpusWriter(inputSampleRate int) *OggOpusWriter {
	return &OggOpusWriter{
		serial:  rand.Uint32(),
		inputSR: uint32(inputSampleRate),
	}
}

func (w *OggOpusWriter) writeHeaders() {
	if w.headersWrote {
		return
	}
	w.headersWrote = true

	// OpusHead (RFC 7845 §5.1): 19 bytes, mono, pre-skip=312, output gain=0, mapping family=0.
	head := make([]byte, 19)
	copy(head[0:8], "OpusHead")
	head[8] = 1 // version
	head[9] = 1 // mono
	binary.LittleEndian.PutUint16(head[10:12], opusPreSkipSamples48k)
	binary.LittleEndian.PutUint32(head[12:16], w.inputSR)
	binary.LittleEndian.PutUint16(head[16:18], 0) // gain
	head[18] = 0                                  // channel mapping family
	w.writePage(head, oggHeaderFlagBOS, 0)

	// OpusTags (RFC 7845 §5.2): magic + vendor length + vendor + 0 user comments.
	tags := make([]byte, 8+4+len(oggVendorString)+4)
	copy(tags[0:8], "OpusTags")
	binary.LittleEndian.PutUint32(tags[8:12], uint32(len(oggVendorString)))
	copy(tags[12:12+len(oggVendorString)], oggVendorString)
	binary.LittleEndian.PutUint32(tags[12+len(oggVendorString):], 0)
	w.writePage(tags, 0, 0)
}

// WritePacket queues one mono Opus packet with the given duration in milliseconds.
func (w *OggOpusWriter) WritePacket(pkt []byte, frameDurMS int) error {
	if w.closed {
		return fmt.Errorf("ogg writer is closed")
	}
	if len(pkt) == 0 {
		return fmt.Errorf("empty opus packet")
	}
	if len(pkt) > MaxOggOpusPacketBytes {
		return fmt.Errorf("opus packet length %d exceeds limit %d", len(pkt), MaxOggOpusPacketBytes)
	}
	if frameDurMS <= 0 || frameDurMS > 120 {
		return fmt.Errorf("invalid opus frame duration %d ms", frameDurMS)
	}
	w.writeHeaders()

	if w.hasPending {
		w.granulePos += uint64(w.pendingDurMS) * 48
		w.writePage(w.pending, 0, w.granulePos)
	}
	w.pending = append(w.pending[:0], pkt...)
	w.pendingDurMS = frameDurMS
	w.hasPending = true
	w.packets++
	return nil
}

// Close finalizes the Ogg stream with an EOS page and returns the complete Ogg bytes.
func (w *OggOpusWriter) Close() ([]byte, error) {
	if w.closed {
		return w.buf.Bytes(), nil
	}
	if w.packets == 0 {
		return nil, fmt.Errorf("cannot close empty ogg opus stream")
	}
	w.closed = true
	if w.hasPending {
		w.granulePos += uint64(w.pendingDurMS) * 48
		w.writePage(w.pending, oggHeaderFlagEOS, w.granulePos)
		w.hasPending = false
		w.pending = nil
	}
	return w.buf.Bytes(), nil
}

// writePage writes a single-packet Ogg page with RFC 3533 multi-segment lacing.
// Packets whose length is a multiple of 255 emit a trailing 0-byte lacing value.
func (w *OggOpusWriter) writePage(packet []byte, headerType byte, granulePos uint64) {
	nFull := len(packet) / 255
	rem := len(packet) % 255
	segCount := nFull + 1
	segs := make([]byte, segCount)
	for i := range nFull {
		segs[i] = 255
	}
	segs[nFull] = byte(rem)

	page := make([]byte, 27+segCount+len(packet))
	copy(page[0:4], "OggS")
	page[4] = 0 // stream structure version
	page[5] = headerType
	binary.LittleEndian.PutUint64(page[6:14], granulePos)
	binary.LittleEndian.PutUint32(page[14:18], w.serial)
	binary.LittleEndian.PutUint32(page[18:22], w.pageSeq)
	// bytes 22..25 stay 0 while computing CRC
	page[26] = byte(segCount)
	copy(page[27:27+segCount], segs)
	copy(page[27+segCount:], packet)
	crc := oggCRC32(page)
	binary.LittleEndian.PutUint32(page[22:26], crc)

	w.pageSeq++
	w.buf.Write(page)
}

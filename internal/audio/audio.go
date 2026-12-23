package audio

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/hajimehoshi/go-mp3"
	"github.com/pion/opus"
)

// Decoder decodes wire audio frames into mono 16 kHz PCM16.
type Decoder interface {
	Decode(packet []byte) ([]int16, error)
}

// Encoder encodes mono 16 kHz PCM16 (60 ms = 960 samples) into a wire frame.
type Encoder interface {
	Encode(pcm []int16) ([]byte, error)
}

// OpusDecoder decodes Opus packets to 16 kHz mono PCM16 (pion/opus).
type OpusDecoder struct {
	dec opus.Decoder
	buf []int16
}

// NewOpusDecoder creates a decoder with 16 kHz mono output.
func NewOpusDecoder() (*OpusDecoder, error) {
	dec, err := opus.NewDecoderWithOutput(16000, 1)
	if err != nil {
		return nil, fmt.Errorf("opus decoder: %w", err)
	}
	return &OpusDecoder{dec: dec, buf: make([]int16, 1920)}, nil
}

// Decode decodes one Opus packet; returns mono PCM16 @16 kHz.
func (d *OpusDecoder) Decode(packet []byte) ([]int16, error) {
	if len(packet) == 0 {
		return nil, fmt.Errorf("empty opus packet")
	}
	n, err := d.dec.DecodeToInt16(packet, d.buf)
	if err != nil {
		return nil, err
	}
	if n <= 0 {
		return nil, nil
	}
	out := make([]int16, n)
	copy(out, d.buf[:n])
	return out, nil
}

// OpusEncoder encodes 16 kHz mono 60 ms PCM16 into SILK-wideband Opus packets.
type OpusEncoder struct {
	enc *opus.Encoder
}

// NewOpusEncoder creates a SILK wideband encoder (24 kbps, 60 ms frames).
func NewOpusEncoder() (*OpusEncoder, error) {
	enc, err := opus.NewEncoder(opus.WithBitrate(24000), opus.WithBandwidth(opus.BandwidthWideband))
	if err != nil {
		return nil, fmt.Errorf("opus encoder: %w", err)
	}
	return &OpusEncoder{enc: enc}, nil
}

// Encode encodes exactly 960 samples (60 ms @ 16 kHz) into an Opus packet.
func (e *OpusEncoder) Encode(pcm []int16) ([]byte, error) {
	if len(pcm) != 960 {
		return nil, fmt.Errorf("opus encoder requires 960 samples (60ms@16k), got %d", len(pcm))
	}
	out := make([]byte, 1275)
	n, err := e.enc.EncodeSILK(pcm, opus.BandwidthWideband, out)
	if err != nil {
		return nil, err
	}
	res := make([]byte, n)
	copy(res, out[:n])
	return res, nil
}

// BytesToInt16 converts little-endian s16le bytes to int16 samples.
func BytesToInt16(b []byte) []int16 {
	n := len(b) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
	}
	return out
}

// Int16ToBytes converts int16 samples to little-endian s16le bytes.
func Int16ToBytes(p []int16) []byte {
	out := make([]byte, len(p)*2)
	for i, s := range p {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

// Resample performs linear resampling between sample rates.
func Resample(pcm []int16, from, to int) []int16 {
	if len(pcm) == 0 || from == to || from <= 0 || to <= 0 {
		return pcm
	}
	ratio := float64(from) / float64(to)
	n := int(float64(len(pcm)) / ratio)
	if n <= 0 {
		return nil
	}
	out := make([]int16, n)
	for i := range out {
		pos := float64(i) * ratio
		i0 := int(pos)
		if i0 >= len(pcm) {
			i0 = len(pcm) - 1
		}
		i1 := i0 + 1
		if i1 >= len(pcm) {
			i1 = len(pcm) - 1
		}
		frac := pos - float64(i0)
		v := float64(pcm[i0])*(1-frac) + float64(pcm[i1])*frac
		out[i] = int16(v)
	}
	return out
}

// DecodeMP3 decodes MP3 bytes into mono PCM16 and its sample rate.
func DecodeMP3(data []byte) ([]int16, int, error) {
	dec, err := mp3.NewDecoder(bytes.NewReader(data))
	if err != nil {
		return nil, 0, fmt.Errorf("mp3 decoder: %w", err)
	}
	sr := dec.SampleRate()
	raw, err := io.ReadAll(dec)
	if err != nil {
		return nil, 0, fmt.Errorf("decode mp3: %w", err)
	}
	// go-mp3 output is always 16-bit little-endian stereo.
	frames := len(raw) / 4
	out := make([]int16, frames)
	for i := 0; i < frames; i++ {
		l := int32(int16(binary.LittleEndian.Uint16(raw[i*4:])))
		r := int32(int16(binary.LittleEndian.Uint16(raw[i*4+2:])))
		out[i] = int16((l + r) / 2)
	}
	return out, sr, nil
}

// EncodeWAV wraps mono 16-bit PCM into a RIFF/WAVE container.
func EncodeWAV(pcm []int16, sampleRate int) []byte {
	data := Int16ToBytes(pcm)
	buf := bytes.NewBuffer(make([]byte, 0, 44+len(data)))
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+len(data)))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(buf, binary.LittleEndian, uint16(1)) // mono
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, uint32(len(data)))
	buf.Write(data)
	return buf.Bytes()
}

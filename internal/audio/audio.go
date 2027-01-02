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
func NewOpusDecoder() (*OpusDecoder, error) { return NewOpusDecoderAt(16000) }

// NewOpusDecoderAt creates a decoder with the requested mono output sample rate.
func NewOpusDecoderAt(sampleRate int) (*OpusDecoder, error) {
	dec, err := opus.NewDecoderWithOutput(sampleRate, 1)
	if err != nil {
		return nil, fmt.Errorf("opus decoder: %w", err)
	}
	bufSize := sampleRate * 120 / 1000
	if bufSize < 1920 {
		bufSize = 1920
	}
	return &OpusDecoder{dec: dec, buf: make([]int16, bufSize)}, nil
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

// EncoderConfig configures OpusEncoder output format.
type EncoderConfig struct {
	SampleRate    int // 16000 | 24000
	FrameDuration int // 20 | 40 | 60 (ms)
	Bitrate       int // 0 (auto) | 6000..128000
}

// OpusEncoder encodes mono PCM16 into Opus packets (16 kHz SILK or 24 kHz SWB CELT).
type OpusEncoder struct {
	enc          *opus.Encoder
	cfg          EncoderConfig
	frameSamples int
	up           *upsample2x
	upBuf        []float32
	celtBuf      [][]byte
}

// NewOpusEncoder creates a SILK wideband encoder (24 kbps, 60 ms frames).
func NewOpusEncoder() (*OpusEncoder, error) {
	return NewOpusEncoderWithConfig(EncoderConfig{SampleRate: 16000, FrameDuration: 60, Bitrate: 24000})
}

// NewOpusEncoderWithConfig creates an encoder for the requested sample rate, frame duration and bitrate.
func NewOpusEncoderWithConfig(cfg EncoderConfig) (*OpusEncoder, error) {
	if cfg.SampleRate != 16000 && cfg.SampleRate != 24000 {
		return nil, fmt.Errorf("unsupported opus sample rate %d", cfg.SampleRate)
	}
	if cfg.FrameDuration != 20 && cfg.FrameDuration != 40 && cfg.FrameDuration != 60 {
		return nil, fmt.Errorf("unsupported opus frame duration %d", cfg.FrameDuration)
	}
	bitrate := cfg.Bitrate
	if bitrate == 0 {
		if cfg.SampleRate == 24000 {
			bitrate = 32000
		} else {
			bitrate = 24000
		}
	}
	if bitrate < 6000 || bitrate > 128000 {
		return nil, fmt.Errorf("unsupported opus bitrate %d", bitrate)
	}
	bw := opus.BandwidthWideband
	if cfg.SampleRate == 24000 {
		bw = opus.BandwidthSuperwideband
	}
	enc, err := opus.NewEncoder(opus.WithBitrate(bitrate), opus.WithBandwidth(bw))
	if err != nil {
		return nil, fmt.Errorf("opus encoder: %w", err)
	}
	cfg.Bitrate = bitrate
	e := &OpusEncoder{
		enc:          enc,
		cfg:          cfg,
		frameSamples: cfg.SampleRate * cfg.FrameDuration / 1000,
	}
	if cfg.SampleRate == 24000 {
		e.up = newUpsample2x()
		e.upBuf = make([]float32, e.frameSamples*2)
		nFrames := cfg.FrameDuration / 20
		e.celtBuf = make([][]byte, nFrames)
		for i := range e.celtBuf {
			e.celtBuf[i] = make([]byte, 1275)
		}
	}
	return e, nil
}

// Encode encodes exactly one configured frame of PCM16 into an Opus packet.
func (e *OpusEncoder) Encode(pcm []int16) ([]byte, error) {
	if len(pcm) != e.frameSamples {
		return nil, fmt.Errorf("opus encoder requires %d samples (%dms@%d), got %d",
			e.frameSamples, e.cfg.FrameDuration, e.cfg.SampleRate, len(pcm))
	}
	if e.cfg.SampleRate == 16000 {
		out := make([]byte, 1275)
		n, err := e.enc.EncodeSILK(pcm, opus.BandwidthWideband, out)
		if err != nil {
			return nil, err
		}
		res := make([]byte, n)
		copy(res, out[:n])
		return res, nil
	}
	up := e.up.process(pcm, e.upBuf)
	frames := make([][]byte, 0, len(e.celtBuf))
	for off := 0; off < up; off += 960 {
		idx := len(frames)
		out := e.celtBuf[idx]
		n, err := e.enc.EncodeFloat32(e.upBuf[off:off+960], out)
		if err != nil {
			return nil, err
		}
		frames = append(frames, out[:n])
	}
	return packCELT20msFrames(frames, e.cfg.FrameDuration)
}

// Resample16k converts mono PCM16 from 16000 or 24000 Hz to 16000 Hz, using a
// FIR low-pass decimator for 24 kHz to avoid aliasing.
func Resample16k(pcm []int16, from int) []int16 {
	switch from {
	case 16000, 0:
		return pcm
	case 24000:
		return resample24to16K(pcm)
	default:
		return Resample(pcm, from, 16000)
	}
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

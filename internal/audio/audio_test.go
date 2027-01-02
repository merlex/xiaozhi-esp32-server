package audio

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func sine(sr, n int, freq float64) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(12000 * math.Sin(2*math.Pi*freq*float64(i)/float64(sr)))
	}
	return out
}

func rms(p []int16) float64 {
	if len(p) == 0 {
		return 0
	}
	var s float64
	for _, v := range p {
		s += float64(v) * float64(v)
	}
	return math.Sqrt(s / float64(len(p)))
}

func TestOpusSILKRoundTrip(t *testing.T) {
	enc, err := NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	dec, err := NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	src := sine(16000, 960, 440)
	pkt, err := enc.Encode(src)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(pkt) == 0 || len(pkt) > 1275 {
		t.Fatalf("unexpected packet size %d", len(pkt))
	}
	out, err := dec.Decode(pkt)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out) != 960 {
		t.Fatalf("decoded %d samples, want 960", len(out))
	}
	if r := rms(out); r < 1000 {
		t.Fatalf("decoded RMS too low: %.1f", r)
	}
	if _, err := enc.Encode(make([]int16, 480)); err == nil {
		t.Fatal("encode of wrong frame size must fail")
	}
	if _, err := dec.Decode(nil); err == nil {
		t.Fatal("decode of empty packet must fail")
	}
}

func TestOpusEncoderConfigsRoundTrip(t *testing.T) {
	for _, sr := range []int{16000, 24000} {
		for _, dur := range []int{20, 40, 60} {
			for _, br := range []int{0, 32000} {
				name := fmt.Sprintf("sr%d_dur%d_br%d", sr, dur, br)
				t.Run(name, func(t *testing.T) {
					enc, err := NewOpusEncoderWithConfig(EncoderConfig{SampleRate: sr, FrameDuration: dur, Bitrate: br})
					if err != nil {
						t.Fatal(err)
					}
					dec, err := NewOpusDecoderAt(sr)
					if err != nil {
						t.Fatal(err)
					}
					n := sr * dur / 1000
					pkt, err := enc.Encode(sine(sr, n, 440))
					if err != nil {
						t.Fatalf("encode: %v", err)
					}
					if len(pkt) == 0 || len(pkt) > 1200 {
						t.Fatalf("unexpected packet size %d", len(pkt))
					}
					out, err := dec.Decode(pkt)
					if err != nil {
						t.Fatalf("decode: %v", err)
					}
					if len(out) != n {
						t.Fatalf("decoded %d samples, want %d (pkt % x)", len(out), n, pkt[:min(len(pkt), 8)])
					}
					if r := rms(out); r < 1000 {
						t.Fatalf("decoded RMS too low: %.1f", r)
					}
				})
			}
		}
	}
}

func TestOpusEncoderConfigErrors(t *testing.T) {
	bad := []EncoderConfig{
		{SampleRate: 8000, FrameDuration: 60},
		{SampleRate: 16000, FrameDuration: 30},
		{SampleRate: 16000, FrameDuration: 60, Bitrate: 1000},
	}
	for _, cfg := range bad {
		if _, err := NewOpusEncoderWithConfig(cfg); err == nil {
			t.Errorf("expected error for %+v", cfg)
		}
	}
	enc, err := NewOpusEncoderWithConfig(EncoderConfig{SampleRate: 24000, FrameDuration: 40})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Encode(make([]int16, 480)); err == nil {
		t.Fatal("wrong frame size must fail for 24k/40ms")
	}
}

func TestResample16kAntiAliasing(t *testing.T) {
	// In-band 440 Hz tone must survive.
	low := sine(24000, 2400, 440)
	out := Resample16k(low, 24000)
	if len(out) != 1600 {
		t.Fatalf("len=%d want 1600", len(out))
	}
	if r := rms(out); r < 4000 {
		t.Fatalf("in-band RMS too low: %.1f", r)
	}
	// Above-Nyquist 10 kHz tone must be strongly attenuated (no aliasing to 6 kHz).
	high := sine(24000, 2400, 10000)
	outHigh := Resample16k(high, 24000)
	if r := rms(outHigh); r > 1500 {
		t.Fatalf("high-frequency aliasing not suppressed: RMS=%.1f", r)
	}
	if got := Resample16k(low, 16000); len(got) != len(low) {
		t.Fatal("16k passthrough changed length")
	}
}

func TestUpsample2xPreservesAmplitude(t *testing.T) {
	src := sine(24000, 1440, 440)
	up := newUpsample2x()
	out := make([]float32, len(src)*2)
	n := up.process(src, out)
	if n != len(src)*2 {
		t.Fatalf("upsampled len=%d want %d", n, len(src)*2)
	}
	// Skip filter warm-up, measure amplitude of both phases.
	var sum float64
	start := 64
	for i := start; i < n; i++ {
		v := float64(out[i]) * 32768
		sum += v * v
	}
	rmsOut := math.Sqrt(sum / float64(n-start))
	if rmsOut < 7800 || rmsOut > 9200 {
		t.Fatalf("upsampled RMS=%.0f, want ~8485 (±10%%)", rmsOut)
	}
}

func TestDecimator24to16StatefulContinuity(t *testing.T) {
	total := sine(24000, 1440*4, 440)
	dec := NewDecimator24to16()
	var got []int16
	for off := 0; off < len(total); off += 1440 {
		frame := dec.Process(total[off : off+1440])
		if len(frame) != 960 {
			t.Fatalf("frame out len=%d want 960", len(frame))
		}
		if r := rms(frame); r < 5000 {
			t.Fatalf("frame RMS dropped at boundary: %.0f", r)
		}
		got = append(got, frame...)
	}
	if len(got) != 3840 {
		t.Fatalf("total out len=%d want 3840", len(got))
	}
	// Compare against one-shot processing: identical samples after startup.
	oneShot := NewDecimator24to16().Process(total)
	for i := range got {
		if got[i] != oneShot[i] {
			t.Fatalf("stateful mismatch at %d: %d vs %d", i, got[i], oneShot[i])
		}
	}
}

func loadLibopusPackets(t *testing.T) [][]byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "libopus_16k_60ms.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var packets [][]byte
	for i := 0; i+2 <= len(raw); {
		n := int(binary.BigEndian.Uint16(raw[i : i+2]))
		i += 2
		if i+n > len(raw) {
			t.Fatalf("corrupt fixture at %d", i)
		}
		packets = append(packets, append([]byte(nil), raw[i:i+n]...))
		i += n
	}
	return packets
}

func TestDecodeLibopusFixture(t *testing.T) {
	packets := loadLibopusPackets(t)
	if len(packets) < 5 {
		t.Fatalf("expected at least 5 packets, got %d", len(packets))
	}
	dec, err := NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	decoded := 0
	for i, p := range packets {
		out, err := dec.Decode(p)
		if err != nil {
			t.Fatalf("packet %d: decode: %v", i, err)
		}
		if len(out) != 960 {
			t.Fatalf("packet %d: got %d samples, want 960", i, len(out))
		}
		decoded++
	}
	if decoded != len(packets) {
		t.Fatalf("decoded %d of %d", decoded, len(packets))
	}
}

func TestDecodeMP3Fixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "sine_24k.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	pcm, sr, err := DecodeMP3(raw)
	if err != nil {
		t.Fatalf("decode mp3: %v", err)
	}
	if sr != 24000 {
		t.Fatalf("sample rate = %d, want 24000", sr)
	}
	if len(pcm) < 2000 {
		t.Fatalf("too few samples: %d", len(pcm))
	}
	if r := rms(pcm); r < 500 {
		t.Fatalf("RMS too low: %.1f", r)
	}
}

func TestResampleAndConverters(t *testing.T) {
	src := sine(24000, 2400, 440)
	out := Resample(src, 24000, 16000)
	if len(out) != 1600 {
		t.Fatalf("resampled length = %d, want 1600", len(out))
	}
	if r := rms(out); r < 3000 {
		t.Fatalf("resampled RMS too low: %.1f", r)
	}
	if got := Resample(src, 24000, 24000); len(got) != len(src) {
		t.Fatalf("identity resample changed length")
	}
	if got := Resample(nil, 24000, 16000); got != nil {
		t.Fatalf("empty resample should return nil")
	}

	bytes := Int16ToBytes(src)
	back := BytesToInt16(bytes)
	if len(back) != len(src) || back[100] != src[100] {
		t.Fatal("int16/bytes round-trip mismatch")
	}

	wav := EncodeWAV(src, 16000)
	if string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || len(wav) != 44+len(src)*2 {
		t.Fatalf("bad wav header")
	}
	if binary.LittleEndian.Uint32(wav[24:28]) != 16000 {
		t.Fatalf("wav sample rate not encoded")
	}
}

func TestAppendOpusLengthBoundaries(t *testing.T) {
	cases := []struct {
		n    int
		want []byte
	}{
		{0, []byte{0}},
		{251, []byte{251}},
		{252, []byte{252, 0}},
		{253, []byte{253, 0}},
		{255, []byte{255, 0}},
		{256, []byte{252, 1}},
		{1024, []byte{252, 193}},
	}
	for _, tc := range cases {
		got := appendOpusLength(nil, tc.n)
		if len(got) != len(tc.want) || got[0] != tc.want[0] || (len(got) > 1 && got[1] != tc.want[1]) {
			t.Fatalf("n=%d got %v want %v", tc.n, got, tc.want)
		}
	}
}

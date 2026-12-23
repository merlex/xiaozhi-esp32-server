package audio

import (
	"encoding/binary"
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

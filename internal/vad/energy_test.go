package vad

import (
	"math"
	"testing"
)

func frame(amp float64, n int) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(amp * math.Sin(float64(i)))
	}
	return out
}

func TestEnergyVAD(t *testing.T) {
	v := NewEnergyVAD(500)
	if v.IsSpeech(nil) {
		t.Fatal("nil frame must not be speech")
	}
	if v.IsSpeech(make([]int16, 960)) {
		t.Fatal("silence detected as speech")
	}
	if v.IsSpeech(frame(100, 960)) {
		t.Fatal("quiet frame detected as speech")
	}
	if !v.IsSpeech(frame(5000, 960)) {
		t.Fatal("loud frame not detected as speech")
	}
	v2 := NewEnergyVAD(0)
	if v2.threshold != 500 {
		t.Fatalf("default threshold not applied: %v", v2.threshold)
	}
}

package aec

import (
	"math"
	"testing"
	"time"
)

func makeChunk(n int, offset int) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16((offset + i) % 1000)
	}
	return out
}

func TestRefBufferLookupAndOffsets(t *testing.T) {
	b := NewRefBuffer(64000)
	now := time.Now()
	// Four contiguous 20 ms chunks: ts 1000..1060 (1280 samples total).
	b.Push(1000, makeChunk(320, 0), now)
	b.Push(1020, makeChunk(320, 320), now)
	b.Push(1040, makeChunk(320, 640), now)
	b.Push(1060, makeChunk(320, 960), now)
	dst := make([]int16, 960)
	if !b.LookupInto(1000, dst, now) {
		t.Fatal("exact lookup failed")
	}
	for i, v := range dst {
		if v != int16(i%1000) {
			t.Fatalf("sample %d = %d, want %d", i, v, i%1000)
		}
	}
	// Positive delta 10 ms -> start 160 samples into history.
	if !b.LookupInto(1010, dst, now) {
		t.Fatal("delta +10 lookup failed")
	}
	if dst[0] != int16(160) {
		t.Fatalf("delta +10 first sample=%d want 160", dst[0])
	}
	// Negative delta 10 ms from first chunk boundary -> out of recorded window.
	dst2 := make([]int16, 320)
	if b.LookupInto(990, dst2, now) {
		t.Fatal("negative delta before earliest sample must fail")
	}
	// Negative delta with enough prior history succeeds.
	prev := NewRefBuffer(64000)
	prev.Push(960, makeChunk(320, 0), now)
	prev.Push(980, makeChunk(320, 500), now)
	prev.Push(1000, makeChunk(320, 0), now)
	if !prev.LookupInto(990, dst2, now) {
		t.Fatal("negative delta with history should succeed")
	}
	if dst2[0] != int16(660) {
		t.Fatalf("negative delta first sample=%d want 660", dst2[0])
	}
	// Out of ±200 ms window.
	if b.LookupInto(2000, dst2, now) {
		t.Fatal("out-of-window lookup must fail")
	}
	// Stale entry.
	stale := now.Add(3 * time.Second)
	if b.LookupInto(1000, dst, stale) {
		t.Fatal("stale reference must be rejected")
	}
}

func TestRefBufferGapAndOverwrite(t *testing.T) {
	b := NewRefBuffer(64000)
	now := time.Now()
	b.Push(1000, makeChunk(320, 0), now)
	b.Push(1500, makeChunk(960, 320), now) // 500 ms pause
	// ts 1480 nearest is 1500 (delta -20 ms); landing in the unrelated chunk A
	// (ts 1000, 500 ms earlier) must fail.
	if b.LookupInto(1480, make([]int16, 320), now) {
		t.Fatal("negative delta across pause must fail")
	}
	// Window crossing temporal gap must also fail.
	if b.LookupInto(1480, make([]int16, 640), now) {
		t.Fatal("window crossing temporal gap must fail")
	}
	// Window fully within the second chunk works.
	if !b.LookupInto(1500, make([]int16, 960), now) {
		t.Fatal("exact lookup in second chunk failed")
	}
	// Overwrite with small ring.
	small := NewRefBuffer(320)
	small.Push(1000, makeChunk(320, 0), now)
	small.Push(2000, makeChunk(320, 1), now)
	if small.LookupInto(1000, make([]int16, 320), now) {
		t.Fatal("overwritten chunk must fail")
	}
	if !small.LookupInto(2000, make([]int16, 320), now) {
		t.Fatal("latest chunk should be readable")
	}
	small.Reset()
	if small.LookupInto(2000, make([]int16, 320), now) {
		t.Fatal("reset buffer should be empty")
	}
}

func TestRefBufferWrapAround(t *testing.T) {
	b := NewRefBuffer(64000)
	now := time.Now()
	ts0 := uint32(0xFFFFFF00)
	b.Push(ts0, makeChunk(320, 0), now)
	b.Push(ts0+20, makeChunk(320, 320), now)
	b.Push(ts0+40, makeChunk(320, 640), now)
	b.Push(ts0+60, makeChunk(320, 960), now)
	if !b.LookupInto(ts0+20, make([]int16, 960), now) {
		t.Fatal("wrap-around lookup failed")
	}
}

func noiseSeq(n int, seed uint32) []int16 {
	out := make([]int16, n)
	x := seed
	for i := range out {
		x = x*1664525 + 1013904223
		// signed pseudo-random in [-8000,8000]
		v := int32(x>>16) - 32768
		out[i] = int16(v / 4)
	}
	return out
}

func TestProcessorERLEAndDoubleTalk(t *testing.T) {
	p, err := NewProcessor(Config{SampleRate: 16000, FilterLengthMS: 128, StepSize: 0.4, SuppressDB: 18})
	if err != nil {
		t.Fatal(err)
	}
	const frame = 960
	const delay = 640 // 40 ms
	const echoGain = 0.5
	erleAt := func(refAll, micAll []int16, warmFrames, measureFrames int) (float64, int) {
		var echoPow, resPow float64
		f := 0
		for ; f < warmFrames && (f+1)*frame <= len(refAll); f++ {
			ref := append([]int16(nil), refAll[f*frame:(f+1)*frame]...)
			mic := append([]int16(nil), micAll[f*frame:(f+1)*frame]...)
			p.ProcessInPlace(mic, ref)
		}
		for n := 0; n < measureFrames && (f+1)*frame <= len(refAll); n, f = n+1, f+1 {
			ref := append([]int16(nil), refAll[f*frame:(f+1)*frame]...)
			mic := append([]int16(nil), micAll[f*frame:(f+1)*frame]...)
			orig := append([]int16(nil), mic...)
			p.ProcessInPlace(mic, ref)
			for i := range mic {
				echoPow += float64(orig[i]) * float64(orig[i])
				resPow += float64(mic[i]) * float64(mic[i])
			}
		}
		if resPow <= 0 {
			resPow = 1
		}
		return 10 * math.Log10(echoPow/resPow), f
	}

	// Phase 1: converge on echo-only (1.5 s warm-up, then measure 1 s).
	const total = frame * 100
	ref1 := noiseSeq(total, 12345)
	mic1 := make([]int16, total)
	for i := delay; i < total; i++ {
		mic1[i] = int16(float64(ref1[i-delay]) * echoGain)
	}
	erleDB, _ := erleAt(ref1, mic1, 25, 25)
	if erleDB < 12 {
		t.Fatalf("ERLE=%.1f dB, want >= 12 dB", erleDB)
	}

	// Phase 2: double-talk on the converged filter (echo + independent near-end).
	const dtFrames = 15
	base := 25 + 25
	var nearPow, dtOutPow float64
	for f := 0; f < dtFrames; f++ {
		ref := append([]int16(nil), ref1[(base+f)*frame:(base+f+1)*frame]...)
		near := noiseSeq(frame, uint32(9000+f))
		mic := make([]int16, frame)
		start := (base + f) * frame
		for i := range mic {
			var echo int16
			idx := start + i - delay
			if idx >= 0 && idx < len(ref1) {
				echo = int16(float64(ref1[idx]) * echoGain)
			}
			mic[i] = int16(float64(echo)*0.6 + float64(near[i])*0.6)
			nearPow += float64(mic[i]) * float64(mic[i])
		}
		p.ProcessInPlace(mic, ref)
		for i := range mic {
			dtOutPow += float64(mic[i]) * float64(mic[i])
		}
	}
	if dtOutPow <= 0 {
		dtOutPow = 1
	}
	atten := 10 * math.Log10(nearPow/dtOutPow)
	if atten > 6 {
		t.Fatalf("near-end attenuated during double-talk by %.1f dB, want <= 6 dB", atten)
	}

	// Phase 3: weights must not be corrupted by double-talk — echo-only ERLE stays high.
	startPos := (base + dtFrames) * frame
	refAfter := noiseSeq(frame*30, 777)
	micAfter := make([]int16, len(refAfter))
	for i := delay; i < len(micAfter); i++ {
		micAfter[i] = int16(float64(refAfter[i-delay]) * echoGain)
	}
	_ = startPos
	erleAfter, _ := erleAt(refAfter, micAfter, 5, 15)
	if erleAfter < 12 {
		t.Fatalf("ERLE after double-talk=%.1f dB, want >= 12 dB (weights corrupted)", erleAfter)
	}

	// ResetFarEnd clears delay line while preserving weights; silence stays silent.
	p.ResetFarEnd()
	mic2 := make([]int16, frame)
	p.ProcessInPlace(mic2, make([]int16, frame))
	for i, v := range mic2 {
		if v != 0 {
			t.Fatalf("silence input produced non-zero output at %d: %d", i, v)
		}
	}
}

func TestProcessorZeroAllocs(t *testing.T) {
	p, err := NewProcessor(Config{SampleRate: 16000, FilterLengthMS: 128, StepSize: 0.4, SuppressDB: 18, SuppressDBSet: true})
	if err != nil {
		t.Fatal(err)
	}
	ref := noiseSeq(960, 1)
	mic := append([]int16(nil), ref...)
	allocs := testing.AllocsPerRun(20, func() {
		p.ProcessInPlace(mic, ref)
	})
	if allocs != 0 {
		t.Fatalf("ProcessInPlace allocations = %.1f, want 0", allocs)
	}
}

func BenchmarkProcessorProcessInPlace(b *testing.B) {
	p, err := NewProcessor(Config{SampleRate: 16000, FilterLengthMS: 128, StepSize: 0.4, SuppressDB: 18, SuppressDBSet: true})
	if err != nil {
		b.Fatal(err)
	}
	ref := noiseSeq(960, 42)
	mic := make([]int16, 960)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.ProcessInPlace(mic, ref)
	}
}

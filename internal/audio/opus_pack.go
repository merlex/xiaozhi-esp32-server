package audio

import (
	"fmt"
	"math"
)

// upsample2x is a stateful half-band FIR 2x upsampler (input -> interleaved float32 at 2x rate).
type upsample2x struct {
	taps [31]float32
	hist [16]float32
	pos  int
}

func newUpsample2x() *upsample2x {
	u := &upsample2x{}
	const n = 31
	const fc = 0.25 // cutoff at 12 kHz for 48 kHz output (input 24 kHz)
	center := (n - 1) / 2
	for i := 0; i < n; i++ {
		x := float64(i - center)
		var sinc float64
		if x == 0 {
			sinc = 1
		} else {
			sinc = math.Sin(2*math.Pi*fc*x) / (2 * math.Pi * fc * x)
		}
		// Hamming window. Zero-stuffed 2x interpolation needs DC gain 2
		// (4*fc*sinc) so both polyphase branches preserve input amplitude.
		w := 0.54 - 0.46*math.Cos(2*math.Pi*float64(i)/float64(n-1))
		u.taps[i] = float32(4 * fc * sinc * w)
	}
	return u
}

func (u *upsample2x) process(src []int16, dst []float32) int {
	out := 0
	const hlen = len(u.taps)
	for _, s := range src {
		u.hist[u.pos] = float32(s) / 32768.0
		for p := 0; p < 2; p++ {
			var sum float32
			for t := p; t < hlen; t += 2 {
				k := (t - p) / 2
				idx := (u.pos - k + len(u.hist)) % len(u.hist)
				sum += u.taps[t] * u.hist[idx]
			}
			dst[out] = sum
			out++
		}
		u.pos = (u.pos + 1) % len(u.hist)
	}
	return out
}

// encodeOpusLength appends an RFC 6716 §3.2.1 frame length field.
func appendOpusLength(dst []byte, n int) []byte {
	if n < 252 {
		return append(dst, byte(n))
	}
	return append(dst, byte(252+(n&3)), byte((n-252)>>2))
}

// packCELT20msFrames packs 1..3 raw 20 ms CELT packets (TOC + payload each) into one
// RFC 6716 packet for 20/40/60 ms using Code 0 / Code 2 / Code 3 (VBR).
func packCELT20msFrames(frames [][]byte, durMS int) ([]byte, error) {
	if len(frames) != durMS/20 || len(frames) < 1 || len(frames) > 3 {
		return nil, fmt.Errorf("invalid celt frame count %d for %d ms", len(frames), durMS)
	}
	for i := range frames {
		if len(frames[i]) < 2 {
			return nil, fmt.Errorf("empty celt frame %d", i)
		}
	}
	toc0 := frames[0][0]
	if toc0&0x04 != 0 {
		return nil, fmt.Errorf("celt frame is not mono")
	}
	for i := 1; i < len(frames); i++ {
		if frames[i][0]&0xFC != toc0&0xFC {
			return nil, fmt.Errorf("celt TOC mismatch between subframes")
		}
	}
	payloads := make([][]byte, len(frames))
	for i, f := range frames {
		payloads[i] = f[1:]
	}
	switch len(frames) {
	case 1:
		out := make([]byte, len(frames[0]))
		copy(out, frames[0])
		return out, nil
	case 2:
		out := make([]byte, 0, 2+len(payloads[0])+len(payloads[1]))
		out = append(out, (toc0&0xFC)|0x02)
		out = appendOpusLength(out, len(payloads[0]))
		out = append(out, payloads[0]...)
		out = append(out, payloads[1]...)
		return out, nil
	default:
		out := make([]byte, 0, 3+len(payloads[0])+len(payloads[1])+len(payloads[2]))
		out = append(out, (toc0&0xFC)|0x03)
		out = append(out, 0x83) // VBR=1, padding=0, M=3
		out = appendOpusLength(out, len(payloads[0]))
		out = appendOpusLength(out, len(payloads[1]))
		out = append(out, payloads[0]...)
		out = append(out, payloads[1]...)
		out = append(out, payloads[2]...)
		return out, nil
	}
}

const (
	decimHalfTaps = 16
	decimTaps     = 2*decimHalfTaps + 1
)

// Decimator24to16 is a stateful polyphase FIR low-pass 24 kHz -> 16 kHz decimator.
type Decimator24to16 struct {
	c0, c1 [decimTaps]float64
	hist   [decimTaps]int16
	pos    int
	phase  int
}

// NewDecimator24to16 creates a precomputed two-phase FIR decimator (2/3 ratio).
func NewDecimator24to16() *Decimator24to16 {
	d := &Decimator24to16{}
	const fc = 1.0 / 3.0 // 8 kHz Nyquist at 24 kHz input
	hk := func(u float64) float64 {
		if u == 0 {
			return 2 * fc
		}
		return math.Sin(2*math.Pi*fc*u) / (math.Pi * u)
	}
	var sum0, sum1 float64
	for k := 0; k < decimTaps; k++ {
		u0 := float64(k - decimHalfTaps)
		u1 := float64(k-decimHalfTaps) + 0.5
		w0 := 0.54 + 0.46*math.Cos(math.Pi*math.Abs(u0)/float64(decimHalfTaps))
		w1 := 0.54 + 0.46*math.Cos(math.Pi*math.Abs(u1)/float64(decimHalfTaps))
		d.c0[k] = hk(u0) * w0
		d.c1[k] = hk(u1) * w1
		sum0 += d.c0[k]
		sum1 += d.c1[k]
	}
	for k := 0; k < decimTaps; k++ {
		d.c0[k] /= sum0
		d.c1[k] /= sum1
	}
	return d
}

// Process converts an arbitrary chunk of 24 kHz mono PCM to 16 kHz,
// preserving filter history across calls (2 outputs per 3 inputs).
func (d *Decimator24to16) Process(src []int16) []int16 {
	if len(src) == 0 {
		return nil
	}
	out := make([]int16, 0, len(src)*2/3+2)
	eval := func(c *[decimTaps]float64) int16 {
		var acc float64
		idx := d.pos
		for k := 0; k < decimTaps; k++ {
			acc += c[k] * float64(d.hist[idx])
			idx--
			if idx < 0 {
				idx = decimTaps - 1
			}
		}
		return clamp16Int(acc)
	}
	for _, s := range src {
		d.pos = (d.pos + 1) % decimTaps
		d.hist[d.pos] = s
		switch d.phase {
		case 0:
			out = append(out, eval(&d.c0))
		case 1:
			out = append(out, eval(&d.c1))
		}
		d.phase = (d.phase + 1) % 3
	}
	return out
}

func clamp16Int(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(math.Round(v))
}

// resample24to16K applies a polyphase FIR low-pass and decimates 24 kHz -> 16 kHz.
func resample24to16K(src []int16) []int16 {
	if len(src) == 0 {
		return nil
	}
	return NewDecimator24to16().Process(src)
}

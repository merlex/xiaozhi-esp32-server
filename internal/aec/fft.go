package aec

import "math"

const (
	// Block size 64 samples (4 ms @ 16 kHz) divides all supported PCM frame
	// lengths (320/640/960) exactly, preserving sample alignment across frames.
	blockSize = 64
	fftSize   = 2 * blockSize
)

type fftPlan struct {
	rev  [fftSize]int
	cosT [fftSize / 2]float64
	sinT [fftSize / 2]float64
}

func newFFTPlan() *fftPlan {
	p := &fftPlan{}
	const bits = 7 // log2(128)
	for i := 0; i < fftSize; i++ {
		r := 0
		x := i
		for b := 0; b < bits; b++ {
			r = (r << 1) | (x & 1)
			x >>= 1
		}
		p.rev[i] = r
	}
	for i := 0; i < fftSize/2; i++ {
		angle := -2 * math.Pi * float64(i) / fftSize
		p.cosT[i] = math.Cos(angle)
		p.sinT[i] = math.Sin(angle)
	}
	return p
}

// transform performs in-place radix-2 complex FFT (inverse=false) or IFFT (inverse=true).
func (p *fftPlan) transform(re, im []float64, inverse bool) {
	for i := 0; i < fftSize; i++ {
		j := p.rev[i]
		if i < j {
			re[i], re[j] = re[j], re[i]
			im[i], im[j] = im[j], im[i]
		}
	}
	for size := 2; size <= fftSize; size <<= 1 {
		half := size >> 1
		step := fftSize / size
		for start := 0; start < fftSize; start += size {
			for k := 0; k < half; k++ {
				idx := k * step
				wr := p.cosT[idx]
				wi := p.sinT[idx]
				if inverse {
					wi = -wi
				}
				a := start + k
				b := a + half
				tr := wr*re[b] - wi*im[b]
				ti := wr*im[b] + wi*re[b]
				re[b] = re[a] - tr
				im[b] = im[a] - ti
				re[a] += tr
				im[a] += ti
			}
		}
	}
	if inverse {
		inv := 1.0 / float64(fftSize)
		for i := 0; i < fftSize; i++ {
			re[i] *= inv
			im[i] *= inv
		}
	}
}

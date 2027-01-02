package aec

import (
	"fmt"
	"math"
)

// Config configures the pure-Go partitioned-block frequency-domain echo canceller.
type Config struct {
	SampleRate     int     // 16000
	FilterLengthMS int     // default 128 (rounded to a multiple of 4 ms = 64 samples)
	StepSize       float64 // default 0.4
	SuppressDB     float64 // default 18
	SuppressDBSet  bool    // true when SuppressDB was explicitly provided (allows 0 dB)
}

const (
	blockMS         = 4 // 64 samples @ 16 kHz
	defaultFilterMS = 128
	defaultStep     = 0.4
	defaultSuppress = 18.0
	maxPartitions   = 128
)

// Processor is a single-threaded partitioned-block frequency-domain (MDF/PBFDAF)
// adaptive filter with double-talk detection and smooth residual echo suppression.
type Processor struct {
	cfg        Config
	partitions int
	plan       *fftPlan

	// Frequency-domain weights W[k] and input delay line X[k] (K blocks of fftSize).
	wRe, wIm []float64
	xRe, xIm []float64

	// Scratch buffers (no per-frame allocations).
	inRe, inIm []float64
	yRe, yIm   []float64
	eRe, eIm   []float64
	gRe, gIm   []float64
	power      []float64
	prevRef    [blockSize]float64
	errBlock   [blockSize]float64
	echoBlock  [blockSize]float64

	// DTD / RES state.
	adapted bool
	resGain float64
}

// NewProcessor validates cfg and allocates processor state.
func NewProcessor(cfg Config) (*Processor, error) {
	if cfg.SampleRate == 0 {
		cfg.SampleRate = 16000
	}
	if cfg.SampleRate != 16000 {
		return nil, fmt.Errorf("aec: unsupported sample rate %d", cfg.SampleRate)
	}
	if cfg.FilterLengthMS == 0 {
		cfg.FilterLengthMS = defaultFilterMS
	}
	if cfg.StepSize == 0 {
		cfg.StepSize = defaultStep
	}
	if cfg.SuppressDB == 0 && !cfg.SuppressDBSet {
		cfg.SuppressDB = defaultSuppress
	}
	if cfg.FilterLengthMS < blockMS {
		return nil, fmt.Errorf("aec: filter_length_ms too small: %d", cfg.FilterLengthMS)
	}
	filterMS := ((cfg.FilterLengthMS + blockMS - 1) / blockMS) * blockMS
	if filterMS > 512 {
		filterMS = 512
	}
	cfg.FilterLengthMS = filterMS
	if cfg.StepSize <= 0 || cfg.StepSize > 1 {
		return nil, fmt.Errorf("aec: step_size out of range: %v", cfg.StepSize)
	}
	if cfg.SuppressDB < 0 || cfg.SuppressDB > 40 {
		return nil, fmt.Errorf("aec: suppress_db out of range: %v", cfg.SuppressDB)
	}
	k := filterMS / blockMS
	if k < 1 {
		k = 1
	}
	if k > maxPartitions {
		k = maxPartitions
	}
	n := k * fftSize
	return &Processor{
		cfg:        cfg,
		partitions: k,
		plan:       newFFTPlan(),
		wRe:        make([]float64, n),
		wIm:        make([]float64, n),
		xRe:        make([]float64, n),
		xIm:        make([]float64, n),
		inRe:       make([]float64, fftSize),
		inIm:       make([]float64, fftSize),
		yRe:        make([]float64, fftSize),
		yIm:        make([]float64, fftSize),
		eRe:        make([]float64, fftSize),
		eIm:        make([]float64, fftSize),
		gRe:        make([]float64, fftSize),
		gIm:        make([]float64, fftSize),
		power:      make([]float64, fftSize),
		resGain:    1.0,
	}, nil
}

// ResetFarEnd clears the far-end delay line while preserving adaptive weights.
func (p *Processor) ResetFarEnd() {
	for i := range p.xRe {
		p.xRe[i] = 0
		p.xIm[i] = 0
	}
	for i := range p.prevRef {
		p.prevRef[i] = 0
	}
}

// Reset clears both filter weights and far-end state.
func (p *Processor) Reset() {
	p.ResetFarEnd()
	for i := range p.wRe {
		p.wRe[i] = 0
		p.wIm[i] = 0
	}
	p.adapted = false
	p.resGain = 1.0
}

// ProcessInPlace cancels echo in mic using the aligned 16 kHz reference ref.
// It modifies mic in place and performs no per-frame allocations.
func (p *Processor) ProcessInPlace(mic, ref []int16) {
	if len(mic) == 0 || len(mic) != len(ref) || len(mic)%blockSize != 0 {
		return
	}
	for off := 0; off+blockSize <= len(mic); off += blockSize {
		p.processBlock(mic[off:off+blockSize], ref[off:off+blockSize])
	}
}

func (p *Processor) processBlock(mic, ref []int16) {
	const b = blockSize
	const n = fftSize
	const eps = 1e-8
	K := p.partitions

	// Input frame = [previous reference block, current reference block].
	copy(p.inRe[:b], p.prevRef[:])
	for i := 0; i < b; i++ {
		x := float64(ref[i]) / 32768.0
		p.inRe[b+i] = x
		p.prevRef[i] = x
		p.inIm[i] = 0
		p.inIm[b+i] = 0
	}
	p.plan.transform(p.inRe, p.inIm, false)

	// Shift frequency-domain delay line and insert current frame spectrum.
	for k := K - 1; k > 0; k-- {
		copy(p.xRe[k*n:(k+1)*n], p.xRe[(k-1)*n:k*n])
		copy(p.xIm[k*n:(k+1)*n], p.xIm[(k-1)*n:k*n])
	}
	copy(p.xRe[:n], p.inRe)
	copy(p.xIm[:n], p.inIm)

	// Echo estimate Y = sum_k X[k] * W[k] and per-bin input power.
	for i := 0; i < n; i++ {
		p.yRe[i] = 0
		p.yIm[i] = 0
		p.power[i] = eps
	}
	for k := 0; k < K; k++ {
		xr := p.xRe[k*n : (k+1)*n]
		xi := p.xIm[k*n : (k+1)*n]
		wr := p.wRe[k*n : (k+1)*n]
		wi := p.wIm[k*n : (k+1)*n]
		for i := 0; i < n; i++ {
			p.yRe[i] += xr[i]*wr[i] - xi[i]*wi[i]
			p.yIm[i] += xr[i]*wi[i] + xi[i]*wr[i]
			p.power[i] += xr[i]*xr[i] + xi[i]*xi[i]
		}
	}
	p.plan.transform(p.yRe, p.yIm, true)

	var yEnergy, micEnergy, refEnergy, errEnergy float64
	for i := 0; i < b; i++ {
		y := p.yRe[b+i]
		p.echoBlock[i] = y
		d := float64(mic[i]) / 32768.0
		e := d - y
		p.errBlock[i] = e
		yEnergy += y * y
		micEnergy += d * d
		errEnergy += e * e
		x := float64(ref[i]) / 32768.0
		refEnergy += x * x
	}

	// Double-talk detector: enable once the filter has converged (residual is a
	// small fraction of the echo estimate), then freeze adaptation when mic
	// energy significantly exceeds the predicted echo.
	if !p.adapted && micEnergy > 1e-6 && yEnergy > 0.25*micEnergy && errEnergy < 0.25*micEnergy {
		p.adapted = true
	}
	doubleTalk := p.adapted && yEnergy > 1e-7 && micEnergy > 1.5*yEnergy

	// Smooth residual echo suppression (no abrupt per-block gate).
	targetGain := 1.0
	farEndActive := refEnergy > 1e-4 && yEnergy > 1e-9
	if farEndActive && !doubleTalk && p.cfg.SuppressDB > 0 {
		targetGain = math.Pow(10, -p.cfg.SuppressDB/20)
	}
	alpha := 0.005
	if targetGain > p.resGain {
		alpha = 0.05 // fast release preserves near-end speech
	}
	for i := 0; i < b; i++ {
		p.resGain += alpha * (targetGain - p.resGain)
		e := p.errBlock[i] * p.resGain
		mic[i] = clamp16(e * 32768.0)
	}

	if doubleTalk {
		return
	}

	// Error spectrum [zeros, e] for overlap-save correlation gradient.
	for i := 0; i < b; i++ {
		p.eRe[i] = 0
		p.eIm[i] = 0
		p.eRe[b+i] = p.errBlock[i]
		p.eIm[b+i] = 0
	}
	p.plan.transform(p.eRe, p.eIm, false)

	mu := p.cfg.StepSize * 4.0
	for k := 0; k < K; k++ {
		xr := p.xRe[k*n : (k+1)*n]
		xi := p.xIm[k*n : (k+1)*n]
		// Frequency-domain correlation conj(X[k]) * E normalized by input power.
		for i := 0; i < n; i++ {
			invP := 1.0 / p.power[i]
			p.gRe[i] = (xr[i]*p.eRe[i] + xi[i]*p.eIm[i]) * invP
			p.gIm[i] = (xr[i]*p.eIm[i] - xi[i]*p.eRe[i]) * invP
		}
		// Constrain gradient impulse response to the first block (causal taps).
		p.plan.transform(p.gRe, p.gIm, true)
		for i := b; i < n; i++ {
			p.gRe[i] = 0
			p.gIm[i] = 0
		}
		p.plan.transform(p.gRe, p.gIm, false)
		wr := p.wRe[k*n : (k+1)*n]
		wi := p.wIm[k*n : (k+1)*n]
		for i := 0; i < n; i++ {
			wr[i] += mu * p.gRe[i]
			wi[i] += mu * p.gIm[i]
		}
	}
}

func clamp16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(math.Round(v))
}

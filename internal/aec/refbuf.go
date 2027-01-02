package aec

import (
	"sync"
	"time"
)

// DefaultMaxRefAge is the maximum age of a reference chunk accepted by LookupInto.
const DefaultMaxRefAge = 2 * time.Second

const (
	lookupWindowMS = int32(200)
	samplesPerMS   = 16
)

type refLabel struct {
	ts     uint32
	start  int64 // absolute sample index of chunk start
	length int
	sentAt time.Time
}

// RefBuffer is a thread-safe timestamp-indexed ring buffer of 16 kHz reference PCM.
type RefBuffer struct {
	mu     sync.Mutex
	buf    []int16
	cap    int
	write  int
	total  int64 // absolute number of samples written
	labels []refLabel
}

// NewRefBuffer creates a ring buffer holding capacitySamples samples (default 4 s = 64000).
func NewRefBuffer(capacitySamples int) *RefBuffer {
	if capacitySamples <= 0 {
		capacitySamples = 64000
	}
	return &RefBuffer{buf: make([]int16, capacitySamples), cap: capacitySamples}
}

// Push appends a 16 kHz reference chunk tagged with its transport timestamp.
func (b *RefBuffer) Push(timestamp uint32, pcm16k []int16, sentAt time.Time) {
	if len(pcm16k) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// If chunk is larger than ring capacity, keep only its tail.
	if len(pcm16k) > b.cap {
		pcm16k = pcm16k[len(pcm16k)-b.cap:]
	}
	start := b.total
	for _, s := range pcm16k {
		b.buf[b.write] = s
		b.write++
		if b.write == b.cap {
			b.write = 0
		}
		b.total++
	}
	b.labels = append(b.labels, refLabel{ts: timestamp, start: start, length: len(pcm16k), sentAt: sentAt})
	// Drop labels fully overwritten by the ring.
	minValid := b.total - int64(b.cap)
	n := 0
	for _, l := range b.labels {
		if l.start+int64(l.length) > minValid {
			b.labels[n] = l
			n++
		}
	}
	b.labels = b.labels[:n]
}

// LookupInto copies len(dst) samples of the reference matching timestamp into dst.
// It returns false on miss, stale entry, overwrite or temporal gap.
func (b *RefBuffer) LookupInto(timestamp uint32, dst []int16, now time.Time) bool {
	if len(dst) == 0 || len(dst)%samplesPerMS != 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.labels) == 0 || len(b.buf) == 0 {
		return false
	}
	minValid := b.total - int64(b.cap)
	// Find nearest label within +/-200 ms with valid age and not overwritten.
	best := -1
	var bestDelta int32
	bestAbs := int64(1<<62 - 1)
	for i := range b.labels {
		l := &b.labels[i]
		if l.start < minValid {
			continue
		}
		if now.Sub(l.sentAt) > DefaultMaxRefAge {
			continue
		}
		delta := int32(timestamp - l.ts)
		abs := int64(delta)
		if abs < 0 {
			abs = -abs
		}
		if abs > int64(lookupWindowMS) {
			continue
		}
		if best == -1 || abs < bestAbs || (abs == bestAbs && delta >= 0 && bestDelta < 0) {
			best = i
			bestDelta = delta
			bestAbs = abs
		}
	}
	if best == -1 {
		return false
	}
	pos := b.labels[best].start + int64(bestDelta)*samplesPerMS
	if pos < minValid || pos < 0 {
		return false
	}
	end := pos + int64(len(dst))
	if end > b.total {
		return false
	}
	// Walk labels forward covering [pos, end) with strict temporal continuity.
	cur := pos
	written := 0
	labelIdx := -1
	for i := range b.labels {
		l := &b.labels[i]
		if l.start < minValid {
			continue
		}
		if l.start <= cur && cur < l.start+int64(l.length) {
			labelIdx = i
			break
		}
	}
	if labelIdx == -1 {
		return false
	}
	// The label covering the read start must map to the requested timestamp;
	// this rejects a negative delta that lands in an unrelated earlier chunk
	// separated by a pause from the nearest label.
	startLabel := &b.labels[labelIdx]
	if (pos-startLabel.start)%samplesPerMS != 0 {
		return false
	}
	if startLabel.ts+uint32((pos-startLabel.start)/samplesPerMS) != timestamp {
		return false
	}
	// When delta < 0, the chain from the starting label to the nearest label
	// must be temporally contiguous (checked below while walking forward).
	for written < len(dst) {
		l := &b.labels[labelIdx]
		if l.start < minValid || now.Sub(l.sentAt) > DefaultMaxRefAge {
			return false
		}
		off := int(cur - l.start)
		avail := l.length - off
		take := len(dst) - written
		if take > avail {
			take = avail
		}
		for i := 0; i < take; i++ {
			dst[written+i] = b.buf[(cur+int64(i))%int64(b.cap)]
		}
		written += take
		cur += int64(take)
		if written == len(dst) {
			break
		}
		// Need next chronologically contiguous label.
		if labelIdx+1 >= len(b.labels) {
			return false
		}
		next := &b.labels[labelIdx+1]
		if next.start < minValid {
			return false
		}
		if next.start != l.start+int64(l.length) {
			return false
		}
		expectedNextTS := l.ts + uint32(l.length/samplesPerMS)
		if next.ts != expectedNextTS {
			return false
		}
		labelIdx++
	}
	return true
}

// Reset clears all buffered reference data and labels.
func (b *RefBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.write = 0
	b.total = 0
	b.labels = b.labels[:0]
}

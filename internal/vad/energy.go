package vad

// VAD reports whether a PCM frame contains speech.
type VAD interface {
	IsSpeech(frame []int16) bool
}

// EnergyVAD is a simple pure-Go energy detector (mean absolute amplitude threshold).
type EnergyVAD struct {
	threshold float64
}

func NewEnergyVAD(threshold float64) *EnergyVAD {
	if threshold <= 0 {
		threshold = 500
	}
	return &EnergyVAD{threshold: threshold}
}

func (v *EnergyVAD) IsSpeech(frame []int16) bool {
	if len(frame) == 0 {
		return false
	}
	var sum float64
	for _, s := range frame {
		a := float64(s)
		if a < 0 {
			a = -a
		}
		sum += a
	}
	return sum/float64(len(frame)) >= v.threshold
}

package audio

import "math"

// LowPass removes what a lower sample rate cannot hold, before a PCMResampler
// takes the audio down to it: interpolation alone folds everything above half
// the new rate back into the voice as noise. It keeps its state across chunks
// and delays the audio by about a millisecond.
type LowPass struct {
	taps []float64
	past []float64 // the last len(taps)-1 samples, oldest first
}

// NewLowPass prepares audio at rate src for a resampler down to dst.
func NewLowPass(src, dst int) *LowPass {
	// A windowed sinc (Hamming): flat up to 0.4 of the new rate, closed at its half.
	cutoff := 0.45 * float64(dst) / float64(src)
	n := int(math.Ceil(3.3*float64(src)/(0.1*float64(dst)))) | 1
	taps := make([]float64, n)
	sum := 0.0
	for i := range taps {
		x := float64(i - n/2)
		v := 2 * cutoff
		if x != 0 {
			v = math.Sin(2*math.Pi*cutoff*x) / (math.Pi * x)
		}
		taps[i] = v * (0.54 - 0.46*math.Cos(2*math.Pi*float64(i)/float64(n-1)))
		sum += taps[i]
	}
	for i := range taps {
		taps[i] /= sum
	}
	return &LowPass{taps: taps, past: make([]float64, n-1)}
}

// Push filters a chunk; as many samples come out as go in.
func (f *LowPass) Push(samples []int16) []int16 {
	line := make([]float64, 0, len(f.past)+len(samples))
	line = append(line, f.past...)
	for _, s := range samples {
		line = append(line, float64(s))
	}
	out := make([]int16, len(samples))
	for i := range out {
		sum := 0.0
		for j, tap := range f.taps {
			sum += tap * line[i+j]
		}
		out[i] = int16(math.Round(max(math.MinInt16, min(math.MaxInt16, sum))))
	}
	copy(f.past, line[len(samples):])
	return out
}

package audio

import (
	"math"
	"testing"
)

// toneLevel takes a tone through the filter in uneven chunks and a resampler
// down to 16 kHz, and returns how loud it comes out, relative to how it went in.
func toneLevel(hz float64, src int) float64 {
	const amplitude = 10000
	filter, resampler := NewLowPass(src, 16000), NewPCMResampler(src, 16000)
	in := make([]int16, src/2)
	for i := range in {
		in[i] = int16(amplitude * math.Sin(2*math.Pi*hz*float64(i)/float64(src)))
	}
	var out []int16
	for i, size := 0, 1; i < len(in); size = size%700 + 97 {
		end := min(len(in), i+size)
		out = append(out, resampler.Push(filter.Push(in[i:end]))...)
		i = end
	}
	out = out[400 : len(out)-400]
	sum := 0.0
	for _, s := range out {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(2*sum/float64(len(out))) / amplitude
}

func TestLowPassKeepsTheVoiceAndStopsAliases(t *testing.T) {
	for _, src := range []int{24000, 44100, 48000} {
		for _, hz := range []float64{200, 1000, 3000} {
			if got := toneLevel(hz, src); got < 0.9 || got > 1.05 {
				t.Errorf("%d Hz tone at %d: level %.3f, want about 1", int(hz), src, got)
			}
		}
		for _, hz := range []float64{8500, 10000, 11500} {
			if got := toneLevel(hz, src); got > 0.01 {
				t.Errorf("%d Hz tone at %d: level %.3f comes back as an alias", int(hz), src, got)
			}
		}
	}
}

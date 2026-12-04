package main

import (
	"math"
	"math/rand"
)

// resample converts with a windowed-sinc low-pass, so a 44.1 kHz voice does
// not fold its top octave into the 16 kHz copy the models hear.
func resample(in []float32, from, to int) []float32 {
	if from == to {
		return append([]float32(nil), in...)
	}
	ratio := float64(to) / float64(from)
	cutoff := math.Min(1, ratio) * 0.95
	const half = 16 // taps each side, in input samples at the lower rate
	width := float64(half) / math.Min(1, ratio)
	n := int(float64(len(in)) * ratio)
	out := make([]float32, n)
	for i := range out {
		center := float64(i) / ratio
		lo := int(math.Ceil(center - width))
		hi := int(math.Floor(center + width))
		var sum, norm float64
		for j := max(lo, 0); j <= hi && j < len(in); j++ {
			x := float64(j) - center
			w := 0.5 + 0.5*math.Cos(math.Pi*x/width) // Hann
			s := cutoff
			if x != 0 {
				s = math.Sin(math.Pi*cutoff*x) / (math.Pi * x)
			}
			sum += float64(in[j]) * s * w
			norm += s * w
		}
		if norm != 0 {
			out[i] = float32(sum / norm)
		}
	}
	return out
}

// pinkNoise is n samples of 1/f noise at RMS 1 (Voss-McCartney, 8 rows).
func pinkNoise(rng *rand.Rand, n int) []float32 {
	const rows = 8
	var r [rows]float64
	var sum float64
	out := make([]float32, n)
	for i := range out {
		k := 0
		for c := i; c&1 == 1 && k < rows-1; c >>= 1 {
			k++
		}
		sum -= r[k]
		r[k] = rng.NormFloat64()
		sum += r[k]
		out[i] = float32(sum + rng.NormFloat64())
	}
	return scaleTo(out, 1)
}

// roomImpulse is a small room's response: the direct sound, a few early
// reflections and an exponential diffuse tail of the given RT60.
func roomImpulse(rng *rand.Rand, rt60 float64, directToReverbDB float64) []float32 {
	n := int(rt60 * 16000)
	h := make([]float32, n)
	decay := math.Log(1000) / (rt60 * 16000) // -60 dB at rt60
	for i := 1; i < n; i++ {
		h[i] = float32(rng.NormFloat64() * math.Exp(-decay*float64(i)))
	}
	for _, ms := range []float64{3.1, 5.7, 8.9, 13.3} {
		if i := int(ms * 16); i < n {
			h[i] += float32(0.5 * math.Exp(-decay*float64(i)))
		}
	}
	// Set the direct-to-reverberant ratio.
	var tail float64
	for _, v := range h[1:] {
		tail += float64(v) * float64(v)
	}
	g := math.Sqrt(1/tail) * math.Pow(10, -directToReverbDB/20)
	for i := range h {
		h[i] *= float32(g)
	}
	h[0] = 1
	return h
}

func convolve(x, h []float32) []float32 {
	out := make([]float32, len(x)+len(h)-1)
	for i, v := range x {
		if v == 0 {
			continue
		}
		for j, w := range h {
			out[i+j] += v * w
		}
	}
	return out[:len(x)]
}

func rms(x []float32) float64 {
	if len(x) == 0 {
		return 0
	}
	var s float64
	for _, v := range x {
		s += float64(v) * float64(v)
	}
	return math.Sqrt(s / float64(len(x)))
}

// activeRMS is the RMS over the 20 ms frames within 30 dB of the loudest:
// the level of the speech, not of the pauses around it.
func activeRMS(x []float32) float64 {
	const f = 320
	var levels []float64
	loud := 0.0
	for i := 0; i+f <= len(x); i += f {
		l := rms(x[i : i+f])
		levels = append(levels, l)
		loud = math.Max(loud, l)
	}
	var s float64
	var k int
	for _, l := range levels {
		if l > loud*0.0316 {
			s += l * l
			k++
		}
	}
	if k == 0 {
		return 0
	}
	return math.Sqrt(s / float64(k))
}

func scaleTo(x []float32, target float64) []float32 {
	r := rms(x)
	if r == 0 {
		return x
	}
	g := float32(target / r)
	for i := range x {
		x[i] *= g
	}
	return x
}

func gain(x []float32, g float64) []float32 {
	out := make([]float32, len(x))
	for i, v := range x {
		out[i] = v * float32(g)
	}
	return out
}

func dbfs(db float64) float64 { return math.Pow(10, db/20) }

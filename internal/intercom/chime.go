package intercom

import (
	"math"
	"time"
)

// The call chimes: a bell that rises when someone joins the call and falls when
// someone leaves. They are rendered once, at the rate the call is mixed at. The
// bell timbre (sharp attack, ringing decay) sets them apart from the ask flow's
// soft "listening" tones.
var (
	joinChime  = renderBells(bridgeRate, 783.99, 1174.66) // G5 -> D6
	leaveChime = renderBells(bridgeRate, 1174.66, 783.99) // D6 -> G5
)

// The ring-back tone a call that waits for an answer plays to the nodes waiting
// in it, when asked to: the European ring-back, 425 Hz, 1.5 s on and 3 s off.
var waitTone = renderTone(bridgeRate, 425, 1500*time.Millisecond)

const waitToneGap = 3 * time.Second

// renderTone synthesizes a steady sine tone of the given length, mono PCM16 at
// sampleRate. Raised-cosine ramps at both ends start and end it at zero, so it
// neither clicks nor thumps.
func renderTone(sampleRate int, freq float64, length time.Duration) []int16 {
	const (
		rampMs = 25
		amp    = 0.25
	)
	sr := float64(sampleRate)
	n := int(sr * length.Seconds())
	ramp := float64(sampleRate * rampMs / 1000)
	out := make([]int16, n)
	for i := range out {
		env := 1.0
		if edge := float64(min(i, n-1-i)); edge < ramp {
			env = 0.5 - 0.5*math.Cos(math.Pi*edge/ramp)
		}
		out[i] = int16(amp * env * math.Sin(2*math.Pi*freq*float64(i)/sr) * 32767)
	}
	return out
}

// renderBells synthesizes the given notes as overlapping bell strikes, mono
// PCM16 at sampleRate.
func renderBells(sampleRate int, notes ...float64) []int16 {
	const (
		strikeMs = 110 // time between strikes
		ringMs   = 320 // how long a strike rings
		attackMs = 4   // ramp that avoids a click on the strike
		decayMs  = 70  // time constant of the ring
		amp      = 0.28
	)
	sr := float64(sampleRate)
	strikeN := int(sr * strikeMs / 1000)
	ringN := int(sr * ringMs / 1000)
	attackN := sr * attackMs / 1000

	mix := make([]float64, strikeN*(len(notes)-1)+ringN)
	for k, f := range notes {
		for i := 0; i < ringN; i++ {
			t := float64(i) / sr
			env := math.Exp(-t * 1000 / decayMs)
			if a := float64(i) / attackN; a < 1 {
				env *= a
			}
			// Fade the last milliseconds to exactly zero so the end does not click.
			if left := float64(ringN-i) / attackN; left < 1 {
				env *= left
			}
			// A second partial an octave up gives the strike its brightness.
			v := math.Sin(2*math.Pi*f*t) + 0.35*math.Sin(2*math.Pi*2*f*t)
			mix[k*strikeN+i] += amp * env * v
		}
	}

	out := make([]int16, len(mix))
	for i, v := range mix {
		out[i] = int16(math.Max(-1, math.Min(1, v)) * 32767)
	}
	return out
}

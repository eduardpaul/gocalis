// Package wakeflow holds the decisions a node makes between its wake word
// firing and its turn starting: how long to keep listening before judging,
// whether a command follows the wake word in one breath, and how loud the
// voice activity detector should hear the turn. The node runtime and the
// wake word evaluation tool (tools/wakeeval) both use it, so what is measured
// is what runs.
package wakeflow

import (
	"context"
	"math"
	"sync/atomic"
	"time"

	"gocalis/internal/audio"
	"gocalis/internal/session"
)

const sampleRate = 16000

// One breath: "Hey Alfred, enciende la luz" with no pause for the reply.
//
// The spotter fires after the wake word has ended (its right context), and
// the VAD stops calling it speech a window later, so speech that the VAD
// reports more than FollowSkip after the detection is new speech. Speech
// starting later than about FollowWindow - FollowSkip - 0.25 s (the VAD's
// minimum speech duration) is a person waiting for the reply.
const (
	// FollowSkip is how long after the detection speech is not counted.
	FollowSkip = 300 * time.Millisecond
	// FollowWindow is how much audio after the detection is heard before
	// deciding.
	FollowWindow = 1000 * time.Millisecond
	// FollowMinSpeech is how much speech after FollowSkip makes it one breath.
	FollowMinSpeech = 100 * time.Millisecond
)

// GainSeconds is how much audio before the detection holds the wake word,
// for its level: the loudest 32 ms of the whole pre-roll could be a door
// slam two seconds before anyone spoke.
const GainSeconds = 1.2

// Samples is d at 16 kHz.
func Samples(d time.Duration) int { return int(d.Seconds() * sampleRate) }

// SecondsToSamples is s seconds at 16 kHz.
func SecondsToSamples(s float64) int { return int(s * sampleRate) }

// SpeechFollows reports whether follow, capturing since the detection, has
// heard a command start right after the wake word.
func SpeechFollows(follow *session.Session) bool {
	return follow.SpeechAfter(Samples(FollowSkip)) >= Samples(FollowMinSpeech)
}

// WaitFed blocks until follow has been fed n samples, ctx ends, or audio has
// stopped arriving (the wall clock has run 1 s past n samples' worth). It
// reports whether the samples arrived.
func WaitFed(ctx context.Context, follow *session.Session, n int) bool {
	deadline := time.Now().Add(time.Duration(float64(n)/sampleRate*float64(time.Second)) + time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for follow.Fed() < n {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
	return true
}

// WakeGain is the gain for the VAD during a turn the wake word started,
// judged from the pre-roll that ends at the detection.
func WakeGain(preroll []float32) float64 {
	if n := SecondsToSamples(GainSeconds); len(preroll) > n {
		preroll = preroll[len(preroll)-n:]
	}
	return audio.VADGain(preroll)
}

// Gain is the gain the VAD hears a node's audio at, safe for concurrent use:
// set by the wake word's turn, read by the audio path. The zero value is 1.
type Gain struct{ bits atomic.Uint64 }

// Set changes the gain; 1 (or less) means none.
func (g *Gain) Set(v float64) {
	if v <= 1 || math.IsNaN(v) {
		v = 0
	}
	g.bits.Store(math.Float64bits(v))
}

// Get returns the gain, 1 when none is set.
func (g *Gain) Get() float64 {
	if v := math.Float64frombits(g.bits.Load()); v > 1 {
		return v
	}
	return 1
}

// Apply returns samples raised by the gain, in buf when it has to copy, or
// samples themselves when there is no gain.
func (g *Gain) Apply(buf, samples []float32) []float32 {
	v := g.Get()
	if v == 1 {
		return samples
	}
	return audio.Amplify(buf, samples, v)
}

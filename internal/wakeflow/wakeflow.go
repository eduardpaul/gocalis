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
// The spotter fires after the wake word has ended (its right context), so
// speech more than FollowSkip after the detection is new speech. The VAD alone
// cannot tell: after a loud word it may go on reporting speech for most of a
// second of silence, so the level counts too (SpeechFollows).
// Speech starting later than about FollowWindow - FollowSkip - 0.25 s (the VAD's
// minimum speech duration) is a person waiting for the reply.
const (
	// FollowSkip is how long after the detection speech is not counted.
	FollowSkip = 300 * time.Millisecond
	// FollowWindow is how much audio after the detection is heard before
	// deciding.
	FollowWindow = 1000 * time.Millisecond
	// FollowMinSpeech is how much speech after FollowSkip makes it one breath.
	FollowMinSpeech = 100 * time.Millisecond
	// FollowQuieterDB is how far below the wake word a command is expected to
	// be at most: the same person, in the same breath.
	FollowQuieterDB = 20.0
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
// heard a command start right after the wake word, which wake holds: speech
// between FollowSkip and FollowWindow after it. Speech later than that is
// someone who waited for the reply, however late the decision is taken.
//
// Speech more than FollowQuieterDB below the wake word is the VAD letting go of
// it, unless there is more to go by: it is still going on when the window ends,
// or worded, that the second opinion read words after the wake phrase.
func SpeechFollows(wake []float32, follow *session.Session, worded bool) bool {
	skip, window, enough := Samples(FollowSkip), Samples(FollowWindow), Samples(FollowMinSpeech)
	runs := follow.SpeechRuns() // before the audio, which then holds them all
	spoken := 0
	for _, run := range runs {
		n := max(0, min(run[1], window)-max(run[0], skip))
		if spoken += n; n >= enough && run[1] >= window {
			return true
		}
	}
	if worded || spoken < enough {
		return spoken >= enough
	}
	floor := loudest(wake) * math.Pow(10, -FollowQuieterDB/10)
	heard := follow.Snapshot()
	heard = heard[:min(len(heard), window)]
	var level levelMeter
	loud := 0
	for i, s := range heard {
		above := level.add(s) >= floor
		for len(runs) > 0 && runs[0][1] <= i {
			runs = runs[1:]
		}
		if above && i >= skip && len(runs) > 0 && runs[0][0] <= i {
			loud++
		}
	}
	return loud >= enough
}

// WaitFed blocks until follow has been fed n samples, ctx ends, or audio has
// stopped arriving (the wall clock has run 1 s past n samples' worth). It
// reports whether the samples arrived.
func WaitFed(ctx context.Context, follow *session.Session, n int) bool {
	return WaitFor(ctx, n, follow.Fed)
}

// WaitFor is WaitFed for any count of samples heard: it blocks until heard()
// reaches n, ctx ends, or the wall clock has run 1 s past n samples' worth.
func WaitFor(ctx context.Context, n int, heard func() int) bool {
	deadline := time.Now().Add(time.Duration(float64(n)/sampleRate*float64(time.Second)) + time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for heard() < n {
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

// NoiseCeilingDBFS is as loud as the gain may make the room's background
// (the quietest frames of the pre-roll): a television or a hum raised to
// speech level would keep a turn from ever hearing silence.
const NoiseCeilingDBFS = -55.0

// WakeAudio is the part of the pre-roll that ends at a detection which holds
// the wake word: its last GainSeconds.
func WakeAudio(preroll []float32) []float32 {
	if n := SecondsToSamples(GainSeconds); len(preroll) > n {
		return preroll[len(preroll)-n:]
	}
	return preroll
}

// WakeGain is the gain for the VAD during a turn the wake word started,
// judged from the pre-roll that ends at the detection: the wake word's level
// (its last GainSeconds), held down so the background stays below
// NoiseCeilingDBFS.
func WakeGain(preroll []float32) float64 {
	g := audio.VADGain(WakeAudio(preroll))
	if floor := audio.NoiseFloorRMS(preroll); floor > 0 {
		g = math.Min(g, math.Max(1, math.Pow(10, NoiseCeilingDBFS/20)/floor))
	}
	return g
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

// LevelWindow is how much audio a level is taken over: long enough to bridge
// the dips inside a word, short enough to follow its end.
const LevelWindow = 128 * time.Millisecond

// Floor keeps what is much quieter than the wake word from counting as speech
// during the turn it started: a television's voices are speech to the VAD, and
// the turn would listen for as long as they talk. Set and Clear are the wake
// word's turn's and safe for concurrent use; Above is the audio path's alone.
// The zero value has no floor.
type Floor struct {
	power atomic.Uint64 // the lowest mean square that counts, as float bits
	level levelMeter
}

// Set puts the floor db below the level of the loudest voice in wake, the audio
// that holds the wake word, and returns that level in dBFS.
func (f *Floor) Set(wake []float32, db float64) float64 {
	power := loudest(wake)
	f.power.Store(math.Float64bits(power * math.Pow(10, -db/10)))
	return 10 * math.Log10(power+1e-10)
}

// Clear takes the floor away.
func (f *Floor) Clear() { f.power.Store(0) }

// Above takes in the node's next samples and reports whether they are loud
// enough to be the speaker. Always so without a floor.
func (f *Floor) Above(samples []float32) bool {
	floor := math.Float64frombits(f.power.Load())
	if floor == 0 {
		return true
	}
	loudest := 0.0
	for _, s := range samples {
		loudest = math.Max(loudest, f.level.add(s))
	}
	return loudest >= floor
}

// levelMeter is the mean square of the last LevelWindow of audio.
type levelMeter struct {
	squares [int(LevelWindow * sampleRate / time.Second)]float64
	next    int
	sum     float64
}

// Level is the level of the loudest voice in x, in dBFS.
func Level(x []float32) float64 { return 10 * math.Log10(loudest(x)+1e-10) }

// loudest is the mean square of the loudest LevelWindow in x.
func loudest(x []float32) float64 {
	var m levelMeter
	power := 0.0
	for _, s := range x {
		power = math.Max(power, m.add(s))
	}
	return power
}

func (m *levelMeter) add(s float32) float64 {
	sq := float64(s) * float64(s)
	m.sum += sq - m.squares[m.next]
	m.squares[m.next] = sq
	if m.next++; m.next == len(m.squares) {
		// Summed anew once a window: the rounding of a running sum adds up.
		m.next, m.sum = 0, 0
		for _, v := range m.squares {
			m.sum += v
		}
	}
	return math.Max(0, m.sum) / float64(len(m.squares))
}

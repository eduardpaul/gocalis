package audionode

import (
	"context"
	"math"
	"time"
)

// Track is what a sound is to the others that play on the same speaker. Each
// track has a level of its own.
type Track int

const (
	// Voice is what is said to somebody, and a call.
	Voice Track = iota
	// Alert is what somebody has to react to: an alarm, a timer.
	Alert
	// Media is music.
	Media
	// Tracks is how many there are.
	Tracks
)

// Silent is the level of a track that runs on unheard, in dB.
var Silent = math.Inf(-1)

// Output is a node's speaker. It plays several sounds at once and decides
// nothing about them: which may sound, and how loud, is focus's to say.
type Output interface {
	// Play starts src on a track and returns at once.
	Play(t Track, src PCM16Source, o PlayOptions) Playback
	// SetGain changes a track's level to db (0: as it is, Silent: unheard) over
	// ramp.
	SetGain(t Track, db float64, ramp time.Duration)
	// Audible tells whether anything can be heard: if so, now is true, and if not,
	// until when something could (zero: nothing was ever played).
	Audible() (now bool, until time.Time)
}

// PlayOptions narrows how a sound is played.
type PlayOptions struct {
	// Tap gets all that the speaker plays while the sound does, each chunk as it
	// is handed to the device: an echo canceller's reference.
	Tap func(pcm []int16)
}

// Playback is one sound on an Output.
type Playback interface {
	// Pause keeps the sound where it is, until Resume.
	Pause()
	Resume()
	// Stop ends it, with Err context.Canceled. It does not wait for that.
	Stop()
	// Heard is how much of it has come out of the speaker.
	Heard() time.Duration
	// Done is closed once it has been heard to its end, was stopped or failed. Its
	// source is not read any more then.
	Done() <-chan struct{}
	// Err is why it ended, nil when it was heard to its end. It is valid after
	// Done.
	Err() error
}

// PlayAndWait plays src on a track until it has been heard or ctx ends, which
// stops it. It tells how much of it was heard.
func PlayAndWait(ctx context.Context, out Output, t Track, src PCM16Source, o PlayOptions) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	p := out.Play(t, src, o)
	select {
	case <-p.Done():
	case <-ctx.Done():
		p.Stop()
		<-p.Done()
	}
	return p.Heard(), p.Err()
}

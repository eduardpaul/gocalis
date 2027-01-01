// Package focus decides, for one node, who may use its speaker and what the
// others do meanwhile. It touches no audio: whoever holds a grant follows the
// effects it is told.
//
// All of the policy is in one table, in this file.
package focus

import (
	"errors"
	"fmt"
)

var (
	// ErrIntercomActive is returned to a claim on a node that is in an intercom
	// call. It is refused instead of waiting: a human is talking through the node,
	// and what would only play once the call is over is stale by then.
	ErrIntercomActive = errors.New("node is in an intercom call")
	// ErrPreempted ends a grant whose node an intercom call took over.
	ErrPreempted = errors.New("interrupted by an intercom call")
	// ErrYielded ends a grant that only filled a gap (Tone).
	ErrYielded = errors.New("gave way to another turn")
	// ErrStopped ends a grant that was told to stop, and a claim dropped while it
	// waited.
	ErrStopped = errors.New("stopped")
	// ErrReplaced ends music that other music took the place of.
	ErrReplaced = errors.New("replaced by other music")
	// ErrClosed is returned to a claim on a node that is gone.
	ErrClosed = errors.New("node is closed")
)

// Use is what a node is claimed for.
type Use int

const (
	// Media is music.
	Media Use = iota
	// Announcement is a text that answers nobody.
	Announcement
	// Clip is a recording that answers nobody. The wake word does not cut it:
	// nobody knows whether the recording says it.
	Clip
	// Alert is what somebody has to react to: an alarm, a timer.
	Alert
	// Heard is a sound that may be the wake word: it is being looked at.
	Heard
	// Asked is a question to the person that a client asked for.
	Asked
	// Woken is a conversation that the person began, with the wake word.
	Woken
	// Listening is either of those two while the person is to speak.
	Listening
	// Awaiting is a conversation whose answer somebody is working on.
	Awaiting
	// Replying is a conversation that is answered. What the wake word does to a
	// text that is said (Announcement), it does to this one.
	Replying
	// Closing is a conversation that is over unless something follows at once. It
	// only keeps the music from coming back in between.
	Closing
	// Tone is the sound of a call that waits to be answered. It fills a gap, and
	// gives way to everything.
	Tone
	// Call is an intercom call in which people talk.
	Call

	uses
)

var useNames = [uses]string{"media", "announcement", "clip", "alert", "heard", "asked", "woken", "listening", "awaiting", "replying", "closing", "tone", "call"}

func (u Use) String() string {
	if u < 0 || u >= uses {
		return fmt.Sprintf("use %d", int(u))
	}
	return useNames[u]
}

// Conversation tells whether the use is an exchange with a person.
func (u Use) Conversation() bool { return u >= Asked && u <= Closing }

// Kind is what a grant's holder does with its sound, from nothing to the most.
type Kind int

const (
	// Full: it sounds as it is.
	Full Kind = iota
	// Duck: it gets quieter.
	Duck
	// Mute: it runs on unheard.
	Mute
	// Pause: it stops, and keeps its place.
	Pause
	// End: it is over. The grant's context has ended, with the reason.
	End
)

func (k Kind) String() string {
	return [...]string{"full", "duck", "mute", "pause", "end"}[k]
}

// entry is what becomes of a claim.
type entry int

const (
	in     entry = iota // it gets in beside the other
	waits               // until the other is done
	refuse              // it fails
)

// rule is what one use of a node does to another one.
type rule struct {
	// does is what it does to the other that is there already, and why, if that
	// is to End it.
	does Kind
	why  error
	// lets is what it does to the other that comes, and why, if that is to refuse
	// it.
	lets  entry
	since error
}

var (
	wait      = rule{lets: waits}
	duck      = rule{does: Duck}
	mute      = rule{does: Mute}
	pause     = rule{does: Pause}
	cut       = rule{does: End, why: ErrStopped, lets: waits}
	replace   = rule{does: End, why: ErrReplaced}
	giveWay   = rule{does: End, why: ErrYielded, lets: waits}
	takeOver  = rule{does: End, why: ErrPreempted, lets: refuse, since: ErrIntercomActive}
	occupied  = rule{lets: refuse, since: ErrIntercomActive}
	undecided = wait // half a second, until it is known what was heard
)

// rules[a][b] is what a does to b. What is not there leaves the other alone. What
// ends another gets in once that one has let go.
//
// A new behaviour is a changed cell, and not a new kind of anything.
var rules = [uses]map[Use]rule{
	Media: {
		Media: replace,
	},
	Announcement: {
		Media:        duck,
		Alert:        duck,
		Announcement: wait,
		Clip:         wait,
		Asked:        wait,
		Woken:        wait,
		Replying:     wait,
		Tone:         giveWay,
	},
	Clip: {
		Media:        duck,
		Alert:        duck,
		Announcement: wait,
		Clip:         wait,
		Asked:        wait,
		Woken:        wait,
		Replying:     wait,
		Tone:         giveWay,
	},
	Alert: {
		Media: duck,
		Alert: wait,
		Tone:  giveWay,
	},
	Heard: {
		Media:        duck,
		Alert:        duck,
		Announcement: undecided,
		Clip:         undecided,
		Asked:        undecided,
		Replying:     undecided,
		Heard:        wait,
		Tone:         giveWay,
	},
	Asked: {
		Media:        pause,
		Alert:        duck,
		Announcement: wait,
		Clip:         wait,
		Asked:        wait,
		Woken:        wait,
		Replying:     wait,
		Closing:      cut,
		Tone:         giveWay,
	},
	Woken: {
		Media:        pause,
		Alert:        duck,
		Announcement: cut,
		Clip:         wait,
		Asked:        wait,
		Woken:        wait,
		Awaiting:     cut,
		Replying:     cut,
		Closing:      cut,
		Tone:         giveWay,
	},
	Listening: {
		Media:        pause,
		Alert:        mute,
		Announcement: wait,
		Clip:         wait,
		Asked:        wait,
		Woken:        wait,
		Replying:     wait,
		Tone:         giveWay,
	},
	Awaiting: {
		Media:        pause,
		Alert:        duck,
		Announcement: wait,
		Clip:         wait,
		Asked:        wait,
		Replying:     wait,
		Tone:         giveWay,
	},
	Replying: {
		Media:        pause,
		Alert:        duck,
		Announcement: wait,
		Clip:         wait,
		Asked:        wait,
		Replying:     wait,
		Closing:      cut,
		Tone:         giveWay,
	},
	Closing: {
		Media: pause,
		Tone:  giveWay,
	},
	Tone: {
		Media:        pause,
		Alert:        wait,
		Announcement: wait,
		Clip:         wait,
		Heard:        wait,
		Asked:        wait,
		Woken:        wait,
		Replying:     wait,
		Tone:         wait,
	},
	Call: {
		Media:        pause,
		Alert:        duck,
		Announcement: takeOver,
		Clip:         takeOver,
		Heard:        takeOver,
		Asked:        takeOver,
		Woken:        takeOver,
		Listening:    takeOver,
		Awaiting:     takeOver,
		Replying:     takeOver,
		Closing:      takeOver,
		Tone:         takeOver,
		Call:         occupied,
	},
}

// rank orders claims by use, before their priority: the highest goes first. What
// has one holds up, while it waits, what it would hold up if it were in.
func (u Use) rank() int {
	switch u {
	case Call:
		return 3
	case Woken:
		return 2
	case Replying:
		return 1
	}
	return 0
}

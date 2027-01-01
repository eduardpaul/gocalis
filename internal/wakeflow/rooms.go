package wakeflow

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"
)

// One person's wake word may be heard in several rooms. Rooms has one of them
// answer: the one that heard it loudest.
const (
	// RoomsHold is how long after a detection the other rooms' are waited for.
	// It costs nothing with kws.verify, which hears 0.4 s more anyway.
	RoomsHold = 300 * time.Millisecond
	// RoomsWindow is how far apart two detections of one wake word may be: a
	// camera's audio comes about 1 s late.
	RoomsWindow = 1500 * time.Millisecond
	// roomsKept is how long a wake word that was answered is remembered. The
	// recognizer may still be on another room's recording of it.
	roomsKept = time.Minute
)

// Rooms decides which node answers a wake word. The zero value is ready.
type Rooms struct {
	mu      sync.Mutex
	claims  []*Claim
	changed chan struct{} // closed, and replaced, when a claim ends or steps back
}

// Seat is the place in an intercom call of a node that heard the wake word. The
// zero value is a node that is in none.
type Seat struct {
	Call any // which call, nil: none
	// HearsCall tells that the node's microphone has what its speaker plays: the
	// others' wake words too, maybe louder than where they were said.
	HearsCall bool
}

// Claim is one node's detection of the wake word. A nil one always answers.
type Claim struct {
	rooms    *Rooms
	node     string
	from, to time.Time // the wake word was said somewhere in between
	decide   time.Time // not before
	level    float64
	seat     Seat
	first    bool // it is its turn to answer: the others wait for what it does
	answered bool
}

// Heard enters a detection of node's, in audio that lasted from from to to.
// level is how loud the wake word was there (WakeLevel), and hold how long the
// other rooms are waited for. Done must be called on the claim.
func (r *Rooms) Heard(node string, from, to time.Time, level float64, seat Seat, hold time.Duration) *Claim {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.claims = slices.DeleteFunc(r.claims, func(c *Claim) bool { return c.answered && now.Sub(c.to) > roomsKept })
	c := &Claim{rooms: r, node: node, from: from, to: to, decide: now.Add(hold), level: level, seat: seat}
	r.claims = append(r.claims, c)
	return c
}

// First waits until it is c's turn to answer: every louder room's detection of
// the same wake word came to nothing. It returns false when another node
// answered, and which, or when ctx ended.
func (c *Claim) First(ctx context.Context) (ok bool, other string) {
	if c == nil {
		return true, ""
	}
	timer := time.NewTimer(time.Until(c.decide))
	defer timer.Stop()
	held := timer.C
	for {
		changed, ok, other := c.look()
		if ok || other != "" {
			return ok, other
		}
		select {
		case <-held:
			held = nil
		case <-changed:
		case <-ctx.Done():
			return false, ""
		}
	}
}

func (c *Claim) look() (changed <-chan struct{}, ok bool, other string) {
	r := c.rooms
	r.mu.Lock()
	defer r.mu.Unlock()
	best := c
	for _, o := range r.claims {
		if !c.rivals(o) {
			continue
		}
		if o.answered {
			return nil, false, o.node
		}
		if o.first || (!best.first && o.loudness() > best.loudness()) {
			best = o
		}
	}
	if best == c && !time.Now().Before(c.decide) {
		c.first = true
		return nil, true, ""
	}
	if r.changed == nil {
		r.changed = make(chan struct{})
	}
	return r.changed, false, ""
}

// Answer has c's node answer the wake word, and no other, once First let it. A
// louder room whose detection came after that goes first all the same: Answer
// then waits for what comes of it, and returns what First does.
func (c *Claim) Answer(ctx context.Context) (ok bool, other string) {
	for c != nil && !c.take() {
		if ok, other = c.First(ctx); !ok {
			return false, other
		}
	}
	return true, ""
}

// take answers the wake word, or leaves c's turn to a louder room.
func (c *Claim) take() bool {
	r := c.rooms
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.answered {
		return true
	}
	c.answered = !slices.ContainsFunc(r.claims, func(o *Claim) bool { return c.rivals(o) && o.loudness() > c.loudness() })
	c.first = c.answered
	r.notify()
	return c.answered
}

// loudness is the level c is compared by. What a node heard of its own call's
// speaker counts below everything as long as the room it was said in claims it
// too. That room is then compared with those outside the call. r.mu is held.
func (c *Claim) loudness() float64 {
	if c.seat.Call != nil && c.seat.HearsCall && slices.ContainsFunc(c.rooms.claims, func(o *Claim) bool {
		return c.rivals(o) && o.seat.Call == c.seat.Call && !o.seat.HearsCall
	}) {
		return c.level - 200
	}
	return c.level
}

// rivals tells whether o is another node's detection of the same wake word.
func (c *Claim) rivals(o *Claim) bool {
	return o.node != c.node && !o.from.After(c.to) && !c.from.After(o.to)
}

// Done takes c back, unless it answered: the next room may.
func (c *Claim) Done() {
	if c == nil {
		return
	}
	r := c.rooms
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.answered {
		return
	}
	r.claims = slices.DeleteFunc(r.claims, func(o *Claim) bool { return o == c })
	r.notify()
}

// notify wakes the claims that wait. r.mu is held.
func (r *Rooms) notify() {
	if r.changed != nil {
		close(r.changed)
		r.changed = nil
	}
}

// WakeLevel is how loud the wake word is in samples, in dBFS: the level its
// loudest tenth (by 20 ms frames) reaches, so that a click does not count.
//
// It is not measured against the background: a microphone that suppresses noise
// has hardly any, and would win from the far end of the house.
func WakeLevel(samples []float32) float64 {
	frame := Samples(20 * time.Millisecond)
	var power []float64
	for ; len(samples) >= frame; samples = samples[frame:] {
		total := 0.0
		for _, s := range samples[:frame] {
			total += float64(s) * float64(s)
		}
		power = append(power, total/float64(frame))
	}
	if len(power) == 0 {
		return -100
	}
	slices.Sort(power)
	return 10 * math.Log10(power[len(power)*9/10]+1e-10)
}

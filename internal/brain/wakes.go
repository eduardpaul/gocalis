package brain

import (
	"context"
	"sync"
	"time"
)

const (
	// sameWake is how far apart two nodes may hear one wake word: measured, 0.3 s
	// at most between two rooms, and a device on Wi-Fi may be late by a stall.
	sameWake = 1500 * time.Millisecond
	// rivalCheck is how long a node waits for the check of a wake word that
	// another one heard louder. It is nearly always over by then: a node decides
	// a second after the wake word, and a check takes about 0.6 s.
	rivalCheck = 700 * time.Millisecond
	// wakesKept is how long a wake word is remembered.
	wakesKept = 15 * time.Second
)

// Wakes makes a wake word that several nodes hear be answered once, by the one
// that heard it loudest: the one the speaker is nearest to. Each node says what
// it heard (Hear), whether it stands (Stand, Refuse), and asks before it starts
// its turn (Answer). The zero value is ready to use.
type Wakes struct {
	mu    sync.Mutex
	heard []*Wake
}

// Wake is one wake word as one node heard it.
type Wake struct {
	all      *Wakes
	node     string
	from, to time.Time
	level    float64
	state    wakeState
}

type wakeState int

const (
	wakeChecking wakeState = iota
	wakeStands
	wakeAnswered // its turn has started
	wakeOut      // refused, or left to another node
)

// Hear tells that node heard the wake word somewhere between from and to (the
// same instant, when it is known), at level dBFS.
func (w *Wakes) Hear(node string, from, to time.Time, level float64) *Wake {
	w.mu.Lock()
	defer w.mu.Unlock()
	kept := w.heard[:0]
	for _, h := range w.heard {
		if to.Sub(h.to) < wakesKept {
			kept = append(kept, h)
		}
	}
	clear(w.heard[len(kept):])
	h := &Wake{all: w, node: node, from: from, to: to, level: level}
	w.heard = append(kept, h)
	return h
}

// Stand tells that the wake word passed the node's check.
func (h *Wake) Stand() { h.set(wakeStands) }

// Refuse tells that it did not: it keeps no other node from answering.
func (h *Wake) Refuse() { h.set(wakeOut) }

func (h *Wake) set(state wakeState) {
	h.all.mu.Lock()
	h.state = state
	h.all.mu.Unlock()
}

// Answer reports whether the node is to answer its wake word. If not, another
// one is, which heard it louder or is answering it already. It waits for the
// check of a louder one that is still under way, for rivalCheck at most.
func (h *Wake) Answer(ctx context.Context) (by *Wake, ok bool) {
	deadline := time.Now().Add(rivalCheck)
	for {
		rival, wait := h.decide(time.Now().Before(deadline) && ctx.Err() == nil)
		if !wait {
			return rival, rival == nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// decide is one look at the other nodes: the one to leave the wake word to, or
// nil when h takes it, or (only if patient) that it is too soon to say.
func (h *Wake) decide(patient bool) (rival *Wake, wait bool) {
	h.all.mu.Lock()
	defer h.all.mu.Unlock()
	for _, o := range h.all.heard {
		if o.node == h.node || o.from.Sub(h.to) >= sameWake || h.from.Sub(o.to) >= sameWake {
			continue
		}
		switch {
		case o.state == wakeAnswered, o.state == wakeStands && o.nearer(h):
			h.state = wakeOut
			return o, false
		case o.state == wakeChecking && o.nearer(h):
			wait = patient
		}
	}
	if !wait {
		h.state = wakeAnswered
	}
	return nil, wait
}

// nearer reports whether h is the one to answer, of two that heard the same.
func (h *Wake) nearer(o *Wake) bool {
	if h.level != o.level {
		return h.level > o.level
	}
	return h.node < o.node
}

// Node is the node that heard it, and Level how loud, in dBFS.
func (h *Wake) Node() string   { return h.node }
func (h *Wake) Level() float64 { return h.level }

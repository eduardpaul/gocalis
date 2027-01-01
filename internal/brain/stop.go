package brain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"gocalis/internal/focus"
)

// StoppedError is what a speak or play request that was stopped fails with. It
// is an focus.ErrStopped.
type StoppedError struct {
	// Played is about how much of it was heard.
	Played time.Duration
}

func (e *StoppedError) Error() string {
	return fmt.Sprintf("%v after %.1f s", focus.ErrStopped, e.Played.Seconds())
}

func (e *StoppedError) Unwrap() error { return focus.ErrStopped }

type layer struct {
	name string
	uses []focus.Use
}

// layers are what a node can sound, the topmost first: what a stop ends by name.
// What waits for its answer, or is over unless something follows, is silent
// already.
var layers = []layer{
	{"conversation", []focus.Use{focus.Asked, focus.Woken, focus.Listening, focus.Replying}},
	{"alert", []focus.Use{focus.Alert}},
	{"announcement", []focus.Use{focus.Announcement, focus.Clip}},
	{"media", []focus.Use{focus.Media}},
}

// EveryLayer stops all of them.
const EveryLayer = "all"

// IsLayer tells whether Stop knows the layer.
func IsLayer(name string) bool {
	return name == "" || name == EveryLayer || slices.ContainsFunc(layers, func(l layer) bool { return l.name == name })
}

// Stop cuts short what a node sounds, or with nodeID "all" what every node does:
// the layer, every one with EveryLayer, and without one the topmost there is. Also
// while its node connects or rings. With queued what waits for the node in such a
// layer goes too, without a layer all of it; otherwise the next of it follows. An
// intercom call, and what is said inside one, is not touched. It returns the nodes
// there was something to stop on. A node that is idle, or not up, is not an error;
// one gocalis does not have is.
func (b *Brain) Stop(nodeID, layer string, queued bool) ([]string, error) {
	var handles []*NodeHandle
	if nodeID == "all" {
		b.nodesMutex.RLock()
		for _, h := range b.nodes {
			handles = append(handles, h)
		}
		b.nodesMutex.RUnlock()
	} else if h := b.GetNodeHandle(nodeID); h != nil {
		handles = append(handles, h)
	} else if !b.declared(nodeID) {
		return nil, fmt.Errorf("unknown node %q", nodeID)
	}
	var stopped []string
	for _, h := range handles {
		if h.stop(layer, queued) {
			stopped = append(stopped, h.ID)
		}
	}
	sort.Strings(stopped)
	return stopped, nil
}

func (h *NodeHandle) stop(layer string, queued bool) bool {
	stopped := false
	// What waits goes first, or it would be let in by what is stopped.
	if queued {
		for _, l := range layers {
			if layer == "" || layer == EveryLayer || layer == l.name {
				stopped = h.Focus.Drop(l.uses...) || stopped
			}
		}
	}
	for _, l := range layers {
		if layer != "" && layer != EveryLayer && layer != l.name {
			continue
		}
		if h.Focus.Stop(l.uses...) {
			stopped = true
			if layer == "" {
				break
			}
		}
	}
	return stopped
}

// Speaking tells whether the node says a text that the wake word may cut: not a clip, a question or an
// intercom call.
func (h *NodeHandle) Speaking() bool {
	return h.Focus.Uses().Has(focus.Announcement, focus.Replying)
}

// say takes the node for c, a text or a clip, and runs play on it, which tells in
// heard how much of it was. Stopped, at whatever point, it fails with a StoppedError.
func (b *Brain) say(ctx context.Context, handle *NodeHandle, c focus.Claim, play func(ctx context.Context, heard *time.Duration) error) error {
	var heard time.Duration
	turn, err := b.take(ctx, handle, c)
	if err == nil {
		defer turn.Release()
		err = focus.Reason(turn.ctx, play(turn.ctx, &heard))
	}
	return stopped(err, heard)
}

// stopped is err, as a StoppedError if it is that something was stopped.
func stopped(err error, heard time.Duration) error {
	if errors.Is(err, focus.ErrStopped) {
		return &StoppedError{Played: heard}
	}
	return err
}

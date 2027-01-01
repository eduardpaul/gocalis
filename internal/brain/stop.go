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

// Stop cuts short what a node is doing, or with nodeID "all" what every node
// is: a speak, a play or an ask, also while its node connects or rings. With
// queued the turns waiting for the node go too; otherwise the next of them
// follows. An intercom call, and what is said inside one, is not touched. It
// returns the nodes there was something to stop on. A node that is idle, or not
// up, is not an error; one gocalis does not have is.
func (b *Brain) Stop(nodeID string, queued bool) ([]string, error) {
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
		if h.Focus.Stop(stoppable, queued) {
			stopped = append(stopped, h.Node.NodeID)
		}
	}
	sort.Strings(stopped)
	return stopped, nil
}

// stoppable tells whether a use is one that Stop ends.
func stoppable(u focus.Use) bool {
	return u == focus.Announcement || u == focus.Clip || u == focus.Alert || u.Conversation()
}

// StopSpeech stops a text that the node says, and nothing else.
func (h *NodeHandle) StopSpeech() bool {
	return h.Focus.Stop(func(u focus.Use) bool { return u == focus.Announcement }, false)
}

// Speaking tells whether the node says a text: not a clip, the prompt of an ask or
// an intercom call.
func (h *NodeHandle) Speaking() bool { return slices.Contains(h.Focus.Uses(), focus.Announcement) }

// say takes the node for c, a text or a clip, and runs play on it, which tells in
// heard how much of it was. Stopped, at whatever point, it fails with a StoppedError.
func (b *Brain) say(ctx context.Context, handle *NodeHandle, c focus.Claim, play func(ctx context.Context, heard *time.Duration) error) error {
	var heard time.Duration
	turn, err := b.take(ctx, handle, c)
	if err == nil {
		defer turn.Release()
		err = focus.Reason(turn.ctx, play(turn.ctx, &heard))
	}
	if errors.Is(err, focus.ErrStopped) {
		return &StoppedError{Played: heard}
	}
	return err
}

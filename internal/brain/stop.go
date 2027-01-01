package brain

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"gocalis/internal/audionode"
)

// StoppedError is what a speak or play request that was stopped fails with. It
// is an ErrStopped.
type StoppedError struct {
	// Played is about how much of it was heard.
	Played time.Duration
}

func (e *StoppedError) Error() string {
	return fmt.Sprintf("%v after %.1f s", ErrStopped, e.Played.Seconds())
}

func (e *StoppedError) Unwrap() error { return ErrStopped }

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
		if h.queue.stop(false, queued) {
			stopped = append(stopped, h.Node.NodeID)
		}
	}
	sort.Strings(stopped)
	return stopped, nil
}

// StopSpeech stops a tts the node is saying, and nothing else.
func (h *NodeHandle) StopSpeech() bool { return h.queue.stop(true, false) }

// Speaking tells whether the node's turn is a tts: not a play, the prompt of an
// ask or an intercom call.
func (h *NodeHandle) Speaking() bool { return h.queue.speaking() }

// say takes the node for a tts (speechTurn) or play (ordinaryTurn) and runs play
// on it. Stopped, at whatever point, it fails with a StoppedError.
func (b *Brain) say(ctx context.Context, handle *NodeHandle, priority int, kind turnKind, play func(ctx context.Context, heard *meter) error) error {
	var heard meter
	turnCtx, release, err := b.take(ctx, handle, priority, kind)
	if err == nil {
		defer release()
		err = turnErr(turnCtx, play(turnCtx, &heard))
	}
	if errors.Is(err, ErrStopped) {
		return &StoppedError{Played: heard.played()}
	}
	return err
}

// meter measures how much of a playback was heard, for one that is cut short.
type meter struct {
	src     audionode.PCM16Source
	samples int
	began   time.Time
}

// of is src with what is read from it measured.
func (m *meter) of(src audionode.PCM16Source) audionode.PCM16Source {
	m.src = src
	return m
}

func (m *meter) SampleRate() int { return m.src.SampleRate() }

func (m *meter) ReadPCM16(ctx context.Context, chunkSize int) ([]int16, error) {
	chunk, err := m.src.ReadPCM16(ctx, chunkSize)
	if len(chunk) > 0 && m.began.IsZero() {
		m.began = time.Now()
	}
	m.samples += len(chunk)
	return chunk, err
}

// played is what the transport took, or the time it has had to play it when
// that is less: most take audio ahead of the speaker.
func (m *meter) played() time.Duration {
	if m.samples == 0 {
		return 0
	}
	taken := time.Duration(m.samples) * time.Second / time.Duration(m.src.SampleRate())
	return min(taken, time.Since(m.began))
}

package brain

import (
	"context"
	"slices"
	"testing"
	"time"

	"gocalis/internal/focus"
)

// The wake word's turn cuts a speech and goes before what waits, but waits for
// another ask.
func TestAcquireOverSpeech(t *testing.T) {
	b := New(nil)
	s, h := registerSpeaker(t, b, "kitchen")
	first := make(chan error, 1)
	go func() {
		first <- b.say(context.Background(), h, focus.Claim{Use: focus.Announcement, Priority: 10}, func(ctx context.Context, heard *time.Duration) error {
			return playSamplesToHandle(ctx, h, clip(1, 10), 16000, heard)
		})
	}()
	eventually(t, "the first clip plays", func() bool { return len(s.played()) == 1 })
	if !h.Speaking() {
		t.Fatal("the node is not speaking")
	}
	second := play(b, "kitchen", 2, 0.02)
	eventually(t, "the second waits", func() bool { return waiting(h) == 1 })

	turn, err := b.Acquire(context.Background(), "kitchen", focus.Claim{Use: focus.Woken, Priority: 10})
	if err != nil {
		t.Fatal(err)
	}
	wantStopped(t, first, 0, 3*time.Second)
	if h.Speaking() || h.StopSpeech() {
		t.Fatal("the turn counts as speech")
	}
	if got := s.played(); !slices.Equal(got, []int16{1}) {
		t.Fatalf("played %v before the turn", got)
	}

	next := make(chan *Turn, 1)
	go func() {
		turn, _ := b.Acquire(context.Background(), "kitchen", focus.Claim{Use: focus.Woken, Priority: 10})
		next <- turn
	}()
	eventually(t, "the next turn waits", func() bool { return waiting(h) == 2 })
	if turn.Context().Err() != nil {
		t.Fatal("another turn was cut")
	}
	turn.Release()
	(<-next).Release()
	if err := outcome(t, second); err != nil {
		t.Fatal(err)
	}
}

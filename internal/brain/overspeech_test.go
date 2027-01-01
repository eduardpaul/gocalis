package brain

import (
	"context"
	"slices"
	"testing"
	"time"
)

// The wake word's turn cuts a speech and goes before what waits, but waits for
// another ask.
func TestAcquireOverSpeech(t *testing.T) {
	b := New(nil)
	s, h := registerSpeaker(t, b, "kitchen")
	first := make(chan error, 1)
	go func() {
		first <- b.say(context.Background(), h, 10, speechTurn, func(ctx context.Context, heard *time.Duration) error {
			return playSamplesToHandle(ctx, h, clip(1, 10), 16000, heard)
		})
	}()
	eventually(t, "the first clip plays", func() bool { return len(s.played()) == 1 })
	if !h.Speaking() {
		t.Fatal("the node is not speaking")
	}
	second := play(b, "kitchen", 2, 0.02)
	eventually(t, "the second waits", func() bool { return waiting(h) == 1 })

	turn, err := b.AcquireNodeOverSpeech(context.Background(), "kitchen", 10)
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
		turn, _ := b.AcquireNodeOverSpeech(context.Background(), "kitchen", 10)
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

// A tts that waits does not start over the command, however urgent it is. A turn
// that is not one keeps its place by priority.
func TestOverSpeechGoesBeforeAnyWaitingSpeech(t *testing.T) {
	q := newNodeQueue()
	h := &NodeHandle{queue: q}
	_, release, err := q.acquire(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	order := make(chan string, 4)
	wait := func(name string, priority int, kind turnKind) {
		before := waiting(h)
		go func() {
			_, release, err := q.acquireMode(context.Background(), priority, kind)
			if err != nil {
				name = err.Error()
			} else {
				defer release()
			}
			order <- name
		}()
		eventually(t, name+" waits", func() bool { return waiting(h) == before+1 })
	}
	wait("urgent tts", 20, speechTurn)
	wait("the wake word's turn", 5, overSpeechTurn)
	wait("more urgent tts", 30, speechTurn)
	wait("urgent ask", 10, ordinaryTurn)
	release()
	for _, want := range []string{"urgent ask", "the wake word's turn", "more urgent tts", "urgent tts"} {
		if got := <-order; got != want {
			t.Errorf("%s had the node; want %s", got, want)
		}
	}
}

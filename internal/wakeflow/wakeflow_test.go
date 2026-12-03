package wakeflow

import (
	"context"
	"testing"
	"time"

	"gocalis/internal/session"
)

func feed(s *session.Session, d time.Duration, speech bool) {
	chunk := make([]float32, 320)
	for i := 0; i < Samples(d)/320; i++ {
		s.FeedPCM(chunk, speech)
	}
}

func TestSpeechFollows(t *testing.T) {
	// The wake word's own tail right after the detection does not count.
	tail := session.New("a", "n")
	tail.StartContinuation()
	feed(tail, 200*time.Millisecond, true)
	feed(tail, 800*time.Millisecond, false)
	if SpeechFollows(tail) {
		t.Error("the wake word's tail was taken for a command")
	}

	// A command straight after it does.
	cmd := session.New("b", "n")
	cmd.StartContinuation()
	feed(cmd, 200*time.Millisecond, true)
	feed(cmd, 200*time.Millisecond, false)
	feed(cmd, 600*time.Millisecond, true)
	if !SpeechFollows(cmd) {
		t.Error("a command said straight after the wake word was missed")
	}
}

func TestWaitFed(t *testing.T) {
	s := session.New("a", "n")
	s.StartContinuation()
	go func() {
		for i := 0; i < 10; i++ {
			s.FeedPCM(make([]float32, 320), false)
			time.Sleep(2 * time.Millisecond)
		}
	}()
	if !WaitFed(context.Background(), s, 3200) {
		t.Error("WaitFed gave up on audio that arrived")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if WaitFed(ctx, s, 1_000_000) {
		t.Error("WaitFed reported audio that never came")
	}
}

func TestGain(t *testing.T) {
	var g Gain
	if g.Get() != 1 {
		t.Fatal("zero Gain is not 1")
	}
	in := []float32{0.1, 0.2}
	if out := g.Apply(nil, in); &out[0] != &in[0] {
		t.Error("no gain should not copy")
	}
	g.Set(4)
	if out := g.Apply(nil, in); out[0] < 0.39 || out[0] > 0.41 || in[0] != 0.1 {
		t.Errorf("Apply = %v (input %v)", out, in)
	}
	g.Set(1)
	if g.Get() != 1 {
		t.Error("Set(1) did not clear the gain")
	}
	quiet := make([]float32, 32000)
	for i := range quiet {
		quiet[i] = 0.001 * float32(i%7-3)
	}
	if WakeGain(quiet) <= 1 {
		t.Error("a quiet wake word got no gain")
	}
}

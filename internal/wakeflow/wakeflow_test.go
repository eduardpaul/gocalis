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

	// Speech after the window is someone who waited for the reply, even when
	// the decision is taken late (the check ran first).
	waited := session.New("c", "n")
	waited.StartContinuation()
	feed(waited, 1200*time.Millisecond, false)
	feed(waited, 1000*time.Millisecond, true)
	if SpeechFollows(waited) {
		t.Error("speech 1.2 s after the wake word was taken for one breath")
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
	// A quiet wake word (about -56 dBFS) in a quiet room (about -80 dBFS).
	quiet := make([]float32, 32000)
	for i := range quiet {
		quiet[i] = 0.0001 * float32(i%2*2-1)
		if i >= 16000 {
			quiet[i] = 0.001 * float32(i%7-3)
		}
	}
	if WakeGain(quiet) <= 1 {
		t.Error("a quiet wake word in a quiet room got no gain")
	}
}

func TestWakeGainLeavesALoudRoomAlone(t *testing.T) {
	// A quiet wake word (-50 dBFS peaks) over a television at -45 dBFS: the
	// gain would raise the television to speech level.
	x := make([]float32, 24000)
	for i := range x {
		x[i] = 0.0056 * float32(i%2*2-1) // about -45 dBFS
		if i >= 16000 {
			x[i] += 0.003 * float32(i%3-1)
		}
	}
	if g := WakeGain(x); g > 1.01 {
		t.Errorf("WakeGain = %.2f over a loud background, want none", g)
	}
}

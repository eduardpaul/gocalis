package wakeflow

import (
	"context"
	"math"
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

// tone is d of a 200 Hz tone at the level db (dBFS, mean).
func tone(d time.Duration, db float64) []float32 {
	x := make([]float32, Samples(d))
	amp := math.Sqrt2 * math.Pow(10, db/20)
	for i := range x {
		x[i] = float32(amp * math.Sin(2*math.Pi*200*float64(i)/sampleRate))
	}
	return x
}

func TestFloorTellsTheSpeakerFromTheTelevision(t *testing.T) {
	// The wake word at -12 dBFS after a television at -25 dBFS.
	pre := append(tone(time.Second, -25), tone(500*time.Millisecond, -12)...)
	var f Floor
	if !f.Above(tone(20*time.Millisecond, -80)) {
		t.Error("without a floor everything counts")
	}
	if level := f.Set(pre, 10); math.Abs(level+12) > 0.5 {
		t.Errorf("wake word's level = %.1f dBFS, want -12", level)
	}
	// feed is what the last 20 ms of x are judged to be.
	feed := func(x []float32) (above bool) {
		for ; len(x) >= 320; x = x[320:] {
			above = f.Above(x[:320])
		}
		return above
	}
	if !feed(tone(300*time.Millisecond, -18)) {
		t.Error("a command 6 dB below the wake word does not count")
	}
	if feed(tone(300*time.Millisecond, -25)) {
		t.Error("a television 13 dB below the wake word counts")
	}
	if !feed(tone(300*time.Millisecond, -14)) {
		t.Error("the speaker does not count after the television")
	}
	f.Clear()
	if !feed(tone(300*time.Millisecond, -60)) {
		t.Error("the floor outlives Clear")
	}
}

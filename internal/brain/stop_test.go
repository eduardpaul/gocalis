package brain

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audionode"
	"gocalis/internal/focus"
)

// speaker plays in real time, having taken up to ahead of the audio before.
type speaker struct {
	audionode.Stub
	ahead  time.Duration
	mu     sync.Mutex
	starts []int16 // the first sample of each clip
}

func (s *speaker) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	began, taken := time.Now(), time.Duration(0)
	for {
		chunk, err := src.ReadPCM16(ctx, src.SampleRate()/50)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if taken == 0 {
			s.mu.Lock()
			s.starts = append(s.starts, chunk[0])
			s.mu.Unlock()
		}
		taken += time.Duration(len(chunk)) * time.Second / time.Duration(src.SampleRate())
		select {
		case <-time.After(taken - s.ahead - time.Since(began)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *speaker) played() []int16 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.starts)
}

func registerSpeaker(t *testing.T, b *Brain, id string) (*speaker, *NodeHandle) {
	t.Helper()
	s := &speaker{}
	h := &NodeHandle{Audio: s}
	b.RegisterNode(id, h)
	t.Cleanup(func() { b.UnregisterNode(id) })
	return s, h
}

// clip is seconds of audio at 16 kHz whose samples are all value.
func clip(value int16, seconds float64) []int16 {
	return slices.Repeat([]int16{value}, int(seconds*16000))
}

// play plays a clip on the node in the background and returns its outcome.
func play(b *Brain, id string, value int16, seconds float64) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- b.PlaySamples(context.Background(), id, clip(value, seconds), 16000, 10, CallReject)
	}()
	return done
}

// playAll plays a clip on every node a broadcast reaches.
func playAll(b *Brain, pcm []int16, priority int) error {
	return b.PlayOn(context.Background(), nil, focus.Claim{Use: focus.Clip, Priority: priority}, CallReject,
		func(context.Context) (Sound, error) { return Sound{PCM: pcm, Rate: 16000}, nil }, func() {})
}

func waiting(h *NodeHandle) int {
	return h.Focus.Waiting()
}

func outcome(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("the request did not end")
		return nil
	}
}

// wantStopped checks that the request was stopped having played about as much.
func wantStopped(t *testing.T, done <-chan error, least, most time.Duration) {
	t.Helper()
	err := outcome(t, done)
	var stopped *StoppedError
	if !errors.As(err, &stopped) || !errors.Is(err, focus.ErrStopped) {
		t.Fatalf("outcome = %v, want stopped", err)
	}
	if stopped.Played < least || stopped.Played > most {
		t.Fatalf("played %s, want between %s and %s", stopped.Played, least, most)
	}
}

func TestStopCutsTheTurnAndLeavesTheQueue(t *testing.T) {
	b := New(nil)
	s, h := registerSpeaker(t, b, "kitchen")
	s.ahead = 5 * time.Second // what it took is not what was heard
	first := play(b, "kitchen", 1, 10)
	eventually(t, "the first clip plays", func() bool { return len(s.played()) == 1 })
	second := play(b, "kitchen", 2, 0.05)
	eventually(t, "the second waits", func() bool { return waiting(h) == 1 })
	time.Sleep(100 * time.Millisecond)

	stopped, err := b.Stop("kitchen", "", false)
	if err != nil || !slices.Equal(stopped, []string{"kitchen"}) {
		t.Fatalf("Stop = %v, %v", stopped, err)
	}
	wantStopped(t, first, 100*time.Millisecond, 3*time.Second)
	if err := outcome(t, second); err != nil {
		t.Fatalf("the waiting clip: %v", err)
	}
	if got := s.played(); !slices.Equal(got, []int16{1, 2}) {
		t.Fatalf("played %v", got)
	}
	if h.Activity() != Idle {
		t.Fatalf("state after the turns = %s", h.Activity())
	}
}

func TestStopWithTheQueue(t *testing.T) {
	b := New(nil)
	s, h := registerSpeaker(t, b, "kitchen")
	first := play(b, "kitchen", 1, 10)
	eventually(t, "the first clip plays", func() bool { return len(s.played()) == 1 })
	second := play(b, "kitchen", 2, 10)
	eventually(t, "the second waits", func() bool { return waiting(h) == 1 })
	if stopped, err := b.Stop("kitchen", "", true); err != nil || len(stopped) != 1 {
		t.Fatalf("Stop = %v, %v", stopped, err)
	}
	wantStopped(t, first, 0, 3*time.Second)
	wantStopped(t, second, 0, 0)
	if got := s.played(); !slices.Equal(got, []int16{1}) {
		t.Fatalf("played %v", got)
	}
}

func TestStopOfAnIdleOrUnknownNode(t *testing.T) {
	b := New(nil)
	registerSpeaker(t, b, "kitchen")
	b.Declare("garage", false) // configured, not up
	for _, id := range []string{"kitchen", "garage", "all"} {
		if stopped, err := b.Stop(id, "", true); err != nil || len(stopped) != 0 {
			t.Errorf("Stop(%s) = %v, %v; want nothing stopped", id, stopped, err)
		}
	}
	if _, err := b.Stop("nowhere", "", false); err == nil {
		t.Error("an unknown node was stopped")
	}
}

func TestStopLeavesAnIntercomCallAlone(t *testing.T) {
	b := New(nil)
	registerSpeaker(t, b, "door")
	call, err := b.Acquire(context.Background(), "door", focus.Claim{Use: focus.Call})
	if err != nil {
		t.Fatal(err)
	}
	defer call.Release()
	if stopped, err := b.Stop("door", "", true); err != nil || len(stopped) != 0 || call.Context().Err() != nil {
		t.Fatalf("Stop in a call = %v, %v; call %v", stopped, err, call.Context().Err())
	}
}

func TestStopWhileItRings(t *testing.T) {
	b := New(&countingTTS{})
	phone := &audionode.PhoneStub{}
	registerPhone(t, b, "phone", phone)
	done := make(chan error, 1)
	go func() { done <- b.Speak(context.Background(), "phone", "hello", 0, CallReject) }()
	eventually(t, "the phone rings", phone.Ringing)
	if stopped, _ := b.Stop("phone", "", false); len(stopped) != 1 {
		t.Fatal("nothing was stopped")
	}
	wantStopped(t, done, 0, 0)
	if phone.Ringing() {
		t.Fatal("it rings on")
	}
}

// Stopping one node of a broadcast does not stop it on the others, nor fail it.
func TestStopOneNodeOfABroadcast(t *testing.T) {
	b := New(nil)
	kitchen, _ := registerSpeaker(t, b, "kitchen")
	hall, _ := registerSpeaker(t, b, "hall")
	broadcast := func(times int) <-chan error {
		done := make(chan error, 1)
		go func() { done <- playAll(b, clip(1, 0.5), 10) }()
		eventually(t, "both play", func() bool { return len(kitchen.played()) == times && len(hall.played()) == times })
		return done
	}
	done := broadcast(1)
	if stopped, _ := b.Stop("kitchen", "", false); !slices.Equal(stopped, []string{"kitchen"}) {
		t.Fatalf("stopped %v", stopped)
	}
	select {
	case err := <-done:
		t.Fatalf("the broadcast ended in the hall too: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := outcome(t, done); err != nil {
		t.Fatalf("the broadcast failed: %v", err)
	}

	done = broadcast(2)
	if stopped, _ := b.Stop("all", "", false); !slices.Equal(stopped, []string{"hall", "kitchen"}) {
		t.Fatalf("stopped %v", stopped)
	}
	wantStopped(t, done, time.Nanosecond, 3*time.Second)
}

// slowTTS synthesizes once it is let to.
type slowTTS struct {
	countingTTS
	started, goOn chan struct{}
}

func (s *slowTTS) SynthesizeToStream(context.Context, string, ai.JobOptions) (ai.AudioStream, error) {
	close(s.started)
	<-s.goOn
	return audionode.NewSliceSource(clip(1, 0.02), 16000), nil
}

// A broadcast whose audio is still being made holds no node yet, and waits for
// them all the same.
func TestStopABroadcastBeingSynthesized(t *testing.T) {
	tts := &slowTTS{started: make(chan struct{}), goOn: make(chan struct{})}
	b := New(tts)
	kitchen, _ := registerSpeaker(t, b, "kitchen")
	hall, _ := registerSpeaker(t, b, "hall")
	done := make(chan error, 1)
	go func() { done <- b.SpeakAll(context.Background(), "hello", 10, CallReject) }()
	<-tts.started
	if stopped, _ := b.Stop("kitchen", "", false); len(stopped) != 0 {
		t.Fatalf("stopped %v, want what waits left", stopped)
	}
	if stopped, _ := b.Stop("kitchen", "", true); len(stopped) != 1 {
		t.Fatal("nothing was stopped")
	}
	close(tts.goOn)
	if err := outcome(t, done); err != nil {
		t.Fatal(err)
	}
	if len(kitchen.played()) != 0 || len(hall.played()) != 1 {
		t.Fatalf("played %v in the kitchen, %v in the hall", kitchen.played(), hall.played())
	}
}

// patientTTS synthesizes until its context ends.
type patientTTS struct {
	countingTTS
	started chan struct{}
}

func (s *patientTTS) SynthesizeToStream(ctx context.Context, _ string, _ ai.JobOptions) (ai.AudioStream, error) {
	s.started <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

// A broadcast dropped on every node is not synthesized to its end.
func TestStopEndsTheSynthesisOfADroppedBroadcast(t *testing.T) {
	tts := &patientTTS{started: make(chan struct{}, 1)}
	b := New(tts)
	registerSpeaker(t, b, "kitchen")
	registerSpeaker(t, b, "hall")
	done := make(chan error, 1)
	go func() { done <- b.SpeakAll(context.Background(), "hello", 10, CallReject) }()
	<-tts.started
	_, _ = b.Stop("kitchen", "", true)
	select {
	case err := <-done:
		t.Fatalf("dropped in the kitchen alone, it ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	_, _ = b.Stop("all", "", true)
	wantStopped(t, done, 0, 0)
}

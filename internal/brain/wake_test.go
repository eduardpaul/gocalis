package brain

import (
	"context"
	"slices"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audionode"
	"gocalis/internal/config"
	"gocalis/internal/node"
	"gocalis/internal/wakeflow"
)

func wakeNode(b *Brain, id string) {
	cfg := config.NodeConfig{NodeID: id}
	cfg.KWS.Enabled = true
	b.RegisterNode(id, &NodeHandle{Node: node.NewPhysicalNode(id, "example"), Audio: &audionode.Stub{}, Config: cfg})
}

func TestTheOnlyNodeWithAWakeWordDoesNotWait(t *testing.T) {
	b := New(nil)
	wakeNode(b, "kitchen")
	b.RegisterNode("doorbell", &NodeHandle{Node: node.NewPhysicalNode("doorbell", "example"), Audio: &audionode.Stub{}})
	started := time.Now()
	if ok, _ := b.WakeHeard("kitchen", started, started, -30, false).First(context.Background()); !ok {
		t.Fatal("it does not answer")
	}
	if d := time.Since(started); d > wakeflow.RoomsHold/2 {
		t.Errorf("it waited %s for nobody", d)
	}
}

// In a call a node that hears itself has the other room's wake word on its
// speaker, louder than that room has it.
func TestANodeThatHearsTheCallAnswersLast(t *testing.T) {
	b := New(nil)
	wakeNode(b, "kitchen")
	wakeNode(b, "living")
	now := time.Now()
	speaker := b.WakeHeard("living", now, now, -10, true)
	said := b.WakeHeard("kitchen", now, now, -35, false)
	if ok, _ := said.First(context.Background()); !ok {
		t.Fatal("the room it was said in does not answer")
	}
	said.Answer(context.Background())
	if ok, other := speaker.First(context.Background()); ok || other != "kitchen" {
		t.Fatalf("the other room: %v, %q", ok, other)
	}
}

func TestWhatWasSaidIsRememberedByItsTime(t *testing.T) {
	b := New(nil)
	before := time.Now()
	time.Sleep(5 * time.Millisecond)
	ended := b.Saying("uno")
	b.Saying("")()
	if got := b.SaidBetween(before, time.Now()); !slices.Equal(got, []string{"uno"}) {
		t.Fatalf("while it is said: %q", got)
	}
	if got := b.SaidBetween(before.Add(-time.Second), before); len(got) != 0 {
		t.Fatalf("before it was said: %q", got)
	}
	ended()
	time.Sleep(5 * time.Millisecond)
	if got := b.SaidBetween(time.Now(), time.Now()); len(got) != 0 {
		t.Fatalf("after it was said: %q", got)
	}
	if got := b.SaidBetween(before, time.Now()); len(got) != 1 {
		t.Fatalf("in an utterance that began before: %q", got)
	}
	b.said[0].ended = time.Now().Add(-2 * saidKept)
	b.Saying("dos")
	if len(b.said) != 1 || b.said[0].text != "dos" {
		t.Errorf("%d texts kept", len(b.said))
	}
}

// callLine is a call in which a clip plays until it is let end.
type callLine struct {
	CallLine
	playing, end chan struct{}
}

func (l *callLine) Play(context.Context, []int16, int, bool) error {
	l.playing <- struct{}{}
	<-l.end
	return nil
}

// What is said in a call is not being said while it is still synthesized.
func TestSayingInACallStartsWithItsAudio(t *testing.T) {
	tts := &slowTTS{started: make(chan struct{}), goOn: make(chan struct{})}
	b := New(tts)
	registerSpeaker(t, b, "kitchen")
	line := &callLine{playing: make(chan struct{}), end: make(chan struct{})}
	b.EnterCall("kitchen", nil, line)
	defer b.LeaveCall("kitchen")
	began := time.Now()
	done := make(chan error, 1)
	go func() { done <- b.Speak(context.Background(), "kitchen", "Soy Ambrosio", 0, CallNode) }()
	<-tts.started
	if got := b.SaidBetween(began, time.Now()); len(got) != 0 {
		t.Errorf("while it is synthesized: %q", got)
	}
	close(tts.goOn)
	<-line.playing
	if got := b.SaidBetween(began, time.Now()); !slices.Equal(got, []string{"Soy Ambrosio"}) {
		t.Errorf("while it plays: %q", got)
	}
	close(line.end)
	if err := outcome(t, done); err != nil {
		t.Fatal(err)
	}
}

// makingTTS hands over the stream at once and its audio once it is made.
type makingTTS struct {
	countingTTS
	read, made chan struct{}
}

func (s *makingTTS) SynthesizeToStream(context.Context, string, ai.JobOptions) (ai.AudioStream, error) {
	return &makingStream{SliceSource: audionode.NewSliceSource(clip(1, 0.2), 16000), tts: s}, nil
}

type makingStream struct {
	*audionode.SliceSource
	tts   *makingTTS
	begun bool
}

func (s *makingStream) ReadPCM16(ctx context.Context, n int) ([]int16, error) {
	if !s.begun {
		s.begun = true
		close(s.tts.read)
		<-s.tts.made
	}
	return s.SliceSource.ReadPCM16(ctx, n)
}

// Nor is it out of one: the speaker may wait a while for the first audio.
func TestSayingStartsWithTheFirstAudio(t *testing.T) {
	tts := &makingTTS{read: make(chan struct{}), made: make(chan struct{})}
	b := New(tts)
	s, _ := registerSpeaker(t, b, "kitchen")
	began := time.Now()
	done := make(chan error, 1)
	go func() { done <- b.Speak(context.Background(), "kitchen", "Soy Ambrosio", 0, CallReject) }()
	<-tts.read
	if got := b.SaidBetween(began, time.Now()); len(got) != 0 {
		t.Errorf("before there is any audio: %q", got)
	}
	close(tts.made)
	eventually(t, "it plays", func() bool { return len(s.played()) == 1 })
	if got := b.SaidBetween(began, time.Now()); !slices.Equal(got, []string{"Soy Ambrosio"}) {
		t.Errorf("while it plays: %q", got)
	}
	if err := outcome(t, done); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if got := b.SaidBetween(time.Now(), time.Now()); len(got) != 0 {
		t.Errorf("after it: %q", got)
	}
}

package brain

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audionode"
	"gocalis/internal/focus"
)

// oneSecondTTS says everything in a second.
type oneSecondTTS struct{ ai.Synthesizer }

func (oneSecondTTS) SynthesizeToStream(context.Context, string, ai.JobOptions) (ai.AudioStream, error) {
	return audionode.NewSliceSource(clip(1, 1), 16000), nil
}

// inRoom runs a test on a node that plays in real time, in a bubble of its own
// time.
func inRoom(t *testing.T, test func(t *testing.T, b *Brain, h *NodeHandle)) {
	synctest.Test(t, func(t *testing.T) {
		b := New(oneSecondTTS{})
		_, h := registerSpeaker(t, b, "room")
		test(t, b, h)
	})
}

// woken is a conversation that the wake word began, waiting for its answer.
func woken(t *testing.T, b *Brain, h *NodeHandle) *Conversation {
	t.Helper()
	c := b.Detect(h, false, false)
	// The conversation outlives what began it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.Take(ctx, 0); err != nil {
		t.Fatal(err)
	}
	c.Listens()
	c.Thinks()
	c.Await()
	return c
}

func wantState(t *testing.T, h *NodeHandle, what, want string) {
	t.Helper()
	synctest.Wait()
	if got := h.State(); got.Conversation == nil && want != "" || got.Conversation != nil && string(got.Conversation.State) != want {
		t.Fatalf("%s: %s, want %q", what, got, want)
	}
}

// What a program says as the answer is heard at once. What it says to nobody
// waits until the conversation is over.
func TestAnAnswerBelongsToItsConversation(t *testing.T) {
	inRoom(t, func(t *testing.T, b *Brain, h *NodeHandle) {
		c := woken(t, b, h)
		began := time.Now()
		var announced, answered time.Duration
		other := make(chan error, 1)
		go func() {
			err := b.Speak(context.Background(), "room", "dinner", 50, CallReject)
			announced = time.Since(began)
			other <- err
		}()
		wantState(t, h, "the command was said", "awaiting")
		answer := make(chan error, 1)
		go func() {
			err := b.Answer(context.Background(), c.ID, "room", "done", 0, CallReject)
			answered = time.Since(began)
			answer <- err
		}()
		time.Sleep(500 * time.Millisecond)
		wantState(t, h, "the answer is said", "speaking")
		if err := errors.Join(<-answer, <-other); err != nil {
			t.Fatal(err)
		}
		if answered > 2*time.Second || announced < answered+time.Second/2 {
			t.Fatalf("the answer was over after %s, the announcement after %s", answered, announced)
		}
	})
}

// Nobody answers: after a while the node is free. An answer that comes still
// later is one.
func TestAConversationWaitsForItsAnswerSoLong(t *testing.T) {
	inRoom(t, func(t *testing.T, b *Brain, h *NodeHandle) {
		c := woken(t, b, h)
		time.Sleep(AnswerWait - time.Second)
		wantState(t, h, "a second before", "awaiting")
		time.Sleep(2 * time.Second)
		wantState(t, h, "a second after", "")
		if h.Focus.Uses() != 0 {
			t.Fatal("it did not let the node go")
		}
		go func() { _ = b.Answer(context.Background(), c.ID, "room", "late", 0, CallReject) }()
		time.Sleep(500 * time.Millisecond)
		wantState(t, h, "the late answer", "speaking")
		if got := h.State().Conversation.ID; got != c.ID {
			t.Fatalf("it is in %s, not in %s", got, c.ID)
		}
		time.Sleep(time.Second)
		wantState(t, h, "after it", "closing")
		time.Sleep(2 * time.Second)
		wantState(t, h, "in the end", "")
	})
}

func TestEndConversation(t *testing.T) {
	inRoom(t, func(t *testing.T, b *Brain, h *NodeHandle) {
		c := woken(t, b, h)
		if !b.EndConversation(c.ID) {
			t.Fatal("nothing to end")
		}
		wantState(t, h, "ended", "")
		if b.EndConversation(c.ID) || b.EndConversation("c-nobody") {
			t.Fatal("ended what was over")
		}
		c = b.Detect(h, false, false)
		if b.EndConversation(c.ID) {
			t.Fatal("ended what the wake word leads")
		}
		c.End()
	})
}

// A stop is for the whole answer: what waits to be said after it goes too, and
// what the program says later is heard.
func TestStopEndsTheWholeAnswer(t *testing.T) {
	inRoom(t, func(t *testing.T, b *Brain, h *NodeHandle) {
		c := woken(t, b, h)
		said := make(chan error, 2)
		for range 2 {
			go func() { said <- b.Answer(context.Background(), c.ID, "room", "a sentence", 0, CallReject) }()
		}
		time.Sleep(300 * time.Millisecond)
		if stopped, _ := b.Stop("room", "", false); len(stopped) != 1 {
			t.Fatal("nothing was stopped")
		}
		for range 2 {
			var stopped *StoppedError
			if err := <-said; !errors.As(err, &stopped) {
				t.Fatalf("outcome = %v, want stopped", err)
			}
		}
		wantState(t, h, "stopped", "")
		if err := b.Answer(context.Background(), c.ID, "room", "sorry", 0, CallReject); err != nil {
			t.Fatal(err)
		}
	})
}

// The wake word ends a conversation that is answered or waits for its answer, and
// tells what it was said over.
func TestTheWakeWordBeginsAnew(t *testing.T) {
	inRoom(t, func(t *testing.T, b *Brain, h *NodeHandle) {
		first := woken(t, b, h)
		second := b.Detect(h, false, false)
		if second.Over != nil {
			t.Fatalf("over %+v, and nothing sounded", second.Over)
		}
		wantState(t, h, "it is only heard", "awaiting")
		if err := second.Take(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
		wantState(t, h, "it stands", "detected")
		if got := h.State().Conversation.ID; got != second.ID {
			t.Fatalf("still in %s", first.ID)
		}
		second.Await()

		answer := make(chan error, 1)
		go func() { answer <- b.Answer(context.Background(), second.ID, "room", "done", 0, CallReject) }()
		time.Sleep(300 * time.Millisecond)
		third := b.Detect(h, false, false)
		if third.Over == nil || third.Over.Layer != "conversation" {
			t.Fatalf("over %+v, want the answer", third.Over)
		}
		if err := third.Take(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
		if err := <-answer; !errors.Is(err, focus.ErrStopped) {
			t.Fatalf("the answer: %v", err)
		}
		third.End()
		wantState(t, h, "the end", "")
	})
}

// While it is not known what was heard, nothing starts. Refused, the node goes on.
func TestADetectionHoldsTheNodeStill(t *testing.T) {
	inRoom(t, func(t *testing.T, b *Brain, h *NodeHandle) {
		c := b.Detect(h, false, false)
		began := time.Now()
		done := make(chan error, 1)
		go func() { done <- b.Speak(context.Background(), "room", "dinner", 0, CallReject) }()
		time.Sleep(600 * time.Millisecond)
		if h.Activity() != Idle {
			t.Fatalf("the node is %s", h.Activity())
		}
		c.End()
		if err := <-done; err != nil || time.Since(began) < 1500*time.Millisecond {
			t.Fatalf("said after %s: %v", time.Since(began), err)
		}
	})
}

// An intercom call ends a conversation that nobody leads just then.
func TestACallEndsAConversationThatWaits(t *testing.T) {
	inRoom(t, func(t *testing.T, b *Brain, h *NodeHandle) {
		c := woken(t, b, h)
		call, err := b.Acquire(context.Background(), "room", focus.Claim{Use: focus.Call})
		if err != nil {
			t.Fatal(err)
		}
		wantState(t, h, "in the call", "")
		if h.State().Call != "live" {
			t.Fatalf("state %s", h.State())
		}
		if err := b.Answer(context.Background(), c.ID, "room", "done", 0, CallReject); !errors.Is(err, focus.ErrIntercomActive) {
			t.Fatalf("an answer in the call: %v", err)
		}
		call.Release()
	})
}

// A question of a program goes on with the conversation it names, and begins one
// without.
func TestAskInAConversation(t *testing.T) {
	inRoom(t, func(t *testing.T, b *Brain, h *NodeHandle) {
		c := woken(t, b, h)
		ctx := context.Background()
		again, err := b.Ask(ctx, "room", c.ID, 0, false)
		if err != nil || again.ID != c.ID {
			t.Fatalf("Ask = %+v, %v", again, err)
		}
		wantState(t, h, "the question", "speaking")
		again.Listens()
		again.Await()
		// Another program's question waits for the end of it.
		began := time.Now()
		other, err := b.Ask(ctx, "room", "", 0, false)
		if err != nil || other.ID == c.ID || time.Since(began) < AnswerWait {
			t.Fatalf("the other question, after %s: %+v, %v", time.Since(began), other, err)
		}
		other.Close()
		wantState(t, h, "the other is over", "closing")
		if other.End(); h.State().Conversation == nil {
			t.Fatal("ended by one that does not lead it any more")
		}
		time.Sleep(2 * time.Second)
		wantState(t, h, "in the end", "")
	})
}

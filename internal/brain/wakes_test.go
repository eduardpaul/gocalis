package brain

import (
	"context"
	"testing"
	"time"
)

var wakeAt = time.Date(2027, 1, 1, 11, 28, 18, 0, time.UTC)

func hear(w *Wakes, node string, after time.Duration, level float64) *Wake {
	at := wakeAt.Add(after)
	return w.Hear(node, at, at, level)
}

func answers(h *Wake) bool {
	_, ok := h.Answer(context.Background())
	return ok
}

// The nearer device answers whichever of the two heard, or decides, first.
func TestWakesTheLoudestAnswers(t *testing.T) {
	for _, farFirst := range []bool{false, true} {
		var w Wakes
		near, far := hear(&w, "satellite", 0, -8), hear(&w, "speaker", 280*time.Millisecond, -34)
		near.Stand()
		far.Stand()
		var nearOK, farOK bool
		if farFirst {
			farOK, nearOK = answers(far), answers(near)
		} else {
			nearOK, farOK = answers(near), answers(far)
		}
		if !nearOK || farOK {
			t.Errorf("far first %v: near answers %v, far %v", farFirst, nearOK, farOK)
		}
	}
}

// A device whose check refused the wake word leaves it to the one that heard it,
// however faintly.
func TestWakesARefusedOneDoesNotCompete(t *testing.T) {
	var w Wakes
	near, far := hear(&w, "satellite", 0, -8), hear(&w, "speaker", 100*time.Millisecond, -34)
	far.Stand()
	go func() {
		time.Sleep(50 * time.Millisecond)
		near.Refuse() // while the other waits for it
	}()
	if !answers(far) {
		t.Error("nobody answered")
	}
}

func TestWakesDoNotWaitLongForACheck(t *testing.T) {
	var w Wakes
	near, far := hear(&w, "satellite", 0, -8), hear(&w, "speaker", 0, -34)
	far.Stand()
	started := time.Now()
	if !answers(far) || time.Since(started) > 2*rivalCheck {
		t.Fatalf("answered late (%s) or not at all", time.Since(started))
	}
	// Too late for the other: the wake word is being answered.
	near.Stand()
	if by, ok := near.Answer(context.Background()); ok || by.Node() != "speaker" {
		t.Error("the wake word was answered twice")
	}
}

func TestWakesEqualLevelsAnswerOnce(t *testing.T) {
	var w Wakes
	a, b := hear(&w, "a", 0, -10), hear(&w, "b", 0, -10)
	a.Stand()
	b.Stand()
	if bOK, aOK := answers(b), answers(a); aOK == bOK {
		t.Errorf("a answers %v, b %v", aOK, bOK)
	}
}

func TestWakesOtherWakeWordsAreTheirOwn(t *testing.T) {
	var w Wakes
	first := hear(&w, "satellite", 0, -8)
	first.Stand()
	// Somebody else, in another room, while that turn goes on.
	later := hear(&w, "speaker", 3*time.Second, -14)
	later.Stand()
	again := hear(&w, "satellite", 1200*time.Millisecond, -20) // the same node's next one
	again.Stand()
	if !answers(first) || !answers(later) || !answers(again) {
		t.Error("a wake word of its own was left to another node")
	}
	// An utterance the recognizer read holds the wake word somewhere in it.
	utterance := w.Hear("camera", wakeAt.Add(-4*time.Second), wakeAt.Add(2*time.Second), -20)
	utterance.Stand()
	if answers(utterance) {
		t.Error("the wake word in an utterance was answered again")
	}
}

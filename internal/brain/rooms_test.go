package brain

import (
	"testing"
	"time"
)

func TestRoomsAnswerAWakeWordOnce(t *testing.T) {
	var r Rooms
	at := time.Now()
	release, _, ok := r.Take("salon", "satellite", at)
	if !ok {
		t.Fatal("a free room was refused")
	}
	if _, by, ok := r.Take("salon", "speaker", at.Add(300*time.Millisecond)); ok || by != "satellite" {
		t.Fatalf("the same wake word was answered twice (by %q)", by)
	}
	if _, _, ok := r.Take("salon", "speaker", at.Add(8*time.Second)); ok {
		t.Fatal("another device took the room in the middle of a turn")
	}
	if _, _, ok := r.Take("kitchen", "other", at); !ok {
		t.Fatal("another room was refused")
	}
	for _, node := range []string{"door", "yard"} {
		if _, _, ok := r.Take("", node, at); !ok {
			t.Fatal("a node in no room was refused")
		}
	}

	release()
	// The detector that heard it first may be the last to have it checked.
	if _, _, ok := r.Take("salon", "speaker", at.Add(-300*time.Millisecond)); ok {
		t.Fatal("the same wake word was answered again after a short turn")
	}
	if _, _, ok := r.Take("salon", "satellite", at.Add(time.Second)); !ok {
		t.Fatal("the device that had the room was refused its next wake word")
	}
}

func TestRoomsAreFreeAfterTheTurn(t *testing.T) {
	var r Rooms
	at := time.Now()
	release, _, _ := r.Take("salon", "satellite", at)
	release()
	next, _, ok := r.Take("salon", "speaker", at.Add(3*time.Second))
	if !ok {
		t.Fatal("the next wake word was refused")
	}
	release() // the earlier turn's: not the one under way
	if _, by, ok := r.Take("salon", "satellite", at.Add(9*time.Second)); ok || by != "speaker" {
		t.Fatal("an earlier turn gave the room away")
	}
	next()
}

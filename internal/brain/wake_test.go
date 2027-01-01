package brain

import (
	"context"
	"slices"
	"testing"
	"time"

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
	said.Answer()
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

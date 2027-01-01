package wakeflow

import (
	"context"
	"testing"
	"time"
)

const testHold = 40 * time.Millisecond

// first runs c.First and hands over what it returned.
func first(ctx context.Context, c *Claim) chan string {
	out := make(chan string, 1)
	go func() {
		ok, other := c.First(ctx)
		if ok {
			other = "me"
		}
		out <- other
	}()
	return out
}

func expect(t *testing.T, what string, got chan string, want string) {
	t.Helper()
	select {
	case g := <-got:
		if g != want {
			t.Fatalf("%s: got %q, want %q", what, g, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: still waiting", what)
	}
}

func waiting(t *testing.T, what string, got chan string) {
	t.Helper()
	select {
	case g := <-got:
		t.Fatalf("%s: got %q before its turn", what, g)
	case <-time.After(3 * testHold):
	}
}

func heardNow(r *Rooms, node string, level float64) *Claim {
	now := time.Now()
	return r.Heard(node, now.Add(-RoomsWindow), now, level, testHold)
}

func TestTheLoudestRoomAnswers(t *testing.T) {
	var r Rooms
	ctx := context.Background()
	// The far one is the first to detect it.
	far := heardNow(&r, "far", -40)
	farGot := first(ctx, far)
	near := heardNow(&r, "near", -20)
	expect(t, "near", first(ctx, near), "me")
	waiting(t, "far, while near is checked", farGot)
	near.Answer()
	near.Done()
	expect(t, "far", farGot, "near")
	far.Done()

	// A camera's audio comes late, louder or not.
	late := heardNow(&r, "camera", -10)
	expect(t, "camera", first(ctx, late), "near")
}

func TestARefusedDetectionLeavesItToTheNextRoom(t *testing.T) {
	var r Rooms
	ctx := context.Background()
	a, b, c := heardNow(&r, "a", -20), heardNow(&r, "b", -30), heardNow(&r, "c", -40)
	bGot, cGot := first(ctx, b), first(ctx, c)
	expect(t, "a", first(ctx, a), "me")
	a.Done() // kws.verify refused it
	expect(t, "b", bGot, "me")
	waiting(t, "c, while b is checked", cGot)
	b.Answer()
	expect(t, "c", cGot, "b")
}

func TestEquallyLoudRoomsAreNotBothFirst(t *testing.T) {
	var r Rooms
	a, b := heardNow(&r, "a", -20), heardNow(&r, "b", -20)
	got := make(chan *Claim, 2)
	for _, c := range []*Claim{a, b} {
		go func() {
			if ok, _ := c.First(context.Background()); ok {
				c.Answer()
				got <- c
				return
			}
			got <- nil
		}()
	}
	if one, two := <-got, <-got; (one == nil) == (two == nil) {
		t.Fatalf("answered: %v and %v", one, two)
	}
}

func TestAnotherWakeWordIsNotTheSame(t *testing.T) {
	var r Rooms
	now := time.Now()
	old := r.Heard("a", now.Add(-5*time.Second-RoomsWindow), now.Add(-5*time.Second), -20, 0)
	old.Answer()
	b := heardNow(&r, "b", -50)
	expect(t, "b, 5 s later", first(context.Background(), b), "me")
	b.Done()

	// The recognizer hears it at the end of a long utterance, which began
	// before the other room answered.
	utterance := r.Heard("c", now.Add(-6*time.Second), now, -10, 0)
	expect(t, "c", first(context.Background(), utterance), "a")
	utterance.Done()

	// A node's own earlier wake word does not keep it from answering again.
	again := r.Heard("a", now.Add(-5*time.Second), now.Add(-4*time.Second), -20, 0)
	expect(t, "a again", first(context.Background(), again), "me")
}

func TestAClaimEndsWithItsContext(t *testing.T) {
	var r Rooms
	heardNow(&r, "near", -10)
	ctx, cancel := context.WithCancel(context.Background())
	got := first(ctx, heardNow(&r, "far", -40))
	waiting(t, "far", got)
	cancel()
	expect(t, "far", got, "")

	var none *Claim
	if ok, _ := none.First(ctx); !ok {
		t.Error("a detection with no other room did not answer")
	}
	none.Answer()
	none.Done()
}

func TestClaimsAreForgotten(t *testing.T) {
	var r Rooms
	past := time.Now().Add(-2 * roomsKept)
	r.Heard("a", past.Add(-RoomsWindow), past, -20, 0).Answer()
	heardNow(&r, "b", -20).Done()
	if c := heardNow(&r, "c", -20); len(r.claims) != 1 || r.claims[0] != c {
		t.Errorf("%d claims kept", len(r.claims))
	}
}

func TestWakeLevelIsTheVoiceNotAClick(t *testing.T) {
	x := tone(1200*time.Millisecond, -60)
	copy(x[8000:], tone(300*time.Millisecond, -25))
	if l := WakeLevel(x); l < -26 || l > -24 {
		t.Errorf("a voice at -25 dBFS: %.1f", l)
	}
	click := tone(1200*time.Millisecond, -60)
	copy(click[8000:], tone(20*time.Millisecond, 0))
	if l := WakeLevel(click); l > -55 {
		t.Errorf("a click over -60 dBFS: %.1f", l)
	}
	if WakeLevel(nil) > -90 {
		t.Error("nothing has a level")
	}
}

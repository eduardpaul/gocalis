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
	return r.Heard(node, now.Add(-RoomsWindow), now, level, Seat{}, testHold)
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
	near.Answer(context.Background())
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
	b.Answer(context.Background())
	expect(t, "c", cGot, "b")
}

// A louder room's detection that comes while the first one is being checked is
// not too late until that one answers.
func TestALouderRoomMayBeLate(t *testing.T) {
	for _, refused := range []bool{false, true} {
		var r Rooms
		ctx := context.Background()
		far := heardNow(&r, "far", -34)
		expect(t, "far", first(ctx, far), "me")
		near := heardNow(&r, "near", -8)
		nearGot := first(ctx, near)
		waiting(t, "near, while far is checked", nearGot)
		farGot := make(chan string, 1)
		go func() {
			ok, other := far.Answer(ctx)
			if ok {
				other = "me"
			}
			farGot <- other
		}()
		expect(t, "near", nearGot, "me")
		waiting(t, "far, while near is checked", farGot)
		if refused {
			near.Done()
			expect(t, "far", farGot, "me")
			continue
		}
		if ok, _ := near.Answer(ctx); !ok {
			t.Fatal("near does not answer")
		}
		expect(t, "far", farGot, "near")
	}
}

func TestEquallyLoudRoomsAreNotBothFirst(t *testing.T) {
	var r Rooms
	a, b := heardNow(&r, "a", -20), heardNow(&r, "b", -20)
	got := make(chan *Claim, 2)
	for _, c := range []*Claim{a, b} {
		go func() {
			if ok, _ := c.First(context.Background()); ok {
				c.Answer(context.Background())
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
	old := r.Heard("a", now.Add(-5*time.Second-RoomsWindow), now.Add(-5*time.Second), -20, Seat{}, 0)
	old.Answer(context.Background())
	b := heardNow(&r, "b", -50)
	expect(t, "b, 5 s later", first(context.Background(), b), "me")
	b.Done()

	// The recognizer hears it at the end of a long utterance, which began
	// before the other room answered.
	utterance := r.Heard("c", now.Add(-6*time.Second), now, -10, Seat{}, 0)
	expect(t, "c", first(context.Background(), utterance), "a")
	utterance.Done()

	// A node's own earlier wake word does not keep it from answering again.
	again := r.Heard("a", now.Add(-5*time.Second), now.Add(-4*time.Second), -20, Seat{}, 0)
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
	none.Answer(context.Background())
	none.Done()
}

func TestClaimsAreForgotten(t *testing.T) {
	var r Rooms
	past := time.Now().Add(-2 * roomsKept)
	r.Heard("a", past.Add(-RoomsWindow), past, -20, Seat{}, 0).Answer(context.Background())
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

// The room of the call it was said in may be the last to claim it, or be refused.
func TestACallsSpeakerYieldsToTheRoomItPlays(t *testing.T) {
	var r Rooms
	ctx := context.Background()
	now := time.Now()
	in := func(node string, level float64, seat Seat) *Claim {
		return r.Heard(node, now.Add(-RoomsWindow), now, level, seat, 0)
	}
	speaker := in("speaker", -10, Seat{Call: 1, HearsCall: true})
	outside := in("outside", -20, Seat{})
	expect(t, "the speaker", first(ctx, speaker), "me")
	outsideGot := first(ctx, outside)
	said := in("said", -35, Seat{Call: 1})
	saidGot := first(ctx, said)
	waiting(t, "the room it was said in, while the speaker is checked", saidGot)
	speakerGot := make(chan bool, 1)
	go func() { ok, _ := speaker.Answer(ctx); speakerGot <- ok }()
	expect(t, "outside", outsideGot, "me")
	outside.Done() // refused
	expect(t, "the room it was said in", saidGot, "me")
	said.Done() // refused too: what the speaker's node heard counts again
	select {
	case ok := <-speakerGot:
		if !ok {
			t.Error("nobody answered")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
}

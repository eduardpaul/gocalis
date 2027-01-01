package playback

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/focus"
)

const rate = 16000

// speaker plays in real time and keeps the loudest sample of every 100 ms.
type speaker struct {
	audionode.Stub
	mu     sync.Mutex
	levels []int16
	fails  error // what the next sound fails with
}

func (s *speaker) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	for {
		chunk, err := src.ReadPCM16(ctx, src.SampleRate()/10)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		fails := s.fails
		if len(chunk) > 0 {
			s.levels = append(s.levels, slices.Max(chunk))
		}
		s.mu.Unlock()
		if fails != nil {
			return fails
		}
		select {
		case <-time.After(time.Duration(len(chunk)) * time.Second / time.Duration(src.SampleRate())):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// last is the loudest of the last 300 ms, and forgets what was before.
func (s *speaker) last() int16 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.levels) == 0 {
		return 0
	}
	v := slices.Max(s.levels[max(0, len(s.levels)-3):])
	s.levels = nil
	return v
}

// halfSecondTTS says everything in half a second.
type halfSecondTTS struct{ ai.Synthesizer }

func (halfSecondTTS) SynthesizeToStream(context.Context, string, ai.JobOptions) (ai.AudioStream, error) {
	return audionode.NewSliceSource(slices.Repeat([]int16{9000}, rate/2), rate), nil
}

// beep is a second of sound, as a file.
func beep() Item {
	return Item{Audio: audio.EncodeWAVPCM16(slices.Repeat([]int16{10000}, rate), rate)}
}

type rig struct {
	t      *testing.T
	brain  *brain.Brain
	m      *Manager
	events chan Event
}

func inHouse(t *testing.T, test func(r *rig)) {
	synctest.Test(t, func(t *testing.T) {
		r := &rig{t: t, brain: brain.New(halfSecondTTS{}), events: make(chan Event, 100)}
		r.m = New(r.brain, func(ev Event) { r.events <- ev })
		defer r.m.Close()
		test(r)
	})
}

func (r *rig) node(id string) *speaker {
	s := &speaker{}
	r.brain.RegisterNode(id, &brain.NodeHandle{Audio: s})
	r.t.Cleanup(func() { r.brain.UnregisterNode(id) })
	return s
}

func (r *rig) start(req Request) string {
	r.t.Helper()
	if req.Volume == 0 {
		req.Volume = 100
	}
	id, err := r.m.Start(req)
	if err != nil {
		r.t.Fatal(err)
	}
	r.next("play_waiting")
	return id
}

func (r *rig) next(name string) Event {
	r.t.Helper()
	select {
	case ev := <-r.events:
		if ev.Name != name {
			r.t.Fatalf("event %+v, want %s", ev, name)
		}
		return ev
	case <-time.After(time.Hour):
		r.t.Fatalf("no %s", name)
		return Event{}
	}
}

func near(a, b time.Duration) bool { return (a - b).Abs() < 300*time.Millisecond }

func TestItemsAreHeardOneAfterTheOther(t *testing.T) {
	inHouse(t, func(r *rig) {
		r.node("kitchen")
		began := time.Now()
		id := r.start(Request{RequestID: "ding", NodeIDs: []string{"kitchen"}, Role: Announcement, Items: []Item{beep(), {Text: "the pasta"}}})
		if ev := r.next("play_started"); ev.PlaybackID != id || ev.RequestID != "ding" || ev.State != Playing {
			t.Fatalf("%+v", ev)
		}
		ev := r.next("play_completed")
		if ev.Status != "success" || ev.Played != 1500*time.Millisecond || !near(time.Since(began), 1500*time.Millisecond) {
			t.Fatalf("%+v after %s", ev, time.Since(began))
		}
		if len(r.m.List()) != 0 {
			t.Fatal("it is still listed")
		}
	})
}

// A loop ends by itself: whoever began it may be gone.
func TestALoopExpires(t *testing.T) {
	inHouse(t, func(r *rig) {
		s := r.node("kitchen")
		r.start(Request{NodeIDs: []string{"kitchen"}, Role: Alert, Items: []Item{beep()}, Loop: &Loop{Pause: 2 * time.Second}, Max: 10 * time.Second})
		r.next("play_started")
		time.Sleep(2 * time.Second) // in the first pause
		if on, _ := r.brain.GetNodeHandle("kitchen").Output.Audible(); on {
			t.Fatal("the pause is not silent")
		}
		if list := r.m.List(); len(list) != 1 || list[0].State != Playing {
			t.Fatalf("listed: %+v", list)
		}
		ev := r.next("play_completed")
		// Heard at 0, 3, 6 and 9 s.
		if ev.Status != "expired" || !near(ev.Played, 4*time.Second) {
			t.Fatalf("%+v", ev)
		}
		if n := len(s.levels); n < 38 || n > 42 {
			t.Fatalf("%d chunks of 100 ms were played", n)
		}
	})
}

// What is said goes over an alert, and the person is heard without it.
func TestAnAlertGivesWayToAConversation(t *testing.T) {
	inHouse(t, func(r *rig) {
		s := r.node("kitchen")
		h := r.brain.GetNodeHandle("kitchen")
		id := r.start(Request{RequestID: "alarm-7", NodeIDs: []string{"kitchen"}, Role: Alert, Items: []Item{beep()}, Loop: &Loop{}})
		r.next("play_started")
		hear := func(what string, low, high int16) {
			t.Helper()
			time.Sleep(time.Second)
			if v := s.last(); v < low || v > high {
				t.Fatalf("%s: level %d, want %d to %d", what, v, low, high)
			}
		}
		hear("alone", 9900, 10000)
		c := r.brain.Detect(h, false, false)
		if c.Over == nil || c.Over.Layer != "alert" || c.Over.PlaybackID != id || c.Over.RequestID != "alarm-7" {
			t.Fatalf("over %+v", c.Over)
		}
		hear("the wake word, perhaps", 900, 1100)
		if err := c.Take(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
		c.Listens()
		hear("the command", 0, 0)
		c.Await()
		hear("the program thinks", 900, 1100)
		c.End()
		if !r.brain.EndConversation(c.ID) {
			t.Fatal("no conversation to end")
		}
		hear("after it", 9900, 10000)
		if stopped := r.m.Stop("", "alarm-7"); len(stopped) != 1 {
			t.Fatalf("stopped %+v", stopped)
		}
		if ev := r.next("play_completed"); ev.Status != "stopped" {
			t.Fatalf("%+v", ev)
		}
	})
}

// An alert does not wait for an announcement, nor the other way round.
func TestAnAlertSoundsUnderAnAnnouncement(t *testing.T) {
	inHouse(t, func(r *rig) {
		r.node("kitchen")
		r.start(Request{NodeIDs: []string{"kitchen"}, Role: Announcement, Items: []Item{beep(), beep(), beep()}})
		r.next("play_started")
		began := time.Now()
		r.start(Request{NodeIDs: []string{"kitchen"}, Role: Alert, Items: []Item{beep()}})
		if ev := r.next("play_started"); ev.Role != Alert || time.Since(began) > 200*time.Millisecond {
			t.Fatalf("%+v after %s", ev, time.Since(began))
		}
		if ev := r.next("play_completed"); ev.Role != Alert || ev.Status != "success" {
			t.Fatalf("%+v", ev)
		}
		r.next("play_completed")
	})
}

func TestAnAlertWaitsForANodeThatWentAway(t *testing.T) {
	for _, back := range []bool{true, false} {
		inHouse(t, func(r *rig) {
			r.node("kitchen")
			r.start(Request{NodeIDs: []string{"kitchen"}, Role: Alert, Items: []Item{beep()}, Loop: &Loop{Pause: time.Second}, Max: 5 * time.Minute})
			r.next("play_started")
			time.Sleep(5 * time.Second)
			r.brain.UnregisterNode("kitchen")
			time.Sleep(30 * time.Second)
			if back {
				s := r.node("kitchen")
				time.Sleep(3 * time.Second)
				if s.last() == 0 {
					t.Fatal("it does not sound on the node that came back")
				}
				if ev := r.next("play_completed"); ev.Status != "expired" {
					t.Fatalf("%+v", ev)
				}
				return
			}
			began := time.Now()
			if ev := r.next("play_completed"); ev.Status != "unavailable" || ev.Reason != "not_ready" || time.Since(began) > 35*time.Second {
				t.Fatalf("%+v after %s", ev, time.Since(began))
			}
		})
	}
}

// What cannot be played says so at once, so that a program can try elsewhere.
func TestWhatCannotBePlayed(t *testing.T) {
	inHouse(t, func(r *rig) {
		r.node("kitchen")
		phone := &audionode.PhoneStub{RingTime: 2 * time.Second}
		r.brain.RegisterNode("phone", &brain.NodeHandle{Audio: phone})
		broken := &speaker{fails: errors.New("no sound card")}
		r.brain.RegisterNode("broken", &brain.NodeHandle{Audio: broken})
		call, err := r.brain.Acquire(context.Background(), "kitchen", focus.Claim{Use: focus.Call})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name           string
			nodes          []string
			role           Role
			items          []Item
			started        bool
			status, reason string
		}{
			{name: "nowhere", nodes: []string{"garage"}, role: Announcement, status: "unavailable", reason: "not_ready"},
			{name: "an alert nowhere", nodes: []string{"garage", "attic"}, role: Alert, status: "unavailable", reason: "not_ready"},
			{name: "in a call", nodes: []string{"kitchen"}, role: Announcement, status: "refused", reason: "call"},
			{name: "an alert in a call, which is heard", nodes: []string{"kitchen", "garage"}, role: Alert, started: true, status: "success"},
			{name: "nobody answers", nodes: []string{"phone"}, role: Alert, status: "unavailable", reason: "unanswered"},
			{name: "no speaker", nodes: []string{"broken"}, role: Alert, started: true, status: "error"},
			{name: "no audio", nodes: []string{"broken"}, role: Alert, items: []Item{{Audio: []byte("la la la")}}, status: "error"},
		} {
			items := c.items
			if items == nil {
				items = []Item{beep()}
			}
			began := time.Now()
			r.start(Request{NodeIDs: c.nodes, Role: c.role, Items: items})
			if c.started {
				r.next("play_started")
			}
			if ev := r.next("play_completed"); ev.Status != c.status || ev.Reason != c.reason {
				t.Errorf("%s: %+v, want %s %s", c.name, ev, c.status, c.reason)
			}
			if time.Since(began) > 3*time.Second {
				t.Errorf("%s took %s", c.name, time.Since(began))
			}
		}
		call.Release()
	})
}

// Two alarms at once are heard one after the other, and one that waits can be
// stopped.
func TestAlertsWaitForEachOther(t *testing.T) {
	inHouse(t, func(r *rig) {
		r.node("kitchen")
		first := r.start(Request{NodeIDs: []string{"kitchen"}, Role: Alert, Items: []Item{beep()}, Loop: &Loop{Pause: time.Second}})
		r.next("play_started")
		second := r.start(Request{NodeIDs: []string{"kitchen"}, Role: Alert, Items: []Item{beep()}})
		third := r.start(Request{NodeIDs: []string{"kitchen"}, Role: Alert, Items: []Item{beep()}})
		time.Sleep(5 * time.Second)
		if list := r.m.List(); len(list) != 3 || list[0].State != Playing || list[1].State != Waiting {
			t.Fatalf("listed: %+v", list)
		}
		r.m.Stop(second, "")
		if ev := r.next("play_completed"); ev.PlaybackID != second || ev.Status != "stopped" || ev.Played != 0 {
			t.Fatalf("%+v", ev)
		}
		r.m.Stop(first, "")
		// The end of the one and the start of the other come in either order.
		var got []string
		for range 2 {
			ev := <-r.events
			got = append(got, ev.Name+" "+ev.PlaybackID)
		}
		slices.Sort(got)
		if want := []string{"play_completed " + first, "play_started " + third}; !slices.Equal(got, want) {
			t.Fatalf("%v, want %v", got, want)
		}
		r.next("play_completed")
	})
}

func TestVolumeAndFadeIn(t *testing.T) {
	sound := brain.Sound{PCM: slices.Repeat([]int16{10000}, 1000), Rate: 1000}
	p := &playing{Request: Request{Volume: 50, FadeIn: 2 * time.Second}}
	first, second, third := p.shape(sound, 0), p.shape(sound, time.Second), p.shape(sound, 2*time.Second)
	if first[0] != 0 || first[999] > 640 || second[0] != 625 || third[0] != 2500 || third[999] != 2500 {
		t.Fatalf("levels %d %d %d %d", first[0], first[999], second[0], third[0])
	}
	if sound.PCM[0] != 10000 {
		t.Fatal("it changed the sound itself")
	}
	p = &playing{Request: Request{Volume: 100}}
	if &p.shape(sound, 0)[0] != &sound.PCM[0] {
		t.Fatal("a sound at full volume is copied")
	}
}

func TestValidate(t *testing.T) {
	good := Request{Role: Alert, Items: []Item{{Text: "up"}}, Volume: 100}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(r *Request){
		"no items":                  func(r *Request) { r.Items = nil },
		"an empty item":             func(r *Request) { r.Items = []Item{{}} },
		"an item that is two":       func(r *Request) { r.Items = []Item{{Text: "a", Audio: []byte{1}}} },
		"another role":              func(r *Request) { r.Role = "urgent" },
		"a loop of an announcement": func(r *Request) { r.Role, r.Loop = Announcement, &Loop{} },
		"too loud":                  func(r *Request) { r.Volume = 101 },
		"for ever":                  func(r *Request) { r.Max = 5 * time.Hour },
		"into a call":               func(r *Request) { r.InCall = brain.CallNode },
	} {
		r := good
		change(&r)
		if r.Validate() == nil {
			t.Errorf("%s is valid", name)
		}
	}
}

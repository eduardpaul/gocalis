package intercom

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/node"
)

// speakerNode is a node whose speaker takes its time, as a real one does: a
// clip plays for as long as it lasts, unless it is cut off. It records every
// clip it played.
type speakerNode struct {
	audionode.Stub
	mu      sync.Mutex
	clips   []playedClip
	playing []int16 // the clip playing now
}

type playedClip struct {
	pcm []int16
	cut bool // it was cut off before its end
}

func (s *speakerNode) Play(ctx context.Context, pcm []int16, rate int) error {
	s.mu.Lock()
	s.playing = pcm
	s.mu.Unlock()
	var err error
	select {
	case <-time.After(time.Duration(len(pcm)) * time.Second / time.Duration(rate)):
	case <-ctx.Done():
		err = ctx.Err()
	}
	s.mu.Lock()
	s.playing = nil
	s.clips = append(s.clips, playedClip{pcm: pcm, cut: err != nil})
	s.mu.Unlock()
	return err
}

func (s *speakerNode) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	var pcm []int16
	for {
		chunk, err := src.ReadPCM16(ctx, 4096)
		if errors.Is(err, io.EOF) {
			return s.Play(ctx, pcm, src.SampleRate())
		}
		if err != nil {
			return err
		}
		pcm = append(pcm, chunk...)
	}
}

// count is how many times the clip was played, or started to be.
func (s *speakerNode) count(clip []int16) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.clips {
		if slices.Equal(c.pcm, clip) {
			n++
		}
	}
	return n
}

// isPlaying reports whether the clip is playing now.
func (s *speakerNode) isPlaying(clip []int16) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.playing != nil && slices.Equal(s.playing, clip)
}

// played returns the clips played so far.
func (s *speakerNode) played() []playedClip {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.clips)
}

// addDoor registers the node "door", whose speaker takes its time, and gives
// the engine a short ring-back tone with short gaps.
func (rig *testRig) addDoor(t *testing.T) *speakerNode {
	t.Helper()
	door := &speakerNode{}
	rig.nodes["door"] = node.NewPhysicalNode("door", "local")
	t.Cleanup(rig.nodes["door"].Close)
	rig.brain.RegisterNode("door", &brain.NodeHandle{Node: rig.nodes["door"], Audio: door, Config: config.NodeConfig{NodeID: "door", Type: "local"}})
	rig.engine.waitTone = tone(3000, 160) // 10 ms
	rig.engine.waitToneGap = 20 * time.Millisecond
	return door
}

// until fails the test unless cond comes true within a few seconds.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The doorbell use: the door waits in a call while the group is rung, and
// another node joining it (the living room) answers it.
func TestAJoinAnswersAWaitingCall(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	phone, _ := rig.addPhone(t, 0)

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	ringing := rig.waitForEvent(t, "intercom_ringing", "")
	if !slices.Equal(ringing.RingingIDs, []string{"P"}) {
		t.Fatalf("ringing event = %+v, want P being rung", ringing)
	}
	rig.waitForState(t, "P", node.StateRinging)
	if calls := rig.engine.Calls(); len(calls) != 1 || !calls[0].Ringing {
		t.Fatalf("calls = %+v, want one that rings", calls)
	}

	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	started := rig.waitForEvent(t, "intercom_started", "")
	if started.ParticipantID != "B" || !slices.Equal(started.NodeIDs, []string{"A", "P", "B"}) || !slices.Equal(started.RingingIDs, []string{"P"}) {
		t.Fatalf("started event = %+v, want it started by B with P still rung", started)
	}
	rig.waitForState(t, "A", node.StateIntercom)
	rig.waitForState(t, "B", node.StateIntercom)
	if !phone.Ringing() {
		t.Fatal("the phone stopped ringing when somebody else answered")
	}
	if calls := rig.engine.Calls(); len(calls) != 1 || calls[0].Ringing || !slices.Equal(calls[0].RingingIDs, []string{"P"}) {
		t.Fatalf("calls = %+v, want a started one still ringing P", calls)
	}

	// The phone answers later: it joins the running call.
	phone.PickUp()
	joined := rig.waitForEvent(t, "intercom_joined", "P")
	if len(joined.RingingIDs) != 0 || len(joined.NodeIDs) != 3 {
		t.Fatalf("joined event = %+v", joined)
	}
	rig.waitForState(t, "P", node.StateIntercom)
	rig.never(t, "intercom_joined", "B")

	rig.engine.Stop("A")
	rig.waitForEvent(t, "intercom_ended", "")
	rig.waitForState(t, "A", node.StateIdle)
}

// The group not answering a call somebody else answered only takes it out of
// the call.
func TestACalleeNobodyAnswersAfterAJoinLeavesTheCallGoingOn(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	rig.addPhone(t, 300*time.Millisecond)

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "P", node.StateRinging)
	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	if started := rig.waitForEvent(t, "intercom_started", ""); started.ParticipantID != "B" {
		t.Fatalf("started event = %+v", started)
	}
	left := rig.waitForEvent(t, "intercom_left", "P")
	if left.Reason != "unanswered" || left.Status != "success" || !slices.Equal(left.NodeIDs, []string{"A", "B"}) {
		t.Fatalf("left event = %+v, want P unanswered", left)
	}
	time.Sleep(50 * time.Millisecond)
	rig.never(t, "intercom_ended", "")
	rig.never(t, "intercom_joined", "P")
	rig.waitForState(t, "A", node.StateIntercom)
	rig.waitForState(t, "P", node.StateIdle)
	if calls := rig.engine.Calls(); len(calls) != 1 || !slices.Equal(calls[0].NodeIDs, []string{"A", "B"}) || len(calls[0].RingingIDs) != 0 {
		t.Fatalf("calls = %+v", calls)
	}
	rig.engine.Stop("A")
	rig.waitForEvent(t, "intercom_ended", "")
}

// A call that waits for an answer is over once nobody is left to answer it,
// however many nodes wait in it.
func TestAWaitingCallNobodyAnswersEndsWithSeveralNodes(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	_, statesOfA := rig.addPhone(t, 60*time.Millisecond)

	if err := rig.engine.Connect([]string{"A", "C", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	if left := rig.waitForEvent(t, "intercom_left", "P"); left.Reason != "unanswered" {
		t.Fatalf("left event = %+v", left)
	}
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if ended.Reason != "unanswered" || ended.Status != "success" {
		t.Fatalf("ended event = %+v, want unanswered", ended)
	}
	rig.never(t, "intercom_started", "")
	if got := statesOfA(); len(got) != 0 {
		t.Fatalf("node A was touched by a call nobody answered: %v", got)
	}
	if calls := rig.engine.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %+v", calls)
	}
}

// A remote joining a call that waits for an answer answers it.
func TestARemoteAnswersAWaitingCall(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	phone, _ := rig.addPhone(t, 0)

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "P", node.StateRinging)
	var pageMu sync.Mutex
	var pageEvents []string
	page := rig.engine.NewNamedRemote("app", func(ev Event) {
		pageMu.Lock()
		pageEvents = append(pageEvents, ev.Event)
		pageMu.Unlock()
	})
	if err := rig.engine.ConnectRemote(page, "A", false, 0); err != nil {
		t.Fatal(err)
	}
	started := rig.waitForEvent(t, "intercom_started", "")
	if started.ParticipantID != "app" || !slices.Equal(started.RemoteIDs, []string{"app"}) || !slices.Equal(started.RingingIDs, []string{"P"}) {
		t.Fatalf("started event = %+v, want it started by the page", started)
	}
	rig.never(t, "intercom_joined", "app")
	rig.waitForState(t, "A", node.StateIntercom)

	// The page hears the door.
	micA := []float32{0.1, -0.2, 0.3, -0.4, 0.5}
	rig.brain.ForwardRawAudio("A", micA)
	readRemote(t, page, func(got []int16) bool { return contains(got, audio.FloatToPCM16(micA)) })

	phone.PickUp()
	rig.waitForEvent(t, "intercom_joined", "P")
	rig.waitForState(t, "P", node.StateIntercom)

	rig.engine.Stop("app")
	rig.waitForEvent(t, "intercom_ended", "")
	<-page.Left()
	pageMu.Lock()
	defer pageMu.Unlock()
	if !slices.Contains(pageEvents, "intercom_started") || !slices.Contains(pageEvents, "intercom_joined") {
		t.Fatalf("the page was told %v", pageEvents)
	}
}

// The ring-back tone plays to the door while the call waits, never to the node
// being rung, and stops for good the moment the call starts.
func TestTheWaitToneRingsUntilTheCallStarts(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	phone, _ := rig.addPhone(t, 0)
	door := rig.addDoor(t)

	if err := rig.engine.Connect([]string{"door", "P"}, CallOptions{WaitTone: true}); err != nil {
		t.Fatal(err)
	}
	until(t, "the door to ring back three times", func() bool { return door.count(rig.engine.waitTone) >= 3 })
	if rig.nodes["door"].GetState() == node.StateIntercom {
		t.Fatal("the door was taken over while the call waited")
	}

	if err := rig.engine.Connect([]string{"door", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_started", "B")
	tones := door.count(rig.engine.waitTone)
	rig.waitForState(t, "door", node.StateIntercom)
	time.Sleep(150 * time.Millisecond) // several tones' worth
	if got := door.count(rig.engine.waitTone); got != tones {
		t.Fatalf("the tone played %d more times in the live call", got-tones)
	}
	if contains(rig.played("B"), rig.engine.waitTone) {
		t.Fatal("node B heard the tone")
	}
	if len(phone.Played) != 0 {
		t.Fatal("the phone being rung heard the tone")
	}
	rig.engine.Stop("door")
	rig.waitForEvent(t, "intercom_ended", "")
}

// The tone stops when the call ends without starting: stopped, or nobody
// answered.
func TestTheWaitToneStopsWhenTheCallEnds(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	phone, _ := rig.addPhone(t, 0)
	door := rig.addDoor(t)

	if err := rig.engine.Connect([]string{"door", "P"}, CallOptions{WaitTone: true}); err != nil {
		t.Fatal(err)
	}
	until(t, "the door to ring back", func() bool { return door.count(rig.engine.waitTone) >= 1 })
	rig.engine.Stop("door")
	if ended := rig.waitForEvent(t, "intercom_ended", ""); ended.Reason != "stopped" {
		t.Fatalf("ended event = %+v", ended)
	}
	tones := door.count(rig.engine.waitTone)
	time.Sleep(150 * time.Millisecond)
	if got := door.count(rig.engine.waitTone); got != tones {
		t.Fatalf("the tone played %d more times after the call was stopped", got-tones)
	}

	rig.events.mu.Lock()
	rig.events.events = nil
	rig.events.mu.Unlock()
	phone.RingTime = 150 * time.Millisecond
	if err := rig.engine.Connect([]string{"door", "P"}, CallOptions{WaitTone: true}); err != nil {
		t.Fatal(err)
	}
	if ended := rig.waitForEvent(t, "intercom_ended", ""); ended.Reason != "unanswered" {
		t.Fatalf("ended event = %+v", ended)
	}
	tones2 := door.count(rig.engine.waitTone)
	if tones2 <= tones {
		t.Fatal("the second call did not ring back")
	}
	time.Sleep(150 * time.Millisecond)
	if got := door.count(rig.engine.waitTone); got != tones2 {
		t.Fatalf("the tone played %d more times after nobody answered", got-tones2)
	}
	// The door is free for what comes next (the voicemail's ask).
	if err := rig.brain.PlaySamples(context.Background(), "door", []int16{1, 2, 3}, 16000, 0, brain.CallReject); err != nil {
		t.Fatalf("PlaySamples after the call: %v", err)
	}
}

// Without wait_tone, or in a call that does not wait, there is no tone.
func TestTheWaitToneOnlyWhenAskedAndWaiting(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	rig.addPhone(t, 0)
	door := rig.addDoor(t)

	if err := rig.engine.Connect([]string{"door", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "P", node.StateRinging)
	time.Sleep(100 * time.Millisecond)
	rig.engine.Stop("door")
	rig.waitForEvent(t, "intercom_ended", "")

	if err := rig.engine.Connect([]string{"door", "B"}, CallOptions{WaitTone: true}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "door", node.StateIntercom)
	time.Sleep(100 * time.Millisecond)
	if n := door.count(rig.engine.waitTone); n != 0 {
		t.Fatalf("the tone played %d times", n)
	}
	rig.engine.Stop("door")
}

// What the door says while the call waits goes ahead of the tone at once, and
// the tone carries on after it.
func TestTheDoorSpeaksWhileTheCallWaits(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	rig.addPhone(t, 0)
	door := rig.addDoor(t)
	rig.engine.waitTone = tone(3000, 2*16000) // a long tone, to be cut

	if err := rig.engine.Connect([]string{"door", "P"}, CallOptions{WaitTone: true}); err != nil {
		t.Fatal(err)
	}
	until(t, "the tone to play", func() bool { return door.isPlaying(rig.engine.waitTone) })

	say := tone(-3000, 320)
	t0 := time.Now()
	if err := rig.brain.PlaySamples(context.Background(), "door", say, 16000, 0, brain.CallReject); err != nil {
		t.Fatalf("PlaySamples while the call waits: %v", err)
	}
	if took := time.Since(t0); took > time.Second {
		t.Fatalf("the door waited %v for the tone to finish", took)
	}
	clips := door.played()
	if len(clips) < 2 || !slices.Equal(clips[len(clips)-2].pcm, rig.engine.waitTone) || !clips[len(clips)-2].cut || !slices.Equal(clips[len(clips)-1].pcm, say) || clips[len(clips)-1].cut {
		t.Fatalf("the door played %d clips; want the tone cut off, then what it said", len(clips))
	}
	until(t, "the tone to carry on", func() bool { return door.isPlaying(rig.engine.waitTone) })
	rig.never(t, "intercom_started", "")

	rig.engine.Stop("door")
	rig.waitForEvent(t, "intercom_ended", "")
	if door.isPlaying(rig.engine.waitTone) {
		t.Fatal("the tone outlived the call")
	}
}

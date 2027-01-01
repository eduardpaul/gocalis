package intercom

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/focus"
)

// addPhone registers node P, which somebody has to answer, and records every
// state node A goes through.
func (rig *testRig) addPhone(t *testing.T, ringTime time.Duration) (*audionode.PhoneStub, func() []brain.Activity) {
	t.Helper()
	phone := &audionode.PhoneStub{RingTime: ringTime}
	rig.nodes["P"] = &brain.NodeHandle{Audio: phone, Config: config.NodeConfig{NodeID: "P"}}
	rig.brain.RegisterNode("P", rig.nodes["P"])

	var mu sync.Mutex
	var states []brain.Activity
	last := brain.Idle
	go rig.nodes["A"].Watch(t.Context(), func() {
		if now := rig.nodes["A"].Activity(); now != last {
			mu.Lock()
			states = append(states, now)
			mu.Unlock()
			last = now
		}
	})
	return phone, func() []brain.Activity {
		mu.Lock()
		defer mu.Unlock()
		return append([]brain.Activity(nil), states...)
	}
}

func (rig *testRig) never(t *testing.T, name, participant string) {
	t.Helper()
	if ev, ok := rig.events.find(name, participant); ok {
		t.Fatalf("unexpected event %+v", ev)
	}
}

func TestACallStartsWhenThePhoneIsAnswered(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{})
	phone, statesOfA := rig.addPhone(t, 0)

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	ringing := rig.waitForEvent(t, "intercom_ringing", "")
	if len(ringing.NodeIDs) != 2 {
		t.Fatalf("ringing event lists %v", ringing.NodeIDs)
	}
	rig.waitForState(t, "P", brain.Ringing)
	time.Sleep(50 * time.Millisecond)
	rig.never(t, "intercom_started", "")
	if got := statesOfA(); len(got) != 0 {
		t.Fatalf("node A was touched while the phone rang: %v", got)
	}

	phone.PickUp()
	if started := rig.waitForEvent(t, "intercom_started", ""); started.ParticipantID != "P" || len(started.RingingIDs) != 0 {
		t.Fatalf("started event = %+v, want it started by P", started)
	}
	rig.waitForState(t, "A", brain.OnCall)
	rig.waitForState(t, "P", brain.OnCall)

	phone.HangUp()
	left := rig.waitForEvent(t, "intercom_left", "P")
	if left.Reason != "hung_up" || left.Status != "success" {
		t.Fatalf("left event = %+v, want reason hung_up", left)
	}
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if ended.Reason != "left" || ended.Status != "success" {
		t.Fatalf("ended event = %+v", ended)
	}
	rig.waitForState(t, "A", brain.Idle)
	rig.waitForState(t, "P", brain.Idle)
}

func TestACallNobodyAnswersNeverStarts(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{})
	_, statesOfA := rig.addPhone(t, 60*time.Millisecond)

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_ringing", "")
	left := rig.waitForEvent(t, "intercom_left", "P")
	if left.Reason != "unanswered" || left.Status != "success" {
		t.Fatalf("left event = %+v, want reason unanswered", left)
	}
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if ended.Reason != "unanswered" || ended.Status != "success" {
		t.Fatalf("ended event = %+v, want reason unanswered", ended)
	}
	rig.never(t, "intercom_started", "")
	if got := statesOfA(); len(got) != 0 {
		t.Fatalf("node A was touched by a call nobody answered: %v", got)
	}
	rig.waitForState(t, "P", brain.Idle)

	// Both are free for a new call.
	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "A", brain.OnCall)
}

func TestACallTimeRunsFromTheAnswer(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{})
	phone, _ := rig.addPhone(t, 0)

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{Duration: 400 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_ringing", "")
	time.Sleep(300 * time.Millisecond)
	phone.PickUp()
	started := rig.waitForEvent(t, "intercom_started", "")
	if started.RemainingSeconds < 0.3 {
		t.Fatalf("the ringing ate the call: %.2fs left at the start", started.RemainingSeconds)
	}
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if ended.Reason != "timeout" {
		t.Fatalf("ended event = %+v, want timeout", ended)
	}
	if ended.DurationSeconds > 0.7 {
		t.Fatalf("the call counts the ringing: lasted %.2fs", ended.DurationSeconds)
	}
	if phone.HungUpBy() != 1 {
		t.Fatalf("the call did not hang up the phone (hung up by %d)", phone.HungUpBy())
	}
}

func TestStoppingACallThatRings(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{})
	phone, statesOfA := rig.addPhone(t, 0)

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "P", brain.Ringing)
	if !rig.engine.Stop("A") {
		t.Fatal("node A is not in the ringing call")
	}
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if ended.Reason != "stopped" {
		t.Fatalf("ended event = %+v, want stopped", ended)
	}
	rig.waitForState(t, "P", brain.Idle)
	if phone.Ringing() {
		t.Fatal("the phone still rings")
	}
	if got := statesOfA(); len(got) != 0 {
		t.Fatalf("node A was touched: %v", got)
	}
}

// slowPhone is a phone whose ring takes a moment to stop.
type slowPhone struct {
	audionode.PhoneStub
	stopTime time.Duration
}

func (p *slowPhone) Call(ctx context.Context) (audionode.Line, error) {
	line, err := p.PhoneStub.Call(ctx)
	if err != nil && ctx.Err() != nil {
		time.Sleep(p.stopTime)
	}
	return line, err
}

// A call that ends while it rings is over once the phone has stopped ringing:
// the phone is free for a turn the moment the end is announced.
func TestACallThatRingsEndsOnceThePhoneIsFree(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{})
	rig.nodes["P"] = &brain.NodeHandle{Audio: &slowPhone{stopTime: 200 * time.Millisecond}, Config: config.NodeConfig{NodeID: "P"}}
	rig.brain.RegisterNode("P", rig.nodes["P"])

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "P", brain.Ringing)
	rig.engine.Stop("A")
	rig.waitForEvent(t, "intercom_ended", "")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	turn, err := rig.brain.Acquire(ctx, "P", focus.Claim{Use: focus.Asked})
	if errors.Is(err, focus.ErrIntercomActive) {
		t.Fatalf("the phone is still taken over after the call ended: %v", err)
	}
	if err == nil {
		turn.Release()
	}
}

func TestAPhoneJoinsARunningCall(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{})
	phone, _ := rig.addPhone(t, 0)

	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_started", "")
	rig.waitForState(t, "B", brain.OnCall)

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_ringing", "P")
	time.Sleep(30 * time.Millisecond)
	rig.never(t, "intercom_joined", "P")

	phone.PickUp()
	joined := rig.waitForEvent(t, "intercom_joined", "P")
	if len(joined.NodeIDs) != 3 {
		t.Fatalf("joined event lists %v", joined.NodeIDs)
	}
	rig.waitForState(t, "P", brain.OnCall)

	// The phone hangs up; the others go on.
	phone.HangUp()
	rig.waitForEvent(t, "intercom_left", "P")
	time.Sleep(30 * time.Millisecond)
	rig.never(t, "intercom_ended", "")
	rig.waitForState(t, "A", brain.OnCall)
}

func TestAPhoneNobodyAnswersLeavesARunningCallAlone(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{})
	rig.addPhone(t, 60*time.Millisecond)

	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "B", brain.OnCall)
	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	left := rig.waitForEvent(t, "intercom_left", "P")
	if left.Reason != "unanswered" {
		t.Fatalf("left event = %+v, want unanswered", left)
	}
	time.Sleep(30 * time.Millisecond)
	rig.never(t, "intercom_ended", "")
	rig.never(t, "intercom_joined", "P")
	rig.waitForState(t, "A", brain.OnCall)
}

// A call's time only starts with the answer: whoever joins while the phone
// rings answers it, and the call gets the longer time the joiner asked for.
func TestAJoinWhileThePhoneRingsKeepsItsDuration(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{})
	phone, _ := rig.addPhone(t, 0)

	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{Duration: 10 * time.Second}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_ringing", "")
	page := rig.engine.NewRemote(nil)
	if err := rig.engine.ConnectRemote(page, "A", false, 5*time.Minute); err != nil {
		t.Fatalf("ConnectRemote failed: %v", err)
	}

	started := rig.waitForEvent(t, "intercom_started", "")
	if started.ParticipantID != page.ID || started.RemainingSeconds < 200 {
		t.Fatalf("started = %+v, want it started by the page with the 300s it asked for", started)
	}
	phone.PickUp()
	rig.waitForEvent(t, "intercom_joined", "P")
}

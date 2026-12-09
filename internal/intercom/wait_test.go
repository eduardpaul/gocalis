package intercom

import (
	"slices"
	"testing"
	"time"

	"gocalis/internal/config"
	"gocalis/internal/node"
)

// Two nodes, without wait: the call is live at once, as always.
func TestTwoNodesWithoutWaitStartAtOnce(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{WaitTone: true, WaitTimeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	started := rig.waitForEvent(t, "intercom_started", "")
	if started.ParticipantID != "" || started.WaitRemaining != 0 {
		t.Fatalf("started event = %+v", started)
	}
	rig.never(t, "intercom_ringing", "")
	rig.waitForState(t, "B", node.StateIntercom)
	rig.engine.Stop("A")
	rig.waitForEvent(t, "intercom_ended", "")
}

// A single node is a call only when it waits, and then it has to be a node
// that is always there.
func TestASingleNodeCallNeedsWait(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	rig.addPhone(t, 0)
	if err := rig.engine.Connect([]string{"A"}, CallOptions{}); err == nil {
		t.Fatal("a single node without wait was accepted")
	}
	if err := rig.engine.Connect([]string{"P"}, CallOptions{Wait: true}); err == nil {
		t.Fatal("a node somebody has to answer waiting alone was accepted")
	}
	if err := rig.engine.Connect([]string{"ghost"}, CallOptions{Wait: true}); err == nil {
		t.Fatal("an unknown node waiting alone was accepted")
	}
}

// The door waits alone, and a node of the house joining answers it.
func TestTheDoorWaitsAloneAndANodeAnswers(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	if err := rig.engine.Connect([]string{"A"}, CallOptions{Wait: true, WaitTimeout: 10 * time.Second}); err != nil {
		t.Fatal(err)
	}
	ringing := rig.waitForEvent(t, "intercom_ringing", "")
	if !slices.Equal(ringing.NodeIDs, []string{"A"}) || len(ringing.RingingIDs) != 0 || ringing.WaitRemaining < 9 || ringing.RemainingSeconds < 29 {
		t.Fatalf("ringing event = %+v", ringing)
	}
	calls := rig.engine.Calls()
	if len(calls) != 1 || !calls[0].Ringing || calls[0].WaitRemaining < 9 {
		t.Fatalf("calls = %+v", calls)
	}
	time.Sleep(50 * time.Millisecond)
	if state := rig.nodes["A"].GetState(); state != node.StateIdle {
		t.Fatalf("the door is %s while it waits", state)
	}

	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	started := rig.waitForEvent(t, "intercom_started", "")
	if started.ParticipantID != "B" || !slices.Equal(started.NodeIDs, []string{"A", "B"}) || started.WaitRemaining != 0 {
		t.Fatalf("started event = %+v", started)
	}
	rig.never(t, "intercom_joined", "B")
	rig.waitForState(t, "A", node.StateIntercom)
	rig.waitForState(t, "B", node.StateIntercom)
	if calls := rig.engine.Calls(); len(calls) != 1 || calls[0].Ringing {
		t.Fatalf("calls = %+v", calls)
	}
	rig.engine.Stop("A")
	rig.waitForEvent(t, "intercom_ended", "")
}

// The door waits alone, and a remote joining answers it.
func TestTheDoorWaitsAloneAndARemoteAnswers(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	if err := rig.engine.Connect([]string{"A"}, CallOptions{Wait: true}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_ringing", "")
	page := rig.engine.NewNamedRemote("app", nil)
	if err := rig.engine.ConnectRemote(page, "A", false, 0); err != nil {
		t.Fatal(err)
	}
	if started := rig.waitForEvent(t, "intercom_started", ""); started.ParticipantID != "app" {
		t.Fatalf("started event = %+v", started)
	}
	rig.waitForState(t, "A", node.StateIntercom)
	rig.engine.Stop("app")
	rig.waitForEvent(t, "intercom_ended", "")
}

// Nobody answers the door waiting alone: the call ends at its deadline,
// unanswered, the door untouched.
func TestTheDoorWaitingAloneEndsAtItsDeadline(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	_, statesOfA := rig.addPhone(t, 0)
	t0 := time.Now()
	if err := rig.engine.Connect([]string{"A"}, CallOptions{Wait: true, WaitTimeout: 200 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if took := time.Since(t0); ended.Reason != "unanswered" || took < 180*time.Millisecond || took > 2*time.Second {
		t.Fatalf("ended event = %+v after %v, want unanswered at the deadline", ended, took)
	}
	rig.never(t, "intercom_started", "")
	if got := statesOfA(); len(got) != 0 {
		t.Fatalf("the door was touched: %v", got)
	}
	if calls := rig.engine.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %+v", calls)
	}
}

// The door waiting alone leaves, or the call is stopped: it ends.
func TestTheDoorWaitingAloneLeavesOrIsStopped(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	if err := rig.engine.Connect([]string{"A"}, CallOptions{Wait: true}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_ringing", "")
	if !rig.engine.Leave("A") {
		t.Fatal("the door is not in its call")
	}
	if ended := rig.waitForEvent(t, "intercom_ended", ""); ended.Reason != "left" {
		t.Fatalf("ended event = %+v, want left", ended)
	}

	rig.events.mu.Lock()
	rig.events.events = nil
	rig.events.mu.Unlock()
	if err := rig.engine.Connect([]string{"A"}, CallOptions{Wait: true}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_ringing", "")
	rig.engine.Stop("A")
	if ended := rig.waitForEvent(t, "intercom_ended", ""); ended.Reason != "stopped" {
		t.Fatalf("ended event = %+v, want stopped", ended)
	}
	rig.waitForState(t, "A", node.StateIdle)
}

// A call that rings and waits longer than the ring goes on waiting when nobody
// answers the phone: a later join answers it.
func TestAWaitLongerThanTheRingOutlivesIt(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	rig.addPhone(t, 60*time.Millisecond)
	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{WaitTimeout: 10 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if left := rig.waitForEvent(t, "intercom_left", "P"); left.Reason != "unanswered" || !slices.Equal(left.NodeIDs, []string{"A"}) || left.WaitRemaining < 9 {
		t.Fatalf("left event = %+v", left)
	}
	time.Sleep(100 * time.Millisecond)
	rig.never(t, "intercom_ended", "")
	if calls := rig.engine.Calls(); len(calls) != 1 || !calls[0].Ringing || !slices.Equal(calls[0].NodeIDs, []string{"A"}) {
		t.Fatalf("calls = %+v, want the door still waiting", calls)
	}
	rig.waitForState(t, "P", node.StateIdle)

	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	if started := rig.waitForEvent(t, "intercom_started", ""); started.ParticipantID != "B" {
		t.Fatalf("started event = %+v", started)
	}
	rig.waitForState(t, "A", node.StateIntercom)
	rig.engine.Stop("A")
	rig.waitForEvent(t, "intercom_ended", "")
}

// Nobody joins after the ring: the call ends at its own deadline.
func TestAWaitLongerThanTheRingEndsAtItsDeadline(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	rig.addPhone(t, 60*time.Millisecond)
	t0 := time.Now()
	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{Wait: true, WaitTimeout: 300 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_left", "P")
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if took := time.Since(t0); ended.Reason != "unanswered" || took < 280*time.Millisecond {
		t.Fatalf("ended event = %+v after %v, want unanswered at the deadline", ended, took)
	}
	rig.never(t, "intercom_started", "")
}

// A wait shorter than the ring ends the call at the deadline, and the phone
// stops ringing.
func TestAWaitShorterThanTheRingEndsItAtTheDeadline(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	phone, statesOfA := rig.addPhone(t, 0)
	t0 := time.Now()
	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{WaitTimeout: 150 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "P", node.StateRinging)
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if took := time.Since(t0); ended.Reason != "unanswered" || took < 130*time.Millisecond || len(ended.RingingIDs) != 0 {
		t.Fatalf("ended event = %+v after %v, want unanswered at the deadline", ended, took)
	}
	rig.waitForState(t, "P", node.StateIdle)
	if phone.Ringing() {
		t.Fatal("the phone still rings")
	}
	rig.never(t, "intercom_started", "")
	if got := statesOfA(); len(got) != 0 {
		t.Fatalf("the door was touched: %v", got)
	}
}

// Somebody on the phone already answers a call that would wait, at once.
func TestAnAnsweredPhoneStartsAWaitingCallAtOnce(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	phone, _ := rig.addPhone(t, 0)
	phone.PickUp()
	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{Wait: true}); err != nil {
		t.Fatal(err)
	}
	started := rig.waitForEvent(t, "intercom_started", "")
	if started.ParticipantID != "P" || len(started.RingingIDs) != 0 {
		t.Fatalf("started event = %+v", started)
	}
	rig.never(t, "intercom_ringing", "")
	rig.waitForState(t, "A", node.StateIntercom)
	rig.waitForState(t, "P", node.StateIntercom)
	rig.engine.Stop("A")
	rig.waitForEvent(t, "intercom_ended", "")
}

// The ring-back tone plays to a door waiting alone, and stops when somebody
// answers.
func TestTheWaitToneForADoorWaitingAloneStopsOnAnswer(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	door := rig.addDoor(t)
	if err := rig.engine.Connect([]string{"door"}, CallOptions{Wait: true, WaitTone: true}); err != nil {
		t.Fatal(err)
	}
	until(t, "the door to ring back twice", func() bool { return door.count(rig.engine.waitTone) >= 2 })
	if err := rig.engine.Connect([]string{"door", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_started", "B")
	tones := door.count(rig.engine.waitTone)
	rig.waitForState(t, "door", node.StateIntercom)
	time.Sleep(150 * time.Millisecond)
	if got := door.count(rig.engine.waitTone); got != tones {
		t.Fatalf("the tone played %d more times in the live call", got-tones)
	}
	rig.engine.Stop("door")
	rig.waitForEvent(t, "intercom_ended", "")
}

// ... and at the deadline.
func TestTheWaitToneForADoorWaitingAloneStopsAtTheDeadline(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	door := rig.addDoor(t)
	if err := rig.engine.Connect([]string{"door"}, CallOptions{Wait: true, WaitTimeout: 200 * time.Millisecond, WaitTone: true}); err != nil {
		t.Fatal(err)
	}
	if ended := rig.waitForEvent(t, "intercom_ended", ""); ended.Reason != "unanswered" {
		t.Fatalf("ended event = %+v", ended)
	}
	tones := door.count(rig.engine.waitTone)
	if tones < 2 {
		t.Fatalf("the door rang back %d times while it waited", tones)
	}
	time.Sleep(150 * time.Millisecond)
	if got := door.count(rig.engine.waitTone); got != tones {
		t.Fatalf("the tone played %d more times after the deadline", got-tones)
	}
}

// Without wait_seconds, a call asked to wait waits default_wait_seconds.
func TestWaitTakesTheConfiguredDefault(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30, DefaultWaitSeconds: 0.25})
	t0 := time.Now()
	if err := rig.engine.Connect([]string{"A"}, CallOptions{Wait: true}); err != nil {
		t.Fatal(err)
	}
	if ringing := rig.waitForEvent(t, "intercom_ringing", ""); ringing.WaitRemaining <= 0 || ringing.WaitRemaining > 0.25 {
		t.Fatalf("ringing event = %+v, want 0.25s to wait", ringing)
	}
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if took := time.Since(t0); ended.Reason != "unanswered" || took < 230*time.Millisecond {
		t.Fatalf("ended event = %+v after %v", ended, took)
	}

	// Unset, it is 60 seconds.
	rig2 := newTestRig(t, config.IntercomConfig{})
	if err := rig2.engine.Connect([]string{"A"}, CallOptions{Wait: true}); err != nil {
		t.Fatal(err)
	}
	if ringing := rig2.waitForEvent(t, "intercom_ringing", ""); ringing.WaitRemaining < 59 || ringing.WaitRemaining > 60 {
		t.Fatalf("ringing event = %+v, want 60s to wait", ringing)
	}
	rig2.engine.Stop("A")
}

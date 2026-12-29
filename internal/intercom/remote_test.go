package intercom

import (
	"slices"
	"strings"
	"testing"
	"time"

	"gocalis/internal/config"
	"gocalis/internal/node"
)

// TestNamedRemotesGetDistinctIDs verifies a named remote is in the call under
// its name, and that a second one with that name, or a name a node has, gets a
// number.
func TestNamedRemotesGetDistinctIDs(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})

	maria := rig.engine.NewNamedRemote("maria", nil)
	if err := rig.engine.ConnectRemote(maria, "A", false, 0); err != nil {
		t.Fatal(err)
	}
	other := rig.engine.NewNamedRemote("maria", nil)
	if err := rig.engine.ConnectRemote(other, "A", false, 0); err != nil {
		t.Fatal(err)
	}
	node := rig.engine.NewNamedRemote("B", nil)
	if err := rig.engine.ConnectRemote(node, "A", false, 0); err != nil {
		t.Fatal(err)
	}
	if maria.ID != "maria" || other.ID == "maria" || !strings.HasPrefix(other.ID, "maria-") || node.ID == "B" || !strings.HasPrefix(node.ID, "B-") {
		t.Fatalf("ids = %q, %q, %q", maria.ID, other.ID, node.ID)
	}
	ev := rig.waitForEvent(t, "intercom_joined", node.ID)
	if !slices.Equal(ev.RemoteIDs, []string{"maria", other.ID, node.ID}) || ev.CallID == "" {
		t.Fatalf("joined = %+v", ev)
	}
}

// TestRemoteInvitesNodesIntoItsCall verifies an intercom request that names a
// remote in a call brings the nodes into that call, and that the calls and
// their ids are listed.
func TestRemoteInvitesNodesIntoItsCall(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	app := rig.engine.NewNamedRemote("app", nil)
	if err := rig.engine.ConnectRemote(app, "A", false, 0); err != nil {
		t.Fatal(err)
	}
	started := rig.waitForEvent(t, "intercom_started", "")

	if err := rig.engine.Connect([]string{"app", "B"}, CallOptions{}); err != nil {
		t.Fatalf("Connect with a remote anchor: %v", err)
	}
	joined := rig.waitForEvent(t, "intercom_joined", "B")
	if joined.CallID != started.CallID || !slices.Equal(joined.NodeIDs, []string{"A", "B"}) {
		t.Fatalf("joined = %+v, started in %s", joined, started.CallID)
	}
	rig.waitForState(t, "B", node.StateIntercom)

	calls := rig.engine.Calls()
	if len(calls) != 1 || calls[0].CallID != started.CallID || !slices.Equal(calls[0].NodeIDs, []string{"A", "B"}) || !slices.Equal(calls[0].RemoteIDs, []string{"app"}) || calls[0].RemainingSeconds <= 0 || calls[0].Ringing {
		t.Fatalf("calls = %+v", calls)
	}

	// An id that is neither a node nor a remote in a call is refused.
	if err := rig.engine.Connect([]string{"ghost", "C"}, CallOptions{}); err == nil {
		t.Fatal("Connect with an unknown remote succeeded")
	}
	// Participants that already are together have nobody to bring in.
	if err := rig.engine.Connect([]string{"app", "A"}, CallOptions{}); err == nil {
		t.Fatal("Connect of participants already together succeeded")
	}

	rig.engine.Stop("app")
	rig.waitForEvent(t, "intercom_ended", "")
	if calls := rig.engine.Calls(); len(calls) != 0 {
		t.Fatalf("calls after the end = %+v", calls)
	}
}

// TestExtendPushesTheDeadlineBack verifies Extend makes a call outlive its
// original deadline and is announced.
func TestExtendPushesTheDeadlineBack(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	app := rig.engine.NewNamedRemote("app", nil)
	if err := rig.engine.ConnectRemote(app, "A", false, 300*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_started", "")
	if !rig.engine.Extend("app", 2*time.Second) {
		t.Fatal("Extend returned false for a participant")
	}
	if ev := rig.waitForEvent(t, "intercom_extended", "app"); ev.RemainingSeconds < 1.5 {
		t.Fatalf("extended = %+v", ev)
	}
	time.Sleep(500 * time.Millisecond)
	if _, ended := rig.events.find("intercom_ended", ""); ended {
		t.Fatal("the call ended by its original deadline")
	}
	// Asking for less than what is left changes nothing and says nothing.
	rig.events.mu.Lock()
	before := len(rig.events.events)
	rig.events.mu.Unlock()
	if !rig.engine.Extend("app", time.Millisecond) {
		t.Fatal("Extend returned false for a participant")
	}
	time.Sleep(50 * time.Millisecond)
	rig.events.mu.Lock()
	after := len(rig.events.events)
	rig.events.mu.Unlock()
	if after != before {
		t.Fatal("an extend that moved nothing was announced")
	}
	if !rig.engine.ExtendAndTell("app", time.Millisecond) {
		t.Fatal("ExtendAndTell returned false for a participant")
	}
	deadline := time.Now().Add(2 * time.Second)
	for told := before; told != before+1; {
		if time.Now().After(deadline) {
			t.Fatalf("%d events after ExtendAndTell, want one more than %d", told, before)
		}
		time.Sleep(5 * time.Millisecond)
		rig.events.mu.Lock()
		told = len(rig.events.events)
		rig.events.mu.Unlock()
	}
	if rig.engine.Extend("nobody", time.Second) || rig.engine.ExtendAndTell("nobody", time.Second) {
		t.Fatal("Extend returned true for no participant")
	}
	rig.engine.Stop("app")
}

// TestLeaveRemoteIsForThatRemote verifies LeaveRemote of a remote that is
// gone does not take out a newer remote that got the same id.
func TestLeaveRemoteIsForThatRemote(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	first := rig.engine.NewNamedRemote("app", nil)
	if err := rig.engine.ConnectRemote(first, "A", false, 0); err != nil {
		t.Fatal(err)
	}
	keep := rig.engine.NewRemote(nil)
	if err := rig.engine.ConnectRemote(keep, "A", false, 0); err != nil {
		t.Fatal(err)
	}
	if !rig.engine.LeaveRemote(first) {
		t.Fatal("LeaveRemote returned false for a participant")
	}
	<-first.Left()
	second := rig.engine.NewNamedRemote("app", nil)
	if err := rig.engine.ConnectRemote(second, "A", false, 0); err != nil {
		t.Fatal(err)
	}
	if second.ID != "app" {
		t.Fatalf("the name was not free again: %q", second.ID)
	}
	if rig.engine.LeaveRemote(first) {
		t.Fatal("LeaveRemote of a remote that left took out another")
	}
	calls := rig.engine.Calls()
	if len(calls) != 1 || !slices.Contains(calls[0].RemoteIDs, "app") {
		t.Fatalf("calls = %+v", calls)
	}
	rig.engine.Stop("app")
}

package intercom

import (
	"testing"
	"time"

	"gocalis/internal/config"
	"gocalis/internal/node"
)

// say has the node's microphone hear pcm (16 kHz).
func (rig *testRig) say(id string, pcm []int16) {
	samples := make([]float32, len(pcm))
	for i, v := range pcm {
		samples[i] = float32(v) / 32768
	}
	rig.brain.ForwardRawAudio(id, samples)
}

// loudest is the peak of what was played. Played only holds playbacks that
// ended, so the call has to be over first.
func loudest(pcm []int16) int16 {
	var peak int16
	for _, v := range pcm {
		peak = max(peak, v)
	}
	return peak
}

func (rig *testRig) talk(levels map[string]int16) {
	for range 20 {
		for id, level := range levels {
			rig.say(id, tone(level, 320))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Two cameras in earshot of each other must not feed each other, or they howl.
func TestUnattendedNodesDoNotHearEachOther(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{Unattended: []string{"A", "B"}})
	if err := rig.engine.Connect([]string{"A", "B", "C"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_started", "")
	for _, id := range []string{"A", "B", "C"} {
		rig.waitForState(t, id, node.StateIntercom)
	}
	rig.talk(map[string]int16{"A": 9000, "B": 7000, "C": 2000})
	rig.engine.Stop("A")
	rig.waitForEvent(t, "intercom_ended", "")
	for _, id := range []string{"A", "B"} {
		if peak := loudest(rig.played(id)); peak < 1900 || peak > 2100 {
			t.Errorf("%s played a peak of %d, want C's 2000 alone", id, peak)
		}
	}
	if peak := loudest(rig.played("C")); peak < 15000 {
		t.Errorf("C heard a peak of %d, want both devices", peak)
	}
}

// When the last person leaves, the call does not go on among devices.
func TestCallEndsWhenOnlyUnattendedNodesAreLeft(t *testing.T) {
	for name, remote := range map[string]bool{"node": false, "app": true} {
		t.Run(name, func(t *testing.T) {
			rig := newTestRig(t, config.IntercomConfig{Unattended: []string{"A", "B"}, DefaultTimeoutSeconds: 30})
			who := "C"
			if remote {
				app := rig.engine.NewNamedRemote("app", nil)
				if err := rig.engine.ConnectRemote(app, "A", false, 0); err != nil {
					t.Fatal(err)
				}
				who = "app"
				rig.waitForEvent(t, "intercom_started", "")
				if err := rig.engine.Connect([]string{"app", "B"}, CallOptions{}); err != nil {
					t.Fatal(err)
				}
			} else if err := rig.engine.Connect([]string{"A", "B", "C"}, CallOptions{}); err != nil {
				t.Fatal(err)
			}
			rig.waitForState(t, "A", node.StateIntercom)
			rig.waitForState(t, "B", node.StateIntercom)
			rig.engine.Leave(who)
			if ev := rig.waitForEvent(t, "intercom_ended", ""); ev.Reason != "left" {
				t.Errorf("ended by %q", ev.Reason)
			}
			rig.waitForState(t, "A", node.StateIdle)
			rig.waitForState(t, "B", node.StateIdle)
		})
	}
}

// Somebody else still there: it goes on.
func TestCallWithUnattendedNodesGoesOnWithAnybodyLeft(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{Unattended: []string{"A"}, DefaultTimeoutSeconds: 30})
	if err := rig.engine.Connect([]string{"A", "B", "C"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "A", node.StateIntercom)
	rig.waitForState(t, "B", node.StateIntercom)
	rig.waitForState(t, "C", node.StateIntercom)
	rig.engine.Leave("C")
	time.Sleep(300 * time.Millisecond)
	rig.never(t, "intercom_ended", "")
}

// Somebody walking from one camera to the other, say: a call of the devices'
// own is like any other, also after ringing somebody who did not answer.
func TestUnattendedNodesCanCallEachOther(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{Unattended: []string{"A", "B"}, DefaultTimeoutSeconds: 30})
	rig.addPhone(t, 100*time.Millisecond)
	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_started", "")
	rig.waitForState(t, "A", node.StateIntercom)
	rig.waitForState(t, "B", node.StateIntercom)
	if err := rig.engine.Connect([]string{"A", "P"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForEvent(t, "intercom_left", "P")
	time.Sleep(300 * time.Millisecond)
	rig.never(t, "intercom_ended", "")
	rig.talk(map[string]int16{"A": 5000, "B": 3000})
	rig.engine.Stop("A")
	rig.waitForEvent(t, "intercom_ended", "")
	if a, b := loudest(rig.played("A")), loudest(rig.played("B")); a < 3000 || b < 5000 {
		t.Errorf("peaks %d and %d: they did not hear each other", a, b)
	}
}

// The person leaving while the nodes are still being taken over counts too.
func TestCallEndsWhenThePersonLeavesBeforeItIsLive(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{Unattended: []string{"A", "B"}, DefaultTimeoutSeconds: 30})
	app := rig.engine.NewRemote(nil)
	rig.engine.mu.Lock()
	c := rig.engine.newCall(0)
	c.addNode("A")
	c.addNode("B")
	c.addRemote(app)
	c.open()
	c.remove(app.ID, "", "")
	ending := c.ending
	rig.engine.mu.Unlock()
	if !ending {
		t.Error("the devices were left in a call of their own")
	}
	c.run()
	rig.waitForEvent(t, "intercom_ended", "")
}

// Somebody at the camera in the yard answers the door from there, and the group
// joins: the yard and the door go on hearing each other, also without the group.
func TestSomebodyAtAnUnattendedNode(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{Unattended: []string{"A", "B"}, DefaultTimeoutSeconds: 30})
	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{Attended: []string{"A"}}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "A", node.StateIntercom)
	rig.waitForState(t, "B", node.StateIntercom)
	if err := rig.engine.Connect([]string{"A", "C"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "C", node.StateIntercom)
	rig.engine.Leave("C")
	time.Sleep(300 * time.Millisecond)
	rig.never(t, "intercom_ended", "")
	rig.talk(map[string]int16{"A": 5000, "B": 3000})
	rig.engine.Leave("A")
	rig.waitForEvent(t, "intercom_ended", "")
	if a, b := loudest(rig.played("A")), loudest(rig.played("B")); a < 3000 || b < 5000 {
		t.Errorf("peaks %d and %d: they did not hear each other", a, b)
	}
	if err := rig.engine.Connect([]string{"A", "B"}, CallOptions{Attended: []string{"C"}}); err == nil {
		t.Error("attended took a node that is not in the list")
	}
}

// Somebody was at the camera in the yard, and left with it. When it comes back
// into the same call with nobody at it, it is kept apart from the door again.
func TestAnUnattendedNodeBackInTheCall(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{Unattended: []string{"A", "B"}, DefaultTimeoutSeconds: 30})
	if err := rig.engine.Connect([]string{"A", "B", "C"}, CallOptions{Attended: []string{"A"}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"A", "B", "C"} {
		rig.waitForState(t, id, node.StateIntercom)
	}
	rig.engine.Leave("A")
	rig.waitForState(t, "A", node.StateIdle)
	if err := rig.engine.Connect([]string{"C", "A"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "A", node.StateIntercom)
	rig.talk(map[string]int16{"A": 9000, "C": 2000})
	rig.engine.Stop("B")
	rig.waitForEvent(t, "intercom_ended", "")
	if peak := loudest(rig.played("B")); peak > 8000 {
		t.Errorf("the door played a peak of %d: it hears the yard", peak)
	}
}

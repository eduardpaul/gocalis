package intercom

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/node"
)

// demandStub is a node connected on demand (an rtc_stream node with autowake:
// false): it counts the holds on its connection.
type demandStub struct {
	audionode.Stub
	mu    sync.Mutex
	holds int
	err   error
}

func (d *demandStub) EnsureReady(context.Context) (func(), error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	d.holds++
	var once sync.Once
	return func() { once.Do(func() { d.mu.Lock(); d.holds--; d.mu.Unlock() }) }, nil
}

func (d *demandStub) held() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.holds
}

func addDemandNode(t *testing.T, rig *testRig, id string, d *demandStub) *node.PhysicalNode {
	t.Helper()
	p := node.NewPhysicalNode(id, "rtc_stream")
	t.Cleanup(p.Close)
	rig.nodes[id] = p
	rig.brain.RegisterNode(id, &brain.NodeHandle{Node: p, Audio: d, Config: config.NodeConfig{NodeID: id, Type: "rtc_stream"}})
	return p
}

// An intercom call keeps an on-demand node connected for its whole duration,
// and lets it go (its idle timeout starts) when the call ends.
func TestIntercomHoldsAnOnDemandNodeForTheWholeCall(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	door := &demandStub{}
	addDemandNode(t, rig, "door", door)

	if err := rig.engine.Connect([]string{"A", "door"}, CallOptions{Duration: 600 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	rig.waitForState(t, "door", node.StateIntercom)
	for i := 0; i < 4; i++ {
		if door.held() != 1 {
			t.Fatalf("door held %d times during the call, want 1", door.held())
		}
		time.Sleep(100 * time.Millisecond)
	}
	rig.waitForEvent(t, "intercom_ended", "")
	deadline := time.Now().Add(5 * time.Second)
	for door.held() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the call did not let the door go")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A door that cannot be connected leaves the call with the reason.
func TestIntercomReportsAnOnDemandNodeThatCannotConnect(t *testing.T) {
	rig := newTestRig(t, config.IntercomConfig{DefaultTimeoutSeconds: 30})
	door := &demandStub{err: errors.New("connect on demand: no audio within 20s")}
	addDemandNode(t, rig, "door", door)

	if err := rig.engine.Connect([]string{"A", "door"}, CallOptions{}); err != nil {
		t.Fatal(err)
	}
	ended := rig.waitForEvent(t, "intercom_ended", "")
	if ended.Status != "error" || !strings.Contains(ended.Message, "no audio within") {
		t.Fatalf("unexpected ended event: %+v", ended)
	}
}

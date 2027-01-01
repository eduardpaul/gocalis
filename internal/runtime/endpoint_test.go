package runtime

import (
	"slices"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/node"
	"gocalis/internal/protocol"
	"gocalis/internal/session"
)

// countingGate calls everything speech and counts what it is asked.
type countingGate struct {
	mu             sync.Mutex
	chunks, resets int
	closed         bool
}

func (g *countingGate) Speech([]float32) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.chunks++
	return true
}
func (g *countingGate) Reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.resets++
}
func (g *countingGate) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
}
func (g *countingGate) counts() (chunks, resets int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.chunks, g.resets
}

type busLog struct {
	mu     sync.Mutex
	events []protocol.Response
}

func (b *busLog) Publish(r protocol.Response) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, r)
}
func (b *busLog) names(nodeID string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var names []string
	for _, e := range b.events {
		if e.NodeID == nodeID && e.Event != "state_changed" {
			names = append(names, e.Event)
		}
	}
	return names
}

// plainStub is a transport that says nothing about echo: it hears itself.
type plainStub struct{ *audionode.Stub }

// endpointRig is a node on somebody else's transport with no settings of its
// own, run by the same runtime as a configured node.
func endpointRig(t *testing.T, transport audionode.AudioNode) (b *brain.Brain, gate *countingGate, events *busLog, remove func()) {
	t.Helper()
	b = brain.New(nil)
	gate, events = &countingGate{}, &busLog{}
	endpoints := NewEndpointsWithGate(events, b, func() (SpeechGate, error) { return gate, nil })
	// The plugin's node block: the guard after a prompt or a call, as a
	// configured node sets it.
	plugin := config.PluginConfig{ID: "line", Type: "example"}
	plugin.Node.KWS.AutoAskCaptureDelaySeconds = 1.5
	remove, err := endpoints.Add(plugin.NodeConfig(), transport)
	if err != nil {
		t.Fatal(err)
	}
	if b.GetNodeHandle("line") == nil {
		t.Fatal("Add returned before the node was in the brain")
	}
	return b, gate, events, remove
}

func captured(s *session.Session) int { return len(s.Snapshot()) }

// A node a plugin brings is in the brain while it is added, says when it is
// up and when it is gone, and leaves its transport to its owner.
func TestEndpointLifecycle(t *testing.T) {
	stub := &audionode.Stub{}
	b, gate, events, remove := endpointRig(t, stub)
	if _, err := NewEndpointsWithGate(events, b, nil).Add(config.NodeConfig{NodeID: "line", Type: "example"}, stub); err == nil {
		t.Fatal("a second node with the same id was added")
	}
	if status, ok := b.NodeStatus("line"); !ok || !status.Ready || status.Settings.Wake != nil {
		t.Fatalf("status %+v", status)
	}
	remove()
	if b.GetNodeHandle("line") != nil {
		t.Fatal("the node is still in the brain")
	}
	if stub.Closed || stub.Connected {
		t.Fatal("the runtime connected or closed a transport it does not own")
	}
	if !gate.closed {
		t.Fatal("the gate was not released")
	}
	if got := events.names("line"); !slices.Equal(got, []string{"node_ready", "node_gone"}) {
		t.Fatalf("events %v", got)
	}
	for _, e := range events.events {
		if e.Event == "node_ready" && e.StateKey != "node/line" {
			t.Fatalf("node_ready names the state %q", e.StateKey)
		}
	}
}

// Without a wake word nothing listens between turns: the gate runs only while
// a turn is registered on the node, and starts afresh for each.
func TestGateRunsOnlyWhileATurnListens(t *testing.T) {
	stub := &audionode.Stub{}
	b, gate, _, remove := endpointRig(t, stub)
	defer remove()
	chunk := make([]float32, 320)

	stub.Emit(chunk)
	stub.Emit(chunk)
	if chunks, _ := gate.counts(); chunks != 0 {
		t.Fatalf("the gate ran on %d chunks nobody listened to", chunks)
	}
	turn := session.New("t1", "line")
	turn.StartCapture()
	b.Sessions().Add(turn)
	stub.Emit(chunk)
	if chunks, resets := gate.counts(); chunks != 1 || resets != 1 || captured(turn) != len(chunk) {
		t.Fatalf("with a turn: %d chunks, %d resets, %d samples captured", chunks, resets, captured(turn))
	}
	b.Sessions().Remove(turn)
	stub.Emit(chunk)
	if chunks, _ := gate.counts(); chunks != 1 {
		t.Fatalf("the gate went on after the turn: %d chunks", chunks)
	}
}

// What a transport declares decides how its node is heard, not who brought
// it: a node that hears itself is not listened to while it speaks, nor right
// after an intercom call; one that declares itself echo free is.
func TestEchoFreeIsDeclaredByTheTransport(t *testing.T) {
	for _, c := range []struct {
		name      string
		transport func(*audionode.Stub) audionode.AudioNode
		heard     bool
	}{
		{"hears itself", func(s *audionode.Stub) audionode.AudioNode { return plainStub{s} }, false},
		{"echo free", func(s *audionode.Stub) audionode.AudioNode { return echoFreeStub{s} }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := &audionode.Stub{}
			b, _, _, remove := endpointRig(t, c.transport(stub))
			defer remove()
			pNode := b.GetNodeHandle("line").Node
			chunk := make([]float32, 320)
			turn := session.New("t1", "line")
			turn.StartCapture()
			b.Sessions().Add(turn)
			defer b.Sessions().Remove(turn)

			setState(t, pNode, node.StateSpeaking)
			stub.Emit(chunk)
			if got := captured(turn) > 0; got != c.heard {
				t.Fatalf("while speaking: heard=%v, want %v", got, c.heard)
			}

			// Right after an intercom call.
			setState(t, pNode, node.StateIntercom)
			stub.Emit(chunk)
			before := captured(turn)
			setState(t, pNode, node.StateIdle)
			stub.Emit(chunk)
			if got := captured(turn) > before; got != c.heard {
				t.Fatalf("right after a call: heard=%v, want %v", got, c.heard)
			}
		})
	}
}

// A node's own configuration declares it too, for either kind of node.
func TestEchoCancellationOfTheConfiguration(t *testing.T) {
	for _, set := range []func(*config.NodeConfig){
		func(c *config.NodeConfig) { c.Audio.EchoCancellation = true },
		func(c *config.NodeConfig) { c.RTCStream.EchoCancellation = true },
	} {
		cfg := config.NodeConfig{NodeID: "line", Type: "example"}
		set(&cfg)
		stub, b := &audionode.Stub{}, brain.New(nil)
		remove, err := NewEndpointsWithGate(&busLog{}, b, func() (SpeechGate, error) { return &countingGate{}, nil }).Add(cfg, plainStub{stub})
		if err != nil {
			t.Fatal(err)
		}
		turn := session.New("t1", "line")
		turn.StartCapture()
		b.Sessions().Add(turn)
		setState(t, b.GetNodeHandle("line").Node, node.StateSpeaking)
		stub.Emit(make([]float32, 320))
		if captured(turn) == 0 {
			t.Errorf("%+v %+v: not heard while speaking", cfg.Audio, cfg.RTCStream)
		}
		b.Sessions().Remove(turn)
		remove()
	}
}

type echoFreeStub struct{ *audionode.Stub }

func (echoFreeStub) EchoFree() bool { return true }

func setState(t *testing.T, n *node.PhysicalNode, s node.NodeState) {
	t.Helper()
	n.SetState(s)
	deadline := time.Now().Add(time.Second)
	for n.GetState() != s {
		if time.Now().After(deadline) {
			t.Fatalf("node did not reach %s", s)
		}
		time.Sleep(time.Millisecond)
	}
}

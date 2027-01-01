package mqtt

import (
	"slices"
	"testing"

	"gocalis/internal/brain"
	"gocalis/internal/protocol"
)

// The client republishes the states that events name (Response.StateKey),
// each once however often it was named, and knows nothing of event names.
func TestStatesToPublishComeFromTheEvents(t *testing.T) {
	c := &Client{dirty: map[string]bool{}, stateDirty: make(chan struct{}, 1)}
	for _, ev := range []protocol.Response{
		protocol.NodeEvent("node_ready", "living_room", brain.NodeSettings{}),
		protocol.NodeEvent("settings_changed", "living_room", brain.NodeSettings{}),
		{Event: "intercom_started", StateKey: "intercom"},
		{Event: "wake", NodeID: "living_room"}, // changes no retained state
	} {
		if ev.StateKey != "" {
			c.markState(ev.StateKey)
		}
	}
	if got := c.takeDirty(); !slices.Equal(got, []string{"intercom", "node/living_room"}) {
		t.Fatalf("states to publish: %v", got)
	}
	if got := c.takeDirty(); len(got) != 0 {
		t.Fatalf("published twice: %v", got)
	}
	select {
	case <-c.stateDirty:
	default:
		t.Fatal("the state loop was not woken")
	}
}

func TestStatePayload(t *testing.T) {
	on := true
	status := brain.NodeStatus{NodeID: "living_room", Settings: brain.NodeSettings{Wake: &on}, NodeActivity: brain.NodeActivity{Ready: true}}
	if got := string(statePayload(status)); got != `{"node_id":"living_room","settings":{"wake":true},"ready":true}` {
		t.Fatalf("node state: %s", got)
	}
	// No value: an empty retained message, which takes the retained one away.
	if got := statePayload(nil); len(got) != 0 {
		t.Fatalf("offline node state: %q", got)
	}
}

func TestTopics(t *testing.T) {
	c := &Client{cfg: Config{TopicPrefix: "gocalis"}}
	if got := c.stateTopic(protocol.NodeStateKey("front_door")); got != "gocalis/state/node/front_door" {
		t.Fatalf("node state topic %q", got)
	}
	if got := actionFromTopic(c.cmdTopic("set"), "gocalis"); got != "set" {
		t.Fatalf("action from topic %q", got)
	}
}

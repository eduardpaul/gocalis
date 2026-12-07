package brain

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocalis/internal/audionode"
	"gocalis/internal/config"
	"gocalis/internal/node"
)

func registerWake(b *Brain, id string, hasWake bool) *NodeHandle {
	cfg := config.NodeConfig{NodeID: id}
	cfg.KWS.Enabled = hasWake
	h := &NodeHandle{Node: node.NewPhysicalNode(id, "local"), Audio: &audionode.Stub{}, Config: cfg}
	b.RegisterNode(id, h)
	return h
}

// What "set" changed is kept in the state file and is what the nodes start
// with after a restart; back at the configuration's, nothing is kept.
func TestSettingsSurviveARestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state", "gocalis.json")
	off, on := false, true

	first := New(nil)
	first.Declare("living_room", true)
	first.Declare("front_door", false)
	if err := first.LoadSettings(file); err != nil {
		t.Fatalf("a state file that is not there yet: %v", err)
	}
	room := registerWake(first, "living_room", true)
	changed, err := first.Set("living_room", NodeSettings{Wake: &off})
	if err != nil || len(changed) != 1 || !changed[0].Ready || *changed[0].Settings.Wake || room.WakeOn() {
		t.Fatalf("set: %+v, %v", changed, err)
	}
	data, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(data), `"living_room"`) {
		t.Fatalf("state file: %q, %v", data, err)
	}

	second := New(nil)
	second.Declare("living_room", true)
	second.Declare("front_door", false)
	if err := second.LoadSettings(file); err != nil {
		t.Fatal(err)
	}
	if status, ok := second.NodeStatus("living_room"); !ok || status.Ready || *status.Settings.Wake {
		t.Fatalf("after the restart, before the node is up: %+v", status)
	}
	if room := registerWake(second, "living_room", true); room.WakeOn() {
		t.Fatal("the node did not start with what the file kept")
	}

	// Back on: the configuration's, so the file keeps nothing for the node.
	if _, err := second.Set("living_room", NodeSettings{Wake: &on}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(file); strings.Contains(string(data), "living_room") {
		t.Fatalf("state file still holds the node: %s", data)
	}
}

func TestLoadSettingsDropsWhatNoNodeHas(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(file, []byte(`{"nodes":{"gone":{"wake":false},"front_door":{"wake":false},"living_room":{"wake":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b := New(nil)
	b.Declare("living_room", true)
	b.Declare("front_door", false) // no wake word
	if err := b.LoadSettings(file); err != nil {
		t.Fatal(err)
	}
	if status, _ := b.NodeStatus("living_room"); *status.Settings.Wake {
		t.Fatal("the kept setting was not taken")
	}
	if status, ok := b.NodeStatus("front_door"); !ok || status.Settings.Wake != nil {
		t.Fatalf("a node without a wake word got one: %+v", status)
	}
	if _, ok := b.NodeStatus("gone"); ok {
		t.Fatal("a node that is not configured any more came back from the file")
	}

	if err := os.WriteFile(file, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New(nil).LoadSettings(file); err == nil {
		t.Fatal("a broken state file was accepted")
	}
}

func TestSetRefusals(t *testing.T) {
	b := New(nil)
	registerWake(b, "front_door", false)
	off := false
	if _, err := b.Set("front_door", NodeSettings{Wake: &off}); err == nil {
		t.Error("wake set on a node without a wake word")
	}
	if _, err := b.Set("garage", NodeSettings{Wake: &off}); err == nil {
		t.Error("wake set on an unknown node")
	}
	if _, err := b.Set("all", NodeSettings{Wake: &off}); err == nil {
		t.Error("all with no node that has a wake word")
	}
	if _, err := b.Set("front_door", NodeSettings{}); err == nil {
		t.Error("an empty change accepted")
	}
}

package runtime

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"gocalis/internal/ask"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/intercom"
	"gocalis/internal/node"
	"gocalis/internal/protocol"
)

// A plugin's node with a wake word (the kws of the plugin's node block) is run
// like a configured node on the plugin's transport: "Hey Ambrosio, ..." said into it is a wake
// for the plugin's id, and taking the node out stops it.
func TestPluginNodeHearsItsWakeWord(t *testing.T) {
	models, corpus, clips := loadCorpus(t)
	var wakes []corpusClip
	for _, c := range clips {
		if c.Kind == "wake_cmd" && strings.Contains(c.Text, "Ambrosio") {
			wakes = append(wakes, c)
		}
	}
	if len(wakes) == 0 {
		t.Skip("the corpus has no \"Hey Ambrosio, ...\" clips")
	}
	keywords, err := os.ReadFile("../../keywords.txt")
	if err != nil {
		t.Fatal(err)
	}
	kws, global, asr := wakeModels(t, models, config.KWSConfig{OneBreath: true, WakeInCall: true,
		Verify: config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"AMBROSIO": {"hey ambrosio", "ambrosio"}}}}, string(keywords))
	plugin := config.PluginConfig{ID: "tg", Type: "telegram_call", Node: config.NodeSettings{KWS: kws}}

	events := &eventLog{ch: make(chan protocol.Response, 8)}
	b := brain.New(&recordingTTS{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpoints := NewEndpoints(ctx, global, events, b, ask.NewEngine(b, asr, nil, config.SpeakerIDConfig{}), 1)
	stub := &audionode.Stub{}
	remove, err := endpoints.Add(plugin.NodeConfig(), echoFreeStub{stub})
	if err != nil {
		t.Fatal(err)
	}
	if b.GetNodeHandle("tg") == nil {
		t.Fatal("Add returned before the node was in the brain")
	}
	h := &wakeHarness{t: t, stub: stub, events: events}

	heard := false
	for _, c := range wakes[:min(len(wakes), 4)] {
		h.play(readClip(t, corpus, c))
		ev, ok := h.awaitWake(12 * time.Second)
		if !ok {
			t.Logf("voice %d: the spotter did not fire; trying the next clip", c.Voice)
			continue
		}
		if ev.Event != "wake" || ev.NodeID != "tg" || ev.Status != "success" {
			t.Fatalf("voice %d: event %+v", c.Voice, ev)
		}
		heard = true
		break
	}
	if !heard {
		t.Fatal("the plugin's node heard none of the wake words")
	}

	// A clip played after one the spotter was slow on may have woken it too:
	// that turn ends before the call.
	for {
		if _, ok := h.awaitWake(30 * time.Second); !ok {
			break
		}
	}

	// In an intercom call with a room (kws.wake_in_call), the wake word still
	// starts a turn, and a command said in one breath with it is heard.
	roomNode := node.NewPhysicalNode("room", "local")
	defer roomNode.Close()
	b.RegisterNode("room", &brain.NodeHandle{Node: roomNode, Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "room", Type: "local"}})
	engine := intercom.NewEngine(b, config.IntercomConfig{DefaultTimeoutSeconds: 120}, func(intercom.Event) {}, nil)
	defer engine.Shutdown()
	// As live: the assistant's reply is said to the node, and the call starts
	// the moment it ends.
	if err := b.Speak(context.Background(), "tg", "Añado el salón.", 0, brain.CallReject); err != nil {
		t.Fatal(err)
	}
	if err := engine.Connect([]string{"tg", "room"}, intercom.CallOptions{}); err != nil {
		t.Fatal(err)
	}
	for b.GetNodeHandle("tg").Node.GetState() != node.StateIntercom {
		h.play(make([]float32, 320))
	}
	heard = false
	for _, c := range wakes[:min(len(wakes), 4)] {
		h.play(readClip(t, corpus, c))
		ev, ok := h.awaitWake(12 * time.Second)
		if !ok {
			t.Logf("in the call, voice %d: the spotter did not fire; trying the next clip", c.Voice)
			continue
		}
		// The command said in the same breath as the wake word comes with it.
		if ev.Event != "wake" || ev.NodeID != "tg" || !ev.InCall || ev.Status != "success" || len(strings.Fields(ev.Text)) < 2 {
			t.Fatalf("in the call, voice %d: event %+v", c.Voice, ev)
		}
		heard = true
		break
	}
	if !heard {
		t.Fatal("in an intercom call the plugin's node heard none of the wake words")
	}
	engine.Shutdown()

	remove()
	if b.GetNodeHandle("tg") != nil {
		t.Fatal("the node is still in the brain once taken out")
	}
	stub.Emit(make([]float32, 320)) // nobody listens any more
}

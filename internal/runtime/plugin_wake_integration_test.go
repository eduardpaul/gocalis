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
	"gocalis/internal/protocol"
)

// A plugin's node with a wake word (the plugin's kws) is run like a configured
// node on the plugin's transport: "Hey Ambrosio, ..." said into it is a wake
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
	kws, global, asr := wakeModels(t, models, config.KWSConfig{OneBreath: true}, string(keywords))
	global.Plugins = []config.PluginConfig{{ID: "tg", Type: "telegram_call", KWS: kws}}

	events := &eventLog{ch: make(chan protocol.Response, 8)}
	b := brain.New(&recordingTTS{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpoints := NewEndpoints(ctx, global, events, b, ask.NewEngine(b, asr, nil, config.SpeakerIDConfig{}), 1)
	stub := &audionode.Stub{}
	remove, err := endpoints.Add("tg", "telegram_call", stub)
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

	remove()
	if b.GetNodeHandle("tg") != nil {
		t.Fatal("the node is still in the brain once taken out")
	}
	stub.Emit(make([]float32, 320)) // nobody listens any more
}

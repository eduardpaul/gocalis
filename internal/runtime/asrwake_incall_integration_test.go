package runtime

import (
	"context"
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
	"gocalis/internal/webrtc"
)

// A node whose spotter does not hear its wake word (a narrowband camera) has
// the recognizer listen for it (kws.asr_fallback), and with kws.wake_in_call
// also while the node is in an intercom call: "Hey Ambrosio, ..." said into the
// call is a wake with its command, heard by the recognizer, in the call.
func TestRecognizerHearsTheWakeWordInACall(t *testing.T) {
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
	wakes = wakes[:min(len(wakes), 4)]
	// The spotter listens for another word: only the recognizer can hear
	// "Ambrosio".
	kws, global, asr := wakeModels(t, models, config.KWSConfig{WakeInCall: true,
		Verify:      config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"AMBROSIO": {"hey ambrosio", "ambrosio"}}},
		ASRFallback: config.ASRFallbackConfig{Enabled: true}}, "▁HE Y ▁A L F RE D @HEY_ALFRED\n")

	h := &wakeHarness{t: t, stub: &audionode.Stub{}, events: &eventLog{ch: make(chan protocol.Response, 8)}, tts: &recordingTTS{}, done: make(chan struct{})}
	b := brain.New(h.tts)
	nodeCfg := config.NodeConfig{NodeID: "camera", Type: "rtc_stream"}
	nodeCfg.KWS = kws
	nodeCfg.RTCStream.ApiURL = "http://127.0.0.1:1984"
	nodeCfg.RTCStream.StreamName = "camera"
	rt := New(nodeCfg, global, h.events, b, ask.NewEngine(b, asr, nil, config.SpeakerIDConfig{}), 1)
	rt.newAudioNode = func(webrtc.Config) (audionode.AudioNode, error) { return h.stub, nil }
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(h.done)
		rt.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-h.done
	})
	for deadline := time.Now().Add(30 * time.Second); b.GetNodeHandle("camera") == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("node did not start")
		}
		h.stub.Emit(make([]float32, 320))
	}

	// hear plays the clips until one is a wake, and checks it came from the
	// recognizer with the command said in the same utterance.
	hear := func(where string, inCall bool) {
		t.Helper()
		for _, c := range wakes {
			h.play(readClip(t, corpus, c))
			for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
				ev, ok := h.awaitWake(time.Until(deadline))
				if !ok {
					break
				}
				if ev.Event != "wake" {
					continue // node_ready and the like
				}
				if ev.NodeID != "camera" || ev.Detector != detectorRecognizer || ev.InCall != inCall || ev.Status != "success" || len(strings.Fields(ev.Text)) < 2 {
					t.Fatalf("%s, voice %d: event %+v", where, c.Voice, ev)
				}
				if !sameWords(ev.Text, c.Command) {
					t.Logf("%s, voice %d: heard %q for %q", where, c.Voice, ev.Text, c.Command)
				}
				return
			}
			t.Logf("%s, voice %d: the recognizer did not hear the wake word; trying the next clip", where, c.Voice)
		}
		t.Fatalf("%s the node heard none of the wake words", where)
	}
	hear("idle", false)

	// In an intercom call with a room.
	roomNode := node.NewPhysicalNode("room", "local")
	defer roomNode.Close()
	b.RegisterNode("room", &brain.NodeHandle{Node: roomNode, Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "room", Type: "local"}})
	engine := intercom.NewEngine(b, config.IntercomConfig{DefaultTimeoutSeconds: 120}, func(intercom.Event) {}, nil)
	defer engine.Shutdown()
	if err := engine.Connect([]string{"camera", "room"}, intercom.CallOptions{}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); b.GetNodeHandle("camera").Node.GetState() != node.StateIntercom; {
		if time.Now().After(deadline) {
			t.Fatal("the node did not go into the call")
		}
		h.play(make([]float32, 320))
	}
	hear("in the call", true)
	if state := b.GetNodeHandle("camera").Node.GetState(); state != node.StateIntercom {
		t.Fatalf("after the wake the node is %s, not in its call", state)
	}
}

package runtime

import (
	"os"
	"strings"
	"testing"
	"time"

	"gocalis/internal/config"
)

// A whole node on the LiveKit engine: a command in the same breath as the wake
// word is handed on without a reply, once, and the wake word alone gets the
// reply. As for the tests of sherpa's spotter, with a corpus for "Ambrosio"
// (`wakeeval gen -wake Ambrosio`) and
//
//	GOCALIS_WAKE_LIVEKIT=<model.onnx>
func TestWakeLivekit(t *testing.T) {
	model := os.Getenv("GOCALIS_WAKE_LIVEKIT")
	if model == "" {
		t.Skip("set GOCALIS_WAKE_LIVEKIT to run a node on a LiveKit model")
	}
	models, corpus, clips := loadCorpus(t)
	h := startWakeNode(t, models, config.KWSConfig{
		Engine:        config.WakeEngineLivekit,
		Model:         model,
		Keyword:       "AMBROSIO",
		Threshold:     0.5,
		OneBreath:     true,
		VADGain:       true,
		Verify:        config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"AMBROSIO": {"hey ambrosio", "ambrosio"}}},
		WakeResponses: []string{"¿Qué desea?"},
	})
	const command = "enciende la luz del salón"
	heard := 0
	for _, c := range clips {
		if c.Kind != "wake_cmd" || c.Command != command {
			continue
		}
		h.play(readClip(t, corpus, c))
		ev, ok := h.awaitWake(30 * time.Second)
		t.Logf("voice %d: event %q %q, text %q", c.Voice, ev.Event, ev.Keyword, ev.Text)
		if !ok {
			continue
		}
		if ev.Event == "wake" && ev.Keyword == "AMBROSIO" && sameWords(ev.Text, command) {
			heard++
		}
		if again, ok := h.awaitWake(3 * time.Second); ok {
			t.Errorf("voice %d: one wake word gave a second event %+v", c.Voice, again)
		}
	}
	if heard == 0 {
		t.Error("no voice's command was handed on")
	}
	if spoken := h.tts.spoken(); len(spoken) != 0 {
		t.Errorf("the replies %q were spoken over the commands", spoken)
	}

	before := len(h.tts.spoken())
	for _, c := range clips {
		if c.Kind != "wake" || !strings.HasSuffix(c.Text, ".") {
			continue
		}
		h.play(readClip(t, corpus, c))
		for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); {
			if h.play(make([]float32, 320)); len(h.tts.spoken()) > before {
				return
			}
		}
		t.Logf("voice %d: no reply to the wake word alone", c.Voice)
	}
	t.Error("no voice's wake word alone got the reply")
}

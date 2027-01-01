package runtime

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/ask"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/session"
	"gocalis/internal/wakeflow"
)

// feedMs feeds the cutter ms of 20 ms chunks, speech or not, each chunk
// holding value. It returns the utterances it handed back.
func feedMs(c *utteranceCutter, ms int, speech bool, value float32) [][]float32 {
	var out [][]float32
	chunk := make([]float32, wakeflow.Samples(20*time.Millisecond))
	for i := range chunk {
		chunk[i] = value
	}
	for t := 0; t < ms; t += 20 {
		if u := c.feed(chunk, speech); u != nil {
			out = append(out, u)
		}
	}
	return out
}

// cutterConfig is kws.asr_fallback with its defaults and the given maximum.
func cutterConfig(maxSeconds float64) config.ASRFallbackConfig {
	cfg := config.ASRFallbackConfig{Enabled: true, MaxSeconds: maxSeconds}
	if err := cfg.Normalize(); err != nil {
		panic(err)
	}
	return cfg
}

func TestUtteranceCutter(t *testing.T) {
	c := newUtteranceCutter(cutterConfig(6))
	if got := feedMs(c, 2000, false, 0.1); len(got) != 0 {
		t.Fatalf("silence gave %d utterances", len(got))
	}
	// 1 s of speech, then the silence that ends it.
	if got := feedMs(c, 1000, true, 0.5); len(got) != 0 {
		t.Fatal("an utterance ended while still speaking")
	}
	got := feedMs(c, 700, false, 0)
	if len(got) != 1 {
		t.Fatalf("got %d utterances, want 1", len(got))
	}
	u := got[0]
	// The 0.6 s before the onset (the silence chunks, 0.1), then the speech.
	pad := wakeflow.SecondsToSamples(cutterConfig(6).PreRollSeconds)
	if u[0] != 0.1 || u[pad-1] != 0.1 || u[pad] != 0.5 {
		t.Errorf("pre-pad: u[0]=%v u[pad-1]=%v u[pad]=%v", u[0], u[pad-1], u[pad])
	}
	if want := pad + wakeflow.SecondsToSamples(1.7); len(u) != want {
		t.Errorf("utterance is %d samples, want %d", len(u), want)
	}

	// A click: less speech than is worth a recognizer run.
	if got := append(feedMs(c, 100, true, 0.5), feedMs(c, 800, false, 0)...); len(got) != 0 {
		t.Error("a 0.1 s click was handed to the recognizer")
	}

	// Speech that goes on: cut at the maximum, the rest starts the next one.
	c = newUtteranceCutter(cutterConfig(2))
	got = feedMs(c, 3000, true, 0.5)
	if len(got) != 1 || len(got[0]) != wakeflow.SecondsToSamples(2) {
		t.Fatalf("long speech: %d utterances", len(got))
	}

	// reset drops what was under way (the spotter fired, the node left idle).
	c = newUtteranceCutter(cutterConfig(6))
	feedMs(c, 1000, true, 0.5)
	c.reset()
	if got := feedMs(c, 1000, false, 0); len(got) != 0 {
		t.Error("an utterance survived reset")
	}
}

func TestASRWakeMatch(t *testing.T) {
	cfg := config.WakeVerifyConfig{
		Enabled:     true,
		Phrases:     map[string][]string{"AMBROSIO": {"hey ambrosio", "ambrosio", "ella en procio"}},
		Confusables: []string{"ambrosía"},
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	v := ai.NewWakeVerifier(&fakeASR{}, cfg, "es", 10)
	for _, c := range []struct {
		text, command string
		ok            bool
	}{
		// What a recognizer writes for a narrowband camera microphone.
		{"Ambrosio.", "", true},
		{"Eh, Ambrosio.", "", true},
		{"probando a Ambrosio de horas", "de horas", true},
		{"Ambrosio, qué hora es.", "qué hora es", true},
		{"Hey Ambrosio, enciende la luz del patio.", "enciende la luz del patio", true},
		{"", "", false}, // empty: the second opinion would keep a detection, this is no detection
		{"me encanta la ambrosía", "", false},
		{"hola, qué tal estás", "", false},
	} {
		keyword, command, verdict, ok := asrWakeMatch(v, cfg, c.text, "es")
		if ok != c.ok {
			t.Errorf("%q: ok=%v (%s %.2f), want %v", c.text, ok, verdict.Reason, verdict.Similarity, c.ok)
			continue
		}
		if ok && (keyword != "AMBROSIO" || !sameWords(command, c.command)) {
			t.Errorf("%q: keyword %q command %q, want AMBROSIO %q", c.text, keyword, command, c.command)
		}
	}
}

// asrTurn is a wake turn as the recognizer's path starts it: no spotter,
// no second opinion, no follow capture.
func asrTurn(t *testing.T, heard, command string) (*wakeTurn, *fakeAsk, *wakeEvents) {
	t.Helper()
	nodeCfg := config.NodeConfig{NodeID: testNode, Type: "rtc_stream"}
	nodeCfg.KWS.Enabled = true
	nodeCfg.KWS.AutoAsk = true
	nodeCfg.KWS.ASRFallback.Enabled = true
	sessions := session.NewRegistry()
	var continuing atomic.Bool
	asker := &fakeAsk{sessions: sessions, continuing: &continuing,
		results: []ask.Result{{Status: "success", Transcription: "qué hora es"}}}
	events := &wakeEvents{}
	return &wakeTurn{
		node:       nodeCfg,
		lang:       "es",
		keyword:    "AMBROSIO",
		pre:        make([]float32, wakeflow.SecondsToSamples(1.5)),
		heard:      heard,
		command:    command,
		detected:   time.Now(),
		wakes:      &brain.Wakes{},
		ask:        asker,
		sessions:   sessions,
		events:     events,
		speak:      func(context.Context, string) error { return nil },
		vadGain:    &wakeflow.Gain{},
		floor:      &wakeflow.Floor{},
		continuing: &continuing,
		signs:      newSigns(&audionode.Stub{}),
	}, asker, events
}

// The command came in the utterance with the wake word: the ask only plays
// the stop chime, as after one breath, and the wake event carries the command.
func TestASRWakeCommandInTheSameUtterance(t *testing.T) {
	turn, asker, events := asrTurn(t, "Ambrosio, qué hora es.", "qué hora es")
	turn.run(context.Background())
	if len(asker.calls) != 1 || asker.calls[0].Transcript != "qué hora es" || len(asker.calls[0].Captured) != len(turn.pre) || asker.calls[0].Continuation != nil {
		t.Fatalf("ask turns %+v, want one with the utterance and its command in hand", asker.calls)
	}
	ev := events.last()
	if ev.Event != "wake" || !ev.AutoAsk || ev.Status != "success" || ev.Text != "qué hora es" || ev.Keyword != "AMBROSIO" || ev.Detector != "recognizer" {
		t.Fatalf("event %+v", ev)
	}
}

// Without auto_ask nothing listens after the wake word: a command the
// recognizer already heard with it goes out with the wake event, not lost.
func TestASRWakeCommandWithoutAutoAsk(t *testing.T) {
	turn, asker, events := asrTurn(t, "Ambrosio, qué hora es.", "qué hora es")
	turn.node.KWS.AutoAsk = false
	turn.run(context.Background())
	if len(asker.calls) != 0 {
		t.Fatalf("ask turns %+v, want none without auto_ask", asker.calls)
	}
	ev := events.last()
	if ev.Event != "wake" || ev.AutoAsk || ev.Text != "qué hora es" || ev.Detector != "recognizer" {
		t.Fatalf("event %+v", ev)
	}
}

// The wake phrase alone: the turn replies and listens, as after the spotter.
func TestASRWakeAloneAsks(t *testing.T) {
	turn, asker, events := asrTurn(t, "Ambrosio.", "")
	turn.run(context.Background())
	if len(asker.calls) != 1 || asker.calls[0].Continuation != nil {
		t.Fatalf("ask turns %+v, want one fresh ask", asker.calls)
	}
	ev := events.last()
	if ev.Event != "wake" || ev.Text != "qué hora es" {
		t.Fatalf("event %+v", ev)
	}
}

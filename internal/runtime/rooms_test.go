package runtime

import (
	"context"
	"slices"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/ask"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/node"
)

// roomGate is a VAD by level.
type roomGate struct{}

func (roomGate) Speech(x []float32) bool { return max(x[0], -x[0]) > 0.05 }
func (roomGate) Reset()                  {}
func (roomGate) Close()                  {}

// deafDetector never fires: the recognizer has to find the wake word.
type deafDetector struct{ loudDetector }

func (d *deafDetector) CreateStream(func(string)) (ai.WakeStream, error) { return d, nil }
func (d *deafDetector) AcceptAudio([]float32)                            {}

// roomASR writes what was said, except for a room where it hears something else.
type roomASR struct {
	fakeASR
	deafTo float32 // the level in that room, 0: none
}

func (f *roomASR) TranscribeSamples(_ context.Context, x []float32, _ int, _ ai.JobOptions) (string, error) {
	if loudest := slices.Max(x); f.deafTo > 0 && loudest > f.deafTo*0.9 && loudest < f.deafTo*1.1 {
		return "pon la alfombra en el pasillo", nil
	}
	return f.text, nil
}

// One person says "Ambrosio, apaga la luz", and two rooms hear it: from the
// microphones to the events, one of them answers.
func TestOneWakeWordOneRoom(t *testing.T) {
	type room struct {
		level float32
		late  time.Duration
		deaf  bool // its spotter does not fire: kws.asr_fallback has to
	}
	for _, c := range []struct {
		name       string
		near, far  room
		oneBreath  bool
		refuseNear bool
		want       string
	}{
		{name: "both at once", near: room{level: 0.5}, far: room{level: 0.12}, oneBreath: true, want: "near"},
		{name: "without one breath", near: room{level: 0.5}, far: room{level: 0.12}, want: "near"},
		{name: "the far one detects it first", near: room{level: 0.5, late: 160 * time.Millisecond}, far: room{level: 0.12}, oneBreath: true, want: "near"},
		{name: "the near one is 0.7 s late", near: room{level: 0.5, late: 700 * time.Millisecond}, far: room{level: 0.12}, oneBreath: true, want: "near"},
		{name: "the far one is a camera, 1 s late", near: room{level: 0.5}, far: room{level: 0.12, late: time.Second}, oneBreath: true, want: "near"},
		{name: "refused in the near one", near: room{level: 0.5}, far: room{level: 0.12}, oneBreath: true, refuseNear: true, want: "far"},
		{name: "the far one's recognizer hears it", near: room{level: 0.5}, far: room{level: 0.12, deaf: true}, oneBreath: true, want: "near"},
		{name: "the far one's recognizer hears it, 2 s late", near: room{level: 0.5}, far: room{level: 0.12, deaf: true, late: 2 * time.Second}, oneBreath: true, want: "near"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			asr := &roomASR{fakeASR: fakeASR{text: "ambrosio apaga la luz"}}
			if c.refuseNear {
				asr.deafTo = c.near.level
			}
			events, b := &busLog{}, brain.New(nil)
			engine := ask.NewEngine(b, asr, nil, config.SpeakerIDConfig{})
			rooms := map[string]room{"near": c.near, "far": c.far}
			mics := map[string]*audionode.Stub{}
			ctx, cancel := context.WithCancel(context.Background())
			for id, r := range rooms {
				cfg := config.NodeConfig{NodeID: id, Type: "example"}
				cfg.KWS = config.KWSConfig{Enabled: true, Keyword: "AMBROSIO", AutoAsk: true, OneBreath: c.oneBreath,
					AutoAskTimeoutSeconds: 0.5, PostSpeechSilenceSeconds: 0.4,
					Verify: config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"AMBROSIO": {"ambrosio"}}}}
				if err := cfg.KWS.Verify.Normalize(); err != nil {
					t.Fatal(err)
				}
				cfg.KWS.ASRFallback.Enabled = r.deaf
				mics[id] = &audionode.Stub{}
				rt := NewOnTransport(cfg, mics[id], &config.Config{}, events, b, engine, 1)
				rt.newGate = func() (SpeechGate, error) { return roomGate{}, nil }
				rt.newDetector = func() (ai.WakeDetector, error) {
					if r.deaf {
						return &deafDetector{}, nil
					}
					return &loudDetector{}, nil
				}
				done := make(chan struct{})
				go func() { defer close(done); rt.Run(ctx) }()
				defer func() { <-done }()
				<-rt.Ready()
			}
			defer cancel()

			// 1.8 s of speech, 20 ms at a time in real time, and the silence after it.
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for at := time.Duration(0); at < 6*time.Second; at += 20 * time.Millisecond {
				for id, r := range rooms {
					level := float32(0.0005)
					if at >= r.late && at < r.late+1800*time.Millisecond {
						level = r.level
					}
					chunk := make([]float32, 320)
					for i := range chunk {
						chunk[i] = level * float32(1-2*(i%2))
					}
					mics[id].Emit(chunk)
				}
				<-ticker.C
			}

			other := map[string]string{"near": "far", "far": "near"}[c.want]
			if got := events.names(c.want); !slices.Contains(got, "wake") {
				t.Errorf("%s did not answer: %v", c.want, got)
			}
			if got := events.names(other); slices.Contains(got, "wake") || slices.Contains(got, "wake_rejected") != c.refuseNear {
				t.Errorf("%s: %v, want it to leave the wake word to the other", other, got)
			}
			events.mu.Lock()
			defer events.mu.Unlock()
			for _, e := range events.events {
				if e.Event == "state_changed" && e.NodeID == other && e.State != string(node.StateIdle) {
					t.Errorf("%s went to %s", other, e.State)
				}
			}
		})
	}
}

package runtime

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/ask"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
)

// Two rooms with the door open: each microphone hears the person, and what the
// other room's speaker says. Its own speaker it does not (echo cancellation).
// The spotter takes any voice for the wake word.

const tick = 320 // samples: 20 ms

// Two voices that the recognizer's stand-in can tell apart in a mix.
var (
	personVoice  = [4]float32{1, -1, 1, -1}
	speakerVoice = [4]float32{1, 1, -1, -1}
)

func addVoice(chunk []float32, voice [4]float32, level float32) {
	for i := range chunk {
		chunk[i] += level * voice[i%4]
	}
}

// holdsVoice tells whether x has at least 0.3 s of the voice.
func holdsVoice(x []float32, voice [4]float32) bool {
	n := 0
	for ; len(x) >= 4; x = x[4:] {
		var sum float32
		for i, v := range voice {
			sum += x[i] * v
		}
		if sum/4 > 0.05 {
			n += 4
		}
	}
	return n > 4800
}

// houseNode plays in real time and does not hear itself.
type houseNode struct {
	audionode.Stub
	playing atomic.Bool
}

func (n *houseNode) EchoFree() bool { return true }

func (n *houseNode) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	n.playing.Store(true)
	defer n.playing.Store(false)
	began, taken := time.Now(), time.Duration(0)
	for {
		chunk, err := src.ReadPCM16(ctx, src.SampleRate()/50)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		taken += time.Duration(len(chunk)) * time.Second / time.Duration(src.SampleRate())
		select {
		case <-time.After(taken - time.Since(began)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (n *houseNode) Play(ctx context.Context, pcm []int16, rate int) error {
	return n.PlayStream(ctx, audionode.NewSliceSource(pcm, rate))
}

// houseTTS says everything in 4 s.
type houseTTS struct{ ai.Synthesizer }

func (houseTTS) SynthesizeToStream(context.Context, string, ai.JobOptions) (ai.AudioStream, error) {
	return audionode.NewSliceSource(make([]int16, 4*16000), 16000), nil
}

// voiceDetector fires on 0.6 s of any voice.
type voiceDetector struct {
	loudDetector
}

func (d *voiceDetector) CreateStream(on func(string)) (ai.WakeStream, error) {
	d.fire = on
	return d, nil
}
func (d *voiceDetector) Reset() { d.loud = 0 }
func (d *voiceDetector) AcceptAudio(x []float32) {
	if slices.Max(x) < 0.1 {
		d.loud = 0
		return
	}
	if d.loud += len(x); d.loud > 9600 {
		d.loud = 0
		d.fire("AMBROSIO")
	}
}

// houseASR writes what the person said, or what the other room's speaker did.
type houseASR struct {
	fakeASR
	speaker string
}

func (f *houseASR) TranscribeSamples(_ context.Context, x []float32, _ int, _ ai.JobOptions) (string, error) {
	switch {
	case f.err != nil:
		return "", f.err
	case holdsVoice(x, personVoice):
		return f.text, nil
	case holdsVoice(x, speakerVoice):
		return f.speaker, nil
	}
	return "", nil
}

func TestTheWakeWordOverSpeechInTwoRooms(t *testing.T) {
	const plain, named = "La cena está lista.", "Soy Ambrosio, la cena está lista."
	type want struct {
		cut    []string // the nodes whose speech was cut
		wakes  []string // the nodes that answered
		reason string   // of a wake_rejected event there must be
	}
	for _, c := range []struct {
		name   string
		off    bool   // without kws.wake_while_speaking
		say    string // what is said
		on     []string
		play   bool // as a recording: "play"
		person string
		asrErr error
		want   want
	}{
		{name: "the near one is cut and answers, the idle one stays out", say: plain, on: []string{"near"}, person: "ambrosio apaga la luz",
			want: want{cut: []string{"near"}, wakes: []string{"near"}, reason: reasonOtherNode}},
		{name: "both speak, only the near one is cut", say: plain, on: []string{"near", "far"}, person: "ambrosio apaga la luz",
			want: want{cut: []string{"near"}, wakes: []string{"near"}, reason: reasonOtherNode}},
		{name: "a broadcast goes on in the far one", say: plain, on: []string{"all"}, person: "ambrosio apaga la luz",
			want: want{wakes: []string{"near"}, reason: reasonOtherNode}},
		{name: "one room's voice says the name to the other", say: named, on: []string{"near"}, want: want{reason: reasonOwnVoice}},
		{name: "both rooms say the name to each other", say: named, on: []string{"near", "far"}, want: want{reason: reasonOwnVoice}},
		{name: "a broadcast says the name", say: named, on: []string{"all"}, want: want{reason: reasonOwnVoice}},
		{name: "one room's voice without the name", say: plain, on: []string{"near", "far"}, want: want{reason: ai.WakeNoMatch}},
		{name: "the person says something else", say: plain, on: []string{"near"}, person: "pon la alfombra en el pasillo", want: want{reason: ai.WakeNoMatch}},
		{name: "the check fails", say: plain, on: []string{"near", "far"}, person: "ambrosio apaga la luz", asrErr: errors.New("down"), want: want{reason: reasonUnverified}},
		{name: "a play is not cut", say: plain, on: []string{"near", "far"}, play: true, person: "ambrosio apaga la luz"},
		{name: "switched off", off: true, say: plain, on: []string{"near", "far"}, person: "ambrosio apaga la luz"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			events, b := &busLog{}, brain.New(houseTTS{})
			asr := &houseASR{fakeASR: fakeASR{text: c.person, err: c.asrErr}, speaker: c.say}
			engine := ask.NewEngine(b, asr, nil, config.SpeakerIDConfig{})
			nodes := map[string]*houseNode{"near": {}, "far": {}}
			ctx, cancel := context.WithCancel(context.Background())
			for id, n := range nodes {
				cfg := config.NodeConfig{NodeID: id, Type: "example"}
				cfg.KWS = config.KWSConfig{Enabled: true, AutoAsk: true, OneBreath: true, WakeWhileSpeaking: !c.off,
					AutoAskTimeoutSeconds: 0.5, PostSpeechSilenceSeconds: 0.4, IgnoreQuieterDB: 6,
					Verify: config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"AMBROSIO": {"ambrosio"}}}}
				if err := cfg.KWS.Verify.Normalize(); err != nil {
					t.Fatal(err)
				}
				rt := NewOnTransport(cfg, n, &config.Config{}, events, b, engine, 1)
				rt.newGate = func() (SpeechGate, error) { return roomGate{}, nil }
				rt.newDetector = func() (ai.WakeDetector, error) { return &voiceDetector{}, nil }
				done := make(chan struct{})
				go func() { defer close(done); rt.Run(ctx) }()
				defer func() { <-done }()
				<-rt.Ready()
			}
			defer cancel()

			var mu sync.Mutex
			var cut []string
			var speech sync.WaitGroup
			speak := func(id, text string) {
				speech.Add(1)
				go func() {
					defer speech.Done()
					var err error
					switch {
					case id == "all":
						err = b.SpeakAll(ctx, text, 0, brain.CallReject)
					case c.play:
						err = b.PlaySamples(ctx, id, make([]int16, 4*16000), 16000, 0, brain.CallReject)
					default:
						err = b.Speak(ctx, id, text, 0, brain.CallReject)
					}
					if errors.Is(err, brain.ErrStopped) {
						mu.Lock()
						cut = append(cut, id)
						mu.Unlock()
					} else if err != nil {
						t.Errorf("%s: %v", id, err)
					}
				}()
			}
			for _, id := range c.on {
				speak(id, c.say)
			}

			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			answered := false
			nearQuiet := time.Duration(0) // when the near one fell silent
			for at := time.Duration(0); at < 9*time.Second; at += 20 * time.Millisecond {
				if nearQuiet == 0 && at > 100*time.Millisecond && !nodes["near"].playing.Load() {
					nearQuiet = at
				}
				for id, other := range map[string]string{"near": "far", "far": "near"} {
					chunk := make([]float32, tick)
					if c.person != "" && at >= time.Second && at < 2600*time.Millisecond {
						addVoice(chunk, personVoice, map[string]float32{"near": 0.5, "far": 0.15}[id])
					}
					if nodes[other].playing.Load() {
						addVoice(chunk, speakerVoice, 0.2)
					}
					nodes[id].Emit(chunk)
				}
				if !answered && events.has("wake") && at < 5*time.Second && !c.play {
					// What answers the command says its name. Nobody wakes to it.
					answered = true
					speak("near", named)
				}
				<-ticker.C
			}
			speech.Wait()

			var wakes []string
			var reasons []string
			events.mu.Lock()
			for _, e := range events.events {
				switch e.Event {
				case "wake":
					wakes = append(wakes, e.NodeID)
					if e.Status != "success" || e.Text != "apaga la luz" {
						t.Errorf("wake = %+v", e)
					}
				case "wake_rejected":
					reasons = append(reasons, e.NodeID+" "+e.Reason)
				}
			}
			events.mu.Unlock()
			if !slices.Equal(cut, c.want.cut) {
				t.Errorf("cut %v, want %v", cut, c.want.cut)
			}
			if !slices.Equal(wakes, c.want.wakes) {
				t.Errorf("answered %v, want %v (%v)", wakes, c.want.wakes, reasons)
			}
			if c.want.reason != "" && !slices.ContainsFunc(reasons, func(r string) bool { return r == "near "+c.want.reason || r == "far "+c.want.reason }) {
				t.Errorf("rejected %v, want %s", reasons, c.want.reason)
			}
			if len(c.want.wakes) > 0 && nearQuiet > 2600*time.Millisecond || len(c.want.wakes) == 0 && nearQuiet < 3900*time.Millisecond {
				t.Errorf("the near one fell silent after %s", nearQuiet)
			}
		})
	}
}

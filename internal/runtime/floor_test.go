package runtime

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/ask"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/protocol"
)

// alwaysSpeech is the VAD in a room with a television on.
type alwaysSpeech struct{}

func (alwaysSpeech) Speech([]float32) bool { return true }
func (alwaysSpeech) Reset()                {}
func (alwaysSpeech) Close()                {}

// loudDetector fires once, on the first loud chunk 0.6 s after it started.
type loudDetector struct {
	fire  func(string)
	loud  int
	fired bool
}

func (d *loudDetector) DetectInFile(string) (bool, string, error) { return false, "", nil }
func (d *loudDetector) CreateStream(on func(string)) (ai.WakeStream, error) {
	d.fire = on
	return d, nil
}
func (d *loudDetector) AcceptAudio(x []float32) {
	if x[len(x)/2] > 0.1 {
		d.loud += len(x)
	}
	if d.loud > 9600 && !d.fired {
		d.fired = true
		d.fire("AMBROSIO")
	}
}
func (d *loudDetector) Reset() {}
func (d *loudDetector) Close() {}

// lampNode is a device with a light.
type lampNode struct {
	*audionode.Stub
	state func() brain.Activity
	mu    sync.Mutex
	shown []string // the sign, and what the node was doing then
}

func (l *lampNode) Indicate(sign audionode.Sign) {
	l.mu.Lock()
	l.shown = append(l.shown, string(sign)+" "+string(l.state()))
	l.mu.Unlock()
}

// The whole way, from the microphone to the end of the turn: a television 20 dB
// below the wake word does not hold the turn open, and the light follows.
func TestATelevisionDoesNotHoldTheTurnOpen(t *testing.T) {
	cfg := config.NodeConfig{NodeID: "line", Type: "example"}
	cfg.KWS = config.KWSConfig{Enabled: true, Keyword: "AMBROSIO", AutoAsk: true, OneBreath: true,
		PostSpeechSilenceSeconds: 0.4, IgnoreQuieterDB: 12}
	events, b := &busLog{}, brain.New(nil)
	line := func() *brain.NodeHandle { return b.GetNodeHandle("line") }
	dev := &lampNode{Stub: &audionode.Stub{}, state: func() brain.Activity { return line().Activity() }}
	rt := NewOnTransport(cfg, dev, &config.Config{}, events, b,
		ask.NewEngine(b, &fakeASR{text: "ambrosio apaga la luz"}, nil, config.SpeakerIDConfig{}), 1)
	rt.newGate = func() (SpeechGate, error) { return alwaysSpeech{}, nil }
	rt.newDetector = func() (ai.WakeDetector, error) { return &loudDetector{}, nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); rt.Run(ctx) }()
	defer func() { cancel(); <-done }()
	<-rt.Ready()

	// 20 ms at a time, in real time: the turn's silence is timed by the clock.
	play := func(d time.Duration, amplitude float32) {
		for range int(d / (20 * time.Millisecond)) {
			chunk := make([]float32, 320)
			for i := range chunk {
				chunk[i] = amplitude * float32(1-2*(i%2))
			}
			dev.Emit(chunk)
			time.Sleep(20 * time.Millisecond)
		}
	}
	tv := float32(0.3 * math.Pow(10, -20.0/20))
	play(1200*time.Millisecond, 0.3) // "Ambrosio, apaga la luz"
	if line().Activity() == brain.Idle {
		play(400*time.Millisecond, 0.3)
	}
	ended := false
	for range 40 {
		play(100*time.Millisecond, tv)
		if events.has("wake") {
			ended = true
			break
		}
	}
	if !ended {
		t.Fatal("the television held the turn open for 4 s")
	}
	// The light: from the wake word on, before the turn takes the node; then
	// that the answer is coming, until there is none.
	wake, _ := events.find("wake")
	time.Sleep(50 * time.Millisecond)
	if !b.EndConversation(wake.ConversationID) {
		t.Error("the conversation did not wait for its answer")
	}
	time.Sleep(50 * time.Millisecond)
	dev.mu.Lock()
	defer dev.mu.Unlock()
	n := len(dev.shown)
	if n < 3 || dev.shown[0] != "listening idle" || !strings.HasPrefix(dev.shown[n-2], "thinking") || dev.shown[n-1] != "off idle" {
		t.Errorf("the light showed %q", dev.shown)
	}
}

func (b *busLog) has(event string) bool {
	_, ok := b.find(event)
	return ok
}

// find is the first event of that name.
func (b *busLog) find(event string) (e protocol.Response, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if i := slices.IndexFunc(b.events, func(e protocol.Response) bool { return e.Event == event }); i >= 0 {
		return b.events[i], true
	}
	return e, false
}

// The recognizer's utterance goes on after the wake word: its level is not that
// of what came last.
func TestFloorOfAnUtteranceFromTheRecognizer(t *testing.T) {
	turn, _, _ := asrTurn(t, "Ambrosio.", "")
	turn.node.KWS.IgnoreQuieterDB = 12
	turn.pre = make([]float32, 3*16000)
	for i := range turn.pre {
		turn.pre[i] = 0.03 * float32(1-2*(i%2))
		if i < 16000 {
			turn.pre[i] *= 10
		}
	}
	var counted bool
	turn.ask = askFunc(func() {
		tv := turn.pre[2*16000:]
		for ; len(tv) >= 320; tv = tv[320:] {
			counted = turn.floor.Above(tv[:320])
		}
	})
	turn.run(context.Background())
	if counted {
		t.Error("the television after the wake word counts as speech")
	}
}

// askFunc is an ask turn that only calls it.
type askFunc func()

func (f askFunc) Run(context.Context, ask.Config) ask.Result {
	f()
	return ask.Result{Status: "silence_timeout"}
}

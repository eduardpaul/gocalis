package ask

import (
	"context"
	"errors"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/node"
	"gocalis/internal/session"
)

// A command said in one breath with the wake word: the ask takes over the
// capture the wake word started, plays no prompt and no listening chime, and
// transcribes the pre-roll followed by everything captured.
func TestContinuationListensOnWithoutAPrompt(t *testing.T) {
	b := brain.New(testTTS{err: errorPromptNotExpected{}})
	asr := &testASR{}
	p := node.NewPhysicalNode("test", "local")
	defer p.Close()
	stub := &audionode.Stub{}
	b.RegisterNode("test", &brain.NodeHandle{Node: p, Audio: stub})
	defer b.UnregisterNode("test")
	e := NewEngine(b, asr, nil, config.SpeakerIDConfig{})

	follow := session.New("wake", "test")
	follow.StartContinuation()
	b.Sessions().Add(follow)
	// What the node heard between the detection and the ask taking over.
	b.Sessions().FeedPCM("test", []float32{0.4, 0.5}, true)

	done := make(chan Result, 1)
	go func() {
		done <- e.Run(context.Background(), Config{
			NodeID:                   "test",
			TTSText:                  "¿Qué desea?",
			Continuation:             follow,
			Preroll:                  []float32{0.1, 0.2, 0.3},
			CaptureDelaySeconds:      1.5,
			PostSpeechSilenceSeconds: 0.1,
		})
	}()
	time.Sleep(20 * time.Millisecond)
	b.Sessions().FeedPCM("test", []float32{0.6}, true) // the command goes on

	var result Result
	select {
	case result = <-done:
	case <-time.After(time.Second):
		t.Fatal("the ask waited for a prompt or the capture delay")
	}
	if result.Status != "success" {
		t.Fatalf("result = %+v", result)
	}
	want := []float32{0.1, 0.2, 0.3, 0.4, 0.5, 0.6}
	if len(asr.samples) != len(want) {
		t.Fatalf("transcribed %v, want the pre-roll then the capture %v", asr.samples, want)
	}
	for i := range want {
		if asr.samples[i] != want[i] {
			t.Fatalf("transcribed %v, want %v", asr.samples, want)
		}
	}
	if n := len(stub.Played); n != 1 {
		t.Errorf("played %d clips, want only the stop chime", n)
	}
	if b.Sessions().ActiveCount("test") != 0 {
		t.Error("the continuation was not removed")
	}
	if p.GetState() != node.StateIdle {
		t.Errorf("terminal state = %s", p.GetState())
	}
}

// With Answered the stop chime is for a command that was said: with none the
// caller goes on to ask, and the chime would be heard just before the start
// chime. A recognizer that fails ends the turn, so the chime plays.
func TestContinuationChimesOnlyForACommand(t *testing.T) {
	for _, inCall := range []bool{false, true} {
		for name, c := range map[string]struct {
			answered bool
			asrErr   error
			chimes   int
		}{
			"a command":               {answered: true, chimes: 1},
			"the wake word alone":     {answered: false, chimes: 0},
			"a recognizer that fails": {asrErr: errors.New("busy"), chimes: 1},
		} {
			e, b, asr, stub, p, line, _ := inCallRig(t)
			if !inCall {
				b.LeaveCall("test")
				p.SetState(node.StateIdle)
			}
			asr.err = c.asrErr
			asr.during = func() {
				line.mu.Lock()
				defer line.mu.Unlock()
				if line.held {
					t.Errorf("%s: kept out of the call while the recognizer works", name)
				}
			}
			follow := session.New("wake", "test")
			follow.StartContinuation()
			b.Sessions().Add(follow)
			b.Sessions().FeedPCM("test", []float32{0.4, 0.5}, true)
			asked := ""
			result := e.Run(context.Background(), Config{
				NodeID: "test", InCall: inCall, Continuation: follow, PostSpeechSilenceSeconds: 0.05,
				Answered: func(transcript string) bool { asked = transcript; return c.answered },
			})
			if (result.Status == "success") != (c.asrErr == nil) || asked != result.Transcription {
				t.Errorf("%s, in call %v: result = %+v, asked about %q", name, inCall, result, asked)
			}
			line.mu.Lock()
			played, held := len(line.clips), line.held
			line.mu.Unlock()
			if !inCall {
				played = len(stub.Played)
			}
			if played != c.chimes || held {
				t.Errorf("%s, in call %v: %d clips, held %v; want %d and the node let go", name, inCall, played, held, c.chimes)
			}
		}
	}
}

type errorPromptNotExpected struct{}

func (errorPromptNotExpected) Error() string { return "the prompt must not be synthesized" }

// A continuation handed to an ask that is refused is still removed: it must
// not keep the node "listening" for good.
func TestContinuationIsRemovedWhenTheAskIsRefused(t *testing.T) {
	b := brain.New(testTTS{})
	e := NewEngine(b, &testASR{}, nil, config.SpeakerIDConfig{})
	follow := session.New("wake", "test")
	follow.StartContinuation()
	b.Sessions().Add(follow)
	result := e.Run(context.Background(), Config{NodeID: "test", Continuation: follow, CaptureDelaySeconds: -1})
	if result.Status != "error" {
		t.Fatalf("result = %+v, want a refused ask", result)
	}
	if b.Sessions().ActiveCount("test") != 0 {
		t.Error("the refused ask left the continuation in the registry")
	}
}

func TestWithPrerollStaysWithinTheRecognizersLimit(t *testing.T) {
	limit := 16000 * ai.MaxAudioSeconds
	pre := []float32{1, 2, 3}
	if got := withPreroll(pre, make([]float32, 10)); len(got) != 13 || got[0] != 1 {
		t.Errorf("short capture: %d samples, first %v", len(got), got[0])
	}
	if got := withPreroll(pre, make([]float32, limit-2)); len(got) != limit || got[0] != 2 {
		t.Errorf("near the limit: %d samples, first %v; want %d, the newest pre-roll", len(got), got[0], limit)
	}
	if got := withPreroll(pre, make([]float32, limit)); len(got) != limit {
		t.Errorf("at the limit: %d samples", len(got))
	}
}

// An utterance already in hand with its transcript (kws.asr_fallback found the
// wake word and a command in it): the ask plays the stop chime, as after one
// breath, and returns it without prompting, listening or transcribing again.
func TestCapturedPlaysTheStopChimeOnly(t *testing.T) {
	b := brain.New(testTTS{err: errorPromptNotExpected{}})
	asr := &testASR{}
	p := node.NewPhysicalNode("test", "local")
	defer p.Close()
	stub := &audionode.Stub{}
	b.RegisterNode("test", &brain.NodeHandle{Node: p, Audio: stub})
	defer b.UnregisterNode("test")
	e := NewEngine(b, asr, nil, config.SpeakerIDConfig{})

	utt := []float32{0.1, 0.2, 0.3}
	result := e.Run(context.Background(), Config{NodeID: "test", TTSText: "¿Qué desea?", Captured: utt, Transcript: "qué hora es"})
	if result.Status != "success" || result.Transcription != "qué hora es" || len(result.Audio) != len(utt) || result.SampleRate != 16000 {
		t.Fatalf("result = %+v", result)
	}
	if asr.samples != nil {
		t.Error("the command was transcribed again")
	}
	if n := len(stub.Played); n != 1 {
		t.Errorf("played %d clips, want only the stop chime", n)
	}
	if p.GetState() != node.StateIdle {
		t.Errorf("terminal state = %s", p.GetState())
	}
}

// An utterance in hand without a transcript goes through the recognizer like
// speech the ask captured itself; a transcript without its utterance, or an
// utterance with a continuation, is refused.
func TestCapturedWithoutTranscriptIsTranscribed(t *testing.T) {
	b := brain.New(testTTS{err: errorPromptNotExpected{}})
	asr := &testASR{}
	p := node.NewPhysicalNode("test", "local")
	defer p.Close()
	stub := &audionode.Stub{}
	b.RegisterNode("test", &brain.NodeHandle{Node: p, Audio: stub})
	defer b.UnregisterNode("test")
	e := NewEngine(b, asr, nil, config.SpeakerIDConfig{})

	utt := []float32{0.1, 0.2, 0.3}
	result := e.Run(context.Background(), Config{NodeID: "test", Captured: utt})
	if result.Status != "success" || len(asr.samples) != len(utt) || len(stub.Played) != 1 {
		t.Fatalf("result = %+v, transcribed %d samples, played %d clips", result, len(asr.samples), len(stub.Played))
	}
	for name, cfg := range map[string]Config{
		"transcript alone":  {NodeID: "test", Transcript: "hola"},
		"with continuation": {NodeID: "test", Captured: utt, Continuation: session.New("s", "test")},
	} {
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

package ask

import (
	"context"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/focus"
	"gocalis/internal/session"
)

// fakeLine is a node's line into a call: it records what is played for the node
// and whether the node is set aside.
type fakeLine struct {
	hangUp func() // the node goes out of its call
	mu     sync.Mutex
	held   bool
	holds  int
	clips  [][]int16
	seat   context.Context
	played chan struct{} // receives after every clip
	busy   bool          // something else uses the line, and goes on
}

func (l *fakeLine) Play(context.Context, []int16, int, bool) error { return nil }

func (l *fakeLine) Hold(ctx context.Context) (brain.CallHold, error) {
	l.mu.Lock()
	if l.busy {
		l.mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer l.mu.Unlock()
	l.held = true
	l.holds++
	hctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(l.seat, func() { cancel(context.Cause(l.seat)) })
	return &fakeHold{line: l, ctx: hctx, cancel: func() { stop(); cancel(nil) }}, nil
}

type fakeHold struct {
	line   *fakeLine
	ctx    context.Context
	cancel func()
}

func (h *fakeHold) Context() context.Context { return h.ctx }
func (h *fakeHold) Play(pcm []int16, _ int) error {
	if err := h.ctx.Err(); err != nil {
		return context.Cause(h.ctx)
	}
	h.line.mu.Lock()
	h.line.clips = append(h.line.clips, pcm)
	h.line.mu.Unlock()
	h.line.played <- struct{}{}
	return nil
}
func (h *fakeHold) Release() {
	h.line.mu.Lock()
	h.line.held = false
	h.line.mu.Unlock()
	h.cancel()
}

func inCallRig(t *testing.T) (*Engine, *brain.Brain, *testASR, *audionode.Stub, *brain.NodeHandle, *fakeLine, context.CancelCauseFunc) {
	t.Helper()
	b := brain.New(testTTS{})
	asr := &testASR{}
	stub := &audionode.Stub{}
	p := &brain.NodeHandle{Audio: stub}
	b.RegisterNode("test", p)
	t.Cleanup(func() { b.UnregisterNode("test") })
	call, err := b.Acquire(context.Background(), "test", focus.Claim{Use: focus.Call})
	if err != nil {
		t.Fatal(err)
	}
	seat, unseat := context.WithCancelCause(context.Background())
	line := &fakeLine{seat: seat, played: make(chan struct{}, 8)}
	b.EnterCall("test", "call", func([]float32) {}, line)
	line.hangUp = func() {
		b.LeaveCall("test")
		call.Release()
	}
	return NewEngine(b, asr, nil, config.SpeakerIDConfig{}), b, asr, stub, p, line, unseat
}

// TestAskInCallGoesThroughTheLine verifies an ask for a node in a call sets the
// node aside, prompts and chimes on its line only, captures what it says and
// puts it back in the call, without ever taking the node from the call.
func TestAskInCallGoesThroughTheLine(t *testing.T) {
	e, b, asr, stub, p, line, _ := inCallRig(t)

	// Speak once the prompt and its chime have played.
	go func() {
		<-line.played
		line.mu.Lock()
		held := line.held
		line.mu.Unlock()
		if !held {
			t.Error("the node was not set aside while the ask prompted it")
		}
		time.Sleep(20 * time.Millisecond)
		b.Sessions().FeedPCM("test", []float32{0.1, 0.2, 0.3}, true)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := e.Run(ctx, Config{NodeID: "test", TTSText: "prompt", VADTimeoutSeconds: 1, PostSpeechSilenceSeconds: 0.05, InCall: true})
	if result.Status != "success" || result.Transcription != "heard speech" || !result.InCall {
		t.Fatalf("result = %+v", result)
	}
	if len(asr.samples) != 3 {
		t.Fatalf("captured speech lost: %v", asr.samples)
	}
	line.mu.Lock()
	defer line.mu.Unlock()
	if line.holds != 1 || line.held {
		t.Fatalf("holds = %d, still held = %v", line.holds, line.held)
	}
	// The prompt (2 samples from the test TTS) leads the start chime; the stop
	// chime follows the capture.
	if len(line.clips) != 2 || line.clips[0][0] != 1 || line.clips[0][1] != 2 || len(line.clips[0]) <= 2 {
		t.Fatalf("clips on the line: %d", len(line.clips))
	}
	if len(stub.Played) != 0 {
		t.Fatal("the ask played on the node directly, behind the call's back")
	}
	if p.Activity() != brain.OnCall {
		t.Fatalf("the ask changed the node's state to %s", p.Activity())
	}
}

// An utterance already in hand, in a call (kws.asr_fallback heard the wake word
// and a command in what the node said into its call): the node alone hears the
// stop chime, set aside while it plays, and the command is returned without
// prompting, listening or transcribing again.
func TestCapturedInCallChimesTheNodeAlone(t *testing.T) {
	e, _, asr, stub, p, line, _ := inCallRig(t)

	utt := []float32{0.1, 0.2, 0.3}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := e.Run(ctx, Config{NodeID: "test", TTSText: "¿Qué desea?", Captured: utt, Transcript: "sácame de la llamada", InCall: true})
	if result.Status != "success" || result.Transcription != "sácame de la llamada" || !result.InCall || len(result.Audio) != len(utt) {
		t.Fatalf("result = %+v", result)
	}
	if asr.samples != nil {
		t.Error("the command was transcribed again")
	}
	line.mu.Lock()
	defer line.mu.Unlock()
	if line.holds != 1 || line.held {
		t.Fatalf("holds = %d, still held = %v", line.holds, line.held)
	}
	if len(line.clips) != 1 {
		t.Fatalf("clips on the line: %d, want only the stop chime", len(line.clips))
	}
	if len(stub.Played) != 0 {
		t.Fatal("the ask played on the node directly, behind the call's back")
	}
	if p.Activity() != brain.OnCall {
		t.Fatalf("the ask changed the node's state to %s", p.Activity())
	}
	if n := e.Brain.Sessions().ActiveCount("test"); n != 0 {
		t.Fatalf("%d sessions left on the node", n)
	}
}

// TestAskInCallEndsWhenTheNodeLeaves verifies an ask stops, saying why, when its
// node goes out of the call while it listens.
func TestAskInCallEndsWhenTheNodeLeaves(t *testing.T) {
	e, _, asr, _, _, line, unseat := inCallRig(t)
	go func() {
		<-line.played
		time.Sleep(30 * time.Millisecond)
		unseat(brain.ErrCallLeft)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := e.Run(ctx, Config{NodeID: "test", VADTimeoutSeconds: 2, InCall: true})
	if result.Status != "error" || result.ErrorMessage != brain.ErrCallLeft.Error() || !result.InCall {
		t.Fatalf("result = %+v", result)
	}
	if asr.samples != nil {
		t.Fatal("ASR ran for an ask that was cut off")
	}
}

// TestAskInCallNeedsTheOption verifies an ask without the option still fails for
// a node in a call, and that the option changes nothing for a node in none.
func TestAskInCallNeedsTheOption(t *testing.T) {
	e, _, _, stub, _, line, _ := inCallRig(t)
	line.hangUp()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := e.Run(ctx, Config{NodeID: "test", VADTimeoutSeconds: 0.05, InCall: true})
	if result.Status != "silence_timeout" || result.InCall {
		t.Fatalf("result = %+v", result)
	}
	if line.holds != 0 || len(stub.Played) == 0 {
		t.Fatal("an ask outside a call did not run on the node itself")
	}
}

// TestAskInCallContinuesACapture verifies a command said in one breath with the
// wake word in a call: the ask sets the node aside and listens on in the
// capture under way, with no prompt and no start chime, and transcribes the
// wake word's audio followed by the command.
func TestAskInCallContinuesACapture(t *testing.T) {
	e, b, asr, _, p, line, _ := inCallRig(t)
	cont := session.New("wake", "test")
	cont.StartContinuation()
	b.Sessions().Add(cont)
	b.Sessions().FeedPCM("test", []float32{0.3, 0.4}, true) // the command, under way

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := e.Run(ctx, Config{NodeID: "test", TTSText: "¿Sí?", VADTimeoutSeconds: 1, PostSpeechSilenceSeconds: 0.05,
		InCall: true, Continuation: cont, Preroll: []float32{0.1, 0.2}})
	if result.Status != "success" || !result.InCall {
		t.Fatalf("result = %+v", result)
	}
	if want := []float32{0.1, 0.2, 0.3, 0.4}; len(asr.samples) != len(want) || asr.samples[0] != 0.1 || asr.samples[3] != 0.4 {
		t.Fatalf("transcribed %v, want %v", asr.samples, want)
	}
	line.mu.Lock()
	defer line.mu.Unlock()
	if line.holds != 1 || line.held || len(line.clips) != 1 {
		t.Fatalf("holds = %d, held = %v, clips = %d: want one hold and the stop chime only", line.holds, line.held, len(line.clips))
	}
	if n := b.Sessions().ActiveCount("test"); n != 0 {
		t.Fatalf("%d sessions left on the node", n)
	}
	if p.Activity() != brain.OnCall {
		t.Fatalf("the ask changed the node's state to %s", p.Activity())
	}
}

// A line still busy when the transcript is in does not hold up what was said:
// the stop chime is given up.
func TestAskInCallDoesNotWaitForABusyLine(t *testing.T) {
	e, b, asr, _, _, line, _ := inCallRig(t)
	asr.during = func() {
		line.mu.Lock()
		line.busy = true
		line.mu.Unlock()
	}
	cont := session.New("wake", "test")
	cont.StartContinuation()
	b.Sessions().Add(cont)
	b.Sessions().FeedPCM("test", []float32{0.3, 0.4}, true)
	started := time.Now()
	result := e.Run(context.Background(), Config{NodeID: "test", InCall: true, Continuation: cont, PostSpeechSilenceSeconds: 0.05,
		Answered: func(string) bool { return true }})
	if result.Status != "success" || result.Transcription == "" || len(line.clips) != 0 {
		t.Fatalf("result = %+v, %d clips", result, len(line.clips))
	}
	if took := time.Since(started); took > chimeInCallWait+time.Second {
		t.Fatalf("the command waited %s for the line", took)
	}
}

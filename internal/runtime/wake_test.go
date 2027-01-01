package runtime

import (
	"context"
	"errors"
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
	"gocalis/internal/focus"
	"gocalis/internal/protocol"
	"gocalis/internal/session"
	"gocalis/internal/wakeflow"
)

// These tests run a wake turn with the real sessions, verifier and wake
// matching, and stand-ins for the recognizer and the ask turn: what the node
// does between a detection and its event, without models.

// fakeASR is the recognizer the second opinion asks.
type fakeASR struct {
	text string
	err  error
}

func (f *fakeASR) TranscribeSamples(context.Context, []float32, int, ai.JobOptions) (string, error) {
	return f.text, f.err
}
func (f *fakeASR) TranscribeFile(context.Context, string, ai.JobOptions) (string, error) {
	return "", nil
}
func (f *fakeASR) CreateStream() (ai.TranscriptionStream, error) { return nil, nil }
func (f *fakeASR) Close()                                        {}

// fakeAsk stands in for the ask engine: it records each turn and answers with
// the next result. Like the engine, it removes a continuation it was handed.
type fakeAsk struct {
	sessions   *session.Registry
	continuing *atomic.Bool
	results    []ask.Result

	mu         sync.Mutex
	calls      []ask.Config
	continued  []bool // whether the node's VAD was held for each turn
	stillThere []bool // whether the continuation was still registered
}

func (f *fakeAsk) Run(_ context.Context, cfg ask.Config) ask.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, cfg)
	f.continued = append(f.continued, f.continuing.Load())
	if cfg.Continuation != nil {
		f.stillThere = append(f.stillThere, f.sessions.ActiveCount(cfg.NodeID) > 0)
		cfg.Continuation.ToDone()
		f.sessions.Remove(cfg.Continuation)
	}
	r := ask.Result{Status: "silence_timeout"}
	if len(f.results) > 0 {
		r, f.results = f.results[0], f.results[1:]
	}
	return r
}

type wakeEvents struct {
	mu     sync.Mutex
	events []protocol.Response
}

func (l *wakeEvents) Publish(ev protocol.Response) {
	l.mu.Lock()
	l.events = append(l.events, ev)
	l.mu.Unlock()
}

func (l *wakeEvents) names() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, ev := range l.events {
		out = append(out, ev.Event)
	}
	return out
}

func (l *wakeEvents) last() protocol.Response {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.events[len(l.events)-1]
}

// turnSetup is what a test changes about a wake turn.
type turnSetup struct {
	verify    bool
	heard     string // what the recognizer writes for the check window
	asrErr    error
	oneBreath bool
	speech    func(ms int) bool // VAD verdict for the follow capture, by ms after the detection; nil: no follow capture
	inCall    bool
	results   []ask.Result
}

const testNode = "door"

// newTurn builds a wake turn as the detector's callback does, with the follow
// capture already fed 1.2 s of audio (speech where setup.speech says).
func newTurn(t *testing.T, setup turnSetup) (*wakeTurn, *fakeAsk, *wakeEvents, *session.Registry) {
	t.Helper()
	nodeCfg := config.NodeConfig{NodeID: testNode, Type: "local"}
	nodeCfg.KWS.Enabled = true
	nodeCfg.KWS.AutoAsk = true
	nodeCfg.KWS.OneBreath = setup.oneBreath
	nodeCfg.KWS.WakeResponses = []string{"¿Sí?"}
	nodeCfg.KWS.Verify = config.WakeVerifyConfig{
		Enabled:     setup.verify,
		Phrases:     map[string][]string{"AMBROSIO": {"hey ambrosio", "ambrosio"}},
		Confusables: []string{"ambrosía"},
	}
	if err := nodeCfg.KWS.Verify.Normalize(); err != nil {
		t.Fatal(err)
	}

	sessions := session.NewRegistry()
	var continuing atomic.Bool
	asker := &fakeAsk{sessions: sessions, continuing: &continuing, results: setup.results}
	events := &wakeEvents{}
	pre := make([]float32, wakeflow.SecondsToSamples(1.5))

	var follow *session.Session
	if setup.speech != nil {
		follow = session.New("wake-test", testNode)
		follow.StartContinuation()
		sessions.Add(follow)
		chunk := wakeflow.Samples(20 * time.Millisecond)
		for ms := 0; ms < 1200; ms += 20 {
			sessions.FeedPCM(testNode, make([]float32, chunk), setup.speech(ms))
		}
	}
	turn := &wakeTurn{
		node:      nodeCfg,
		lang:      "es",
		keyword:   "AMBROSIO",
		pre:       pre,
		follow:    follow,
		inCall:    setup.inCall,
		verifier:  ai.NewWakeVerifier(&fakeASR{text: setup.heard, err: setup.asrErr}, nodeCfg.KWS.Verify, "es", 10),
		postroll:  wakeflow.SecondsToSamples(nodeCfg.KWS.Verify.PostRollSeconds),
		oneBreath: setup.oneBreath,
		ask:       asker,
		sessions:  sessions,
		events:    events,
		speak: func(context.Context, string, string) error {
			t.Error("the wake reply was spoken outside the ask turn")
			return nil
		},
		vadGain:    &wakeflow.Gain{},
		floor:      &wakeflow.Floor{},
		continuing: &continuing,
		signs:      newSigns(&audionode.Stub{}),
		talk:       detected(t),
	}
	return turn, asker, events, sessions
}

// detected is a conversation that the wake word may have begun on testNode.
func detected(t *testing.T) *brain.Conversation {
	b := brain.New(nil)
	h := &brain.NodeHandle{Audio: &audionode.Stub{}}
	b.RegisterNode(testNode, h)
	t.Cleanup(func() { b.UnregisterNode(testNode) })
	return b.Detect(h, false, false)
}

// commandAt is speech from 400 ms to 900 ms after the detection: a command
// said straight after the wake word.
func commandAt(ms int) bool { return ms >= 400 && ms < 900 }

// pause is no speech after the detection: someone waiting for the reply.
func pause(int) bool { return false }

func TestWakeTurnRefusedByTheSecondOpinion(t *testing.T) {
	turn, asker, events, sessions := newTurn(t, turnSetup{verify: true, heard: "pon la alfombra en el pasillo", oneBreath: true, speech: commandAt})
	turn.run(context.Background())

	if got := events.names(); !slices.Equal(got, []string{"wake_rejected"}) {
		t.Fatalf("events = %v, want only wake_rejected", got)
	}
	if ev := events.last(); ev.Reason != ai.WakeNoMatch || ev.Text != "pon la alfombra en el pasillo" || ev.Keyword != "AMBROSIO" {
		t.Fatalf("wake_rejected = %+v", ev)
	}
	if len(asker.calls) != 0 {
		t.Fatalf("a refused wake word started %d turns", len(asker.calls))
	}
	if n := sessions.ActiveCount(testNode); n != 0 {
		t.Fatalf("the follow capture is still registered (%d sessions)", n)
	}
}

func TestWakeTurnRefusesAConfusable(t *testing.T) {
	turn, asker, events, _ := newTurn(t, turnSetup{verify: true, heard: "la ambrosía", speech: pause})
	turn.run(context.Background())
	if got := events.names(); !slices.Equal(got, []string{"wake_rejected"}) || len(asker.calls) != 0 {
		t.Fatalf("events = %v, turns = %d", got, len(asker.calls))
	}
}

func TestWakeTurnOneBreath(t *testing.T) {
	turn, asker, events, sessions := newTurn(t, turnSetup{
		verify: true, heard: "hey ambrosio enciende", oneBreath: true, speech: commandAt,
		results: []ask.Result{{Status: "success", Transcription: "Hey Ambrosio, enciende la luz."}},
	})
	follow := turn.follow
	turn.run(context.Background())

	if len(asker.calls) != 1 {
		t.Fatalf("turns = %d, want the one-breath turn only", len(asker.calls))
	}
	if asker.calls[0].Continuation != follow || !asker.stillThere[0] {
		t.Fatal("the turn did not take over the live follow capture")
	}
	if answered := asker.calls[0].Answered; !answered("Ambrosio, enciende la luz.") || answered("Ambrosio.") || answered("") {
		t.Fatal("the turn ends with its chime when a command was said, and only then")
	}
	if !asker.continued[0] || turn.continuing.Load() {
		t.Fatalf("the VAD hold was %v during the turn and %v after it", asker.continued[0], turn.continuing.Load())
	}
	ev := events.last()
	if !slices.Equal(events.names(), []string{"wake"}) || ev.Text != "enciende la luz." || !ev.AutoAsk || ev.Status != "success" {
		t.Fatalf("events = %v, wake = %+v", events.names(), ev)
	}
	if n := sessions.ActiveCount(testNode); n != 0 {
		t.Fatalf("%d sessions left on the node", n)
	}
}

// In an intercom call a command said in one breath with the wake word is
// taken as outside one: the turn takes over the follow capture, in the call.
func TestWakeTurnOneBreathInCall(t *testing.T) {
	turn, asker, events, _ := newTurn(t, turnSetup{
		verify: true, heard: "ambrosio quita el salón", oneBreath: true, speech: commandAt, inCall: true,
		results: []ask.Result{{Status: "success", Transcription: "Ambrosio, quita el salón.", InCall: true}},
	})
	follow := turn.follow
	turn.run(context.Background())

	if len(asker.calls) != 1 || asker.calls[0].Continuation != follow || !asker.calls[0].InCall {
		t.Fatalf("turns = %+v, want the one-breath turn in the call", asker.calls)
	}
	if ev := events.last(); ev.Text != "quita el salón." || !ev.InCall {
		t.Fatalf("wake = %+v", ev)
	}
}

func TestWakeTurnOneBreathWithoutACommandReplies(t *testing.T) {
	turn, asker, events, _ := newTurn(t, turnSetup{
		verify: true, heard: "hey ambrosio", oneBreath: true, speech: commandAt,
		results: []ask.Result{
			{Status: "success", Transcription: "Hey Ambrosio."}, // a noise after the wake word
			{Status: "success", Transcription: "Apaga la radio."},
		},
	})
	turn.run(context.Background())

	if len(asker.calls) != 2 || asker.calls[1].Continuation != nil || asker.calls[1].TTSText != "¿Sí?" || asker.continued[1] {
		t.Fatalf("turns = %+v, want a one-breath turn then one with the reply", asker.calls)
	}
	if ev := events.last(); !slices.Equal(events.names(), []string{"wake"}) || ev.Text != "Apaga la radio." {
		t.Fatalf("events = %v, wake = %+v", events.names(), ev)
	}
}

func TestWakeTurnPauseGetsTheReply(t *testing.T) {
	turn, asker, events, sessions := newTurn(t, turnSetup{
		verify: true, heard: "ambrosio", oneBreath: true, speech: pause,
		results: []ask.Result{{Status: "success", Transcription: "Abre la puerta."}},
	})
	turn.run(context.Background())

	if len(asker.calls) != 1 || asker.calls[0].Continuation != nil || asker.calls[0].TTSText != "¿Sí?" {
		t.Fatalf("turns = %+v, want one with the reply", asker.calls)
	}
	if n := sessions.ActiveCount(testNode); n != 0 {
		t.Fatalf("the follow capture is still registered (%d sessions)", n)
	}
	if ev := events.last(); ev.Text != "Abre la puerta." {
		t.Fatalf("wake = %+v", ev)
	}
}

func TestWakeTurnCheckFailsOpen(t *testing.T) {
	turn, asker, events, _ := newTurn(t, turnSetup{
		verify: true, asrErr: errors.New("recognizer busy"), speech: pause,
		results: []ask.Result{{Status: "success", Transcription: "Hola."}},
	})
	turn.run(context.Background())
	if len(asker.calls) != 1 || !slices.Equal(events.names(), []string{"wake"}) {
		t.Fatalf("turns = %d, events = %v: a failed check must accept the detection", len(asker.calls), events.names())
	}
}

// TestWakeTurnWithoutTheOptions is a node with neither kws.verify nor
// kws.one_breath: no follow capture, one turn with the reply, as before them.
func TestWakeTurnWithoutTheOptions(t *testing.T) {
	turn, asker, events, _ := newTurn(t, turnSetup{results: []ask.Result{{Status: "success", Transcription: "Hola."}}})
	if turn.verifier != nil || turn.follow != nil {
		t.Fatal("the options are on")
	}
	turn.run(context.Background())
	if len(asker.calls) != 1 || asker.calls[0].Continuation != nil || asker.calls[0].TTSText != "¿Sí?" || len(asker.calls[0].Preroll) != len(turn.pre) {
		t.Fatalf("turns = %+v", asker.calls)
	}
	if ev := events.last(); !slices.Equal(events.names(), []string{"wake"}) || ev.Text != "Hola." {
		t.Fatalf("events = %v, wake = %+v", events.names(), ev)
	}
}

// TestWakeTurnInCallRefused checks the second opinion in an intercom call,
// where it hears the ring instead of a follow capture.
func TestWakeTurnInCallRefused(t *testing.T) {
	turn, asker, events, _ := newTurn(t, turnSetup{verify: true, heard: "mira el frente", inCall: true, speech: pause})
	turn.run(context.Background())
	if ev := events.last(); !slices.Equal(events.names(), []string{"wake_rejected"}) || !ev.InCall || len(asker.calls) != 0 {
		t.Fatalf("events = %v, last = %+v, turns = %d", events.names(), ev, len(asker.calls))
	}
}

// A command said with the wake word and already over when the check ran
// ("Ambrosio, cuelga" in a call: nothing follows the detection): the check's
// own transcript is the command, with no reply and no listening for another.
func TestWakeTurnCommandHeardByTheCheck(t *testing.T) {
	for _, inCall := range []bool{false, true} {
		turn, asker, events, sessions := newTurn(t, turnSetup{
			verify: true, heard: "Ambrosio cuelga.", oneBreath: true, speech: pause, inCall: inCall,
			results: []ask.Result{{Status: "success", Transcription: "cuelga.", InCall: inCall}},
		})
		turn.run(context.Background())

		if len(asker.calls) != 1 || asker.calls[0].Transcript != "cuelga." || len(asker.calls[0].Captured) == 0 || asker.calls[0].Continuation != nil {
			t.Fatalf("in call %v: turns = %+v, want one with the command in hand", inCall, asker.calls)
		}
		if ev := events.last(); !slices.Equal(events.names(), []string{"wake"}) || ev.Text != "cuelga." || ev.InCall != inCall {
			t.Fatalf("in call %v: events = %v, wake = %+v", inCall, events.names(), ev)
		}
		if n := sessions.ActiveCount(testNode); n != 0 {
			t.Fatalf("in call %v: %d sessions left on the node", inCall, n)
		}
	}
}

// Speech after the detection is still one breath: the check's transcript is
// only the start of the command, so the turn listens on as before.
func TestWakeTurnCheckTranscriptDoesNotCutOneBreath(t *testing.T) {
	turn, asker, events, _ := newTurn(t, turnSetup{
		verify: true, heard: "ambrosio enciende", oneBreath: true, speech: commandAt,
		results: []ask.Result{{Status: "success", Transcription: "Ambrosio, enciende la luz del patio."}},
	})
	turn.run(context.Background())
	if len(asker.calls) != 1 || asker.calls[0].Continuation == nil {
		t.Fatalf("turns = %+v, want the one-breath turn", asker.calls)
	}
	if ev := events.last(); ev.Text != "enciende la luz del patio." {
		t.Fatalf("wake = %+v", ev)
	}
}

// Told to stop while it waited for the node, the turn does not ask for it again.
func TestWakeTurnStoppedWhileItWaitsForTheNode(t *testing.T) {
	turn, asker, events, sessions := newTurn(t, turnSetup{verify: true, heard: "ambrosio apaga la luz", oneBreath: true, speech: commandAt})
	b := brain.New(nil)
	h := &brain.NodeHandle{Audio: &audionode.Stub{}}
	b.RegisterNode(testNode, h)
	clip, err := b.Acquire(context.Background(), testNode, focus.Claim{Use: focus.Clip})
	if err != nil {
		t.Fatal(err)
	}
	defer clip.Release()
	turn.talk = b.Detect(h, false, false)
	go func() {
		for h.Focus.Waiting() == 0 {
			time.Sleep(time.Millisecond)
		}
		h.Focus.Stop(func(u focus.Use) bool { return u == focus.Woken }, true)
	}()
	turn.run(context.Background())
	if got := events.names(); !slices.Equal(got, []string{"wake"}) || len(asker.calls) != 0 {
		t.Fatalf("events = %v, turns = %d", got, len(asker.calls))
	}
	if ev := events.last(); ev.Status != "stopped" || ev.Text != "" || !ev.AutoAsk {
		t.Fatalf("wake = %+v", ev)
	}
	if n := sessions.ActiveCount(testNode); n != 0 {
		t.Fatalf("the follow capture is still registered (%d sessions)", n)
	}
}

// windowASR notes how much audio it is given.
type windowASR struct {
	fakeASR
	samples int
}

func (f *windowASR) TranscribeSamples(_ context.Context, x []float32, _ int, _ ai.JobOptions) (string, error) {
	f.samples = len(x)
	return f.text, nil
}

// A room that had to wait for a louder one checks the wake word it heard, not
// what was said while it waited: half a command is not one in hand.
func TestWakeTurnChecksNoMoreForHavingWaited(t *testing.T) {
	turn, _, _, _ := newTurn(t, turnSetup{verify: true, heard: "ambrosio", speech: commandAt})
	asr := &windowASR{fakeASR: fakeASR{text: "ambrosio"}}
	turn.verifier = ai.NewWakeVerifier(asr, turn.node.KWS.Verify, "es", 10)
	var rooms wakeflow.Rooms
	now := time.Now()
	louder := rooms.Heard("kitchen", now.Add(-time.Second), now, -10, wakeflow.Seat{}, 0)
	turn.claim = rooms.Heard(testNode, now.Add(-time.Second), now, -30, wakeflow.Seat{}, 0)
	time.AfterFunc(50*time.Millisecond, louder.Done)
	turn.run(context.Background())
	if want := len(turn.pre) + turn.postroll; asr.samples != want {
		t.Fatalf("the check was given %d samples, want %d", asr.samples, want)
	}
}

// A command far quieter than the wake word (shouted, or a door slammed with it)
// is still listened to: whole when the check read only its start, and without a
// reply over it when it read none of it.
func TestWakeTurnQuietCommandIsNotCut(t *testing.T) {
	for heard, speech := range map[string]func(int) bool{
		"ambrosio en": commandAt,                              // over within the window
		"ambrosio":    func(ms int) bool { return ms >= 400 }, // still going on after it
	} {
		turn, asker, events, _ := newTurn(t, turnSetup{
			verify: true, heard: heard, oneBreath: true, speech: speech,
			results: []ask.Result{{Status: "success", Transcription: "Ambrosio, enciende la luz."}},
		})
		for i := range turn.pre {
			turn.pre[i] = 0.5 // the capture after it is silence, to the level
		}
		turn.run(context.Background())
		if len(asker.calls) != 1 || asker.calls[0].Continuation == nil {
			t.Fatalf("check heard %q: turns = %+v, want the one-breath turn only", heard, asker.calls)
		}
		if ev := events.last(); ev.Text != "enciende la luz." {
			t.Fatalf("check heard %q: wake = %+v", heard, ev)
		}
	}
}

// Two devices hear the same wake word, one of them from another room: the one
// that heard it loudest answers, and the other drops its turn without an event.
func TestWakeTurnTheNearestDeviceAnswers(t *testing.T) {
	setup := turnSetup{verify: true, heard: "ambrosio", oneBreath: true, speech: commandAt,
		results: []ask.Result{{Status: "success", Transcription: "Ambrosio, enciende la luz."}}}
	far, farAsk, farEvents, farSessions := newTurn(t, setup)
	near, nearAsk, nearEvents, _ := newTurn(t, setup)
	misheard, misheardAsk, _, _ := newTurn(t, turnSetup{verify: true, heard: "la alfombra", oneBreath: true, speech: commandAt})
	var rooms wakeflow.Rooms
	for _, d := range []struct {
		turn  *wakeTurn
		id    string
		level float32
	}{{far, "far", 0.02}, {near, "near", 0.3}, {misheard, "misheard", 0.9}} {
		d.turn.node.NodeID = d.id
		for i := range d.turn.pre {
			d.turn.pre[i] = d.level
		}
		now := time.Now()
		d.turn.claim = rooms.Heard(d.id, now.Add(-wakeflow.RoomsWindow), now, wakeflow.WakeLevel(d.turn.pre), wakeflow.Seat{}, wakeflow.RoomsHold)
		// What follows the detection arrives as it is said.
		d.turn.sessions.Remove(d.turn.follow)
		d.turn.follow = session.New("wake-live", testNode)
		d.turn.follow.StartContinuation()
		d.turn.sessions.Add(d.turn.follow)
		follow := d.turn.follow
		time.AfterFunc(100*time.Millisecond, func() {
			follow.FeedPCM(make([]float32, wakeflow.Samples(wakeflow.FollowWindow)), false)
		})
	}

	var wg sync.WaitGroup
	for _, turn := range []*wakeTurn{far, near, misheard} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			turn.run(context.Background())
		}()
		time.Sleep(time.Millisecond) // the far one is heard first
	}
	wg.Wait()
	if len(nearAsk.calls) != 1 || !slices.Equal(nearEvents.names(), []string{"wake"}) || len(misheardAsk.calls) != 0 {
		t.Fatalf("the nearest device: %d turns, events %v", len(nearAsk.calls), nearEvents.names())
	}
	if len(farAsk.calls) != 0 || len(farEvents.names()) != 0 || farSessions.ActiveCount(testNode) != 0 {
		t.Fatalf("the far device: %d turns, events %v, %d sessions left", len(farAsk.calls), farEvents.names(), farSessions.ActiveCount(testNode))
	}
}

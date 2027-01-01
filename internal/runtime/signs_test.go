package runtime

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"gocalis/internal/ask"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/focus"
)

// lamp is a node that keeps the signs it was given.
type lamp struct {
	audionode.Stub
	shown []audionode.Sign
}

func (l *lamp) Indicate(sign audionode.Sign) { l.shown = append(l.shown, sign) }

func (l *lamp) expect(t *testing.T, what string, want ...audionode.Sign) {
	t.Helper()
	if !slices.Equal(l.shown, want) {
		t.Errorf("%s: shown %v, want %v", what, l.shown, want)
	}
	l.shown = nil
}

const (
	off       = audionode.SignOff
	listening = audionode.SignListening
	thinking  = audionode.SignThinking
)

// lampRig is a node with a light, and a step that does something and then has the
// light follow.
func lampRig(t *testing.T) (b *brain.Brain, h *brain.NodeHandle, l *lamp, step func(what string, do func(), want ...audionode.Sign)) {
	t.Helper()
	l = &lamp{}
	b, h = brain.New(nil), &brain.NodeHandle{Audio: l}
	b.RegisterNode(testNode, h)
	s := newSigns(l)
	return b, h, l, func(what string, do func(), want ...audionode.Sign) {
		t.Helper()
		do()
		s.follow(h.Sign)
		l.expect(t, what, want...)
	}
}

func TestSignsOfAConversation(t *testing.T) {
	b, h, _, step := lampRig(t)
	ctx := context.Background()
	var c *brain.Conversation
	step("the wake word", func() { c = b.Detect(h, false, true) }, listening)
	step("it stands, one breath", func() { _ = c.Take(ctx, 0) })
	step("the command", c.Listens)
	step("the recognizer", c.Thinks, thinking)
	step("the client", c.Await)
	step("a question back", func() { c, _ = b.Ask(ctx, testNode, c.ID, 0, false) }, off)
	step("the answer to it", c.Listens, listening)
	step("nothing said", c.Close, off)
	step("the wake word again", func() { c = b.Detect(h, false, true) }, listening)
	step("another room answers", c.End, off)
}

func TestSignsOfAnAnnouncement(t *testing.T) {
	b, _, _, step := lampRig(t)
	var turn *brain.Turn
	step("something nobody asked for", func() { turn, _ = b.Acquire(context.Background(), testNode, focus.Claim{}) })
	step("its end", turn.Release)
}

func TestSignsOfACommandInACall(t *testing.T) {
	b, h, _, step := lampRig(t)
	call, _ := b.Acquire(context.Background(), testNode, focus.Claim{Use: focus.Call})
	b.EnterCall(testNode, "call", nil, struct{ brain.CallLine }{})
	c := b.Detect(h, true, true)
	_ = c.Take(context.Background(), 0)
	step("in the call", c.Listens)
	step("the command", c.Await)
	step("the call it ended", call.Release)
}

func TestSignsRefuse(t *testing.T) {
	l := &lamp{}
	b, h := brain.New(nil), &brain.NodeHandle{Audio: l}
	b.RegisterNode(testNode, h)
	s := newSigns(l)
	c := b.Detect(h, false, true)
	s.follow(h.Sign)
	s.refuse(c.End)
	s.follow(h.Sign)
	l.expect(t, "refused", listening, audionode.SignRefused)
	s.close()
	b.Detect(h, false, true)
	s.follow(h.Sign)
	l.expect(t, "after the node is gone")
}

func TestSignsGiveUpOnAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, h, _, step := lampRig(t)
		c := b.Detect(h, false, false)
		step("waiting", func() { _ = c.Take(context.Background(), 0); c.Await() }, thinking)
		step("still", func() { time.Sleep(brain.AnswerWait - time.Second) })
		step("no answer came", func() { time.Sleep(2 * time.Second); synctest.Wait() }, off)
	})
}

func TestSignsOfANodeWithoutALight(t *testing.T) {
	s := newSigns(&audionode.Stub{})
	s.follow(func() audionode.Sign { return listening })
	s.refuse(func() {})
}

func TestWakeTurnShowsHowItEnded(t *testing.T) {
	for name, tc := range map[string]struct {
		heard  string
		result ask.Result
		want   []audionode.Sign
	}{
		"refused":   {heard: "la ambrosía", want: []audionode.Sign{audionode.SignRefused}},
		"a command": {heard: "ambrosio", result: ask.Result{Status: "success", Transcription: "apaga la luz"}, want: []audionode.Sign{thinking}},
		"silence":   {heard: "ambrosio", result: ask.Result{Status: "silence_timeout"}},
	} {
		t.Run(name, func(t *testing.T) {
			turn, _, _, _ := newTurn(t, turnSetup{verify: true, heard: tc.heard, speech: pause, results: []ask.Result{tc.result}})
			l := &lamp{}
			turn.signs = newSigns(l)
			b, h := brain.New(nil), &brain.NodeHandle{Audio: l}
			b.RegisterNode(testNode, h)
			turn.talk = b.Detect(h, false, false)
			turn.run(context.Background())
			turn.signs.follow(h.Sign)
			l.expect(t, name, tc.want...)
		})
	}
}

package runtime

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"gocalis/internal/ask"
	"gocalis/internal/audionode"
	"gocalis/internal/node"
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

func TestSignsOfATurn(t *testing.T) {
	l := &lamp{}
	s := newSigns(l)
	s.wake()
	l.expect(t, "the wake word", listening)
	// One breath: the turn takes the node at once.
	s.setState(node.StateProcessing)
	s.setState(node.StateListening)
	l.expect(t, "the turn starts", off, listening)
	s.setState(node.StateProcessing)
	s.setState(node.StateIdle)
	s.done(true)
	if last := l.shown[len(l.shown)-1]; last != thinking {
		t.Errorf("after the command: %v, want thinking to stay", l.shown)
	}
	l.shown = nil
	// The answer.
	s.setState(node.StateProcessing)
	s.setState(node.StateSpeaking)
	s.setState(node.StateIdle)
	l.expect(t, "the answer", off)
}

func TestSignsOfAnAnnouncement(t *testing.T) {
	l := &lamp{}
	s := newSigns(l)
	s.setState(node.StateProcessing)
	s.setState(node.StateSpeaking)
	s.setState(node.StateIdle)
	l.expect(t, "something nobody asked for")
}

func TestSignsOfACommandInACall(t *testing.T) {
	l := &lamp{}
	s := newSigns(l)
	s.setState(node.StateIntercom)
	s.done(true)
	s.setState(node.StateIdle)
	l.expect(t, "the call it ended")
}

func TestSignsEndWithTheNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lamp{}
		s := newSigns(l)
		s.done(true)
		l.expect(t, "a command", thinking)
		s.close()
		time.Sleep(answerWait + time.Second)
		synctest.Wait()
		l.expect(t, "after the node is gone")
	})
}

func TestSignsWithoutACommand(t *testing.T) {
	l := &lamp{}
	s := newSigns(l)
	s.wake()
	s.refuse()
	l.expect(t, "refused", listening, audionode.SignRefused)
	s.wake()
	s.done(false)
	l.expect(t, "nothing said", listening, off)
}

func TestSignsGiveUpOnAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &lamp{}
		s := newSigns(l)
		s.done(true)
		time.Sleep(answerWait - time.Second)
		synctest.Wait()
		l.expect(t, "waiting", thinking)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		l.expect(t, "no answer came", off)
	})
}

func TestSignsOfANodeWithoutALight(t *testing.T) {
	s := newSigns(&audionode.Stub{})
	s.wake()
	s.refuse()
	s.done(true)
	s.setState(node.StateSpeaking)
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
			turn.run(context.Background())
			l.expect(t, name, tc.want...)
			turn.signs.close()
		})
	}
}

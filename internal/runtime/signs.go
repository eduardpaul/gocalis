package runtime

import (
	"sync"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/node"
)

// answerWait is how long after a command the node shows that the answer is on
// the way. Whoever answers does so with a turn of its own (a tts), and may not
// answer at all.
const answerWait = 20 * time.Second

// signs works out what a node shows (audionode.Indicator) from its state and
// its wake word's turn. The state alone does not tell: the node is IDLE while
// the wake word is checked and while the assistant works on its answer.
type signs struct {
	show func(audionode.Sign) // nil: the node has nothing to show it with

	mu       sync.Mutex
	state    node.NodeState
	detected bool        // the wake word was heard, and its turn has not taken the node yet
	waiting  *time.Timer // a command was heard and not answered yet; nil otherwise
	shown    audionode.Sign
}

func newSigns(audio audionode.AudioNode) *signs {
	s := &signs{state: node.StateIdle, shown: audionode.SignOff}
	if indicator, ok := audio.(audionode.Indicator); ok {
		s.show = indicator.Indicate
	}
	return s
}

// setState follows the node's state.
func (s *signs) setState(state node.NodeState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
	if state != node.StateIdle {
		s.detected = false
	}
	if state != node.StateIdle && state != node.StateProcessing {
		s.stopWaiting()
	}
	s.update()
}

// wake: the wake word was heard, and what follows it is being listened to.
func (s *signs) wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.detected = true
	s.stopWaiting()
	s.update()
}

// refuse: the second opinion did not hear the wake word.
func (s *signs) refuse() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.detected = false
	if s.show != nil {
		s.show(audionode.SignRefused)
	}
	s.shown = audionode.SignOff
	s.update()
}

// done: the wake word's turn is over, with a command somebody is to answer or
// without one.
func (s *signs) done(command bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.detected = false
	s.stopWaiting()
	if command {
		var timer *time.Timer
		timer = time.AfterFunc(answerWait, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.waiting == timer {
				s.waiting = nil
				s.update()
			}
		})
		s.waiting = timer
	}
	s.update()
}

func (s *signs) stopWaiting() {
	if s.waiting != nil {
		s.waiting.Stop()
		s.waiting = nil
	}
}

func (s *signs) update() {
	sign := audionode.SignOff
	switch s.state {
	case node.StateListening:
		sign = audionode.SignListening
	case node.StateProcessing:
		sign = audionode.SignThinking
	case node.StateIdle:
		if s.detected {
			sign = audionode.SignListening
		} else if s.waiting != nil {
			sign = audionode.SignThinking
		}
	}
	if s.show != nil && sign != s.shown {
		s.show(sign)
	}
	s.shown = sign
}

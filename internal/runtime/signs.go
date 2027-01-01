package runtime

import (
	"sync"

	"gocalis/internal/audionode"
)

// signs is what a node shows (audionode.Indicator): what its conversation tells
// (brain.NodeHandle.Sign), and for a moment that a wake word was refused.
type signs struct {
	mu    sync.Mutex
	show  func(audionode.Sign) // nil: the node has nothing to show it with
	shown audionode.Sign
}

func newSigns(audio audionode.AudioNode) *signs {
	s := &signs{shown: audionode.SignOff}
	if indicator, ok := audio.(audionode.Indicator); ok {
		s.show = indicator.Indicate
	}
	return s
}

// follow shows what there is to show now.
func (s *signs) follow(now func() audionode.Sign) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sign := now(); s.show != nil && sign != s.shown {
		s.show(sign)
		s.shown = sign
	}
}

// refuse shows that the second opinion did not hear the wake word, as the last
// thing of a conversation that end ends.
func (s *signs) refuse(end func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	end()
	if s.show != nil {
		s.show(audionode.SignRefused)
	}
	s.shown = audionode.SignOff // the node puts it out itself
}

// close: the node is gone, and nothing is shown from here on.
func (s *signs) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.show = nil
}

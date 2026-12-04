// Package session models a single voice interaction turn as an explicit finite
// state machine. Each Session owns its own capture buffer and barge-in signaling,
// so multiple turns can run concurrently on the same node without sharing mutable
// per-turn state. A Registry fans captured microphone audio out to every active
// session on a node.
package session

import (
	"sync"
	"time"
)

// State is a stage in a turn's lifecycle.
type State string

const (
	// StatePrompting: the node is playing the TTS prompt (barge-in may be armed).
	StatePrompting State = "PROMPTING"
	// StateListening: capturing the user's spoken response.
	StateListening State = "LISTENING"
	// StateProcessing: running ASR / speaker-ID on the captured audio.
	StateProcessing State = "PROCESSING"
	// StateDone: the turn has completed (terminal).
	StateDone State = "DONE"
)

// capturePreRoll is how much audio before the VAD first calls it speech a
// capture keeps. Silero needs 0.25 s of speech, plus its window, before it
// says so, so a shorter pre-roll cuts a soft first syllable ("apaga" heard as
// "paga").
const capturePreRoll = 16000 / 2

// Session owns the per-turn state for one interaction: an explicit lifecycle
// FSM, an isolated capture buffer, and barge-in signaling. It is safe for
// concurrent use.
type Session struct {
	ID     string
	NodeID string

	mu            sync.Mutex
	state         State
	captureActive bool
	captured      []float32
	preRoll       []float32
	speechStarted time.Time
	lastSpeech    time.Time

	// fed counts the samples fed since capture started, and speechRuns the
	// stretches of them the VAD called speech ([start, end) in samples).
	fed        int
	speechRuns [][2]int

	barged     bool
	bargeArmed bool
	bargeCh    chan struct{}
}

// New creates a Session in the Prompting state.
func New(id, nodeID string) *Session {
	return &Session{ID: id, NodeID: nodeID, state: StatePrompting}
}

// State returns the current lifecycle state.
func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *Session) setState(st State) {
	s.mu.Lock()
	s.state = st
	s.mu.Unlock()
}

// ToListening transitions the session into the capture phase.
func (s *Session) ToListening() { s.setState(StateListening) }

// ToProcessing transitions the session into the post-capture analysis phase.
func (s *Session) ToProcessing() { s.setState(StateProcessing) }

// ToDone marks the session terminal.
func (s *Session) ToDone() { s.setState(StateDone) }

// ArmBargeIn enables barge-in detection and returns a channel that receives a
// single signal the first time speech is fed to the session.
func (s *Session) ArmBargeIn() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bargeCh = make(chan struct{}, 1)
	s.bargeArmed = true
	s.barged = false
	return s.bargeCh
}

// DisarmBargeIn disables barge-in detection.
func (s *Session) DisarmBargeIn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bargeArmed = false
	s.bargeCh = nil
	return s.barged
}

// StartCapture begins accumulating speech samples, discarding any prior buffer.
func (s *Session) StartCapture() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.captureActive = true
	s.captured = nil
	s.preRoll = nil
	s.speechStarted = time.Time{}
	s.lastSpeech = time.Time{}
	s.fed = 0
	s.speechRuns = nil
}

// StartContinuation begins capturing as though speech were already under
// way: the turn picks up where the wake word left off, so everything fed from
// now on is kept (nothing is held back as pre-roll) and the end of the turn
// is the first long enough silence from now on.
func (s *Session) StartContinuation() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.captureActive = true
	s.captured = nil
	s.preRoll = nil
	s.speechStarted = now
	s.lastSpeech = now
	s.fed = 0
	s.speechRuns = nil
}

// Snapshot returns a copy of what has been captured so far, without stopping
// the capture.
func (s *Session) Snapshot() []float32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]float32(nil), s.captured...)
}

// Fed is how many samples have been fed since capture started.
func (s *Session) Fed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fed
}

// SpeechBetween is how many of the samples fed since capture started, from
// sample from up to sample to, the VAD called speech.
func (s *Session) SpeechBetween(from, to int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, run := range s.speechRuns {
		start, end := max(run[0], from), min(run[1], to)
		if end > start {
			total += end - start
		}
	}
	return total
}

// StopCapture stops accumulating samples and returns what was captured.
func (s *Session) StopCapture() []float32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.captureActive = false
	return s.captured
}

// CapturedCount returns the number of samples captured so far.
func (s *Session) CapturedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.captured)
}

// Feed delivers a detected-speech segment to the session. It signals barge-in
// (when armed) and appends to the capture buffer (when capturing).
func (s *Session) Feed(samples []float32) { s.FeedPCM(samples, true) }

// SpeechActivity reports live speech timing independently of PCM accumulation.
func (s *Session) SpeechActivity() (time.Time, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.speechStarted, s.lastSpeech
}

// FeedPCM preserves onset pre-roll and pauses, while live VAD controls endpointing.
func (s *Session) FeedPCM(samples []float32, speech bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(samples) == 0 {
		return
	}
	if speech && s.bargeArmed && !s.barged {
		s.barged = true
		s.captureActive = true
		s.captured = nil
		s.state = StateListening
		s.bargeCh <- struct{}{}
	}

	if s.captureActive {
		if speech {
			if n := len(s.speechRuns); n > 0 && s.speechRuns[n-1][1] == s.fed {
				s.speechRuns[n-1][1] += len(samples)
			} else {
				s.speechRuns = append(s.speechRuns, [2]int{s.fed, s.fed + len(samples)})
			}
		}
		s.fed += len(samples)
		if speech {
			if s.speechStarted.IsZero() {
				s.speechStarted = time.Now()
				s.captured = append(s.captured, s.preRoll...)
				s.preRoll = nil
			}
			s.lastSpeech = time.Now()
		}
		if s.speechStarted.IsZero() {
			s.preRoll = append(s.preRoll, samples...)
			if len(s.preRoll) > capturePreRoll {
				s.preRoll = append([]float32(nil), s.preRoll[len(s.preRoll)-capturePreRoll:]...)
			}
			return
		}
		remaining := 16000*120 - len(s.captured)
		if len(samples) > remaining {
			samples = samples[:remaining]
		}
		s.captured = append(s.captured, samples...)
	}
}

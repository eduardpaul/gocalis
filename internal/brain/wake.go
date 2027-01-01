package brain

import (
	"context"
	"log"
	"slices"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/wakeflow"
)

// saidKept is how long what was said is remembered: the recognizer may still be
// on an utterance of that time (kws.asr_fallback).
const saidKept = time.Minute

// saying is a text gocalis says out loud somewhere.
type saying struct {
	text  string
	began time.Time
	ended time.Time // zero while it is being said
}

// Saying tells that text is being said on some node, until the returned function
// is called: a microphone that hears it may take it for the wake word.
func (b *Brain) Saying(text string) (ended func()) {
	b.saidMu.Lock()
	defer b.saidMu.Unlock()
	now := time.Now()
	b.said = slices.DeleteFunc(b.said, func(s *saying) bool { return !s.ended.IsZero() && now.Sub(s.ended) > saidKept })
	if text == "" {
		return func() {}
	}
	s := &saying{text: text, began: now}
	b.said = append(b.said, s)
	return func() {
		b.saidMu.Lock()
		defer b.saidMu.Unlock()
		s.ended = time.Now()
	}
}

// SayingFrom is Saying for a text whose audio is still being made: it is said
// from the moment src, which is to be played in its place, gives any. ended must
// be called once that is no longer read.
func (b *Brain) SayingFrom(src audionode.PCM16Source, text string) (playing audionode.PCM16Source, ended func()) {
	return b.sayingFrom(src, text, func() {})
}

// sayingFrom is SayingFrom that calls begun too, from that moment.
func (b *Brain) sayingFrom(src audionode.PCM16Source, text string, begun func()) (playing audionode.PCM16Source, ended func()) {
	s := &saidSource{PCM16Source: src, begin: func() func() { begun(); return b.Saying(text) }}
	return s, func() {
		if s.ended != nil {
			s.ended()
		}
	}
}

type saidSource struct {
	audionode.PCM16Source
	begin func() (ended func())
	ended func() // nil until there was audio
}

func (s *saidSource) ReadPCM16(ctx context.Context, chunkSize int) ([]int16, error) {
	chunk, err := s.PCM16Source.ReadPCM16(ctx, chunkSize)
	if len(chunk) > 0 && s.ended == nil {
		s.ended = s.begin()
	}
	return chunk, err
}

// SaidBetween is what gocalis was saying, in any room, between from and to.
func (b *Brain) SaidBetween(from, to time.Time) []string {
	b.saidMu.Lock()
	defer b.saidMu.Unlock()
	var texts []string
	for _, s := range b.said {
		if !s.began.After(to) && (s.ended.IsZero() || !s.ended.Before(from)) {
			texts = append(texts, s.text)
		}
	}
	return texts
}

// WakeHeard enters a wake word nodeID heard between from and to, level dBFS
// loud: of the nodes that heard the same one, the claims let one answer. Only
// where another node has its wake word on is it waited for. hearsItself tells that
// the node's microphone has what its speaker plays, which in a call is the others'
// wake words.
func (b *Brain) WakeHeard(nodeID string, from, to time.Time, level float64, hearsItself bool) *wakeflow.Claim {
	hold := time.Duration(0)
	b.nodesMutex.RLock()
	for id, h := range b.nodes {
		if id != nodeID && h.WakeOn() {
			hold = wakeflow.RoomsHold
		}
	}
	b.nodesMutex.RUnlock()
	log.Printf("[Node:%s] Wake word heard at %.0f dBFS\n", nodeID, level)
	b.callsMu.RLock()
	seat := wakeflow.Seat{Call: b.calls[nodeID].call, HearsCall: hearsItself}
	b.callsMu.RUnlock()
	return b.rooms.Heard(nodeID, from, to, level, seat, hold)
}

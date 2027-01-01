// Package hostmix is a speaker output that mixes in gocalis, for every device
// that takes one stream of audio: a sound card, a camera, a phone room, a
// satellite.
package hostmix

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
	"time"

	"gocalis/internal/audio"
	"gocalis/internal/audionode"
)

// Sink is the device: it pulls audio from src at the pace it plays, and returns
// once the last of it was heard. audionode.AudioNode is one.
type Sink interface {
	PlayStream(ctx context.Context, src audionode.PCM16Source) error
}

const (
	// fade is how long a sound takes to go when it is paused or stopped under
	// others, and to come back.
	fade = 20 * time.Millisecond
	// mixFrame is the most that is mixed at once of several sounds, so that a
	// change of level is heard soon.
	mixFrame = 20 * time.Millisecond
	// grace is how long the others wait for a sound that has nothing ready. It
	// is left out of what is played next then, as silence.
	grace = 10 * time.Millisecond
)

// Mixer is the audionode.Output of one device. The device has one stream open
// for as long as anything plays. A sound that plays alone is passed on as it is,
// read when the device asks for it: mixing costs it nothing.
type Mixer struct {
	sink   Sink
	gainDb float32 // the device's output gain

	mu       sync.Mutex
	tracks   [audionode.Tracks]ramp
	playing  []*playback // what sounds, paused ones too
	draining []*playback // read to their end, and on their way out of the speaker
	stream   *stream     // nil while nothing plays
	running  bool        // run is going

	// ready tells the stream that something changed.
	ready chan struct{}

	// until is when all that was handed to the device has been heard, and loud
	// the same of what was not silent. sounding: the last of it was not.
	until, loud time.Time
	sounding    bool
}

var _ audionode.Output = (*Mixer)(nil)

// New is the output of sink, which gets everything gainDb louder.
func New(sink Sink, gainDb float32) *Mixer {
	m := &Mixer{sink: sink, gainDb: gainDb, ready: make(chan struct{}, 1)}
	for i := range m.tracks {
		m.tracks[i] = ramp{level: 1, target: 1}
	}
	return m
}

// Play implements audionode.Output.
func (m *Mixer) Play(t audionode.Track, src audionode.PCM16Source, o audionode.PlayOptions) audionode.Playback {
	ctx, cancel := context.WithCancel(context.Background())
	p := &playback{
		m: m, track: t, src: src, rate: src.SampleRate(), tap: o.Tap,
		ctx: ctx, cancel: cancel,
		need: make(chan struct{}, 1), over: make(chan struct{}), done: make(chan struct{}),
		fade: ramp{level: 1, target: 1},
	}
	if p.rate <= 0 {
		p.err = fmt.Errorf("invalid sample rate %d", p.rate)
		p.ended = true
		cancel()
		close(p.done)
		return p
	}
	go p.feed()
	m.mu.Lock()
	m.playing = append(m.playing, p)
	m.start()
	m.mu.Unlock()
	m.changed()
	return p
}

// SetGain implements audionode.Output.
func (m *Mixer) SetGain(t audionode.Track, db float64, over time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.ContainsFunc(m.playing, func(p *playback) bool { return p.track == t && !p.paused }) {
		over = 0 // nobody hears it change
	}
	m.tracks[t].to(math.Pow(10, db/20), over)
}

// Audible implements audionode.Output.
func (m *Mixer) Audible() (bool, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stream != nil && m.sounding || time.Now().Before(m.loud), m.loud
}

// changed wakes the stream.
func (m *Mixer) changed() {
	select {
	case m.ready <- struct{}{}:
	default:
	}
}

// start opens the device's stream unless it is open. m.mu is held.
func (m *Mixer) start() {
	if !m.running {
		m.running = true
		go m.run()
	}
}

// run plays streams on the device until nothing is left to play.
func (m *Mixer) run() {
	for {
		m.mu.Lock()
		rate := 0
		for _, p := range m.playing {
			if !p.paused {
				rate = max(rate, p.rate)
			}
		}
		if rate == 0 {
			m.running = false
			m.mu.Unlock()
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		s := &stream{m: m, rate: rate, cancel: cancel}
		m.stream = s
		for _, p := range m.playing {
			if !p.paused {
				p.join(s)
			}
		}
		m.mu.Unlock()

		err := m.sink.PlayStream(ctx, s)
		cancel()

		m.mu.Lock()
		m.stream = nil
		m.sounding = false
		if now := time.Now(); m.loud.After(now) {
			m.loud = now
		}
		if m.until.After(time.Now()) {
			m.until = time.Now()
		}
		if s.cut && err != nil {
			err = context.Canceled
		}
		for _, p := range m.draining {
			p.end(err)
		}
		m.draining = nil
		if !s.cut && !s.ended {
			// The device failed, or takes no more. What came too late for this
			// stream gets one of its own.
			for _, p := range m.playing {
				if !p.paused && p.in == s {
					p.end(err)
				}
			}
		}
		m.playing = slices.DeleteFunc(m.playing, func(p *playback) bool { return p.ended })
		m.mu.Unlock()
	}
}

// stream is what the device pulls its audio from.
type stream struct {
	m      *Mixer
	rate   int
	cancel context.CancelFunc
	ended  bool // the device was told that it is over
	cut    bool // it was cancelled with its only sound
}

func (s *stream) SampleRate() int { return s.rate }

func (s *stream) ReadPCM16(ctx context.Context, size int) ([]int16, error) {
	if size <= 0 {
		return nil, errors.New("chunk size must be positive")
	}
	var late *time.Timer // runs while some have audio and others do not
	defer func() {
		if late != nil {
			late.Stop()
		}
	}()
	patient := true
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunk, taps, wait, err := s.mix(size, patient)
		if len(chunk) > 0 {
			for _, tap := range taps {
				tap(slices.Clone(chunk))
			}
		}
		if len(chunk) > 0 || err != nil {
			return chunk, err
		}
		var timeout <-chan time.Time
		if wait {
			if late == nil {
				late = time.NewTimer(grace)
			}
			timeout = late.C
		}
		select {
		case <-s.m.ready:
		case <-timeout:
			patient = false
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// mix is the next chunk of the stream, io.EOF when nothing plays any more. With
// neither, something has to be waited for; wait tells that there is audio of
// others, so not for long. patient: sounds that have nothing ready are still
// waited for.
func (s *stream) mix(size int, patient bool) (chunk []int16, taps []func([]int16), wait bool, err error) {
	m := s.m
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case s.cut:
		return nil, nil, false, context.Canceled
	case s.ended:
		return nil, nil, false, io.EOF
	}

	var active []*playback
	var failed error
	for _, p := range m.playing {
		if !p.paused {
			p.join(s)
		}
		switch {
		case p.paused:
		case p.exhausted():
			if p.srcErr != nil {
				failed = p.srcErr
				p.end(p.srcErr)
			} else {
				m.draining = append(m.draining, p)
				p.draining = true
			}
		case p.leaving != stay && p.fade.level == 0, p.leaving != stay && p.available() == 0:
			p.leave()
		default:
			active = append(active, p)
		}
	}
	m.playing = slices.DeleteFunc(m.playing, func(p *playback) bool { return p.ended || p.draining })
	if len(active) == 0 {
		s.ended = true
		if failed != nil {
			return nil, nil, false, failed // the device drops what it still has
		}
		return nil, nil, false, io.EOF
	}
	// What was read to its end is heard to its end while others play on.
	for _, p := range m.draining {
		if !p.timed {
			p.timed = true
			time.AfterFunc(time.Until(p.until), func() { m.heardOut(p) })
		}
	}
	alone := len(active) == 1
	if !alone {
		size = min(size, max(1, s.rate*int(mixFrame/time.Millisecond)/1000))
	}

	have, lacking := false, false
	for _, p := range active {
		p.ask(size)
		n := p.available()
		have = have || n > 0
		lacking = lacking || n < size && !p.eof
	}
	if !have || !alone && lacking && patient {
		return nil, nil, have, nil
	}

	first := active[0]
	if alone && first.fade.still(1) && m.tracks[first.track].still(1) {
		chunk = audio.ApplyGainPCM16(first.take(size), m.gainDb)
	} else {
		chunk = m.sum(active, size, s.rate)
	}
	now := time.Now()
	if m.until.Before(now) {
		m.until = now
	}
	m.until = m.until.Add(samples(len(chunk), s.rate))
	m.sounding = false
	for _, p := range active {
		if p.took {
			p.until = m.until
		}
		if p.tap != nil {
			taps = append(taps, p.tap)
		}
		m.sounding = m.sounding || p.took && m.tracks[p.track].level > 0
	}
	if m.sounding {
		m.loud = m.until
	}
	// Of several, the next chunk is read ahead; one alone is asked when the
	// device wants it, which keeps a call as close as it is.
	for _, p := range active {
		if alone {
			p.want = 0
		} else {
			p.ask(size)
		}
	}
	return chunk, taps, false, nil
}

// sum mixes up to size samples of the given sounds. m.mu is held.
func (m *Mixer) sum(active []*playback, size, rate int) []int16 {
	mixed := make([]float64, 0, size)
	var tracks [audionode.Tracks][]float64 // the levels of each, sample by sample
	for _, p := range active {
		pcm := p.take(size)
		if len(pcm) > len(mixed) {
			mixed = mixed[:len(pcm)]
		}
		if tracks[p.track] == nil {
			tracks[p.track] = m.tracks[p.track].next(size, rate)
		}
		own := p.fade.next(len(pcm), rate)
		for i, v := range pcm {
			mixed[i] += float64(v) * tracks[p.track][i] * own[i]
		}
	}
	gain := math.Pow(10, float64(m.gainDb)/20)
	out := make([]int16, len(mixed))
	for i, v := range mixed {
		out[i] = int16(min(max(v*gain, math.MinInt16), math.MaxInt16))
	}
	return out
}

// heardOut ends a sound that played out under others.
func (m *Mixer) heardOut(p *playback) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := slices.Index(m.draining, p); i >= 0 && m.stream != nil && !m.stream.ended {
		m.draining = slices.Delete(m.draining, i, i+1)
		p.end(nil)
	}
}

func samples(n, rate int) time.Duration {
	return time.Duration(n) * time.Second / time.Duration(rate)
}

// ramp is a level on its way to another.
type ramp struct {
	level, target float64
	perSecond     float64
}

func (r *ramp) to(target float64, over time.Duration) {
	r.target = target
	if over <= 0 {
		r.level = target
		return
	}
	r.perSecond = math.Abs(target-r.level) / over.Seconds()
}

// still tells whether it is at level and stays there.
func (r *ramp) still(level float64) bool { return r.level == level && r.target == level }

// next is its level at each of the next n samples.
func (r *ramp) next(n, rate int) []float64 {
	out := make([]float64, n)
	step := r.perSecond / float64(rate)
	for i := range out {
		if r.level < r.target {
			r.level = min(r.target, r.level+step)
		} else if r.level > r.target {
			r.level = max(r.target, r.level-step)
		}
		out[i] = r.level
	}
	return out
}

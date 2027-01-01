package hostmix

import (
	"context"
	"io"
	"slices"
	"time"

	"gocalis/internal/audio"
	"gocalis/internal/audionode"
)

// leaving is what becomes of a sound once it has faded out.
type leaving int

const (
	stay leaving = iota
	toPause
	toStop
)

// playback is one sound of a Mixer. The mixer's lock guards all of it that is
// not set once.
type playback struct {
	m     *Mixer
	track audionode.Track
	src   audionode.PCM16Source
	rate  int
	tap   func([]int16)

	ctx    context.Context // ends with the sound: its source is read on it
	cancel context.CancelFunc
	need   chan struct{} // tells feed that want changed
	over   chan struct{} // closed by end
	done   chan struct{} // closed once feed is done too

	want   int     // how much feed is to have in buf
	buf    []int16 // read and not taken, at the source's rate
	eof    bool    // nothing more comes
	srcErr error   // why, when the source failed

	// At another rate than the stream's: out is what was converted and not taken.
	filter    *audio.LowPass
	resampler *audio.PCMResampler
	out       []int16
	flushed   bool
	in        *stream // what it plays on, or did
	to        int     // that one's rate

	fade     ramp
	leaving  leaving
	paused   bool
	draining bool
	timed    bool // its end is, while draining
	ended    bool
	err      error

	took  bool          // the last chunk had some of it
	taken time.Duration // how much the device got
	until time.Time     // when that has been heard
	heard time.Duration // how much was, once it has ended
}

// feed reads the source, as much as is asked for.
func (p *playback) feed() {
	defer func() {
		<-p.over
		close(p.done)
	}()
	for {
		select {
		case <-p.need:
		case <-p.ctx.Done():
			return
		}
		for {
			p.m.mu.Lock()
			short := p.want - len(p.buf)
			p.m.mu.Unlock()
			if short <= 0 || p.ctx.Err() != nil {
				break
			}
			chunk, err := p.src.ReadPCM16(p.ctx, short)
			p.m.mu.Lock()
			p.buf = append(p.buf, chunk...)
			if err != nil {
				p.eof = true
				if err != io.EOF {
					p.srcErr = err
				}
			}
			p.m.mu.Unlock()
			p.m.changed()
			if err != nil {
				return
			}
		}
	}
}

// join readies the sound for the stream, unless it is on it.
func (p *playback) join(s *stream) {
	if p.in == s {
		return
	}
	p.in, p.to = s, s.rate
	p.filter, p.resampler, p.out, p.flushed = nil, nil, nil, false
	if p.rate != s.rate {
		p.resampler = audio.NewPCMResampler(p.rate, s.rate)
	}
	if p.rate > s.rate {
		p.filter = audio.NewLowPass(p.rate, s.rate)
	}
}

// source is how much of the source makes n samples of the stream.
func (p *playback) source(n int) int {
	if p.resampler == nil {
		return n
	}
	return n*p.rate/p.to + 2
}

// ask has n samples of the stream read, unless they are there.
func (p *playback) ask(n int) {
	if p.eof || p.available() >= n {
		return
	}
	p.want = p.source(n)
	select {
	case p.need <- struct{}{}:
	default:
	}
}

// available is how much of the stream take can give now, about.
func (p *playback) available() int {
	if p.resampler == nil {
		return len(p.buf)
	}
	n := len(p.out) + max(0, len(p.buf)-1)*p.to/p.rate
	if p.eof && !p.flushed && n == 0 {
		n = 1
	}
	return n
}

// exhausted tells whether all of it was taken.
func (p *playback) exhausted() bool {
	return p.eof && len(p.buf) == 0 && len(p.out) == 0 && (p.resampler == nil || p.flushed)
}

// take is up to n samples of it, at the stream's rate.
func (p *playback) take(n int) []int16 {
	if p.resampler == nil {
		n = min(n, len(p.buf))
		chunk := p.buf[:n:n]
		p.buf = p.buf[n:]
		return p.count(chunk)
	}
	if len(p.out) < n {
		k := min(p.source(n-len(p.out)), len(p.buf))
		pcm := slices.Clone(p.buf[:k])
		p.buf = p.buf[k:]
		if p.filter != nil {
			pcm = p.filter.Push(pcm)
		}
		p.out = append(p.out, p.resampler.Push(pcm)...)
		if p.eof && len(p.buf) == 0 && !p.flushed {
			p.flushed = true
			p.out = append(p.out, p.resampler.Flush()...)
		}
	}
	n = min(n, len(p.out))
	chunk := p.out[:n:n]
	p.out = p.out[n:]
	return p.count(chunk)
}

func (p *playback) count(chunk []int16) []int16 {
	p.took = len(chunk) > 0
	p.taken += samples(len(chunk), p.to)
	return chunk
}

// end is called once at the end of the sound, with the lock held.
func (p *playback) end(err error) {
	if p.ended {
		return
	}
	p.heard = p.taken
	if err != nil {
		p.heard = p.heardNow()
	}
	p.ended, p.err = true, err
	p.cancel()
	close(p.over)
}

// leave carries out what the sound faded out for. The lock is held.
func (p *playback) leave() {
	switch p.leaving {
	case toPause:
		p.paused = true
		p.want = 0
	case toStop:
		p.end(context.Canceled)
	}
	p.leaving = stay
}

// Pause implements audionode.Playback.
func (p *playback) Pause() {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	if p.ended || p.draining || p.paused || p.leaving != stay {
		return
	}
	p.leaving = toPause
	p.fade.to(0, fade)
	if p.m.stream == nil || p.in != p.m.stream {
		p.leave()
	}
	p.m.changed()
}

// Resume implements audionode.Playback.
func (p *playback) Resume() {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	if p.ended || p.leaving == toStop || !p.paused && p.leaving == stay {
		return
	}
	p.leaving = stay
	p.fade.to(1, fade)
	if p.paused {
		p.paused = false
		p.m.start()
	}
	p.m.changed()
}

// Stop implements audionode.Playback.
func (p *playback) Stop() {
	m := p.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.ended {
		return
	}
	others := func(q *playback) bool { return q != p && !q.ended && !q.paused }
	switch {
	case p.paused || m.stream == nil || p.in != m.stream:
		// Nothing of it is on its way.
		p.end(context.Canceled)
		m.playing = slices.DeleteFunc(m.playing, func(q *playback) bool { return q == p })
	case !slices.ContainsFunc(m.playing, others) && !slices.ContainsFunc(m.draining, others):
		// Alone: what the device still has is dropped too.
		m.stream.cut = true
		m.stream.cancel()
		if !p.draining { // it ends with the stream
			m.playing = slices.DeleteFunc(m.playing, func(q *playback) bool { return q == p })
			m.draining = append(m.draining, p)
			p.draining = true
		}
	case p.draining:
		m.draining = slices.DeleteFunc(m.draining, func(q *playback) bool { return q == p })
		p.end(context.Canceled)
	default:
		p.leaving = toStop
		p.fade.to(0, fade)
	}
	m.changed()
}

// Heard implements audionode.Playback.
func (p *playback) Heard() time.Duration {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	if p.ended {
		return p.heard
	}
	return p.heardNow()
}

func (p *playback) heardNow() time.Duration {
	return max(0, p.taken-max(0, time.Until(p.until)))
}

// Done implements audionode.Playback.
func (p *playback) Done() <-chan struct{} { return p.done }

// Err implements audionode.Playback.
func (p *playback) Err() error {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	return p.err
}

package audio

import (
	"math"
	"sort"
	"sync"
)

// VADLevelDBFS is where the voice activity detector should hear the loudest
// moment of the wake word. Silero misses speech far below full scale; a
// capture without automatic gain control (a doorbell, a microphone across the
// room) delivers it there. Measured by Home Assistant's voice support app.
const VADLevelDBFS = -30.0

// MaxVADGain caps how far quiet audio is raised for the detector.
const MaxVADGain = 16.0

// vadFrame is one Silero window (32 ms at 16 kHz).
const vadFrame = 512

// LoudestFrameRMS is the RMS level of the loudest 32 ms frame of samples (in
// [-1, 1] units). A trailing partial frame is ignored.
func LoudestFrameRMS(samples []float32) float64 {
	loudest := 0.0
	for start := 0; start+vadFrame <= len(samples); start += vadFrame {
		total := 0.0
		for _, v := range samples[start : start+vadFrame] {
			total += float64(v) * float64(v)
		}
		loudest = math.Max(loudest, math.Sqrt(total/vadFrame))
	}
	return loudest
}

// VADGain is the gain that brings the loudest 32 ms of samples (the wake
// word) up to VADLevelDBFS: at least 1 (gain only ever raises) and at most
// MaxVADGain. Audio with no full frame gets 1.
func VADGain(samples []float32) float64 {
	if len(samples) < vadFrame {
		return 1
	}
	loudest := LoudestFrameRMS(samples)
	if loudest <= 0 {
		return MaxVADGain
	}
	return math.Min(MaxVADGain, math.Max(1, math.Pow(10, VADLevelDBFS/20)/loudest))
}

// NoiseFloorRMS is the RMS level of the quietest tenth of the 32 ms frames
// of samples: the room between words. A trailing partial frame is ignored.
func NoiseFloorRMS(samples []float32) float64 {
	var levels []float64
	for start := 0; start+vadFrame <= len(samples); start += vadFrame {
		total := 0.0
		for _, v := range samples[start : start+vadFrame] {
			total += float64(v) * float64(v)
		}
		levels = append(levels, math.Sqrt(total/vadFrame))
	}
	if len(levels) == 0 {
		return 0
	}
	sort.Float64s(levels)
	return levels[len(levels)/10]
}

// Amplify writes src raised by gain into dst (grown as needed), clipped to
// [-1, 1] rather than wrapped, and returns it.
func Amplify(dst, src []float32, gain float64) []float32 {
	dst = append(dst[:0], src...)
	if gain == 1 {
		return dst
	}
	g := float32(gain)
	for i, v := range dst {
		v *= g
		if v > 1 {
			v = 1
		} else if v < -1 {
			v = -1
		}
		dst[i] = v
	}
	return dst
}

// Ring keeps the most recent samples of a stream, for audio from before an
// event (the wake word's pre-roll), and counts what was written so that what
// came after the event can be taken too. It is safe for concurrent use.
type Ring struct {
	mu    sync.Mutex
	buf   []float32
	next  int
	full  bool
	total int64
}

// NewRing keeps the last n samples.
func NewRing(n int) *Ring {
	if n < 1 {
		n = 1
	}
	return &Ring{buf: make([]float32, n)}
}

// Write appends samples, overwriting the oldest.
func (r *Ring) Write(samples []float32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total += int64(len(samples))
	if len(samples) >= len(r.buf) {
		copy(r.buf, samples[len(samples)-len(r.buf):])
		r.next, r.full = 0, true
		return
	}
	n := copy(r.buf[r.next:], samples)
	if n < len(samples) {
		copy(r.buf, samples[n:])
		r.full = true
	}
	r.next = (r.next + len(samples)) % len(r.buf)
	if r.next == 0 && len(samples) > 0 {
		r.full = true
	}
}

// Total is how many samples were written since the ring was made or reset.
func (r *Ring) Total() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// Last returns a copy of the most recent n samples (fewer if fewer were
// written), oldest first.
func (r *Ring) Last(n int) []float32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last(n)
}

// Since returns a copy of the samples written after Total was mark, as many
// of them as the ring still holds. A mark does not survive a Reset.
func (r *Ring) Since(mark int64) []float32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.total - mark
	if mark < 0 || n <= 0 || n > r.total {
		return nil
	}
	return r.last(int(min(n, int64(len(r.buf)))))
}

func (r *Ring) last(n int) []float32 {
	size := r.next
	if r.full {
		size = len(r.buf)
	}
	if n > size {
		n = size
	}
	out := make([]float32, n)
	start := r.next - n
	if start >= 0 {
		copy(out, r.buf[start:r.next])
		return out
	}
	k := copy(out, r.buf[len(r.buf)+start:])
	copy(out[k:], r.buf[:r.next])
	return out
}

// Reset forgets everything written.
func (r *Ring) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next, r.full, r.total = 0, false, 0
}

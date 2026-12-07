package sound

import (
	"math"
	"math/rand"
	"testing"
	"time"
)

// feeder plays synthetic audio into a meter in chunks, with a clock that moves with it.
type feeder struct {
	m     *Meter
	t     time.Time
	rng   *rand.Rand
	pos   int // samples played
	chunk int
	got   []Reading
}

func newFeeder(chunk int) *feeder {
	f := &feeder{t: time.Unix(1_800_000_000, 0), rng: rand.New(rand.NewSource(1)), chunk: chunk}
	f.m = NewMeter(Config{}, func() time.Time { return f.t })
	return f
}

// play: seconds of audio, sample i (from the start of everything) given by gen
func (f *feeder) play(seconds float64, gen func(i int) float32) {
	n := int(seconds * Rate)
	for done := 0; done < n; {
		k := min(f.chunk, n-done)
		buf := make([]float32, k)
		for j := range buf {
			buf[j] = gen(f.pos + j)
		}
		f.pos += k
		done += k
		f.t = f.t.Add(time.Duration(k) * time.Second / Rate)
		f.got = append(f.got, f.m.Add(buf)...)
	}
}

func (f *feeder) last() Reading { return f.got[len(f.got)-1] }

func (f *feeder) noise(amp float64) func(int) float32 {
	return func(int) float32 { return float32(amp * (f.rng.Float64()*2 - 1)) }
}

// clicks: a kick (a decaying 60 Hz thump plus a noise snap) every 60/bpm s over a noise floor
func (f *feeder) clicks(bpm, floor float64) func(int) float32 {
	period := int(60 / bpm * Rate)
	return func(i int) float32 {
		ph := i % period
		x := floor * (f.rng.Float64()*2 - 1)
		if ph < Rate/20 { // 50 ms
			env := math.Exp(-float64(ph) / (Rate * 0.012))
			x += env * (0.5*math.Sin(2*math.Pi*60*float64(ph)/Rate) + 0.3*(f.rng.Float64()*2-1))
		}
		return float32(x)
	}
}

func TestReadingsEvery250ms(t *testing.T) {
	f := newFeeder(333) // chunks that do not fit frames
	f.play(2, f.noise(0.01))
	if len(f.got) != 8 {
		t.Fatalf("2 s gave %d readings, want 8", len(f.got))
	}
}

func TestTempoOfAClickTrack(t *testing.T) {
	for _, bpm := range []float64{96, 120, 128, 140} {
		f := newFeeder(320)
		f.play(9, f.clicks(bpm, 0.003))
		r := f.last()
		if math.Abs(r.BPM-bpm) > 2 {
			t.Errorf("%v BPM heard as %v (conf %v)", bpm, r.BPM, r.BeatConf)
		}
		if r.BeatConf < 0.3 {
			t.Errorf("%v BPM: conf %v, want ≥ 0.3", bpm, r.BeatConf)
		}
		// the beat it places is a click's start (to 30 ms), in the clock the audio came with
		period := 60 / bpm
		start := time.Unix(1_800_000_000, 0)
		at := float64(time.UnixMilli(r.BeatAt).Sub(start)) / float64(time.Second)
		off := math.Mod(at, period)
		if off > period/2 {
			off -= period
		}
		if math.Abs(off) > 0.03 {
			t.Errorf("%v BPM: beat at %.3f s, %.0f ms off a click", bpm, at, off*1000)
		}
		if f.last().BeatAt > f.t.UnixMilli() {
			t.Errorf("a beat placed in the future")
		}
	}
}

func TestNoTempoInTheFirstSecondsNorInNoise(t *testing.T) {
	f := newFeeder(320)
	f.play(3, f.clicks(120, 0.003))
	if r := f.last(); r.BPM != 0 || r.BeatAt != 0 {
		t.Errorf("a tempo after 3 s: %+v", r)
	}
	g := newFeeder(320)
	g.play(9, g.noise(0.05))
	if r := g.last(); r.BeatConf >= 0.3 {
		t.Errorf("steady noise heard as a sure tempo: %+v", r)
	}
}

func TestQuiet(t *testing.T) {
	f := newFeeder(320)
	f.play(5, f.noise(0.0005)) // about -72 dBFS
	r := f.last()
	if r.QuietS < 4.9 || r.DB > -60 {
		t.Errorf("silence: %+v", r)
	}
	f.play(1, f.clicks(120, 0.003))
	// a sparse click track has silent 250 ms between some clicks: never more than that
	for _, r := range f.got[len(f.got)-4:] {
		if r.QuietS > 0.5 {
			t.Errorf("music is not quiet: %+v", r)
		}
	}
}

func TestBurstOnceOnAJump(t *testing.T) {
	f := newFeeder(320)
	f.play(4, f.noise(0.01)) // -45 dBFS or so
	for _, r := range f.got {
		if r.Burst {
			t.Fatalf("a burst in steady sound: %+v", r)
		}
	}
	n := len(f.got)
	f.play(1.5, f.noise(0.2)) // +26 dB
	bursts := 0
	for _, r := range f.got[n:] {
		if r.Burst {
			bursts++
		}
	}
	if bursts != 1 {
		t.Errorf("%d bursts on one jump, want 1", bursts)
	}
	if r := f.last(); r.Loud < 0.9 {
		t.Errorf("after the jump loud is %v, want near 1", r.Loud)
	}
}

func TestResetForgets(t *testing.T) {
	f := newFeeder(320)
	f.play(9, f.clicks(120, 0.003))
	f.m.Reset()
	f.got = nil
	f.play(1, f.clicks(120, 0.003))
	if r := f.last(); r.BPM != 0 {
		t.Errorf("a tempo right after a reset: %+v", r)
	}
}

func TestWindowsFollowTheInterval(t *testing.T) {
	for _, ms := range []int{100, 250, 1000} {
		m := NewMeter(Config{IntervalMs: ms}, time.Now)
		if got := time.Duration(m.burstBase*ms) * time.Millisecond; got != burstSpan {
			t.Errorf("%d ms: bursts measured against %v, want %v", ms, got, burstSpan)
		}
		if got := time.Duration(m.levelsKept*ms) * time.Millisecond; got != levelsSpan {
			t.Errorf("%d ms: loudness scaled against %v, want %v", ms, got, levelsSpan)
		}
	}
}

func TestReadingsCarryTheirTime(t *testing.T) {
	f := newFeeder(320)
	f.play(1, f.noise(0.01))
	for i, r := range f.got {
		want := time.Unix(1_800_000_000, 0).Add(time.Duration(i+1) * 250 * time.Millisecond).UnixMilli()
		if r.At != want {
			t.Errorf("reading %d at %d, want %d", i, r.At, want)
		}
	}
}

func TestAGapInTheAudioStartsOver(t *testing.T) {
	f := newFeeder(320)
	f.play(9, f.clicks(120, 0.003))
	if f.last().BPM == 0 {
		t.Fatal("no tempo before the gap")
	}
	f.t = f.t.Add(30 * time.Second) // the stream dropped
	f.got = nil
	f.play(1, f.clicks(120, 0.003))
	if r := f.last(); r.BPM != 0 {
		t.Errorf("a tempo right after a 30 s gap: %+v", r)
	}
}

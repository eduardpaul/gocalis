// Package sound measures what a node's microphone hears, for lights that follow the music:
// how loud it is (dBFS, and 0–1 against the last minute), the tempo and the time of one beat,
// bursts (a drop after a quiet part, a cheer, applause) and how long it has been quiet.
//
// It is fed the node's audio as it comes (16 kHz mono float32, what every node's audio is
// turned into) and gives a Reading every interval. The tempo comes from an onset envelope:
// every 10 ms, how much the energy rose in three bands (below 200 Hz, 200–2000 Hz, above
// 2000 Hz). Its autocorrelation over the last 8 s, weighted towards 120 BPM so that half and
// double tempos lose, gives the beat's period; folding the last 4 s of it at that period gives
// where the beats fall.
//
// The microphone's audio reaches gocalis late (a camera's RTSP, go2rtc, WebRTC: about a
// second). BeatAt is the time the beat reached gocalis; whoever follows the beats predicts the
// next ones from it and the tempo, and allows for that delay.
package sound

import (
	"math"
	"sort"
	"time"
)

// Rate is the sample rate the meter expects.
const Rate = 16000

const (
	hop        = Rate / 100 // a 10 ms frame
	envFrames  = 800        // the onset envelope kept: 8 s
	phaseSpan  = 400        // the frames folded to place the beats: 4 s
	minFrames  = 400        // no tempo before 4 s of envelope
	minBPM     = 70
	maxBPM     = 180
	levelsSpan = time.Minute     // the readings loudness is scaled against
	burstSpan  = 3 * time.Second // the readings a burst is measured against
	burstGap   = 2 * time.Second
	// gapReset: audio that arrives this much later than the previous chunk's length is not
	// joined to it (the stream dropped, the meter was off): the meter starts over.
	gapReset = time.Second
)

// Config tunes a meter. Zero values take the defaults.
type Config struct {
	// IntervalMs: one reading this often (default 250).
	IntervalMs int
	// QuietDB: a reading below this level (dBFS) is quiet (default -50).
	QuietDB float64
	// BurstDB: a reading this many dB above the median of the 3 s before it is a burst
	// (default 9).
	BurstDB float64
}

func (c Config) withDefaults() Config {
	if c.IntervalMs <= 0 {
		c.IntervalMs = 250
	}
	if c.QuietDB == 0 {
		c.QuietDB = -50
	}
	if c.BurstDB <= 0 {
		c.BurstDB = 9
	}
	return c
}

// Reading is what the meter heard in one interval.
type Reading struct {
	At       int64   `json:"at"`        // unix ms when the interval's audio reached gocalis
	DB       float64 `json:"db"`        // the interval's level, dBFS
	Loud     float64 `json:"loud"`      // 0–1 between the last minute's quiet (10th percentile) and loud (95th)
	BPM      float64 `json:"bpm"`       // the tempo; 0: none yet
	BeatConf float64 `json:"beat_conf"` // how sure, 0–1 (the envelope's autocorrelation at the period)
	BeatAt   int64   `json:"beat_at"`   // unix ms of one beat (the latest placed); 0: none
	Burst    bool    `json:"burst"`     // a sudden jump in level (at most one every 2 s)
	QuietS   float64 `json:"quiet_s"`   // seconds it has been quiet (below QuietDB)
}

// Meter turns audio into Readings. Not safe for concurrent use.
type Meter struct {
	cfg   Config
	now   func() time.Time
	every int // frames per reading
	// levelsKept, burstBase: readings in levelsSpan and burstSpan, at this interval
	levelsKept, burstBase int

	bands    [3]*chain
	prevDB   [3]float64
	started  bool
	pending  []float32
	env      []float64 // onset envelope, a ring of envFrames
	envN     int       // frames written to env in all
	lastTime time.Time // when the last frame ended
	arrived  time.Time // when the last chunk arrived
	chunkDur time.Duration

	sumSq    float64 // this interval's energy
	nSamples int
	frames   int // frames in this interval

	levels    []float64 // the readings' dB, the last minute
	quietFor  time.Duration
	lastBurst time.Time
}

// NewMeter makes a meter; now is the clock (time.Now).
func NewMeter(cfg Config, now func() time.Time) *Meter {
	cfg = cfg.withDefaults()
	m := &Meter{cfg: cfg, now: now, every: max(1, cfg.IntervalMs/10)}
	interval := time.Duration(m.every) * 10 * time.Millisecond
	m.burstBase = max(1, int((burstSpan+interval/2)/interval))
	m.levelsKept = max(m.burstBase+1, int(levelsSpan/interval))
	m.Reset()
	return m
}

// Reset forgets everything heard (the meter was off for a while). Add also starts over by
// itself after a gap in the audio.
func (m *Meter) Reset() {
	m.bands = [3]*chain{
		newChain(lowpass(200)),
		newChain(highpass(200), lowpass(2000)),
		newChain(highpass(2000)),
	}
	m.prevDB = [3]float64{}
	m.started = false
	m.pending = m.pending[:0]
	m.env = make([]float64, envFrames)
	m.envN = 0
	m.sumSq, m.nSamples, m.frames = 0, 0, 0
	m.levels = m.levels[:0]
	m.quietFor = 0
	m.lastBurst = time.Time{}
}

// Add takes a chunk of audio that has just arrived and returns the readings that fell due in it
// (usually none or one).
func (m *Meter) Add(samples []float32) []Reading {
	arrived := m.now()
	if !m.arrived.IsZero() && arrived.Sub(m.arrived) > m.chunkDur+gapReset {
		m.Reset()
	}
	m.arrived, m.chunkDur = arrived, time.Duration(len(samples))*time.Second/Rate
	var out []Reading
	m.pending = append(m.pending, samples...)
	used := 0
	for len(m.pending)-used >= hop {
		f := m.pending[used : used+hop]
		used += hop
		// the frame ended this long before the chunk arrived (the samples after it)
		m.lastTime = arrived.Add(-time.Duration(len(m.pending)-used) * time.Second / Rate)
		m.frame(f)
		if m.frames >= m.every {
			out = append(out, m.reading())
		}
	}
	m.pending = append(m.pending[:0], m.pending[used:]...)
	return out
}

func (m *Meter) frame(f []float32) {
	var all float64
	var e [3]float64
	for _, s := range f {
		x := float64(s)
		all += x * x
		for b, c := range m.bands {
			y := c.step(x)
			e[b] += y * y
		}
	}
	m.sumSq += all
	m.nSamples += len(f)
	m.frames++
	level := db(all / float64(len(f)))
	onset := 0.0
	for b := range e {
		d := db(e[b] / float64(len(f)))
		if m.started && level > m.cfg.QuietDB-10 {
			onset += math.Max(0, d-m.prevDB[b])
		}
		m.prevDB[b] = d
	}
	m.started = true
	m.env[m.envN%envFrames] = onset
	m.envN++
}

func (m *Meter) reading() Reading {
	interval := time.Duration(m.frames) * 10 * time.Millisecond
	r := Reading{At: m.lastTime.UnixMilli(), DB: round1(db(m.sumSq / float64(max(1, m.nSamples))))}
	m.sumSq, m.nSamples, m.frames = 0, 0, 0

	// bursts: against the median of the readings just before this one
	if len(m.levels) >= m.burstBase {
		base := median(m.levels[len(m.levels)-m.burstBase:])
		if r.DB >= base+m.cfg.BurstDB && r.DB > m.cfg.QuietDB && m.lastTime.Sub(m.lastBurst) >= burstGap {
			r.Burst = true
			m.lastBurst = m.lastTime
		}
	}
	m.levels = append(m.levels, r.DB)
	if len(m.levels) > m.levelsKept {
		m.levels = append(m.levels[:0], m.levels[len(m.levels)-m.levelsKept:]...)
	}
	lo, hi := percentile(m.levels, 0.10), percentile(m.levels, 0.95)
	r.Loud = round2(clamp((r.DB-lo)/math.Max(hi-lo, 12), 0, 1))

	if r.DB < m.cfg.QuietDB {
		m.quietFor += interval
	} else {
		m.quietFor = 0
	}
	r.QuietS = round1(m.quietFor.Seconds())

	if bpm, conf, beat, ok := m.tempo(); ok {
		r.BPM, r.BeatConf, r.BeatAt = round1(bpm), round2(conf), beat.UnixMilli()
	}
	return r
}

// tempo: the beat's period from the envelope's autocorrelation, and where the latest beat fell.
func (m *Meter) tempo() (bpm, conf float64, beat time.Time, ok bool) {
	n := min(m.envN, envFrames)
	if n < minFrames {
		return 0, 0, time.Time{}, false
	}
	x := make([]float64, n) // oldest first
	mean := 0.0
	for i := range n {
		x[i] = m.env[(m.envN-n+i)%envFrames]
		mean += x[i]
	}
	mean /= float64(n)
	for i := range x {
		x[i] -= mean
	}
	ac := func(lag int) float64 {
		s := 0.0
		for i := lag; i < n; i++ {
			s += x[i] * x[i-lag]
		}
		return s / float64(n-lag)
	}
	r0 := ac(0)
	if r0 <= 1e-9 {
		return 0, 0, time.Time{}, false
	}
	minLag, maxLag := 6000/maxBPM, 6000/minBPM+1
	r := make([]float64, maxLag+2)
	best, bestScore := -1, math.Inf(-1)
	for lag := minLag - 1; lag <= maxLag+1; lag++ {
		r[lag] = ac(lag) / r0
	}
	for lag := minLag; lag <= maxLag; lag++ {
		oct := math.Log2(6000 / float64(lag) / 120)
		score := r[lag] * math.Exp(-0.5*oct*oct/(0.9*0.9))
		if score > bestScore {
			best, bestScore = lag, score
		}
	}
	conf = clamp(r[best], 0, 1)
	if conf <= 0 {
		return 0, 0, time.Time{}, false
	}
	// the peak between lags (a parabola through it and its neighbours)
	lag := float64(best)
	if a, b, c := r[best-1], r[best], r[best+1]; a-2*b+c < 0 {
		lag += clamp(0.5*(a-c)/(a-2*b+c), -0.5, 0.5)
	}
	// where the beats fall: the phase whose comb over the last 4 s collects the most onsets
	period := lag
	span := min(n, phaseSpan)
	bestPhase, bestSum := 0, math.Inf(-1)
	for p := 0; p < best; p++ {
		s := 0.0
		for k := 0.0; ; k++ {
			i := n - 1 - p - int(math.Round(k*period))
			if i < n-span {
				break
			}
			s += x[i]
		}
		if s > bestSum {
			bestPhase, bestSum = p, s
		}
	}
	beat = m.lastTime.Add(-time.Duration(bestPhase) * 10 * time.Millisecond)
	return 6000 / lag, conf, beat, true
}

// ---------------------------------------------------------------------------- helpers

func db(meanSquare float64) float64 { return 10 * math.Log10(meanSquare+1e-12) }

func clamp(x, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, x)) }
func round1(x float64) float64        { return math.Round(x*10) / 10 }
func round2(x float64) float64        { return math.Round(x*100) / 100 }

func median(xs []float64) float64 { return percentile(xs, 0.5) }

func percentile(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	return s[int(math.Round(p*float64(len(s)-1)))]
}

// biquad: a second-order filter (RBJ's cookbook), Q 0.707.
type biquad struct{ b0, b1, b2, a1, a2, x1, x2, y1, y2 float64 }

func (f *biquad) step(x float64) float64 {
	y := f.b0*x + f.b1*f.x1 + f.b2*f.x2 - f.a1*f.y1 - f.a2*f.y2
	f.x2, f.x1, f.y2, f.y1 = f.x1, x, f.y1, y
	return y
}

func design(hz float64, high bool) biquad {
	w := 2 * math.Pi * hz / Rate
	alpha := math.Sin(w) / (2 * 0.7071)
	cw := math.Cos(w)
	a0 := 1 + alpha
	var b0, b1 float64
	if high {
		b0, b1 = (1+cw)/2, -(1 + cw)
	} else {
		b0, b1 = (1-cw)/2, 1-cw
	}
	return biquad{b0: b0 / a0, b1: b1 / a0, b2: b0 / a0, a1: -2 * cw / a0, a2: (1 - alpha) / a0}
}
func lowpass(hz float64) biquad  { return design(hz, false) }
func highpass(hz float64) biquad { return design(hz, true) }

type chain []biquad

func newChain(fs ...biquad) *chain { c := chain(fs); return &c }

func (c *chain) step(x float64) float64 {
	for i := range *c {
		x = (*c)[i].step(x)
	}
	return x
}

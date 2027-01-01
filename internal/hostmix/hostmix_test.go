package hostmix

import (
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audionode"
)

const rate = 16000

// device plays in real time, having taken up to ahead of the audio before, and
// keeps what it was given: one entry per stream.
type device struct {
	ahead time.Duration
	err   error // it fails with it after 50 ms

	mu      sync.Mutex
	streams [][]int16
	rates   []int
}

func (d *device) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	d.mu.Lock()
	n := len(d.streams)
	d.streams = append(d.streams, nil)
	d.rates = append(d.rates, src.SampleRate())
	d.mu.Unlock()
	began, taken := time.Now(), time.Duration(0)
	wait := func(until time.Duration) error {
		select {
		case <-time.After(until - time.Since(began)):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for {
		chunk, err := src.ReadPCM16(ctx, src.SampleRate()/50)
		if err == io.EOF {
			return wait(taken)
		}
		if err != nil {
			return err
		}
		d.mu.Lock()
		d.streams[n] = append(d.streams[n], chunk...)
		d.mu.Unlock()
		taken += time.Duration(len(chunk)) * time.Second / time.Duration(src.SampleRate())
		if d.err != nil && taken >= 50*time.Millisecond {
			return d.err
		}
		if err := wait(taken - d.ahead); err != nil {
			return err
		}
	}
}

func (d *device) got() [][]int16 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.streams)
}

// tone is that much audio whose samples are all value.
func tone(value int16, ms, rate int) audionode.PCM16Source {
	return audionode.NewSliceSource(slices.Repeat([]int16{value}, ms*rate/1000), rate)
}

func ended(t *testing.T, p audionode.Playback) error {
	t.Helper()
	select {
	case <-p.Done():
		return p.Err()
	case <-time.After(3 * time.Second):
		t.Fatal("the sound never ended")
		return nil
	}
}

func playing(p audionode.Playback) bool {
	select {
	case <-p.Done():
		return false
	default:
		return true
	}
}

// most is the value that most of the samples have.
func most(pcm []int16) int16 {
	n := map[int16]int{}
	var best int16
	for _, v := range pcm {
		if n[v]++; n[v] > n[best] {
			best = v
		}
	}
	return best
}

func TestOneSoundIsPassedOnAsItIs(t *testing.T) {
	d := &device{}
	m := New(d, 0)
	want := make([]int16, 3001)
	for i := range want {
		want[i] = int16(i * 7)
	}
	if _, err := audionode.PlayAndWait(context.Background(), m, audionode.Voice, audionode.NewSliceSource(want, 24000), audionode.PlayOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := d.got(); len(got) != 1 || !slices.Equal(got[0], want) || d.rates[0] != 24000 {
		t.Fatalf("streams = %d at %v", len(got), d.rates)
	}
	if now, until := m.Audible(); now || time.Since(until) > time.Second {
		t.Fatalf("audible = %v until %v", now, until)
	}
}

func TestTheDevicesGain(t *testing.T) {
	d := &device{}
	pcm := []int16{1000, -1000, 30000}
	m := New(d, 6)
	if _, err := audionode.PlayAndWait(context.Background(), m, audionode.Voice, audionode.NewSliceSource(pcm, rate), audionode.PlayOptions{}); err != nil {
		t.Fatal(err)
	}
	got := d.got()[0]
	if got[0] != 1995 || got[1] != -1995 || got[2] != math.MaxInt16 {
		t.Fatalf("played %v", got)
	}
	if pcm[0] != 1000 {
		t.Fatal("the recording was changed")
	}
}

// A voice over music: the music gets quieter, the two are added up, and the
// music goes on by itself at its own level.
func TestAVoiceOverMusic(t *testing.T) {
	d := &device{}
	m := New(d, 0)
	music := m.Play(audionode.Media, tone(1000, 900, rate), audionode.PlayOptions{})
	time.Sleep(100 * time.Millisecond)
	m.SetGain(audionode.Media, -20, 50*time.Millisecond)
	time.Sleep(150 * time.Millisecond)
	voice := m.Play(audionode.Voice, tone(5000, 200, rate), audionode.PlayOptions{})
	if err := ended(t, voice); err != nil {
		t.Fatal(err)
	}
	if !playing(music) {
		t.Fatal("the music ended with the voice")
	}
	m.SetGain(audionode.Media, 0, 50*time.Millisecond)
	if err := ended(t, music); err != nil {
		t.Fatal(err)
	}
	got := d.got()
	if len(got) != 1 {
		t.Fatalf("%d streams, want one without a break", len(got))
	}
	pcm := got[0]
	if n := len(pcm); n != 900*rate/1000 {
		t.Fatalf("%d samples: the music lost or gained some", n)
	}
	at := func(ms int) int16 { return pcm[ms*rate/1000] }
	if at(50) != 1000 || at(210) != 100 || at(850) != 1000 {
		t.Fatalf("music at %d, ducked %d, back %d", at(50), at(210), at(850))
	}
	both := 0
	for _, v := range pcm {
		if v == 5100 {
			both++
		}
	}
	if want := 200 * rate / 1000; both != want {
		t.Fatalf("%d samples of voice over quiet music, want %d", both, want)
	}
	// Ramps, and no steps.
	for i := 1; i < 240*rate/1000; i++ {
		if step := int(pcm[i]) - int(pcm[i-1]); step > 2 || step < -2 {
			t.Fatalf("a step of %d at sample %d", step, i)
		}
	}
}

func TestLoudSoundsDoNotWrapAround(t *testing.T) {
	d := &device{}
	m := New(d, 0)
	a := m.Play(audionode.Voice, tone(30000, 200, rate), audionode.PlayOptions{})
	b := m.Play(audionode.Alert, tone(30000, 200, rate), audionode.PlayOptions{})
	_, _ = ended(t, a), ended(t, b)
	for _, v := range d.got()[0] {
		if v < 0 {
			t.Fatal("wrapped around")
		}
	}
}

func TestAnotherRateIsConverted(t *testing.T) {
	d := &device{}
	m := New(d, 0)
	music := m.Play(audionode.Media, tone(1000, 600, 16000), audionode.PlayOptions{})
	time.Sleep(50 * time.Millisecond)
	voice := m.Play(audionode.Voice, tone(4000, 200, 24000), audionode.PlayOptions{})
	_, _ = ended(t, voice), ended(t, music)
	both := 0
	for _, v := range d.got()[0] {
		if v > 4500 {
			both++
		}
	}
	if want := 200 * 16; both < want-40 || both > want+40 {
		t.Fatalf("%d samples of both, want about %d", both, want)
	}
}

func TestPauseKeepsThePlace(t *testing.T) {
	d := &device{}
	m := New(d, 0)
	ramp := make([]int16, 400*rate/1000)
	for i := range ramp {
		ramp[i] = int16(i)
	}
	p := m.Play(audionode.Media, audionode.NewSliceSource(ramp, rate), audionode.PlayOptions{})
	time.Sleep(150 * time.Millisecond)
	p.Pause()
	time.Sleep(100 * time.Millisecond)
	heard := p.Heard()
	if now, _ := m.Audible(); now || heard < 100*time.Millisecond || heard > 250*time.Millisecond {
		t.Fatalf("paused: audible %v, heard %v", now, heard)
	}
	time.Sleep(200 * time.Millisecond)
	if !playing(p) || p.Heard() != heard {
		t.Fatalf("it went on while paused: %v then %v", heard, p.Heard())
	}
	p.Resume()
	if err := ended(t, p); err != nil {
		t.Fatal(err)
	}
	got := slices.Concat(d.got()...)
	if len(got) != len(ramp) {
		t.Fatalf("%d samples played of %d", len(got), len(ramp))
	}
	if h := p.Heard(); h != 400*time.Millisecond {
		t.Fatalf("heard %v in the end", h)
	}
}

// Stopped alone, a sound is cut at once, with what the device took ahead.
func TestStopAloneIsAtOnce(t *testing.T) {
	d := &device{ahead: time.Second}
	m := New(d, 0)
	p := m.Play(audionode.Voice, tone(1, 5000, rate), audionode.PlayOptions{})
	time.Sleep(200 * time.Millisecond)
	before := time.Now()
	p.Stop()
	if err := ended(t, p); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if took := time.Since(before); took > 100*time.Millisecond {
		t.Fatalf("it took %v", took)
	}
	if h := p.Heard(); h < 150*time.Millisecond || h > 400*time.Millisecond {
		t.Fatalf("heard %v", h)
	}
	if now, _ := m.Audible(); now {
		t.Fatal("still audible")
	}
	// And the next one starts with a clean device.
	q := m.Play(audionode.Voice, tone(7, 40, rate), audionode.PlayOptions{})
	if err := ended(t, q); err != nil {
		t.Fatal(err)
	}
	if got := d.got(); len(got) != 2 || most(got[1]) != 7 || len(got[1]) != 640 {
		t.Fatalf("%d streams", len(got))
	}
}

// The tail of a sound that was all read is cut by a stop as well.
func TestStopCutsTheTail(t *testing.T) {
	m := New(&device{ahead: 10 * time.Second}, 0)
	p := m.Play(audionode.Voice, tone(1, 2000, rate), audionode.PlayOptions{})
	time.Sleep(100 * time.Millisecond)
	p.Stop()
	select {
	case <-p.Done():
	case <-time.After(200 * time.Millisecond):
		t.Fatal("the tail played on")
	}
}

func TestStopUnderOthersFades(t *testing.T) {
	d := &device{}
	m := New(d, 0)
	music := m.Play(audionode.Media, tone(1000, 500, rate), audionode.PlayOptions{})
	alarm := m.Play(audionode.Alert, tone(8000, 5000, rate), audionode.PlayOptions{})
	time.Sleep(200 * time.Millisecond)
	alarm.Stop()
	if err := ended(t, alarm); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := ended(t, music); err != nil {
		t.Fatal(err)
	}
	pcm := d.got()[0]
	if pcm[len(pcm)-1] != 1000 {
		t.Fatal("the music did not stay")
	}
	for i := 1; i < len(pcm); i++ {
		if pcm[i]-pcm[i-1] < -40 {
			t.Fatalf("cut without a fade at sample %d", i)
		}
	}
}

// A sound read to its end under others ends when it was heard, not before.
func TestEndUnderOthersIsWhenItWasHeard(t *testing.T) {
	m := New(&device{ahead: 300 * time.Millisecond}, 0)
	music := m.Play(audionode.Media, tone(1, 2000, rate), audionode.PlayOptions{})
	time.Sleep(50 * time.Millisecond)
	began := time.Now()
	voice := m.Play(audionode.Voice, tone(2, 100, rate), audionode.PlayOptions{})
	_ = ended(t, voice)
	if took := time.Since(began); took < 350*time.Millisecond || took > 600*time.Millisecond {
		t.Fatalf("it ended after %v, with 300 ms of music before its 100", took)
	}
	music.Stop()
	_ = ended(t, music)
}

func TestAFailedDevice(t *testing.T) {
	broken := errors.New("unplugged")
	m := New(&device{err: broken}, 0)
	a := m.Play(audionode.Media, tone(1, 500, rate), audionode.PlayOptions{})
	b := m.Play(audionode.Voice, tone(1, 500, rate), audionode.PlayOptions{})
	if err := ended(t, a); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	if err := ended(t, b); !errors.Is(err, broken) {
		t.Fatal(err)
	}
}

// failing fails after some audio.
type failing struct {
	audionode.PCM16Source
	err error
}

func (f failing) ReadPCM16(ctx context.Context, n int) ([]int16, error) {
	chunk, err := f.PCM16Source.ReadPCM16(ctx, n)
	if err == io.EOF {
		err = f.err
	}
	return chunk, err
}

func TestAFailedSourceEndsOnlyItself(t *testing.T) {
	broken := errors.New("no more synthesis")
	m := New(&device{}, 0)
	music := m.Play(audionode.Media, tone(1, 300, rate), audionode.PlayOptions{})
	voice := m.Play(audionode.Voice, failing{tone(1, 60, rate), broken}, audionode.PlayOptions{})
	if err := ended(t, voice); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	if err := ended(t, music); err != nil {
		t.Fatal(err)
	}
	alone := m.Play(audionode.Voice, failing{tone(1, 60, rate), broken}, audionode.PlayOptions{})
	if err := ended(t, alone); !errors.Is(err, broken) {
		t.Fatal(err)
	}
}

// stalling gives nothing until it is let go.
type stalling struct {
	audionode.PCM16Source
	go_ chan struct{}
}

func (s stalling) ReadPCM16(ctx context.Context, n int) ([]int16, error) {
	select {
	case <-s.go_:
		return s.PCM16Source.ReadPCM16(ctx, n)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A voice that is still being made does not hold up the music.
func TestASlowSourceDoesNotStopTheOthers(t *testing.T) {
	d := &device{}
	m := New(d, 0)
	music := m.Play(audionode.Media, tone(1000, 400, rate), audionode.PlayOptions{})
	voice := m.Play(audionode.Voice, stalling{tone(1, 50, rate), make(chan struct{})}, audionode.PlayOptions{})
	began := time.Now()
	if err := ended(t, music); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 800*time.Millisecond {
		t.Fatalf("400 ms of music took %v", took)
	}
	if voice.Heard() != 0 {
		t.Fatal("nothing of the voice was there to hear")
	}
	voice.Stop()
	if err := ended(t, voice); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestASilentTrackIsNotAudible(t *testing.T) {
	m := New(&device{}, 0)
	p := m.Play(audionode.Alert, tone(1000, 2000, rate), audionode.PlayOptions{})
	time.Sleep(60 * time.Millisecond)
	if now, _ := m.Audible(); !now {
		t.Fatal("not audible")
	}
	m.SetGain(audionode.Alert, audionode.Silent, 20*time.Millisecond)
	time.Sleep(120 * time.Millisecond)
	if now, _ := m.Audible(); now {
		t.Fatal("audible, and silenced")
	}
	p.Stop()
	_ = ended(t, p)
}

func TestTheTapGetsWhatTheDeviceGets(t *testing.T) {
	d := &device{}
	m := New(d, 6)
	var tapped []int16
	_, err := audionode.PlayAndWait(context.Background(), m, audionode.Voice, tone(100, 100, rate), audionode.PlayOptions{
		Tap: func(pcm []int16) { tapped = append(tapped, pcm...) },
	})
	if err != nil || !slices.Equal(tapped, d.got()[0]) {
		t.Fatalf("tapped %d samples, %v", len(tapped), err)
	}
}

// Many short sounds from many programs, paused, resumed and stopped at random
// moments: each one ends, and the device is free in the end.
func TestEverySoundEnds(t *testing.T) {
	m := New(&device{ahead: 30 * time.Millisecond}, 0)
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i*13%200) * time.Millisecond)
			p := m.Play(audionode.Track(i%3), tone(int16(i), 20+i*7%120, []int{16000, 24000, 48000}[i%3]), audionode.PlayOptions{})
			time.Sleep(time.Duration(i*31%70) * time.Millisecond)
			switch i % 4 {
			case 0:
				p.Stop()
			case 1:
				p.Pause()
				time.Sleep(20 * time.Millisecond)
				p.Resume()
			case 2:
				p.Pause()
				p.Stop()
			}
			select {
			case <-p.Done():
			case <-time.After(5 * time.Second):
				t.Errorf("sound %d never ended", i)
			}
		}()
	}
	wg.Wait()
	time.Sleep(50 * time.Millisecond)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running || len(m.playing)+len(m.draining) != 0 {
		t.Fatalf("running %v, %d playing, %d draining", m.running, len(m.playing), len(m.draining))
	}
}

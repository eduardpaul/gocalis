package runtime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/node"
)

// onDemandStub is a node connected on demand: it counts the holds taken on it.
type onDemandStub struct {
	audionode.Stub
	mu    sync.Mutex
	holds int
	fail  error
}

func (s *onDemandStub) EnsureReady(context.Context) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return nil, s.fail
	}
	s.holds++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.holds--
			s.mu.Unlock()
		})
	}, nil
}

func (s *onDemandStub) held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holds
}

func soundStates(l *wakeEvents) (out []bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ev := range l.events {
		if ev.Event == "sound_state" {
			out = append(out, *ev.Enabled)
		}
	}
	return out
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func soundRuntime(t *testing.T, audio audionode.AudioNode) (*NodeRuntime, *brain.NodeHandle, *wakeEvents) {
	t.Helper()
	old := soundTick
	soundTick = 10 * time.Millisecond
	t.Cleanup(func() { soundTick = old })
	cfg := config.NodeConfig{NodeID: "yard", Type: "rtc_stream", Sound: config.SoundConfig{Enabled: true}}
	events := &wakeEvents{}
	h := &brain.NodeHandle{Node: node.NewPhysicalNode("yard", "rtc_stream"), Audio: audio, Config: cfg}
	return &NodeRuntime{node: cfg, events: events}, h, events
}

func TestSoundMeterHoldsAnOnDemandNodeAndSaysWhenItRunsOut(t *testing.T) {
	audio := &onDemandStub{}
	r, h, events := soundRuntime(t, audio)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.keepSoundMeter(ctx, h); close(done) }()

	h.SetSound(time.Now().Add(150 * time.Millisecond).UnixMilli())
	waitFor(t, "the node is not held while the meter is on", func() bool { return audio.held() == 1 })
	waitFor(t, "the node is still held after the meter's time", func() bool { return audio.held() == 0 })
	waitFor(t, "no sound_state when the time ran out", func() bool { return len(soundStates(events)) == 1 })
	if s := soundStates(events); s[0] {
		t.Fatalf("sound_state %v", s)
	}

	// switched off by the command (which says so itself): released, no event
	h.SetSound(time.Now().Add(time.Hour).UnixMilli())
	waitFor(t, "not held again", func() bool { return audio.held() == 1 })
	h.SetSound(0)
	waitFor(t, "not released when switched off", func() bool { return audio.held() == 0 })
	time.Sleep(50 * time.Millisecond)
	if s := soundStates(events); len(s) != 1 {
		t.Fatalf("sound_state on a switch off: %v", s)
	}

	h.SetSound(time.Now().Add(time.Hour).UnixMilli())
	waitFor(t, "not held again", func() bool { return audio.held() == 1 })
	cancel()
	<-done
	if audio.held() != 0 {
		t.Fatal("still held after the node closed")
	}
}

func TestSoundMeterOffWhenTheNodeCannotBeConnected(t *testing.T) {
	audio := &onDemandStub{fail: errors.New("go2rtc is down")}
	r, h, events := soundRuntime(t, audio)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.keepSoundMeter(ctx, h)

	h.SetSound(time.Now().Add(time.Hour).UnixMilli())
	waitFor(t, "the meter stays on though the node cannot be connected", func() bool { return !h.SoundOn(time.Now().UnixMilli()) })
	waitFor(t, "no sound_state", func() bool { return len(soundStates(events)) == 1 })
	var sawError bool
	events.mu.Lock()
	for _, ev := range events.events {
		sawError = sawError || ev.Event == "error"
	}
	events.mu.Unlock()
	if !sawError || soundStates(events)[0] {
		t.Fatalf("events: %v", events.names())
	}
}

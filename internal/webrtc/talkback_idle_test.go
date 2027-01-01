package webrtc

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audionode"
)

// newIdleTalkback connects an always-connected node whose backchannel is open
// only to play and closed idle after the last sound.
func newIdleTalkback(t *testing.T, f *fakeGo2rtc, idle time.Duration) *Client {
	t.Helper()
	cfg := f.config()
	cfg.TalkbackIdle = idle
	c, err := NewClientWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.talkbackCheckEvery = 50 * time.Millisecond
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *Client) talkbackOpen() bool {
	c.tbMu.Lock()
	defer c.tbMu.Unlock()
	return c.tb != nil
}

func talkbackPacers() int {
	n := 0
	for _, g := range clientGoroutines() {
		if strings.Contains(g, "webrtc.(*talkbackSender).run") {
			n++
		}
	}
	return n
}

// The node connects without a backchannel; a play opens it and speaks only
// once the device's backchannel is attached; idle after the play it is closed
// (WHIP producer gone, route cleared, no more audio to go2rtc); the next play
// opens it again.
func TestTalkbackIdleOpensToPlayAndClosesAfterIdle(t *testing.T) {
	f := newFakeGo2rtc(t)
	const idle = 600 * time.Millisecond
	c := newIdleTalkback(t, f, idle)

	time.Sleep(300 * time.Millisecond) // several watchdog ticks
	if n := f.counts(); n.wsTotal != 1 || n.whipTotal != 0 || n.routePosts != 0 || n.rtpReceived != 0 {
		t.Fatalf("after Connect: %+v; want connected with no backchannel", n)
	}
	if c.talkbackOpen() || talkbackPacers() != 0 {
		t.Fatal("a backchannel is open before anything played")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.PlayStream(ctx, audionode.NewSliceSource(tone(), 16000)); err != nil {
		t.Fatal(err)
	}
	ended := time.Now()
	n := f.counts()
	if n.whipTotal != 1 || n.routePosts != 1 || n.deadBridges != 0 || !n.attached || n.rtpReceived == 0 {
		t.Fatalf("after the play: %+v; want one producer, one route POST made while it was sending, attached, audio received", n)
	}

	time.Sleep(idle / 2)
	if !c.talkbackOpen() || f.counts().clears != 0 {
		t.Fatal("the backchannel was closed before the idle time")
	}
	waitFor(t, "the backchannel to close", 5*time.Second, func() bool { return !c.talkbackOpen() })
	if gone := time.Since(ended); gone < idle {
		t.Fatalf("closed %v after the play, before the idle time %v", gone, idle)
	}
	waitFor(t, "the route to be cleared", 5*time.Second, func() bool { return f.counts().clears == 1 })
	waitFor(t, "the pacer to end", 5*time.Second, func() bool { return talkbackPacers() == 0 })
	before := f.counts().rtpReceived
	time.Sleep(300 * time.Millisecond)
	if n := f.counts(); n.rtpReceived != before || n.whipTotal != 1 || n.routePosts != 1 {
		t.Fatalf("after the close: %+v (audio packets were %d); want no audio and no new producer or route", n, before)
	}
	if f.counts().wsOpen != 1 {
		t.Fatal("closing the backchannel dropped the node's microphone")
	}

	if err := c.PlayStream(ctx, audionode.NewSliceSource(tone(), 16000)); err != nil {
		t.Fatal(err)
	}
	if n := f.counts(); n.whipTotal != 2 || n.routePosts != 2 || n.deadBridges != 0 || !n.attached {
		t.Fatalf("after the second play: %+v; want the backchannel opened again", n)
	}
}

// Plays closer together than the idle time share one backchannel.
func TestTalkbackIdleStaysOpenBetweenPlays(t *testing.T) {
	f := newFakeGo2rtc(t)
	const idle = 800 * time.Millisecond
	c := newIdleTalkback(t, f, idle)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		if err := c.PlayStream(ctx, audionode.NewSliceSource(tone(), 16000)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(idle / 2)
	}
	if n := f.counts(); n.whipTotal != 1 || n.routePosts != 1 || n.clears != 0 {
		t.Fatalf("%+v; want one backchannel for the three plays", n)
	}
	waitFor(t, "the backchannel to close", 5*time.Second, func() bool { return !c.talkbackOpen() })
}

// A play still going holds the backchannel open past another one's idle time.
func TestTalkbackIdleHeldWhilePlaying(t *testing.T) {
	f := newFakeGo2rtc(t)
	const idle = 200 * time.Millisecond
	c := newIdleTalkback(t, f, idle)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	long := make([]int16, 16000) // 1 s
	copy(long, tone())
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errs <- c.PlayStream(ctx, audionode.NewSliceSource(tone(), 16000)) }()
	go func() { defer wg.Done(); errs <- c.PlayStream(ctx, audionode.NewSliceSource(long, 16000)) }()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := f.counts(); n.whipTotal != 1 || n.clears != 0 {
		t.Fatalf("%+v; want one backchannel, not closed while a play held it", n)
	}
	waitFor(t, "the backchannel to close", 5*time.Second, func() bool { return !c.talkbackOpen() })
	if n := f.counts(); n.clears != 1 {
		t.Fatalf("%+v; want the route cleared once", n)
	}
}

// Close during the idle time closes the backchannel at once and stops the timer.
func TestTalkbackIdleClose(t *testing.T) {
	f := newFakeGo2rtc(t)
	c := newIdleTalkback(t, f, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.PlayStream(ctx, audionode.NewSliceSource(tone(), 16000)); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if c.talkbackOpen() {
		t.Fatal("Close left the backchannel open")
	}
	waitFor(t, "the goroutines to end", 5*time.Second, func() bool { return len(clientGoroutines()) == 0 })
	if n := f.counts(); n.clears != 1 {
		t.Fatalf("%+v; want the route cleared once", n)
	}
}

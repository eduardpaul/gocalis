package webrtc

import (
	"context"
	"testing"
	"time"

	"gocalis/internal/audionode"
)

// tone is 200 ms of PCM16 at 16 kHz.
func tone() []int16 {
	pcm := make([]int16, 3200)
	for i := range pcm {
		pcm[i] = int16(i%64*256 - 8192)
	}
	return pcm
}

// A talkback set-up posts the route once, and only once its producer is
// sending: the bridge the POST starts probes talkback_in, and with no packets
// there it stalls and never attaches. go2rtc takes a while to attach the
// doorbell's backchannel to the bridge it starts; neither the watchdog tick
// that was waiting on the set-up (it used to re-post ~65 ms after the first
// POST, restarting the bridge that was coming up) nor speech that follows at
// once may post it again.
func TestTalkbackSetUpPostsTheRouteOnce(t *testing.T) {
	f := newFakeGo2rtc(t)
	f.attachDelay = time.Second
	f.whipDelay = time.Second // the set-up spans several watchdog ticks
	c, err := NewClientWithConfig(f.config())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.talkbackCheckEvery = 20 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if !c.receiving(time.Now()) {
		t.Fatal("no doorbell audio after the talkback set-up: the watchdog was never armed")
	}
	if got := f.counts().routePosts; got != 1 {
		t.Fatalf("%d route POSTs after the set-up, want 1", got)
	}
	// Speech right after the set-up trusts the route that was just posted.
	if err := c.PlayStream(ctx, audionode.NewSliceSource(tone(), 16000)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the backchannel to attach", 5*time.Second, func() bool { return f.counts().attached })
	time.Sleep(200 * time.Millisecond) // more watchdog ticks, now with the route up
	if got := f.counts(); got.routePosts != 1 || got.whipTotal != 1 || got.deadBridges != 0 {
		t.Fatalf("%d route POSTs (%d before the producer was sending) and %d WHIP producers for one set-up, want 1, 0 and 1", got.routePosts, got.deadBridges, got.whipTotal)
	}
}

// A route that goes missing (the HomeKit session reconnected and left the
// bridge feeding nobody) is still re-posted, once its grace period is over,
// and only once.
func TestTalkbackMissingRouteIsRepostedAfterTheGracePeriod(t *testing.T) {
	f := newFakeGo2rtc(t)
	f.attachDelay = 100 * time.Millisecond
	c, err := NewClientWithConfig(f.config())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.talkbackCheckEvery = 20 * time.Millisecond
	c.routeGrace = 800 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	posted := time.Now()
	waitFor(t, "the backchannel to attach", 5*time.Second, func() bool { return f.counts().attached })

	// Missing within the grace period: left alone.
	f.detach()
	time.Sleep(time.Until(posted.Add(c.routeGrace)) - 150*time.Millisecond)
	if got := f.counts().routePosts; got != 1 {
		t.Fatalf("route re-posted within the grace period (%d POSTs)", got)
	}
	// Still missing after it: re-posted, once.
	waitFor(t, "the missing route to be re-posted", 5*time.Second, func() bool { return f.counts().routePosts == 2 })
	waitFor(t, "the backchannel to attach again", 5*time.Second, func() bool { return f.counts().attached })
	time.Sleep(c.routeGrace + 200*time.Millisecond)
	if got := f.counts(); got.routePosts != 2 || got.deadBridges != 0 {
		t.Fatalf("%d route POSTs (%d before the producer was sending), want 2 (the set-up and one re-post) and 0", got.routePosts, got.deadBridges)
	}
}

// Speech after the grace period checks the route and re-posts it when it is
// missing; within the period it trusts the recent POST.
func TestEnsureRouteTrustsARecentPost(t *testing.T) {
	f := newFakeGo2rtc(t)
	f.attachDelay = time.Hour // never attaches
	tb := &talkbackSender{apiBaseURL: f.srv.URL, inStream: "talkback_in", dstStream: "doorbell_raw_homekit", routeGrace: 300 * time.Millisecond}
	ctx := context.Background()
	if err := tb.assertRoute(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tb.ensureRoute(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.counts().routePosts; got != 1 {
		t.Fatalf("ensureRoute re-posted a route posted just now (%d POSTs)", got)
	}
	time.Sleep(tb.routeGrace)
	if err := tb.ensureRoute(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.counts().routePosts; got != 2 {
		t.Fatalf("a route still missing after the grace period was not re-posted (%d POSTs)", got)
	}
}

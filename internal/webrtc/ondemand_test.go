package webrtc

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"gocalis/internal/audionode"
)

func newOnDemand(t *testing.T, f *fakeGo2rtc, idle time.Duration) *Client {
	t.Helper()
	cfg := f.config()
	cfg.OnDemand = true
	cfg.IdleTimeout = idle
	cfg.ReadyTimeout = 10 * time.Second
	c, err := NewClientWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

// clientGoroutines lists the goroutines running the package's connection code
// (signaling and track readers, reconnect loop, watchdogs, talkback pacer).
func clientGoroutines() []string {
	buf := make([]byte, 4<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var found []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "webrtc.clientGoroutines") {
			continue
		}
		if strings.Contains(g, "webrtc.(*Client).") || strings.Contains(g, "webrtc.(*talkbackSender).run") {
			found = append(found, g)
		}
	}
	return found
}

// assertIdle checks that the client holds nothing: no link, no PeerConnection,
// no talkback sender, no goroutines, and go2rtc sees no consumer.
func assertIdle(t *testing.T, c *Client, f *fakeGo2rtc) {
	t.Helper()
	waitFor(t, "the client to go idle", 5*time.Second, func() bool {
		state, _ := c.onDemandState()
		return state == demandIdle
	})
	waitFor(t, "go2rtc to see no consumer", 5*time.Second, func() bool {
		n := f.counts()
		return n.wsOpen == 0 && n.consumers == 0
	})
	if c.currentLink() != nil {
		t.Fatal("idle client still has a link")
	}
	if n := f.counts().deadBridges; n != 0 {
		t.Fatalf("%d route POSTs were made before the producer was sending", n)
	}
	if pc, _ := c.current(); pc != nil {
		t.Fatal("idle client still has a receive PeerConnection")
	}
	c.tbMu.Lock()
	tb := c.tb
	c.tbMu.Unlock()
	if tb != nil {
		t.Fatal("idle client still has a talkback sender")
	}
	waitFor(t, "the connection's goroutines to end", 5*time.Second, func() bool { return len(clientGoroutines()) == 0 })
}

func TestOnDemandNodeConnectsNothingAtStart(t *testing.T) {
	f := newFakeGo2rtc(t)
	c := newOnDemand(t, f, time.Second)
	time.Sleep(300 * time.Millisecond)
	if n := f.counts(); n.wsTotal != 0 || n.whipTotal != 0 || n.routePosts != 0 || n.clears != 0 {
		t.Fatalf("an on-demand node touched go2rtc at start: %+v", n)
	}
	assertIdle(t, c, f)
}

// say on an idle node connects it (one receive connection, one WHIP producer,
// one route POST), plays, and the node is disconnected the idle timeout after
// the speech ended, releasing everything.
func TestOnDemandSayConnectsAndIdleTimeoutTearsDown(t *testing.T) {
	f := newFakeGo2rtc(t)
	const idle = 1500 * time.Millisecond
	c := newOnDemand(t, f, idle)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	asked := time.Now()
	if err := c.PlayStream(ctx, audionode.NewSliceSource(tone(), 16000)); err != nil {
		t.Fatal(err)
	}
	ended := time.Now()
	// Connect, route attach (300 ms here) and 200 ms of speech; not the
	// 10 s ready timeout.
	if took := ended.Sub(asked); took > 4*time.Second {
		t.Fatalf("say on an idle node took %v", took)
	}
	n := f.counts()
	if n.wsTotal != 1 || n.consumers != 1 || n.whipTotal != 1 || n.routePosts != 1 || n.deadBridges != 0 || !n.attached {
		t.Fatalf("after say: %+v; want one consumer, one WHIP producer, one route POST made while it was sending, attached", n)
	}
	if n.rtpReceived == 0 {
		t.Fatal("no talkback audio reached go2rtc")
	}
	if state, holds := c.onDemandState(); state != demandReady || holds != 0 {
		t.Fatalf("after say: %s with %d holds", state, holds)
	}
	pc, _ := c.current()
	c.tbMu.Lock()
	producer := c.tb.pc
	c.tbMu.Unlock()
	if len(clientGoroutines()) == 0 {
		t.Fatal("the leak check sees no goroutine of a connected client")
	}

	// Still connected well within the idle timeout, counted from the end of
	// the speech.
	time.Sleep(idle / 2)
	if state, _ := c.onDemandState(); state != demandReady || f.counts().wsOpen != 1 {
		t.Fatal("disconnected before the idle timeout")
	}
	assertIdle(t, c, f)
	if gone := time.Since(ended); gone < idle {
		t.Fatalf("disconnected %v after the speech ended, before the idle timeout %v", gone, idle)
	}
	if pc.ConnectionState() != webrtc.PeerConnectionStateClosed || producer.ConnectionState() != webrtc.PeerConnectionStateClosed {
		t.Fatalf("PeerConnections left open: receive %s, talkback %s", pc.ConnectionState(), producer.ConnectionState())
	}
	if n := f.counts(); n.routePosts != 1 || n.clears != 1 {
		t.Fatalf("after teardown: %+v; want the route posted once and cleared once", n)
	}
	time.Sleep(500 * time.Millisecond)
	if n := f.counts(); n.wsTotal != 1 || n.whipTotal != 1 || n.routePosts != 1 {
		t.Fatalf("an idle node reconnected by itself: %+v", n)
	}
}

// Requests that arrive while the node is connecting share that connect.
func TestOnDemandConcurrentRequestsShareOneConnect(t *testing.T) {
	f := newFakeGo2rtc(t)
	f.whipDelay = 300 * time.Millisecond
	c := newOnDemand(t, f, 300*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const callers = 5
	releases := make(chan func(), callers)
	errs := make(chan error, callers)
	ask := func() {
		release, err := c.EnsureReady(ctx)
		if err != nil {
			errs <- err
			return
		}
		releases <- release
	}
	go ask()
	waitFor(t, "the connect to start", 5*time.Second, func() bool {
		state, _ := c.onDemandState()
		return state == demandConnecting
	})
	for i := 1; i < callers; i++ {
		go ask()
	}
	for i := 0; i < callers; i++ {
		select {
		case err := <-errs:
			t.Fatal(err)
		case release := <-releases:
			defer release()
		}
	}
	if n := f.counts(); n.wsTotal != 1 || n.whipTotal != 1 || n.routePosts != 1 {
		t.Fatalf("%d callers: %+v; want one connect", callers, n)
	}
	if _, holds := c.onDemandState(); holds != callers {
		t.Fatalf("%d holds, want %d", holds, callers)
	}
}

// A request that comes while the node is being torn down waits for the
// teardown and connects again.
func TestOnDemandRequestDuringTeardownReconnects(t *testing.T) {
	f := newFakeGo2rtc(t)
	clearing := make(chan struct{})
	unblock := make(chan struct{})
	var once sync.Once
	f.onClear = func() {
		once.Do(func() { close(clearing) })
		<-unblock
	}
	c := newOnDemand(t, f, 200*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	release, err := c.EnsureReady(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case <-clearing: // the teardown is clearing the route
	case <-time.After(5 * time.Second):
		t.Fatal("no teardown")
	}
	if state, _ := c.onDemandState(); state != demandStopping {
		t.Fatalf("state %s during teardown", state)
	}

	done := make(chan error, 1)
	go func() {
		release, err := c.EnsureReady(ctx)
		if err == nil {
			defer release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("EnsureReady returned during the teardown: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := f.counts(); n.wsTotal != 2 || n.whipTotal != 2 || n.routePosts != 2 || n.clears != 1 {
		t.Fatalf("after reconnecting: %+v; want a second connect with one route POST", n)
	}
	assertIdle(t, c, f)
}

// A node that cannot be connected fails the request with an error within the
// ready timeout, and nothing keeps trying in the background.
func TestOnDemandConnectFailureReturnsAnError(t *testing.T) {
	f := newFakeGo2rtc(t)
	f.refuseOffers = true
	cfg := f.config()
	cfg.OnDemand = true
	cfg.ReadyTimeout = time.Second
	c, err := NewClientWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	release, err := c.EnsureReady(context.Background())
	if err == nil {
		release()
		t.Fatal("EnsureReady succeeded with go2rtc refusing the stream")
	}
	if !strings.Contains(err.Error(), "connect on demand") {
		t.Fatalf("unclear error: %v", err)
	}
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("failure took %v with a 1 s ready timeout", took)
	}
	// Play fails the same way.
	if err := c.PlayStream(context.Background(), audionode.NewSliceSource(tone(), 16000)); err == nil {
		t.Fatal("Play succeeded on a node that cannot connect")
	}
	assertIdle(t, c, f)
	attempts := f.counts().wsTotal
	time.Sleep(1500 * time.Millisecond)
	if n := f.counts(); n.wsTotal != attempts || n.whipTotal != 0 || n.routePosts != 0 {
		t.Fatalf("still trying after the failure: %+v", n)
	}
}

// A request given up while connecting (its context ends) does not leave the
// connection behind: it goes idle after the idle timeout.
func TestOnDemandAbandonedConnectGoesIdle(t *testing.T) {
	f := newFakeGo2rtc(t)
	f.whipDelay = 500 * time.Millisecond
	c := newOnDemand(t, f, 200*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.EnsureReady(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("EnsureReady = %v, want the caller's deadline", err)
	}
	waitFor(t, "the connect to finish", 10*time.Second, func() bool { return f.counts().routePosts == 1 })
	assertIdle(t, c, f)
}

// A hold (an intercom call) keeps the node connected for as long as it lasts,
// however much longer than the idle timeout; the idle timeout starts when it
// ends. Meanwhile a lost connection is reconnected as on an always-connected
// node, and once idle nothing reconnects.
func TestOnDemandHoldKeepsTheNodeConnectedAndReconnecting(t *testing.T) {
	f := newFakeGo2rtc(t)
	const idle = 300 * time.Millisecond
	c := newOnDemand(t, f, idle)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	release, err := c.EnsureReady(ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * idle)
	if state, _ := c.onDemandState(); state != demandReady || f.counts().wsOpen != 1 {
		t.Fatal("disconnected during a hold")
	}

	f.kick() // go2rtc restarted under the call
	waitFor(t, "the reconnect", 20*time.Second, func() bool {
		n := f.counts()
		return n.wsTotal >= 2 && n.wsOpen == 1 && c.receiving(time.Now())
	})

	release()
	assertIdle(t, c, f)
	total := f.counts().wsTotal
	time.Sleep(time.Second)
	if n := f.counts(); n.wsTotal != total || n.wsOpen != 0 {
		t.Fatalf("an idle node reconnected: %+v", n)
	}
}

// Close during a connect and after it releases everything.
func TestOnDemandCloseReleasesEverything(t *testing.T) {
	f := newFakeGo2rtc(t)
	cfg := f.config()
	cfg.OnDemand = true
	cfg.IdleTimeout = time.Hour
	c, err := NewClientWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnsureReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if _, err := c.EnsureReady(context.Background()); err == nil {
		t.Fatal("EnsureReady succeeded on a closed client")
	}
	waitFor(t, "go2rtc to see no consumer", 5*time.Second, func() bool { return f.counts().wsOpen == 0 })
	waitFor(t, "the goroutines to end", 5*time.Second, func() bool { return len(clientGoroutines()) == 0 })
}

// Without on-demand (the default) the node connects at start, stays
// connected, and EnsureReady changes nothing.
func TestAlwaysConnectedNodeIsUnchanged(t *testing.T) {
	f := newFakeGo2rtc(t)
	cfg := f.config()
	cfg.IdleTimeout = 100 * time.Millisecond // ignored without OnDemand
	c, err := NewClientWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.counts(); n.wsTotal != 1 || n.whipTotal != 1 || n.routePosts != 1 || n.deadBridges != 0 {
		t.Fatalf("after Connect: %+v; want connected with the talkback warm", n)
	}
	waitFor(t, "the backchannel to attach", 3*time.Second, func() bool { return f.counts().attached })
	release, err := c.EnsureReady(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := c.PlayStream(ctx, audionode.NewSliceSource(tone(), 16000)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if n := f.counts(); n.wsOpen != 1 || n.wsTotal != 1 || n.whipTotal != 1 || n.routePosts != 1 || n.clears != 0 {
		t.Fatalf("an always-connected node changed its connection: %+v", n)
	}
	if state, _ := c.onDemandState(); state != demandIdle {
		t.Fatalf("on-demand state %s on an always-connected node", state)
	}
	if len(clientGoroutines()) == 0 {
		t.Fatal("the leak check sees no goroutine of a connected client")
	}
	_ = c.Close()
	waitFor(t, "go2rtc to see no consumer", 5*time.Second, func() bool { return f.counts().wsOpen == 0 })
	waitFor(t, "the goroutines to end", 5*time.Second, func() bool { return len(clientGoroutines()) == 0 })
}

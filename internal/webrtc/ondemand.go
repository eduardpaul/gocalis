package webrtc

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/taskgroup"
)

// Client is connected on demand when its config says so.
var _ audionode.OnDemand = (*Client)(nil)

const (
	// defaultIdleTimeout is how long an on-demand client stays connected after
	// its last turn ended (rtc_stream.idle_timeout_seconds).
	defaultIdleTimeout = 30 * time.Second
	// defaultReadyTimeout bounds an on-demand connect
	// (rtc_stream.ready_timeout_seconds).
	defaultReadyTimeout = 20 * time.Second
	// connectRetryWait spaces the connect attempts of one on-demand bring-up.
	connectRetryWait = time.Second
	// routeAttachPoll is how often a bring-up looks whether go2rtc attached the
	// doorbell's backchannel to the route it just posted.
	routeAttachPoll = 200 * time.Millisecond
	// routeAttachWait bounds that wait. A working bridge attaches within a few
	// seconds; one that does not is re-posted by the talkback watchdog after
	// the grace period, and waiting longer would only delay the turn.
	routeAttachWait = 5 * time.Second
)

// errClientClosed is returned by EnsureReady once the client is closed.
var errClientClosed = errors.New("webrtc: client is closed")

type demandState int

const (
	demandIdle       demandState = iota // nothing connected
	demandConnecting                    // bringUp in progress
	demandReady                         // connected; holds > 0 or the idle timer runs
	demandStopping                      // idle teardown in progress
)

func (s demandState) String() string {
	return [...]string{"idle", "connecting", "ready", "stopping"}[s]
}

// demand is the on-demand connection state of a Client (Config.OnDemand).
//
// Every turn on the node holds it (EnsureReady ... release). The first hold
// connects; concurrent holds share that one connect. While there is a hold the
// node stays connected, reconnecting as an always-connected node does. When the
// last hold is released an idle timer starts, and when it fires with no hold
// taken meanwhile the connection is torn down. A hold taken while a teardown is
// running waits for it to finish and connects again.
type demand struct {
	enabled      bool
	idleTimeout  time.Duration
	readyTimeout time.Duration

	mu      sync.Mutex
	state   demandState
	holds   int
	settled chan struct{} // closed when the current connect or teardown ends
	err     error         // why the last connect failed
	idle    *time.Timer
	idleSeq uint64 // invalidates idle timers that were stopped or replaced
	closed  bool
}

func (d *demand) init(cfg Config) {
	d.enabled = cfg.OnDemand
	d.idleTimeout = cfg.IdleTimeout
	if d.idleTimeout <= 0 {
		d.idleTimeout = defaultIdleTimeout
	}
	d.readyTimeout = cfg.ReadyTimeout
	if d.readyTimeout <= 0 {
		d.readyTimeout = defaultReadyTimeout
	}
}

// close stops the idle timer; EnsureReady fails from now on.
func (d *demand) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	d.stopIdleLocked()
}

func (d *demand) stopIdleLocked() {
	d.idleSeq++
	if d.idle != nil {
		d.idle.Stop()
		d.idle = nil
	}
}

// EnsureReady makes sure the node is connected and holds it connected until
// release is called (exactly once; more calls do nothing). On an
// always-connected client it returns at once.
//
// On an on-demand client it connects when the node is idle: the receive
// PeerConnection, until the node's audio flows, then the talkback backchannel
// (WHIP producer and a single AAC-ELD route POST), waiting for go2rtc to attach
// the device's backchannel to that route. Concurrent callers share one
// connect. The connect is bounded by Config.ReadyTimeout; when it fails every
// caller gets the error and the node stays idle, with nothing retrying in the
// background. A caller whose ctx ends first gets ctx's error, and the connect
// goes on for the others (or is torn down after the idle timeout).
//
// The idle timeout counts from the moment the last hold is released.
func (c *Client) EnsureReady(ctx context.Context) (release func(), err error) {
	d := &c.demand
	if !d.enabled {
		return func() {}, nil
	}
	d.mu.Lock()
	d.holds++
	d.stopIdleLocked()
	for {
		if d.closed {
			d.holds--
			d.mu.Unlock()
			return nil, errClientClosed
		}
		if d.state == demandReady {
			d.mu.Unlock()
			var once sync.Once
			return func() { once.Do(c.releaseHold) }, nil
		}
		if d.state == demandIdle {
			settled := make(chan struct{})
			if err := c.tasks.Go(func(context.Context) { c.connectOnDemand(settled) }); err != nil {
				d.holds--
				d.mu.Unlock()
				return nil, errClientClosed
			}
			d.state, d.settled = demandConnecting, settled
		}
		waitingFor, settled := d.state, d.settled
		d.mu.Unlock()
		select {
		case <-settled:
		case <-ctx.Done():
			c.releaseHold()
			return nil, ctx.Err()
		}
		d.mu.Lock()
		if waitingFor == demandConnecting && d.state != demandReady {
			// The connect this caller waited for failed.
			err := d.err
			d.holds--
			d.mu.Unlock()
			if err == nil {
				err = errClientClosed
			}
			return nil, err
		}
		// A teardown ended: connect again.
	}
}

// releaseHold drops one hold; the last one starts the idle timer.
func (c *Client) releaseHold() {
	d := &c.demand
	d.mu.Lock()
	defer d.mu.Unlock()
	d.holds--
	if d.holds == 0 && d.state == demandReady {
		c.armIdleLocked()
	}
}

func (c *Client) armIdleLocked() {
	d := &c.demand
	d.stopIdleLocked()
	if d.closed {
		return
	}
	seq := d.idleSeq
	d.idle = time.AfterFunc(d.idleTimeout, func() {
		// On the client's task group, so Close joins a teardown in progress.
		_ = c.tasks.Go(func(context.Context) { c.idleExpired(seq) })
	})
}

// idleExpired tears the connection down, unless a hold was taken (or the timer
// replaced) since the timer was armed.
func (c *Client) idleExpired(seq uint64) {
	d := &c.demand
	d.mu.Lock()
	if seq != d.idleSeq || d.holds > 0 || d.state != demandReady || d.closed {
		d.mu.Unlock()
		return
	}
	d.idle = nil
	settled := make(chan struct{})
	d.state, d.settled = demandStopping, settled
	d.mu.Unlock()

	log.Printf("[WebRTC] On demand: %s unused for %v; disconnecting", c.signalingURL, d.idleTimeout)
	_ = c.tearDownLink()

	d.mu.Lock()
	d.state = demandIdle
	close(settled)
	d.mu.Unlock()
}

// connectOnDemand runs one bring-up and publishes its result to the callers of
// EnsureReady waiting on settled.
func (c *Client) connectOnDemand(settled chan struct{}) {
	err := c.bringUp()
	d := &c.demand
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil || d.closed {
		d.state, d.err = demandIdle, err
	} else {
		d.state, d.err = demandReady, nil
		if d.holds == 0 {
			// Everybody who asked gave up meanwhile.
			c.armIdleLocked()
		}
	}
	close(settled)
}

// bringUp connects an on-demand client within its ready timeout: a new link, a
// receive PeerConnection with audio flowing on it (retrying), the watchdogs and
// the talkback backchannel. On failure everything it set up is torn down.
func (c *Client) bringUp() (err error) {
	started := time.Now()
	lctx, lcancel := context.WithCancel(c.ctx)
	l := &link{ctx: lctx, cancel: lcancel, tasks: taskgroup.New(lctx, 32)}
	c.pcMu.Lock()
	if c.ctx.Err() != nil || c.link != nil {
		c.pcMu.Unlock()
		lcancel()
		l.tasks.Close()
		return errClientClosed
	}
	c.link = l
	c.pcMu.Unlock()
	defer func() {
		if err != nil {
			_ = c.tearDownLink()
			err = fmt.Errorf("connect on demand: %w", err)
			log.Printf("[WebRTC] On demand: %s not ready: %v", c.signalingURL, err)
		}
	}()

	ctx, cancel := context.WithTimeout(lctx, c.demand.readyTimeout)
	defer cancel()
	log.Printf("[WebRTC] On demand: connecting %s", c.signalingURL)
	for attempt := 1; ; attempt++ {
		err = c.reconnectOnce(l, ctx)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return fmt.Errorf("no audio within %v: %w", c.demand.readyTimeout, err)
		}
		log.Printf("[WebRTC] On demand: connect attempt %d failed: %v", attempt, err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("no audio within %v: %w", c.demand.readyTimeout, err)
		case <-time.After(connectRetryWait):
		}
	}

	// From here on an outage is the reconnect loop's, as on an
	// always-connected client, until the node goes idle.
	c.reconnectMu.Lock()
	l.up = true
	c.reconnectMu.Unlock()
	c.startWatchdogs(l)

	if c.talkbackEnabled() && c.talkbackIdle <= 0 {
		tb, err := c.ensureTalkback(ctx)
		if err != nil {
			return fmt.Errorf("talkback: %w", err)
		}
		c.waitRouteAttached(ctx, tb)
	}
	log.Printf("[WebRTC] On demand: %s ready in %v", c.signalingURL, time.Since(started).Round(time.Millisecond))
	return nil
}

// waitRouteAttached waits, at most routeAttachWait and within the route's
// grace period, for go2rtc to attach the device's backchannel to the route just
// posted, so the first words are not spoken into a bridge that is still
// starting. It only looks (it never re-posts); a route that does not come up in
// time is the talkback watchdog's.
func (c *Client) waitRouteAttached(ctx context.Context, tb *talkbackSender) {
	ctx, cancel := context.WithTimeout(ctx, routeAttachWait)
	defer cancel()
	t := time.NewTicker(routeAttachPoll)
	defer t.Stop()
	for tb.routeSettling() {
		if active, err := tb.routeActive(ctx); err == nil && active {
			return
		}
		select {
		case <-ctx.Done():
			log.Printf("[Talkback] %s route not attached yet; going on", tb.routeSource())
			return
		case <-t.C:
		}
	}
	log.Printf("[Talkback] %s route not attached yet; going on", tb.routeSource())
}

// onDemandState reports the on-demand state, for diagnostics and tests.
func (c *Client) onDemandState() (demandState, int) {
	c.demand.mu.Lock()
	defer c.demand.mu.Unlock()
	return c.demand.state, c.demand.holds
}

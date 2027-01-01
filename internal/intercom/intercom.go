// Package intercom implements live audio calls through gocalis's nodes.
//
// A call is a conference its participants join and leave while it runs. A
// participant is either a node (a registered audio node: the doorbell, a local
// speakerphone) or a remote (an app or intercom web page, which streams its
// microphone to gocalis and plays the mix gocalis sends back). Every node is taken over for
// as long as it is in the call as a focus.Call, which preempts
// the TTS or ask turn in progress and rejects any other turn until the node
// leaves: the call's mix is the only audio sent to that node's speaker, through
// the node's normal output path (for the doorbell, the one WHIP talkback track
// and AAC-ELD bridge). Each participant hears a mix of every OTHER participant
// (mix-minus), so no one hears themselves. A bell chime tells the call that
// someone joined or left.
//
// A call may wait before it starts: when it is asked to (a doorbell waiting
// alone for somebody at home), or when it rings a node somebody has to answer
// (a Telegram group). It leaves its nodes alone meanwhile. Whoever joins it, or
// a rung node answering, starts it; until then it may play a ring-back tone to
// the nodes that wait in it.
//
// A call ends when fewer than two participants remain, by its deadline (pushed
// back whenever someone joins), or when it is stopped. Every step of its life is
// announced as an event.
package intercom

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/focus"
)

// MaxParticipants bounds one call (nodes plus remotes); each participant costs a
// mixer input/output pair and a playback goroutine.
const MaxParticipants = 16

// bridgeRate is the PCM sample rate the call is mixed at. It matches the
// model/capture rate produced by the transports' OnAudio path.
const bridgeRate = 16000

// drainGrace bounds how long a node that leaves gets to play out its buffered
// tail before its stream is cancelled.
const drainGrace = 3 * time.Second

// remotePrimeMs is the jitter cushion held for a remote's microphone before its
// audio is mixed (and rebuilt after an underrun).
const remotePrimeMs = 60

// remoteMaxMs bounds a remote's buffered audio in each direction (drop-oldest),
// so a network stall followed by a burst cannot build up lasting latency.
const remoteMaxMs = 250

// EchoCanceller removes the acoustic echo of a node's own speaker output from
// its microphone. Playback feeds the far-end reference (what is being played on
// the node); Capture returns the near-end mic with that echo removed. It is fed
// from two goroutines (playback vs. capture) and must tolerate that.
type EchoCanceller interface {
	Playback(farPCM []int16)
	Capture(nearPCM []int16) []int16
	Close()
}

// RemoteSampleRate is the PCM16 rate of a Remote's audio, in both directions.
const RemoteSampleRate = bridgeRate

// Remote is a participant outside gocalis: an app or an intercom web page. Its
// transport pushes the remote's microphone with Push and sends the remote what
// Read returns.
type Remote struct {
	// ID is the remote's participant id, unique among the participants of every
	// call. A named remote gets it when it joins (see NewNamedRemote).
	ID string

	// name is what a named remote's id is made from.
	name string

	notify func(Event)
	mic    *bridge
	out    *bridge
	left   chan struct{}

	// plays is the node this page plays by itself (from the go2rtc viewer it
	// embeds), which gocalis therefore leaves out of what it sends the page.
	plays string
}

// Push queues microphone audio (16 kHz mono PCM16) from the page.
func (r *Remote) Push(pcm []int16) { r.mic.push(pcm) }

// Read returns the next piece of the call's mix for the page (16 kHz mono
// PCM16), blocking until there is some. It returns io.EOF once the page is out
// of the call and everything meant for it has been read.
func (r *Remote) Read(ctx context.Context) ([]int16, error) {
	return r.out.ReadPCM16(ctx, bridgeRate*mixFrameMs/1000)
}

// Left is closed once the page is out of the call (it left, or the call ended)
// and the last event about that has been delivered to its notify callback.
func (r *Remote) Left() <-chan struct{} { return r.left }

// Event is an intercom lifecycle notification emitted to the transport layer.
// It is transport-neutral so this package does not depend on protocol.
type Event struct {
	Event            string   // "intercom_ringing" | "intercom_started" | "intercom_joined" | "intercom_left" | "intercom_extended" | "intercom_ended"
	CallID           string   // the call's id, unique for the life of the engine ("call-1", ...)
	RequestID        string   // the client's own name for the request that began the call
	ParticipantID    string   // who is rung to join a running call, joined or left (a node id or a remote id); on "intercom_started", who started a call that waited for an answer
	NodeIDs          []string // nodes in the call after the event, in join order, including those still being rung
	RemoteIDs        []string // remotes in the call after the event, in join order
	RingingIDs       []string // nodes of NodeIDs still being rung, which are not in the mix yet
	WaitRemaining    float64  // while a call waits with a deadline: seconds left until it gives up (0 otherwise)
	Status           string   // "success" | "error"
	Reason           string   // on "intercom_ended": "timeout" | "stopped" | "left" | "unanswered" | "shutdown" | "error"; on "intercom_left": "unanswered" | "hung_up", or empty
	Message          string   // error detail, when Status == "error"
	DurationSeconds  float64  // on "intercom_ended": how long the call lasted
	RemainingSeconds float64  // otherwise: time left until the call's deadline (while it waits, its whole length, which counts from the answer)
}

// Engine coordinates intercom calls against the central brain.
type Engine struct {
	brain *brain.Brain
	cfg   config.IntercomConfig
	emit  func(Event)

	// newAEC builds a per-node echo canceller. When nil (or AEC disabled in
	// config), mics are mixed verbatim. Injected so the cgo speex backend is
	// pluggable and tests can substitute a fake or none.
	newAEC func(rate, frameSamples, tailSamples int) (EchoCanceller, error)

	// joinChime and leaveChime are what a call plays when someone joins or
	// leaves (PCM16 at bridgeRate).
	joinChime, leaveChime []int16

	// unattended are the nodes nobody is at (config.IntercomConfig.Unattended).
	unattended map[string]bool

	// waitTone is the ring-back tone a call that waits for an answer plays to
	// its nodes when asked to (PCM16 at bridgeRate), again after every
	// waitToneGap of silence.
	waitTone    []int16
	waitToneGap time.Duration

	// baseCtx roots every node takeover so calls survive the short-lived
	// per-request context of the transport that started them, and all end
	// together on Shutdown. baseCancel cancels it.
	baseCtx    context.Context
	baseCancel context.CancelFunc

	// mu guards the registry and the state of every call.
	mu        sync.Mutex
	calls     map[string]*call // participant id -> the call it is in
	remoteSeq int
	callSeq   int

	// outbox holds the notifications still to deliver. They are queued under mu
	// (so their order is the order things happened in) and delivered outside it
	// by a single drain goroutine.
	outbox   []func()
	draining bool
}

// call is one conference. Its fields are guarded by Engine.mu, and its methods
// expect it held unless they say otherwise.
type call struct {
	requestID string // CallOptions.RequestID
	e         *Engine
	id        string
	seq       int
	started   time.Time
	mix       *mixer
	over      chan struct{} // closed when the call has to end

	nodes    []*nodeMember // in join order
	remotes  []*Remote     // in join order
	duration time.Duration // how long the call was asked to last
	deadline time.Time
	waiting  bool   // it has not started: a node somebody has to answer is being rung
	live     bool   // the initial participants are in the mix; later ones join on their own
	ending   bool   // the call is over: nobody can join any more
	reason   string // why it is ending
	failure  string // the error that ended it, if one did

	// attended: somebody who is not an unattended node is or has been in the
	// call, which then ends when the last of them leaves.
	attended bool

	// present are the unattended nodes somebody is at after all, for as long
	// as they are in this call (see CallOptions.Attended).
	present map[string]bool

	// answeredBy is who started the call that waited (the node that answered,
	// or the participant that joined it); answered is closed then.
	answeredBy string
	answered   chan struct{}

	// wait asks the call to wait for an answer even with nobody to ring, and
	// waitFor is how long a waiting call waits (0: as long as somebody is
	// rung). waitDeadline is when it gives up, for a call that waits with one.
	wait         bool
	waitFor      time.Duration
	waitDeadline time.Time

	// waitTone asks for the ring-back tone while the call waits; tones counts
	// the goroutines playing it.
	waitTone bool
	tones    sync.WaitGroup

	// acquiring counts the takeovers under way in the background (see
	// acquireLater): the call is not over until each has let its node go.
	acquiring sync.WaitGroup
}

// nodeMember is a node's place in a call.
type nodeMember struct {
	id string

	// ctx bounds the node's takeover and playback; cancel cuts both short.
	ctx    context.Context
	cancel context.CancelFunc

	// seat ends (cause brain.ErrCallLeft) when the node goes out of the mix,
	// which is when whatever the assistant was doing with it has to stop.
	seat   context.Context
	unseat context.CancelCauseFunc

	turn      *brain.Turn        // the takeover, once the node has been acquired
	ringing   bool               // it is being rung: it is not in the mix until it answers
	joinLater bool               // it answered after somebody else started the call, before it went live
	stopTone  context.CancelFunc // stops its ring-back tone, if it plays one
	out       *bridge            // the node's mix, once it is in the mix
	aec       EchoCanceller      // its echo canceller, if enabled
	gone      bool               // it left the call
	streamed  chan struct{}      // closed once its playback is over and the node is free
}

// NewEngine creates an intercom engine backed by the brain, emitting lifecycle
// events through emit. newAEC may be nil to disable software echo cancellation.
func NewEngine(b *brain.Brain, cfg config.IntercomConfig, emit func(Event), newAEC func(rate, frameSamples, tailSamples int) (EchoCanceller, error)) *Engine {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	unattended := make(map[string]bool)
	for _, id := range cfg.Unattended {
		unattended[id] = true
	}
	return &Engine{
		unattended:  unattended,
		brain:       b,
		cfg:         cfg,
		emit:        emit,
		newAEC:      newAEC,
		joinChime:   joinChime,
		leaveChime:  leaveChime,
		waitTone:    waitTone,
		waitToneGap: waitToneGap,
		baseCtx:     baseCtx,
		baseCancel:  baseCancel,
		calls:       make(map[string]*call),
	}
}

// Shutdown ends every active call (reason "shutdown") and prevents new ones.
func (e *Engine) Shutdown() { e.baseCancel() }

// CallOptions is how a call asked for with Connect is to be.
type CallOptions struct {
	// RequestID is the client's own name for the request. The events of a new call
	// carry it.
	RequestID string

	// Duration is how long the call lasts from now at least; when <= 0 the
	// configured default is used.
	Duration time.Duration

	// Wait has a new call wait for an answer even when it rings nobody: it
	// leaves its nodes alone until a participant joins it, or a node it rings
	// answers. With it the call may have a single node (a doorbell waiting
	// for somebody at home).
	Wait bool

	// WaitTimeout is how long a new call that waits (because of Wait, or
	// because it rings a node) waits for an answer before it ends
	// ("unanswered"). A call that waits with a timeout goes on waiting when a
	// node it rings is not answered. When <= 0: the configured default with
	// Wait, and without it as long as a node is rung. It does nothing on a
	// call that does not wait.
	WaitTimeout time.Duration

	// WaitTone plays a ring-back tone to the nodes of a new call that waits
	// for an answer (all but the ones being rung) until it starts or ends. It
	// does nothing on a call that does not wait.
	WaitTone bool

	// Attended names the nodes of the list somebody is at, of those that are
	// not as a rule (config.IntercomConfig.Unattended): who asked for the call
	// by voice at the camera in the yard, say. In this call they count as any
	// other node, until they leave it.
	Attended []string
}

// Connect puts the given nodes (two or more, distinct) in a call together. When
// none of them is in a call, a new one starts ("intercom_started"). When some
// already are in one, the others join it ("intercom_joined" for each). It
// returns at once: the call runs in the background.
//
// The list may also name remotes that are in a call (an app): that call is the
// one the nodes join. That is how a remote brings more nodes into its call.
//
// A new call waits for an answer when opts.Wait asks for it (then a single node
// will do), or when one of its nodes is one somebody has to answer and nobody
// is on: that node is rung. A call that waits announces "intercom_ringing", and
// leaves its nodes alone (free for any other turn) until it is answered, the
// ones not rung hearing the ring-back tone if opts.WaitTone asks for it. It is
// answered by a rung node answering, or by any other participant joining it (a
// node here, or a remote with ConnectRemote): it starts at once
// ("intercom_started", naming who started it in ParticipantID). A rung node
// that has not answered by then keeps ringing, to join the running call:
// "intercom_joined" once answered, or "intercom_left" with reason "unanswered"
// when nobody does. A node somebody is already on answers at once: such a call
// does not wait.
//
// A call that waits with a timeout (opts.WaitTimeout, or opts.Wait and the
// configured default) ends at it unanswered ("intercom_ended", reason
// "unanswered"), and stops ringing whoever it still rings. Until then it goes
// on waiting while a node not being rung is in it, even when a rung node is
// not answered. A call that waits only because it rings ends unanswered once
// nobody is left being rung. Joining a running call, a node somebody has to
// answer is announced with "intercom_ringing" and "intercom_joined" once
// answered. Wait, WaitTimeout and WaitTone do nothing for nodes that join a
// call already there.
func (e *Engine) Connect(nodes []string, opts CallOptions) error {
	uniq, err := distinctNodes(nodes)
	if err != nil {
		return err
	}
	switch {
	case len(uniq) == 1 && opts.Wait:
		// A call that waits alone waits for somebody to join it: the node
		// has to be one that is always there.
		if e.brain.GetNodeHandle(uniq[0]) == nil {
			return fmt.Errorf("node '%s' not registered", uniq[0])
		}
		if e.brain.IsCallee(uniq[0]) {
			return fmt.Errorf("an intercom call that waits alone needs a node that is always there")
		}
	case len(uniq) < 2:
		return fmt.Errorf("intercom requires at least two distinct nodes, or one with wait")
	}
	if len(uniq) > MaxParticipants {
		return fmt.Errorf("intercom supports at most %d participants", MaxParticipants)
	}
	for _, n := range opts.Attended {
		if !slices.Contains(uniq, n) {
			return fmt.Errorf("attended names '%s', which is not among the nodes", n)
		}
	}
	var remotes []string
	for _, n := range uniq {
		if e.brain.GetNodeHandle(n) == nil {
			remotes = append(remotes, n)
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.baseCtx.Err() != nil {
		return fmt.Errorf("intercom engine is shutting down")
	}
	// An id that is no node has to be a remote in a call, which then is the
	// call to join.
	for _, id := range remotes {
		if c := e.calls[id]; c == nil || !slices.ContainsFunc(c.remotes, func(r *Remote) bool { return r.ID == id }) {
			return fmt.Errorf("node '%s' not registered", id)
		}
	}
	var c *call
	var joiners []string
	for _, n := range uniq {
		switch in := e.calls[n]; {
		case in == nil:
			joiners = append(joiners, n)
		case c != nil && in != c:
			return fmt.Errorf("nodes are in different intercom calls")
		default:
			c = in
		}
	}
	if c == nil {
		c = e.newCall(opts.Duration)
		c.requestID = opts.RequestID
		c.wait = opts.Wait
		c.waitFor = opts.WaitTimeout
		if c.waitFor <= 0 && opts.Wait {
			c.waitFor = time.Duration(e.cfg.GetDefaultWaitSeconds() * float64(time.Second))
		}
		c.waitTone = opts.WaitTone
		for _, n := range uniq {
			c.addNode(n)
		}
		c.attend(opts.Attended)
		c.open()
		go c.run()
		return nil
	}
	if len(joiners) == 0 {
		return fmt.Errorf("nodes are already in the same intercom call")
	}
	if err := c.admit(len(joiners)); err != nil {
		return err
	}
	c.extend(opts.Duration)
	c.attend(opts.Attended)
	for _, n := range joiners {
		m := c.addNode(n)
		switch {
		case e.brain.NeedsAnswer(n):
			// It rings on its own, whatever the others do.
			m.ringing = true
			c.announce(c.event("intercom_ringing", n))
			c.acquireLater(m)
			continue
		case c.waiting:
			// Joining a call that waits for an answer answers it: the call
			// starts, and its start is the joiner's announcement. A second
			// joiner before it is live is one more of those the start lists.
			c.answerBy(n)
		default:
			c.announce(c.event("intercom_joined", n))
			if c.live {
				c.acquireLater(m)
			}
		}
		c.meet(n)
	}
	return nil
}

// NewRemote creates a remote participant, ready to be passed to ConnectRemote.
// Its id ("web-1", ...) is unique within this engine. notify, when not nil,
// receives every event of the call the remote is in, in order; it must not
// block.
func (e *Engine) NewRemote(notify func(Event)) *Remote {
	return e.NewNamedRemote("", notify)
}

// NewNamedRemote is NewRemote for a remote that says who it is (the app of
// "maria"). Its id is the name, or, when a node or a participant of a call
// already has that id, the name with a number ("maria-3"). It gets its id when
// it joins, in ConnectRemote. Without a name it is NewRemote.
func (e *Engine) NewNamedRemote(name string, notify func(Event)) *Remote {
	id := ""
	if name == "" {
		e.mu.Lock()
		e.remoteSeq++
		id = fmt.Sprintf("web-%d", e.remoteSeq)
		e.mu.Unlock()
	}
	mic := newBridgeBuffer(bridgeRate, bridgeRate*remoteMaxMs/1000)
	mic.prime = bridgeRate * remotePrimeMs / 1000
	return &Remote{
		ID:     id,
		name:   name,
		notify: notify,
		mic:    mic,
		out:    newBridgeBuffer(bridgeRate, bridgeRate*remoteMaxMs/1000),
		left:   make(chan struct{}),
	}
}

// ConnectRemote puts the remote in a call with the node: it joins the call the
// node is in ("intercom_joined"), or starts one with it ("intercom_started").
// Joining a call that waits for an answer answers it, as in Connect: the call
// starts ("intercom_started", with the remote in ParticipantID). playsNode
// tells that the page plays that node by itself (from its go2rtc viewer), so
// gocalis sends it the rest of the call only. duration is as in Connect.
func (e *Engine) ConnectRemote(r *Remote, nodeID string, playsNode bool, duration time.Duration) error {
	if e.brain.GetNodeHandle(nodeID) == nil {
		return fmt.Errorf("node '%s' not registered", nodeID)
	}
	if r.ID != "" && e.brain.GetNodeHandle(r.ID) != nil {
		return fmt.Errorf("remote id '%s' clashes with a node", r.ID)
	}
	if playsNode {
		r.plays = nodeID
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.baseCtx.Err() != nil {
		return fmt.Errorf("intercom engine is shutting down")
	}
	if r.ID == "" {
		id := r.name
		for e.calls[id] != nil || e.brain.GetNodeHandle(id) != nil {
			e.remoteSeq++
			id = fmt.Sprintf("%s-%d", r.name, e.remoteSeq)
		}
		r.ID = id
	}
	if e.calls[r.ID] != nil {
		return fmt.Errorf("remote '%s' is already in an intercom call", r.ID)
	}
	c := e.calls[nodeID]
	if c == nil {
		c = e.newCall(duration)
		c.addNode(nodeID)
		c.addRemote(r)
		c.open()
		go c.run()
		return nil
	}
	if err := c.admit(1); err != nil {
		return err
	}
	c.extend(duration)
	c.addRemote(r)
	if c.waiting {
		// It answers the call: the start announces it.
		c.answerBy(r.ID)
	} else {
		c.announce(c.event("intercom_joined", r.ID))
	}
	if c.live {
		c.attachRemote(r)
		c.mix.play(c.e.joinChime, "")
	}
	return nil
}

// Leave takes one participant (a node id or a remote id) out of its call. The
// call goes on for the others, unless fewer than two remain. It returns false
// when the participant is not in a call.
func (e *Engine) Leave(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.calls[id]
	if c == nil {
		return false
	}
	if !c.ending {
		c.remove(id, "", "")
	}
	return true
}

// LeaveRemote is Leave for this very remote: it does nothing (and returns false)
// when the remote is out of its call already, even if a newer remote got the
// same id since.
func (e *Engine) LeaveRemote(r *Remote) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.calls[r.ID]
	if c == nil || !slices.Contains(c.remotes, r) {
		return false
	}
	if !c.ending {
		c.remove(r.ID, "", "")
	}
	return true
}

// Stop ends the whole call that the participant is in, for everyone. It returns
// false when the participant is not in a call.
func (e *Engine) Stop(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.calls[id]
	if c == nil {
		return false
	}
	c.end("stopped")
	return true
}

// Extend pushes back the deadline of the call the participant is in, so that it
// lasts at least duration from now (when <= 0, the configured default), and
// announces it ("intercom_extended") when that moved the deadline: a call with
// more time left than asked for is left as it is. It returns false when the
// participant is not in a call.
func (e *Engine) Extend(id string, duration time.Duration) bool {
	return e.extend(id, duration, false)
}

// ExtendAndTell is Extend for somebody who only hears the events: the call is
// announced ("intercom_extended", with the time it has left) also when it had
// more time than asked for.
func (e *Engine) ExtendAndTell(id string, duration time.Duration) bool {
	return e.extend(id, duration, true)
}

func (e *Engine) extend(id string, duration time.Duration, tell bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.calls[id]
	if c == nil || c.ending {
		return false
	}
	if c.extend(duration) || tell {
		c.announce(c.event("intercom_extended", id))
	}
	return true
}

// CallOf describes the call the participant is in, or returns nil when it is in
// none (or the call is ending).
func (e *Engine) CallOf(id string) *CallInfo {
	e.mu.Lock()
	c := e.calls[id]
	e.mu.Unlock()
	if c == nil {
		return nil
	}
	for _, info := range e.Calls() {
		if info.CallID == c.id {
			return &info
		}
	}
	return nil
}

// CallInfo describes a call in progress.
type CallInfo struct {
	CallID           string   `json:"call_id"`
	NodeIDs          []string `json:"node_ids"`
	RemoteIDs        []string `json:"remote_ids"`
	RingingIDs       []string `json:"ringing_ids,omitempty"`            // nodes of NodeIDs still being rung
	WaitRemaining    float64  `json:"wait_remaining_seconds,omitempty"` // while it waits with a deadline: seconds left until it gives up
	Ringing          bool     `json:"ringing"`                          // it waits for somebody to answer before it starts
	StartedAt        int64    `json:"started_at"`                       // unix seconds; when it was asked for, while ringing
	RemainingSeconds float64  `json:"remaining_seconds"`
}

// Calls lists the calls in progress, oldest first. A call that is ending is not
// listed.
func (e *Engine) Calls() []CallInfo {
	e.mu.Lock()
	defer e.mu.Unlock()
	var calls []*call
	for _, c := range e.calls {
		if !c.ending && !slices.Contains(calls, c) {
			calls = append(calls, c)
		}
	}
	slices.SortFunc(calls, func(a, b *call) int { return a.seq - b.seq })
	out := make([]CallInfo, 0, len(calls))
	for _, c := range calls {
		ev := c.event("", "")
		info := CallInfo{
			CallID:           c.id,
			NodeIDs:          append([]string{}, ev.NodeIDs...),
			RemoteIDs:        append([]string{}, ev.RemoteIDs...),
			RingingIDs:       ev.RingingIDs,
			WaitRemaining:    ev.WaitRemaining,
			Ringing:          c.waiting && c.answeredBy == "",
			StartedAt:        c.started.Unix(),
			RemainingSeconds: ev.RemainingSeconds,
		}
		out = append(out, info)
	}
	return out
}

// timeout resolves a requested call length against the configured default.
func (e *Engine) timeout(duration time.Duration) time.Duration {
	if duration > 0 {
		return duration
	}
	return time.Duration(e.cfg.GetDefaultTimeoutSeconds() * float64(time.Second))
}

// newCanceller builds a node's echo canceller, or nil when echo cancellation is
// off or unavailable (the microphone is then mixed verbatim).
func (e *Engine) newCanceller(nodeID string) EchoCanceller {
	if !e.cfg.EchoCancellation.Enabled || e.newAEC == nil {
		return nil
	}
	frame := bridgeRate * e.cfg.EchoCancellation.GetFrameMs() / 1000
	tail := bridgeRate * e.cfg.EchoCancellation.GetTailMs() / 1000
	c, err := e.newAEC(bridgeRate, frame, tail)
	if err != nil {
		log.Printf("[Intercom] no echo cancellation for '%s': %v\n", nodeID, err)
		return nil
	}
	return c
}

// post queues a notification for delivery outside mu, after the ones queued
// before it. The caller holds mu.
func (e *Engine) post(fn func()) {
	e.outbox = append(e.outbox, fn)
	if !e.draining {
		e.draining = true
		go e.drain()
	}
}

// drain delivers the queued notifications one by one. It does not hold mu while
// delivering.
func (e *Engine) drain() {
	for {
		e.mu.Lock()
		if len(e.outbox) == 0 {
			e.draining = false
			e.mu.Unlock()
			return
		}
		fn := e.outbox[0]
		e.outbox = e.outbox[1:]
		e.mu.Unlock()
		fn()
	}
}

func (e *Engine) newCall(duration time.Duration) *call {
	now := time.Now()
	e.callSeq++
	return &call{
		e:        e,
		id:       fmt.Sprintf("call-%d", e.callSeq),
		seq:      e.callSeq,
		started:  now,
		mix:      newMixer(bridgeRate),
		over:     make(chan struct{}),
		answered: make(chan struct{}),
		duration: duration,
		deadline: now.Add(e.timeout(duration)),
	}
}

// open announces a new call: started, or, when it waits for an answer (it was
// asked to, or one of its nodes has to be answered first), ringing. Every node
// somebody has to answer rings on its own, at once, so the call does not hang
// on any of them: the first to answer a call that waits starts it, and the
// others (and those that answer after somebody joined) join the running call
// when they answer. A node somebody is already on answers at once, so a call
// with one does not wait. A call that waits plays its ring-back tone, if asked
// to.
func (c *call) open() {
	waits := c.wait
	answered := ""
	for _, m := range c.nodes {
		switch {
		case c.e.brain.NeedsAnswer(m.id):
			m.ringing = true
			waits = true
			c.acquireLater(m)
		case answered == "" && c.e.brain.IsCallee(m.id):
			answered = m.id
		}
		if !m.ringing {
			c.meet(m.id)
		}
	}
	if waits && answered != "" && len(c.nodes) >= 2 {
		// Somebody is on already: the call starts, answered by them.
		c.announce(c.event("intercom_started", answered))
		return
	}
	if !waits {
		c.announce(c.event("intercom_started", ""))
		return
	}
	c.waiting = true
	if c.waitFor > 0 {
		c.waitDeadline = time.Now().Add(c.waitFor)
	}
	c.announce(c.event("intercom_ringing", ""))
	if c.waitTone {
		c.startTones()
	}
}

// startTones plays the ring-back tone to every node of the call that is not
// being rung, until the call is answered or ends, or the node leaves.
//
// The tone is played in turns of its own (focus.Tone), one
// per tone, not by taking the nodes over. While the call waits its nodes are
// not in it yet: they must keep working for everything else, as the doorbell
// says "un momento, por favor" or asks who is there while the group is rung. A
// tone only plays when nobody else wants the node and gives way at
// once to any turn that comes, so a speak, play or ask on the node goes ahead as
// if the tone were not there, and the tone carries on after it. Taking the node
// over (as the call does once live) would reject those turns, and an ordinary
// turn per tone would make each of them wait for the tone to finish. When the
// call goes live, taking the node over cuts off a tone in progress, and the
// call's audio only starts once the tone's turn has let go.
func (c *call) startTones() {
	for _, m := range c.nodes {
		if m.ringing || c.e.brain.IsCallee(m.id) {
			continue
		}
		ctx, stop := context.WithCancel(m.ctx)
		m.stopTone = stop
		c.tones.Add(1)
		go c.ringBack(ctx, m.id)
	}
}

// stopTones stops the ring-back tone; tones in progress are cut short.
func (c *call) stopTones() {
	for _, m := range c.nodes {
		if m.stopTone != nil {
			m.stopTone()
		}
	}
}

// ringBack plays the ring-back tone on the node, a tone after every gap of
// silence, until ctx ends. It does not take mu.
func (c *call) ringBack(ctx context.Context, nodeID string) {
	defer c.tones.Done()
	e := c.e
	reported := false
	for {
		turn, err := e.brain.Acquire(ctx, nodeID, focus.Claim{Use: focus.Tone})
		if err == nil {
			err = focus.Reason(turn.Context(), turn.Play(turn.Context(), e.waitTone, bridgeRate))
			turn.Release()
		}
		if ctx.Err() != nil {
			return
		}
		// Another turn wanted the node: the tone resumes after it.
		if err != nil && !errors.Is(err, focus.ErrYielded) && !reported {
			reported = true
			log.Printf("[Intercom] no ring-back tone on '%s': %v\n", nodeID, err)
		}
		timer := time.NewTimer(e.waitToneGap)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

// admit tells whether n more participants may join the call.
func (c *call) admit(n int) error {
	if c.ending {
		return fmt.Errorf("the intercom call is ending")
	}
	if len(c.nodes)+len(c.remotes)+n > MaxParticipants {
		return fmt.Errorf("intercom supports at most %d participants", MaxParticipants)
	}
	return nil
}

// extend pushes the deadline back so the call lasts at least duration from now.
// It reports whether the deadline moved.
func (c *call) extend(duration time.Duration) bool {
	// A call that has not started counts its time from the answer (goLive):
	// keep the longest it was asked to last.
	if c.waiting && c.e.timeout(duration) > c.e.timeout(c.duration) {
		c.duration = duration
	}
	if d := time.Now().Add(c.e.timeout(duration)); d.After(c.deadline) {
		c.deadline = d
		return true
	}
	return false
}

func (c *call) addNode(id string) *nodeMember {
	ctx, cancel := context.WithCancel(c.e.baseCtx)
	seat, unseat := context.WithCancelCause(ctx)
	m := &nodeMember{id: id, ctx: ctx, cancel: cancel, seat: seat, unseat: unseat, streamed: make(chan struct{})}
	c.nodes = append(c.nodes, m)
	c.e.calls[id] = c
	return m
}

func (c *call) addRemote(r *Remote) {
	c.remotes = append(c.remotes, r)
	c.e.calls[r.ID] = c
	c.meet(r.ID)
}

// event builds a lifecycle event from the call as it is now.
func (c *call) event(name, participant string) Event {
	ev := Event{Event: name, CallID: c.id, RequestID: c.requestID, ParticipantID: participant, Status: "success"}
	for _, m := range c.nodes {
		ev.NodeIDs = append(ev.NodeIDs, m.id)
	}
	for _, r := range c.remotes {
		ev.RemoteIDs = append(ev.RemoteIDs, r.ID)
	}
	if name != "intercom_ended" {
		for _, m := range c.nodes {
			if m.ringing {
				ev.RingingIDs = append(ev.RingingIDs, m.id)
			}
		}
	}
	if c.waiting && c.answeredBy == "" && !c.waitDeadline.IsZero() && name != "intercom_ended" {
		ev.WaitRemaining = max(0, time.Until(c.waitDeadline).Seconds())
	}
	if name == "intercom_ended" {
		ev.Reason = c.reason
		ev.DurationSeconds = time.Since(c.started).Seconds()
		if c.failure != "" {
			ev.Status = "error"
			ev.Message = c.failure
		}
	} else if c.waiting {
		// Its time counts from the answer.
		ev.RemainingSeconds = c.e.timeout(c.duration).Seconds()
	} else {
		ev.RemainingSeconds = max(0, time.Until(c.deadline).Seconds())
	}
	return ev
}

// announce sends the event to the event bus and to every page in the call, plus
// the given ones (a page that has just left).
func (c *call) announce(ev Event, also ...*Remote) {
	pages := append(slices.Clone(c.remotes), also...)
	c.e.post(func() {
		c.e.emit(ev)
		for _, r := range pages {
			if r.notify != nil {
				r.notify(ev)
			}
		}
	})
}

// end makes the call finish for the given reason, unless it already is.
func (c *call) end(reason string) {
	if c.ending {
		return
	}
	c.ending = true
	c.reason = reason
	close(c.over)
	c.stopTones()
	// Nodes still being taken over are not needed any more.
	for _, m := range c.nodes {
		if m.out == nil {
			m.cancel()
		}
	}
}

// remove takes a participant out of the call: it left, for the given reason if
// there is one to tell ("unanswered", "hung_up"), or was lost to an error
// (failure). The call ends when that leaves fewer than two, or only unattended
// nodes where somebody has been.
func (c *call) remove(id, reason, failure string) {
	delete(c.e.calls, id)
	delete(c.present, id)
	var page *Remote
	if i := slices.IndexFunc(c.nodes, func(m *nodeMember) bool { return m.id == id }); i >= 0 {
		m := c.nodes[i]
		c.nodes = slices.Delete(c.nodes, i, i+1)
		m.gone = true
		c.detachNode(m, c.e.leaveChime)
	} else if i := slices.IndexFunc(c.remotes, func(r *Remote) bool { return r.ID == id }); i >= 0 {
		page = c.remotes[i]
		c.remotes = slices.Delete(c.remotes, i, i+1)
		c.detachRemote(page, nil)
	}

	ev := c.event("intercom_left", id)
	ev.Reason = reason
	if failure != "" {
		ev.Status = "error"
		ev.Message = failure
	}
	if page != nil {
		c.announce(ev, page)
		c.e.post(func() { close(page.left) })
	} else {
		c.announce(ev)
	}

	var goesOn bool
	ringing := slices.ContainsFunc(c.nodes, func(m *nodeMember) bool { return m.ringing })
	switch {
	case c.waiting && c.answeredBy == "" && !c.waitDeadline.IsZero():
		// A call that waits with a deadline waits on while a node that
		// does not have to be answered is in it; the deadline ends it.
		goesOn = slices.ContainsFunc(c.nodes, func(m *nodeMember) bool { return !m.ringing })
	case c.waiting && c.answeredBy == "":
		// A call that waits only because it rings is over once nobody is
		// left to answer it, however many wait in it.
		goesOn = ringing && len(c.nodes)+len(c.remotes) >= 2
	default:
		goesOn = len(c.nodes)+len(c.remotes) >= 2 && !c.abandoned()
	}
	switch {
	case goesOn:
		if c.live {
			c.mix.play(c.e.leaveChime, "")
		}
	case failure != "":
		c.failure = failure
		c.end("error")
	case reason == "unanswered" && !c.live && c.answeredBy == "":
		// The call never started.
		c.end("unanswered")
	default:
		c.end("left")
	}
}

// meet notes that the participant takes part: from when it joins, before the
// call is live too, or from when it answers, if it has to be rung.
func (c *call) meet(id string) {
	if !c.nobodyAt(id) {
		c.attended = true
	}
	if !c.attended {
		return
	}
	// Also for an unattended node: somebody may have been at it when it was in
	// the call before.
	apart := make(map[string]bool)
	for id := range c.e.unattended {
		apart[id] = c.nobodyAt(id)
	}
	c.mix.keepApart(apart)
}

func (c *call) nobodyAt(id string) bool { return c.e.unattended[id] && !c.present[id] }

// attend notes that somebody is at the nodes. The ones that are in the call
// already take part from now on; the others do when they join.
func (c *call) attend(ids []string) {
	for _, id := range ids {
		if c.present == nil {
			c.present = make(map[string]bool)
		}
		c.present[id] = true
		if c.e.calls[id] == c {
			c.meet(id)
		}
	}
}

// abandoned tells whether only unattended nodes are left in a call that
// somebody has been in. A node still being rung is somebody.
func (c *call) abandoned() bool {
	return c.attended && len(c.remotes) == 0 &&
		!slices.ContainsFunc(c.nodes, func(m *nodeMember) bool { return !c.nobodyAt(m.id) })
}

// answerBy starts the call that waits for an answer, answered by the
// participant: a node that answered, or a participant that joined it. Its
// ring-back tone stops, and run takes the other nodes over and puts everyone in
// the mix; nodes still being rung join later, when they answer. It does nothing
// when the call does not wait or somebody answered it already.
func (c *call) answerBy(id string) {
	if !c.waiting || c.answeredBy != "" || c.ending {
		return
	}
	c.answeredBy = id
	c.stopTones()
	close(c.answered)
}

// goLive puts every participant in the mix and starts mixing. A call that was
// waiting for somebody to answer starts here: its time runs from now.
func (c *call) goLive() {
	c.live = true
	if c.waiting {
		c.waiting = false
		c.started = time.Now()
		c.deadline = c.started.Add(c.e.timeout(c.duration))
		c.announce(c.event("intercom_started", c.answeredBy))
		for _, m := range c.nodes {
			if m.joinLater {
				m.joinLater = false
				c.announce(c.event("intercom_joined", m.id))
			}
		}
	}
	// Nodes still being rung go in when they answer.
	for _, m := range c.nodes {
		if m.turn != nil {
			c.attachNode(m)
		}
	}
	for _, r := range c.remotes {
		c.attachRemote(r)
	}
	c.mix.play(c.e.joinChime, "")
	go c.mix.run()

	aec := "OFF"
	if c.e.cfg.EchoCancellation.Enabled && c.e.newAEC != nil {
		aec = "ON"
	}
	log.Printf("[Intercom] %s started (echo cancellation %s)\n", c.participants(), aec)
}

// attachNode puts an acquired node in the mix: its microphone (echo-cancelled
// when enabled) becomes a talker and its speaker plays its mix-minus. From here
// on the brain reaches the node through its line into the call.
func (c *call) attachNode(m *nodeMember) {
	// Whoever answers a call does so on a device that cancels its own echo.
	if !c.e.brain.IsCallee(m.id) {
		m.aec = c.e.newCanceller(m.id)
	}
	in := newBridgeBuffer(bridgeRate, bridgeRate/2)
	m.out = newBridgeBuffer(bridgeRate, bridgeRate/2)
	c.mix.addTalker(m.id, in)
	c.mix.addListener(m.id, m.out, "")

	aec := m.aec
	c.e.brain.EnterCall(m.id, c, func(samples []float32) {
		pcm := audio.FloatToPCM16(samples)
		if aec != nil {
			pcm = aec.Capture(pcm)
		}
		in.push(pcm)
	}, newLine(c.mix, m.id, m.seat))
	go c.stream(m)
}

func (c *call) attachRemote(r *Remote) {
	c.mix.addTalker(r.ID, r.mic)
	c.mix.addListener(r.ID, r.out, r.plays)
}

// detachNode takes a node out of the mix and lets it go: its speaker plays what
// is still buffered plus tail, then the node is free for other turns.
func (c *call) detachNode(m *nodeMember, tail []int16) {
	if m.out == nil {
		// Never made it into the mix: it is still being taken over, or it was
		// and is waiting for the call to go live.
		m.cancel()
		if m.turn != nil {
			m.turn.Release()
		}
		return
	}
	c.e.brain.LeaveCall(m.id)
	m.unseat(brain.ErrCallLeft)
	c.mix.remove(m.id)
	m.out.push(tail)
	m.out.close()
	go func() {
		// A playback blocked on something other than its source (an rtc_stream
		// node still connecting) only unwinds on its context.
		select {
		case <-m.streamed:
		case <-time.After(drainGrace):
		}
		m.cancel()
	}()
}

// detachRemote takes a page out of the mix; it still gets tail.
func (c *call) detachRemote(r *Remote, tail []int16) {
	c.mix.remove(r.ID)
	r.out.push(tail)
	r.out.close()
}

// participants lists who is in the call, for logs.
func (c *call) participants() string {
	ev := c.event("", "")
	return strings.Join(append(ev.NodeIDs, ev.RemoteIDs...), ", ")
}

// acquireLater takes the member's node over in the background (see acquire),
// for a node that is rung or that joins a running call. run waits for it before
// it announces the end of the call, so the node is free by then. The caller
// holds mu, and the call is not ending.
func (c *call) acquireLater(m *nodeMember) {
	c.acquiring.Go(func() { c.acquire(m) })
}

// acquire takes the member's node over for the call, cutting off whatever the
// node was doing. Once the call is live the node goes straight into the mix;
// before that, run puts every initial participant in together. It takes mu.
func (c *call) acquire(m *nodeMember) {
	e := c.e
	turn, err := e.brain.Acquire(m.ctx, m.id, focus.Claim{Use: focus.Call})

	e.mu.Lock()
	defer e.mu.Unlock()
	shutdown := e.baseCtx.Err() != nil
	if err == nil && (m.gone || c.ending || shutdown) {
		turn.Release()
	}
	switch {
	case m.gone || c.ending:
		// It left, or the call ended, while the node was being taken over.
	case shutdown:
		c.end("shutdown")
	case errors.Is(err, audionode.ErrUnanswered):
		c.remove(m.id, "unanswered", "")
	case err != nil:
		c.remove(m.id, "", "could not acquire node '"+m.id+"': "+err.Error())
	default:
		m.turn = turn
		if m.ringing {
			m.ringing = false
			c.meet(m.id)
			switch {
			case c.waiting && c.answeredBy == "":
				// The first to answer a call that waits starts it.
				c.answerBy(m.id)
			case c.waiting:
				// Somebody else started the call, which is not live yet: it
				// joins right after the start.
				m.joinLater = true
			default:
				c.announce(c.event("intercom_joined", m.id))
			}
		}
		if c.live {
			c.attachNode(m)
			c.mix.play(c.e.joinChime, "")
		}
	}
}

// stream plays the node's mix on its speaker until the node leaves the call,
// then frees the node. A playback failure drops the node from the call. It
// takes mu.
func (c *call) stream(m *nodeMember) {
	defer close(m.streamed)
	var played func(pcm []int16)
	if m.aec != nil {
		// What the node plays is its echo canceller's far-end reference.
		played = m.aec.Playback
	}
	err := m.turn.StreamOut(m.turn.Context(), m.out, played)
	hungUp := m.turn.HungUp() || errors.Is(err, audionode.ErrHungUp)
	if (err != nil || hungUp) && m.ctx.Err() == nil {
		c.e.mu.Lock()
		switch {
		case m.gone || c.ending:
		case hungUp:
			c.remove(m.id, "hung_up", "")
		default:
			c.remove(m.id, "", err.Error())
		}
		c.e.mu.Unlock()
	}
	m.turn.Release()
	if m.aec != nil {
		m.aec.Close()
	}
}

// run drives a call end to end: ring the nodes somebody has to answer, wait
// for an answer if the call needs one, take the other nodes over, put everyone
// in the mix, wait for the call to be over, then let every participant go and
// announce the end. It takes mu.
func (c *call) run() {
	e := c.e

	e.mu.Lock()
	waiting := c.waiting
	e.mu.Unlock()

	// A call that waits leaves its other nodes alone (free for any other
	// turn) until somebody answers it.
	if waiting {
		e.mu.Lock()
		var giveUp <-chan time.Time
		if !c.waitDeadline.IsZero() {
			timer := time.NewTimer(time.Until(c.waitDeadline))
			defer timer.Stop()
			giveUp = timer.C
		}
		e.mu.Unlock()
		select {
		case <-c.answered:
		case <-c.over:
		case <-giveUp:
			// Nobody answered in time: whoever is still rung stops ringing
			// as the call ends.
			e.mu.Lock()
			if c.answeredBy == "" {
				c.end("unanswered")
			}
			e.mu.Unlock()
		case <-e.baseCtx.Done():
			e.mu.Lock()
			c.end("shutdown")
			e.mu.Unlock()
		}
	}

	// Take the other nodes over one by one; the call goes live once none is
	// left. Whoever joins meanwhile is one more initial participant.
	for {
		e.mu.Lock()
		var next *nodeMember
		for _, m := range c.nodes {
			if m.turn == nil && !m.ringing {
				next = m
				break
			}
		}
		if next == nil && !c.ending {
			c.goLive()
		}
		ready := next == nil || c.ending
		e.mu.Unlock()
		if ready {
			break
		}
		c.acquire(next)
	}

	// Wait for the deadline (which joins push back), the end of the call, or
	// process shutdown.
	for {
		e.mu.Lock()
		left := time.Until(c.deadline)
		if left <= 0 {
			c.end("timeout")
		}
		ending := c.ending
		e.mu.Unlock()
		if ending {
			break
		}
		timer := time.NewTimer(left)
		select {
		case <-timer.C:
		case <-c.over:
		case <-e.baseCtx.Done():
			e.mu.Lock()
			c.end("shutdown")
			e.mu.Unlock()
		}
		timer.Stop()
	}

	// Let everyone go. Each one still plays the leave chime, so both sides hear
	// that the call is over; the nodes are free once their playback has drained.
	e.mu.Lock()
	tail := e.leaveChime
	if c.reason == "shutdown" {
		tail = nil
	}
	var playing []chan struct{}
	for _, m := range c.nodes {
		if m.out != nil {
			playing = append(playing, m.streamed)
		}
		c.detachNode(m, tail)
	}
	for _, r := range c.remotes {
		c.detachRemote(r, tail)
	}
	live := c.live
	e.mu.Unlock()

	if live {
		c.mix.stop()
	}
	for _, done := range playing {
		<-done
	}
	// A ring-back tone that was cut short has let its node go too, and so has
	// a node that was still being rung or taken over.
	c.tones.Wait()
	c.acquiring.Wait()

	// Only now is every node free again: take the call off the registry and
	// announce its end.
	e.mu.Lock()
	for _, m := range c.nodes {
		delete(e.calls, m.id)
	}
	for _, r := range c.remotes {
		delete(e.calls, r.ID)
	}
	ev := c.event("intercom_ended", "")
	c.announce(ev)
	pages := slices.Clone(c.remotes)
	e.post(func() {
		for _, r := range pages {
			close(r.left)
		}
	})
	who := c.participants()
	e.mu.Unlock()
	log.Printf("[Intercom] %s ended (%s, %.0fs)\n", who, ev.Reason, ev.DurationSeconds)
}

// distinctNodes drops empty ids from a node list and rejects repeats.
func distinctNodes(nodes []string) ([]string, error) {
	seen := make(map[string]bool, len(nodes))
	uniq := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n == "" {
			continue
		}
		if seen[n] {
			return nil, fmt.Errorf("intercom node '%s' listed more than once", n)
		}
		seen[n] = true
		uniq = append(uniq, n)
	}
	return uniq, nil
}

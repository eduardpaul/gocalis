// Package brain implements the central orchestrator that owns all audio nodes,
// enforces turn-taking, and routes global commands such as TTS to one or all devices.
package brain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/config"
	"gocalis/internal/diagnostics"
	"gocalis/internal/node"
	"gocalis/internal/session"
	"gocalis/internal/wakeflow"
)

// NodeHandle bundles everything the brain needs to control a single physical audio node.
type NodeHandle struct {
	Recorder *diagnostics.Recorder
	Node     *node.PhysicalNode
	Audio    audionode.AudioNode
	Config   config.NodeConfig
	// queue serializes turns (speak utterances and full ask flows) on this node
	// so a lower-priority speak waits for an in-progress higher-priority ask
	// instead of cutting into it. Assigned by RegisterNode.
	queue *nodeQueue
	// wakeOff: the wake word was switched off (the "set" command). The brain
	// keeps what was set by node id and applies it here when the node
	// registers and on every change; the audio path reads it.
	wakeOff atomic.Bool
	// soundUntil: the sound meter is on until then (unix ms; the "sound"
	// command). Not kept across restarts.
	soundUntil atomic.Int64
}

// SoundOn says whether the node's sound meter is on at now: configured
// (sound.enabled) and switched on until later than now.
func (h *NodeHandle) SoundOn(nowMs int64) bool {
	return h.Config.Sound.Enabled && h.soundUntil.Load() > nowMs
}

// SetSound switches the node's sound meter on until untilMs, or off (0).
func (h *NodeHandle) SetSound(untilMs int64) { h.soundUntil.Store(untilMs) }

// SoundUntil is when the node's sound meter goes off (unix ms; 0: switched off).
func (h *NodeHandle) SoundUntil() int64 { return h.soundUntil.Load() }

// StopSound switches the meter off if it is still on until untilMs: not when a
// "sound" command came in meanwhile.
func (h *NodeHandle) StopSound(untilMs int64) bool { return h.soundUntil.CompareAndSwap(untilMs, 0) }

// WakeOn says whether the node's wake word is on: configured (kws.enabled)
// and not switched off.
func (h *NodeHandle) WakeOn() bool { return h.Config.KWS.Enabled && !h.wakeOff.Load() }

// apply takes the settings that differ from the node's configuration.
func (h *NodeHandle) apply(override NodeSettings) {
	h.wakeOff.Store(override.Wake != nil && !*override.Wake)
}

// Settings is what is set on the node now.
func (h *NodeHandle) Settings() NodeSettings {
	var settings NodeSettings
	if h.Config.KWS.Enabled {
		on := h.WakeOn()
		settings.Wake = &on
	}
	return settings
}

// NodeInfo is a read-only snapshot of a registered node for dashboards/APIs.
type NodeInfo struct {
	NodeID string `json:"node_id"`
	Type   string `json:"type"`
	State  string `json:"state"`
	// Answer is "auto" for a node that is always there (a speaker, a doorbell)
	// and "call" for one somebody has to answer before anything plays on it.
	Answer string `json:"answer"`
	// Settings is what the "set" command can change on the node, as it is
	// now: "wake", whether its wake word is on, absent on a node without one.
	Settings NodeSettings `json:"settings"`
	// Sound: whether its sound meter is on; absent on a node without one.
	Sound       *bool `json:"sound,omitempty"`
	Diagnostics any   `json:"diagnostics,omitempty"`
}

// Brain is the central orchestrator for all audio streams / physical devices.
type Brain struct {
	ttsEngine  ai.Synthesizer
	nodes      map[string]*NodeHandle
	nodesMutex sync.RWMutex
	sessions   *session.Registry

	// calls holds what the intercom engine registered for each node that is in
	// a call: the sink for its microphone and its line into the call. No entry
	// = the node is in no call, and zero overhead on the hot capture path.
	calls   map[string]callSeat
	callsMu sync.RWMutex

	// rooms has one node answer a wake word that several heard.
	rooms wakeflow.Rooms
	// said is what gocalis is saying, or was lately (Saying).
	said   []*saying
	saidMu sync.Mutex

	// settings is what the "set" command changed, by node id. Its lock is
	// taken before nodesMutex.
	settings settingsStore
}

// New creates a new Brain backed by the given TTS engine.
func New(ttsEngine ai.Synthesizer) *Brain {
	return &Brain{
		ttsEngine: ttsEngine,
		nodes:     make(map[string]*NodeHandle),
		sessions:  session.NewRegistry(),
		calls:     make(map[string]callSeat),
		settings:  settingsStore{declared: make(map[string]bool), set: make(map[string]NodeSettings)},
	}
}

// Sessions returns the registry of active interaction turns. The audio ingestion
// path feeds captured speech into it, and the ask engine registers turns on it.
func (b *Brain) Sessions() *session.Registry {
	return b.sessions
}

// FeedAudio delivers a detected-speech segment for a node to every active
// session on that node.
func (b *Brain) FeedAudio(nodeID string, samples []float32) {
	b.sessions.Feed(nodeID, samples)
}

// RegisterNode registers a physical node so the brain can route commands to
// it. The node starts with what was set on its id (see Set).
func (b *Brain) RegisterNode(nodeID string, handle *NodeHandle) {
	if handle.queue == nil {
		handle.queue = newNodeQueue()
	}
	b.settings.mu.Lock()
	defer b.settings.mu.Unlock()
	b.settings.declared[nodeID] = handle.Config.KWS.Enabled
	handle.apply(b.settings.set[nodeID])
	b.nodesMutex.Lock()
	defer b.nodesMutex.Unlock()
	b.nodes[nodeID] = handle
}

// UnregisterNode removes a physical node from the brain's routing table.
func (b *Brain) UnregisterNode(nodeID string) {
	b.nodesMutex.Lock()
	defer b.nodesMutex.Unlock()
	if h := b.nodes[nodeID]; h != nil {
		h.queue.close()
	}
	delete(b.nodes, nodeID)
}

// GetNodeHandle returns the registered handle for a node, or nil if not found.
func (b *Brain) GetNodeHandle(nodeID string) *NodeHandle {
	b.nodesMutex.RLock()
	defer b.nodesMutex.RUnlock()
	return b.nodes[nodeID]
}

// NodeCount returns the number of currently registered nodes.
func (b *Brain) NodeCount() int {
	b.nodesMutex.RLock()
	defer b.nodesMutex.RUnlock()
	return len(b.nodes)
}

// ListNodes returns a snapshot of all registered nodes.
func (b *Brain) ListNodes() []NodeInfo {
	b.nodesMutex.RLock()
	defer b.nodesMutex.RUnlock()

	infos := make([]NodeInfo, 0, len(b.nodes))
	for _, h := range b.nodes {
		var diagnostics any
		if provider, ok := h.Audio.(interface{ Diagnostics() any }); ok && h.Config.Diagnostics.Enabled {
			diagnostics = provider.Diagnostics()
		}
		var sound *bool
		if h.Config.Sound.Enabled {
			on := h.SoundOn(time.Now().UnixMilli())
			sound = &on
		}
		infos = append(infos, NodeInfo{
			NodeID:      h.Node.NodeID,
			Type:        h.Node.Type,
			State:       string(h.Node.GetState()),
			Answer:      h.answer(),
			Settings:    h.Settings(),
			Sound:       sound,
			Diagnostics: diagnostics,
		})
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].NodeID < infos[j].NodeID })
	return infos
}

// Speak routes a TTS utterance to a single node. inCall says what happens when
// the node is in an intercom call.
func (b *Brain) Speak(ctx context.Context, nodeID string, text string, priority int, inCall CallMode) error {
	b.nodesMutex.RLock()
	handle, ok := b.nodes[nodeID]
	b.nodesMutex.RUnlock()

	if !ok {
		return fmt.Errorf("node '%s' not registered", nodeID)
	}

	// Empty text is a no-op: never take the node's turn slot for nothing.
	if strings.TrimSpace(text) == "" {
		return nil
	}

	said := func() {}
	done, err := b.playInCall(ctx, nodeID, inCall, func() ([]int16, int, error) {
		samples, rate, err := b.Synthesize(ctx, text, priority)
		if err == nil {
			said = b.Saying(text) // not before: making it takes a while
		}
		return samples, rate, err
	})
	said()
	if done {
		return err
	}

	// Wait for this node's turn (higher-priority work runs first) instead of
	// being rejected when the node is busy. A node that enters an intercom call
	// rejects the request (ErrIntercomActive), and a call starting mid-utterance
	// cuts it off (ErrPreempted).
	err = b.say(ctx, handle, priority, speechTurn, func(ctx context.Context, heard *meter) error {
		return b.speakToHandle(ctx, handle, text, priority, heard)
	})
	if err != nil {
		return fmt.Errorf("node '%s': %w", nodeID, err)
	}
	return nil
}

// PlaySamples plays a pre-recorded PCM16 clip on a single node, honoring the
// node's turn queue and priority, and its intercom call, exactly like Speak.
func (b *Brain) PlaySamples(ctx context.Context, nodeID string, samples []int16, sampleRate int, priority int, inCall CallMode) error {
	b.nodesMutex.RLock()
	handle, ok := b.nodes[nodeID]
	b.nodesMutex.RUnlock()

	if !ok {
		return fmt.Errorf("node '%s' not registered", nodeID)
	}

	if sampleRate <= 0 || sampleRate > 192000 || len(samples) > sampleRate*ai.MaxAudioSeconds {
		return fmt.Errorf("invalid audio rate or duration")
	}
	// Empty audio is a no-op: never take the node's turn slot for nothing.
	if len(samples) == 0 {
		return nil
	}

	if done, err := b.playInCall(ctx, nodeID, inCall, func() ([]int16, int, error) {
		return samples, sampleRate, nil
	}); done {
		return err
	}

	err := b.say(ctx, handle, priority, ordinaryTurn, func(ctx context.Context, heard *meter) error {
		return playSamplesToHandle(ctx, handle, samples, sampleRate, heard)
	})
	if err != nil {
		return fmt.Errorf("node '%s': %w", nodeID, err)
	}
	return nil
}

// PlaySamplesAll plays the same recording on every node a broadcast reaches
// (see SpeakAll). Each node is
// driven independently through its own turn queue at the given priority, exactly
// like SpeakAll: free nodes play immediately, busy nodes queue behind their
// current turn, and nodes never block one another.
func (b *Brain) PlaySamplesAll(ctx context.Context, samples []int16, sampleRate int, priority int, inCall CallMode) error {
	if len(samples) == 0 {
		return nil
	}

	handles := b.broadcastHandles()
	if len(handles) == 0 {
		return fmt.Errorf("no nodes registered")
	}

	return b.playAll(ctx, handles, nil, "", samples, sampleRate, priority, inCall)
}

// playSamplesToHandle plays pre-recorded samples on a single node with the same
// state transitions and output-gain handling as speakToHandle. The caller must
// already hold the node's turn slot (via the queue).
func playSamplesToHandle(ctx context.Context, handle *NodeHandle, baseSamples []int16, sampleRate int, heard *meter) error {
	if len(baseSamples) == 0 {
		return nil
	}

	handle.Node.SetState(node.StateProcessing)

	samples := baseSamples
	if handle.Config.RTCStream.OutputGainDb != 0 {
		samples = audio.ApplyGainPCM16(baseSamples, handle.Config.RTCStream.OutputGainDb)
	}

	handle.Node.SetState(node.StateSpeaking)
	err := handle.Audio.PlayStream(ctx, heard.of(audionode.NewSliceSource(samples, sampleRate)))
	handle.Node.SetState(node.StateIdle)
	if err != nil {
		return fmt.Errorf("failed to play audio: %w", err)
	}
	return nil
}

// AcquireNode reserves a node for an exclusive turn, in priority/FIFO order.
// The turn must run on Turn.Context(), which an intercom call cancels (cause
// ErrPreempted) when it takes the node over. A node in an intercom call rejects
// the request with ErrIntercomActive. A node somebody has to answer is called
// first: the turn starts once they did, fails with audionode.ErrUnanswered when
// nobody does, and its context ends (cause audionode.ErrHungUp) when they hang
// up.
func (b *Brain) AcquireNode(ctx context.Context, nodeID string, priority int) (*Turn, error) {
	return b.acquireNode(ctx, nodeID, priority, ordinaryTurn)
}

// AcquireNodeOverSpeech is AcquireNode for a turn that does not wait for what
// the node is saying: a tts under way is stopped as Stop does. Any other
// turn, an ask's or an intercom call's, is not.
func (b *Brain) AcquireNodeOverSpeech(ctx context.Context, nodeID string, priority int) (*Turn, error) {
	return b.acquireNode(ctx, nodeID, priority, overSpeechTurn)
}

func (b *Brain) acquireNode(ctx context.Context, nodeID string, priority int, kind turnKind) (*Turn, error) {
	handle := b.GetNodeHandle(nodeID)
	if handle == nil {
		return nil, fmt.Errorf("node '%s' not registered", nodeID)
	}
	turnCtx, release, err := b.take(ctx, handle, priority, kind)
	if err != nil {
		return nil, fmt.Errorf("node '%s': %w", nodeID, err)
	}
	return &Turn{Handle: handle, ctx: turnCtx, release: release}, nil
}

// AcquireNodeIntercom takes a node over for an intercom call. It preempts the
// turn in progress (TTS, prompt or a whole ask flow, which see ErrPreempted),
// and until the returned turn is released every other turn request for the node
// fails with ErrIntercomActive. It is the only way to hold a node exclusively,
// so the call is the single source of audio on that node's speaker. A node
// somebody has to answer is called first, as in AcquireNode.
func (b *Brain) AcquireNodeIntercom(ctx context.Context, nodeID string) (*Turn, error) {
	return b.acquireNode(ctx, nodeID, 0, exclusiveTurn)
}

// AcquireNodeBackground reserves a node for a turn that only fills a gap, such
// as an intercom call's ring-back tone. The turn starts once no other turn holds
// or waits for the node, and any turn requested while it holds the node cuts it
// off (its context ends with cause ErrYielded) and goes first, so the node
// works for everything else as if it were free. A node in an intercom call
// rejects it with ErrIntercomActive, and a node somebody has to answer is
// refused: background sound must not ring a phone.
func (b *Brain) AcquireNodeBackground(ctx context.Context, nodeID string) (*Turn, error) {
	handle := b.GetNodeHandle(nodeID)
	if handle == nil {
		return nil, fmt.Errorf("node '%s' not registered", nodeID)
	}
	if _, callee := handle.Audio.(audionode.Callee); callee {
		return nil, fmt.Errorf("node '%s' has to be answered: no background turn", nodeID)
	}
	turnCtx, release, err := b.take(ctx, handle, 0, backgroundTurn)
	if err != nil {
		return nil, fmt.Errorf("node '%s': %w", nodeID, err)
	}
	return &Turn{Handle: handle, ctx: turnCtx, release: release}, nil
}

// SpeakAll routes the same TTS utterance to every registered node that is
// always there. A node somebody has to answer is not part of a broadcast: an
// announcement for the house must not ring a phone.
//
// The utterance is synthesized once. Each node then waits independently for
// its turn and applies its own gain without changing the shared recording.
func (b *Brain) SpeakAll(ctx context.Context, text string, priority int, inCall CallMode) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	handles := b.broadcastHandles()
	if len(handles) == 0 {
		return fmt.Errorf("no nodes registered")
	}
	// Dropped on every node, it is not synthesized any further: the next thing
	// to say would wait for that.
	synthesis, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var left atomic.Int32
	left.Store(int32(len(handles)))
	dropped := func() {
		if left.Add(-1) == 0 {
			cancel(ErrStopped)
		}
	}
	expected := make([]*expectedTurn, len(handles))
	for i, handle := range handles {
		expected[i] = handle.queue.expect(dropped)
		defer expected[i].over()
	}
	samples, rate, err := b.Synthesize(synthesis, text, priority)
	if err != nil {
		if errors.Is(context.Cause(synthesis), ErrStopped) {
			return &StoppedError{}
		}
		return err
	}
	return b.playAll(ctx, handles, expected, text, samples, rate, priority, inCall)
}

// playAll plays the clip on every given node at once. A node in an intercom
// call gets it inside the call, for itself alone, unless inCall rejects calls:
// then the broadcast skips it rather than failing for every other node. A node
// it was stopped on is not a failure either: the broadcast is stopped when every
// node was. expected, when set, is its announced turn on each node, and text what
// the clip says, "" when that is not known.
func (b *Brain) playAll(ctx context.Context, handles []*NodeHandle, expected []*expectedTurn, text string, samples []int16, rate, priority int, inCall CallMode) error {
	if inCall == CallAll {
		// One copy per node of a call would play several times over for the
		// whole call.
		inCall = CallNode
	}
	kind := ordinaryTurn
	if text != "" {
		kind = speechTurn
	}
	errs := make([]error, len(handles))
	skipped := make([]bool, len(handles))
	stopped := make([]*StoppedError, len(handles))
	var wg sync.WaitGroup
	for i, handle := range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if expected != nil && !expected[i].over() {
				stopped[i] = &StoppedError{}
				return
			}
			said := func() {}
			done, err := b.playInCall(ctx, handle.Node.NodeID, inCall, func() ([]int16, int, error) {
				said = b.Saying(text)
				return samples, rate, nil
			})
			said()
			if done {
				errs[i] = err
				return
			}
			err = b.say(ctx, handle, priority, kind, func(ctx context.Context, heard *meter) error {
				defer b.Saying(text)()
				return playSamplesToHandle(ctx, handle, samples, rate, heard)
			})
			if errors.Is(err, ErrIntercomActive) {
				log.Printf("[Brain] broadcast skips node '%s': %v\n", handle.Node.NodeID, err)
				skipped[i] = true
				return
			}
			if errors.As(err, &stopped[i]) {
				return
			}
			if err != nil {
				errs[i] = fmt.Errorf("node %s: %w", handle.Node.NodeID, err)
			}
		}()
	}
	wg.Wait()
	allSkipped, heard := true, false
	var cut *StoppedError // on the node that heard the most of it
	for i := range handles {
		allSkipped = allSkipped && skipped[i]
		heard = heard || !skipped[i] && stopped[i] == nil
		if s := stopped[i]; s != nil && (cut == nil || s.Played > cut.Played) {
			cut = s
		}
	}
	if allSkipped {
		return ErrIntercomActive
	}
	if !heard {
		return cut
	}
	return errors.Join(errs...)
}

// speakToHandle synthesizes audio for a single node and streams it as it is
// generated, so playback can begin before synthesis completes.
func (b *Brain) speakToHandle(ctx context.Context, handle *NodeHandle, text string, priority int, heard *meter) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Empty text is a no-op: never spin up the TTS pipeline for nothing.
	if strings.TrimSpace(text) == "" {
		return nil
	}

	handle.Node.SetState(node.StateProcessing)

	audioStream, err := b.ttsEngine.SynthesizeToStream(ctx, text, ai.JobOptions{Priority: priority})
	if err != nil {
		handle.Node.SetState(node.StateIdle)
		return fmt.Errorf("TTS synthesis failed: %w", err)
	}

	var src audionode.PCM16Source = audioStream
	if handle.Config.RTCStream.OutputGainDb != 0 {
		src = &gainSource{src: audioStream, gainDb: handle.Config.RTCStream.OutputGainDb}
	}

	handle.Node.SetState(node.StateSpeaking)
	src, said := b.SayingFrom(src, text)
	err = handle.Audio.PlayStream(ctx, heard.of(src))
	said()
	handle.Node.SetState(node.StateIdle)
	if err != nil {
		return fmt.Errorf("failed to stream audio: %w", err)
	}
	return nil
}

// Synthesize converts text to PCM16 samples using the brain's TTS engine.
func (b *Brain) Synthesize(ctx context.Context, text string, priority int) ([]int16, int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Empty text is a no-op: never spin up the TTS pipeline for nothing.
	if strings.TrimSpace(text) == "" {
		return nil, 0, nil
	}

	audioStream, err := b.ttsEngine.SynthesizeToStream(ctx, text, ai.JobOptions{Priority: priority})
	if err != nil {
		return nil, 0, fmt.Errorf("TTS synthesis failed: %w", err)
	}
	return readAllSamples(ctx, audioStream)
}

// Turn holds exclusive ownership of one node until Release is called.
// State-neutral playback is available only through a reserved turn.
type Turn struct {
	Handle  *NodeHandle
	ctx     context.Context
	release func()
}

func (t *Turn) Release() { t.release() }

// Context is the context the turn must run on: it is cancelled when the turn is
// released, when the acquiring context ends, when an intercom call takes the
// node over (cause ErrPreempted), or when the turn is stopped (ErrStopped).
func (t *Turn) Context() context.Context { return t.ctx }

// Preempted reports whether the turn was cut off by an intercom call.
func (t *Turn) Preempted() bool {
	return t.ctx != nil && errors.Is(context.Cause(t.ctx), ErrPreempted)
}

// HungUp reports whether the turn ended because whoever was on the node hung
// up.
func (t *Turn) HungUp() bool {
	return t.ctx != nil && errors.Is(context.Cause(t.ctx), audionode.ErrHungUp)
}

// Stopped reports whether the turn was told to stop (Stop).
func (t *Turn) Stopped() bool {
	return t.ctx != nil && errors.Is(context.Cause(t.ctx), ErrStopped)
}

// PlayClip plays a clip on the turn's node the way PlaySamples does, unlike
// Play: the node is SPEAKING while it plays (so a half-duplex node does not
// hear itself) and IDLE after.
func (t *Turn) PlayClip(ctx context.Context, samples []int16, sampleRate int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sampleRate <= 0 {
		return fmt.Errorf("invalid sample rate")
	}
	return turnErr(t.ctx, playSamplesToHandle(ctx, t.Handle, samples, sampleRate, &meter{}))
}

func (t *Turn) Play(ctx context.Context, samples []int16, sampleRate int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sampleRate <= 0 {
		return fmt.Errorf("invalid sample rate")
	}
	if t.Handle.Config.RTCStream.OutputGainDb != 0 {
		samples = audio.ApplyGainPCM16(samples, t.Handle.Config.RTCStream.OutputGainDb)
	}
	return t.Handle.Audio.Play(ctx, samples, sampleRate)
}

// broadcastHandles returns the nodes a broadcast reaches: every registered one
// that is always there.
func (b *Brain) broadcastHandles() []*NodeHandle {
	b.nodesMutex.RLock()
	defer b.nodesMutex.RUnlock()

	handles := make([]*NodeHandle, 0, len(b.nodes))
	for _, h := range b.nodes {
		if _, callee := h.Audio.(audionode.Callee); !callee {
			handles = append(handles, h)
		}
	}
	return handles
}

// answer says how the node is reached, for NodeInfo.
func (h *NodeHandle) answer() string {
	if _, callee := h.Audio.(audionode.Callee); callee {
		return "call"
	}
	return "auto"
}

// NeedsAnswer tells whether the node is one somebody has to answer and nobody
// is on right now: a turn on it starts by ringing.
func (b *Brain) NeedsAnswer(nodeID string) bool {
	handle := b.GetNodeHandle(nodeID)
	if handle == nil {
		return false
	}
	callee, ok := handle.Audio.(audionode.Callee)
	return ok && !callee.Answered()
}

// IsCallee tells whether the node is one somebody has to answer.
func (b *Brain) IsCallee(nodeID string) bool {
	handle := b.GetNodeHandle(nodeID)
	if handle == nil {
		return false
	}
	_, callee := handle.Audio.(audionode.Callee)
	return callee
}

// take reserves the node for a turn of the given kind. It waits for the node's
// turn slot (or, exclusive, takes the node over for an intercom call; in the
// background, waits behind everybody), connects a node that is connected on
// demand (audionode.OnDemand) and holds it connected until the turn is
// released, and then, on a node somebody has to answer, calls it: the node is
// RINGING until they do. The returned context is the turn's: besides what the
// queue ends it for, it ends with cause audionode.ErrHungUp when the far side
// goes. release must be called exactly once; it also lets the line go, hanging
// up at once after an exclusive turn.
func (b *Brain) take(ctx context.Context, handle *NodeHandle, priority int, kind turnKind) (context.Context, func(), error) {
	var (
		turnCtx context.Context
		release func()
		err     error
	)
	exclusive := kind == exclusiveTurn
	switch kind {
	case exclusiveTurn:
		// Ahead of every ordinary waiter, whatever its priority.
		turnCtx, release, err = handle.queue.acquireExclusive(ctx)
	case backgroundTurn:
		// Behind every other waiter, whatever its priority.
		turnCtx, release, err = handle.queue.acquireBackground(ctx)
	default:
		turnCtx, release, err = handle.queue.acquireMode(ctx, priority, kind)
	}
	if err != nil {
		return nil, nil, err
	}
	// A node connected on demand is connected now, for the whole turn: its
	// idle timeout only starts once the turn is released (for an intercom
	// call, once the node leaves the call).
	if od, ok := handle.Audio.(audionode.OnDemand); ok {
		done, err := od.EnsureReady(turnCtx)
		if err != nil {
			err = turnErr(turnCtx, err)
			release()
			return nil, nil, err
		}
		inner := release
		var once sync.Once
		release = func() { once.Do(func() { inner(); done() }) }
	}
	callee, ok := handle.Audio.(audionode.Callee)
	if !ok {
		return turnCtx, release, nil
	}
	if !callee.Answered() {
		handle.Node.SetState(node.StateRinging)
	}
	line, err := callee.Call(turnCtx)
	if err != nil {
		handle.Node.SetState(node.StateIdle)
		err = turnErr(turnCtx, err)
		release()
		return nil, nil, err
	}
	callCtx, cancel := context.WithCancelCause(turnCtx)
	go func() {
		select {
		case <-line.Gone():
			cancel(audionode.ErrHungUp)
		case <-callCtx.Done():
		}
	}()
	var once sync.Once
	return callCtx, func() {
		once.Do(func() {
			cancel(nil)
			// A turn that never set a state (it was cut off right after the
			// answer) must not leave the node ringing.
			if handle.Node.GetState() == node.StateRinging {
				handle.Node.SetState(node.StateIdle)
			}
			line.Release(exclusive)
			release()
		})
	}, nil
}

// readAllSamples drains an AudioStream into a single int16 slice.
func readAllSamples(ctx context.Context, stream ai.AudioStream) ([]int16, int, error) {
	var samples []int16
	chunkSize := 1024

	for {
		chunk, err := stream.ReadPCM16(ctx, chunkSize)
		samples = append(samples, chunk...)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 0, err
		}
	}

	return samples, stream.SampleRate(), nil
}

// gainSource wraps a PCM16 source, applying an output dB gain to each chunk as it
// is pulled. It lets streamed playback apply per-node gain without buffering the
// whole utterance first.
type gainSource struct {
	src    audionode.PCM16Source
	gainDb float32
}

func (g *gainSource) SampleRate() int {
	return g.src.SampleRate()
}

func (g *gainSource) ReadPCM16(ctx context.Context, chunkSize int) ([]int16, error) {
	chunk, err := g.src.ReadPCM16(ctx, chunkSize)
	if len(chunk) > 0 {
		chunk = audio.ApplyGainPCM16(chunk, g.gainDb)
	}
	return chunk, err
}

// SynthesisStream begins synthesis without buffering the complete prompt.
func (b *Brain) SynthesisStream(ctx context.Context, text string, priority int) (ai.AudioStream, error) {
	return b.ttsEngine.SynthesizeToStream(ctx, text, ai.JobOptions{Priority: priority})
}

// PlayStream preserves turn ownership and output gain during incremental playback.
func (t *Turn) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if src.SampleRate() <= 0 {
		return fmt.Errorf("invalid sample rate")
	}
	if gain := t.Handle.Config.RTCStream.OutputGainDb; gain != 0 {
		src = &gainSource{src: src, gainDb: gain}
	}
	return t.Handle.Audio.PlayStream(ctx, src)
}

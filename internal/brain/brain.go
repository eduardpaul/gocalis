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
	"gocalis/internal/audionode"
	"gocalis/internal/config"
	"gocalis/internal/diagnostics"
	"gocalis/internal/focus"
	"gocalis/internal/hostmix"
	"gocalis/internal/session"
	"gocalis/internal/wakeflow"
)

// NodeHandle bundles everything the brain needs to control a single physical audio node.
type NodeHandle struct {
	// ID is the node's, set by RegisterNode.
	ID       string
	Recorder *diagnostics.Recorder
	Audio    audionode.AudioNode
	// Output is the node's speaker. RegisterNode makes one that mixes here when
	// it is not set.
	Output audionode.Output
	Config config.NodeConfig
	// Focus is who may use the node's speaker and microphone, and when.
	// RegisterNode makes it when it is not set.
	Focus *focus.Focus
	// wakeOff: the wake word was switched off (the "set" command). The brain
	// keeps what was set by node id and applies it here when the node
	// registers and on every change; the audio path reads it.
	wakeOff atomic.Bool
	// soundUntil: the sound meter is on until then (unix ms; the "sound"
	// command). Not kept across restarts.
	soundUntil atomic.Int64

	brain   *Brain
	talk    talk
	ringing atomic.Int32  // claims that wait for somebody to answer the node
	changes chan struct{} // of its conversation (Watch)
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
	NodeStatus
	Type string `json:"type"`
	// Answer is "auto" for a node that is always there (a speaker, a doorbell)
	// and "call" for one somebody has to answer before anything plays on it.
	Answer string `json:"answer"`
	// Sound: whether its sound meter is on; absent on a node without one.
	Sound       *bool `json:"sound,omitempty"`
	Diagnostics any   `json:"diagnostics,omitempty"`
}

// ErrNotRegistered is that a node is not there: it is not up, or there is no such.
var ErrNotRegistered = errors.New("not registered")

func notRegistered(nodeID string) error {
	return fmt.Errorf("node '%s' %w", nodeID, ErrNotRegistered)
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

	conversations conversations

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
		ttsEngine:     ttsEngine,
		nodes:         make(map[string]*NodeHandle),
		sessions:      session.NewRegistry(),
		calls:         make(map[string]callSeat),
		conversations: conversations{all: make(map[string]*exchange)},
		settings:      settingsStore{declared: make(map[string]bool), set: make(map[string]NodeSettings)},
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
	handle.ID, handle.brain, handle.changes = nodeID, b, make(chan struct{}, 1)
	if handle.Output == nil {
		handle.Output = hostmix.New(handle.Audio, handle.Config.RTCStream.OutputGainDb)
	}
	if handle.Focus == nil {
		handle.Focus = focus.New()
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
		h.Focus.Close()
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
			NodeStatus:  NodeStatus{NodeID: h.ID, Settings: h.Settings(), NodeActivity: h.State()},
			Type:        h.Config.Type,
			Answer:      h.answer(),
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
		return notRegistered(nodeID)
	}

	// Empty text is a no-op: never claim the node for nothing.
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
	// rejects the request (focus.ErrIntercomActive), and a call starting mid-utterance
	// cuts it off (focus.ErrPreempted).
	err = b.say(ctx, handle, focus.Claim{Use: focus.Announcement, Priority: priority}, func(ctx context.Context, heard *time.Duration) error {
		return b.speakToHandle(ctx, handle, text, priority, heard, func() {})
	})
	if err != nil {
		return fmt.Errorf("node '%s': %w", nodeID, err)
	}
	return nil
}

// PlaySamples plays a pre-recorded PCM16 clip on a single node, honoring the
// rules of focus and the priority, and its intercom call, exactly like Speak.
func (b *Brain) PlaySamples(ctx context.Context, nodeID string, samples []int16, sampleRate int, priority int, inCall CallMode) error {
	b.nodesMutex.RLock()
	handle, ok := b.nodes[nodeID]
	b.nodesMutex.RUnlock()

	if !ok {
		return notRegistered(nodeID)
	}

	if sampleRate <= 0 || sampleRate > 192000 || len(samples) > sampleRate*ai.MaxAudioSeconds {
		return fmt.Errorf("invalid audio rate or duration")
	}
	// Empty audio is a no-op: never claim the node for nothing.
	if len(samples) == 0 {
		return nil
	}

	if done, err := b.playInCall(ctx, nodeID, inCall, func() ([]int16, int, error) {
		return samples, sampleRate, nil
	}); done {
		return err
	}

	err := b.say(ctx, handle, focus.Claim{Use: focus.Clip, Priority: priority}, func(ctx context.Context, heard *time.Duration) error {
		return playSamplesToHandle(ctx, handle, samples, sampleRate, heard)
	})
	if err != nil {
		return fmt.Errorf("node '%s': %w", nodeID, err)
	}
	return nil
}

// playSamplesToHandle plays pre-recorded samples on a single node, and tells in
// heard how much of it was. The caller must already hold the node.
func playSamplesToHandle(ctx context.Context, handle *NodeHandle, samples []int16, sampleRate int, heard *time.Duration) error {
	if len(samples) == 0 {
		return nil
	}

	var err error
	*heard, err = handle.voice(ctx, audionode.NewSliceSource(samples, sampleRate), audionode.PlayOptions{})
	if err != nil {
		return fmt.Errorf("failed to play audio: %w", err)
	}
	return nil
}

// Acquire waits until the rules of focus let the claim have the node, and readies
// it: a node connected on demand is connected, and one somebody has to answer is
// called. The turn must run on Turn.Context(), which ends with what ends the
// grant (an intercom call taking the node over, a stop), or, with cause
// audionode.ErrHungUp, when whoever answered hangs up. It fails with
// focus.ErrIntercomActive on a node in an intercom call, and with
// audionode.ErrUnanswered when nobody answers.
//
// A focus.Call holds the node alone until the turn is released, so the call is the
// single source of audio on its speaker, and hangs up at the end. A focus.Tone
// must not ring a phone: it is refused on a node somebody has to answer.
func (b *Brain) Acquire(ctx context.Context, nodeID string, c focus.Claim) (*Turn, error) {
	handle := b.GetNodeHandle(nodeID)
	if handle == nil {
		return nil, notRegistered(nodeID)
	}
	if _, callee := handle.Audio.(audionode.Callee); callee && c.Use == focus.Tone {
		return nil, fmt.Errorf("node '%s' has to be answered: no tone", nodeID)
	}
	turn, err := b.take(ctx, handle, c)
	if err != nil {
		return nil, fmt.Errorf("node '%s': %w", nodeID, err)
	}
	return turn, nil
}

// Sound is something to play.
type Sound struct {
	PCM  []int16
	Rate int
	Says string // the words in it, as far as they are known
}

// SpeakAll says the same text on every registered node that is always there. A
// node somebody has to answer is not part of a broadcast: an announcement for the
// house must not ring a phone.
//
// The text is synthesized once. Each node then waits independently for its turn
// and applies its own gain without changing the shared recording.
func (b *Brain) SpeakAll(ctx context.Context, text string, priority int, inCall CallMode) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return b.PlayOn(ctx, nil, focus.Claim{Use: focus.Announcement, Priority: priority}, inCall, func(ctx context.Context) (Sound, error) {
		samples, rate, err := b.Synthesize(ctx, text, priority)
		return Sound{PCM: samples, Rate: rate, Says: text}, err
	}, func() {})
}

// PlayOn plays what make gives on the nodes, each at its own turn for the claim: an
// Announcement or a Clip. Without nodes it is a broadcast (see SpeakAll); of those
// given the ones that are not there are left out, unless none is, which is
// ErrNotRegistered. begun is called for each node it begins on.
func (b *Brain) PlayOn(ctx context.Context, nodeIDs []string, claim focus.Claim, inCall CallMode, make func(ctx context.Context) (Sound, error), begun func()) error {
	var handles []*NodeHandle
	if nodeIDs == nil {
		if handles = b.broadcastHandles(); len(handles) == 0 {
			return fmt.Errorf("no nodes registered")
		}
	}
	for _, id := range nodeIDs {
		if h := b.GetNodeHandle(id); h != nil {
			handles = append(handles, h)
		}
	}
	if len(handles) == 0 {
		return notRegistered(strings.Join(nodeIDs, "', '"))
	}
	// Dropped on every node, it is not made any further: the next thing to say
	// would wait for that.
	making, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var left atomic.Int32
	left.Store(int32(len(handles)))
	dropped := func() {
		if left.Add(-1) == 0 {
			cancel(focus.ErrStopped)
		}
	}
	var expected []*focus.Expected
	for _, handle := range handles {
		e := handle.Focus.Expect(claim.Use, dropped)
		expected = append(expected, e)
		defer e.Over()
	}
	sound, err := make(making)
	if err != nil {
		if errors.Is(context.Cause(making), focus.ErrStopped) {
			return &StoppedError{}
		}
		return err
	}
	return b.playAll(ctx, handles, expected, sound, claim, inCall, begun)
}

// playAll plays the sound on every given node at once. A node in an intercom
// call gets it inside the call, for itself alone when there are several, unless
// inCall rejects calls: then the node is skipped rather than failing for every
// other one. A node it was stopped on is not a failure either: it is stopped when
// it was on every node. expected is its announced turn on each node.
func (b *Brain) playAll(ctx context.Context, handles []*NodeHandle, expected []*focus.Expected, sound Sound, claim focus.Claim, inCall CallMode, begun func()) error {
	if len(sound.PCM) == 0 {
		return nil
	}
	if inCall == CallAll && len(handles) > 1 {
		// One copy per node of a call would play several times over for the
		// whole call.
		inCall = CallNode
	}
	errs := make([]error, len(handles))
	skipped := make([]bool, len(handles))
	stopped := make([]*StoppedError, len(handles))
	var wg sync.WaitGroup
	for i, handle := range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !expected[i].Over() {
				stopped[i] = &StoppedError{}
				return
			}
			said := func() {}
			done, err := b.playInCall(ctx, handle.ID, inCall, func() ([]int16, int, error) {
				begun()
				said = b.Saying(sound.Says)
				return sound.PCM, sound.Rate, nil
			})
			said()
			if done {
				errs[i] = err
				return
			}
			err = b.say(ctx, handle, claim, func(ctx context.Context, heard *time.Duration) error {
				begun()
				defer b.Saying(sound.Says)()
				return playSamplesToHandle(ctx, handle, sound.PCM, sound.Rate, heard)
			})
			if errors.Is(err, focus.ErrIntercomActive) {
				log.Printf("[Brain] '%s' is skipped: %v\n", handle.ID, err)
				skipped[i] = true
				return
			}
			if errors.As(err, &stopped[i]) {
				return
			}
			if err != nil {
				errs[i] = fmt.Errorf("node '%s': %w", handle.ID, err)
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
		return focus.ErrIntercomActive
	}
	if !heard {
		return cut
	}
	return errors.Join(errs...)
}

// speakToHandle synthesizes audio for a single node and streams it as it is
// generated, so playback can begin before synthesis completes. begun is called when
// it does.
func (b *Brain) speakToHandle(ctx context.Context, handle *NodeHandle, text string, priority int, heard *time.Duration, begun func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Empty text is a no-op: never spin up the TTS pipeline for nothing.
	if strings.TrimSpace(text) == "" {
		return nil
	}

	audioStream, err := b.ttsEngine.SynthesizeToStream(ctx, text, ai.JobOptions{Priority: priority})
	if err != nil {
		return fmt.Errorf("TTS synthesis failed: %w", err)
	}

	src, said := b.sayingFrom(audioStream, text, begun)
	*heard, err = handle.voice(ctx, src, audionode.PlayOptions{})
	said()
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

// Turn is the use of one node until Release is called.
type Turn struct {
	Handle  *NodeHandle
	grant   *focus.Grant
	ctx     context.Context
	release func()
}

// Release lets the node go. It may be called more than once.
func (t *Turn) Release() { t.release() }

// SetUse tells what the turn uses the node for now (focus.Grant.SetUse).
func (t *Turn) SetUse(u focus.Use) { t.grant.SetUse(u) }

// Effects tells what the turn is to do with its sound (focus.Grant.Effects).
func (t *Turn) Effects() <-chan focus.Kind { return t.grant.Effects() }

// Context is the context the turn must run on: it is cancelled when the turn is
// released, when the acquiring context ends, when an intercom call takes the
// node over (cause focus.ErrPreempted), or when the turn is stopped (focus.ErrStopped).
func (t *Turn) Context() context.Context { return t.ctx }

// Preempted reports whether the turn was cut off by an intercom call.
func (t *Turn) Preempted() bool {
	return t.ctx != nil && errors.Is(context.Cause(t.ctx), focus.ErrPreempted)
}

// HungUp reports whether the turn ended because whoever was on the node hung
// up.
func (t *Turn) HungUp() bool {
	return t.ctx != nil && errors.Is(context.Cause(t.ctx), audionode.ErrHungUp)
}

// Stopped reports whether the turn was told to stop (Stop).
func (t *Turn) Stopped() bool {
	return t.ctx != nil && errors.Is(context.Cause(t.ctx), focus.ErrStopped)
}

// Play plays a clip on the turn's node.
func (t *Turn) Play(ctx context.Context, samples []int16, sampleRate int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sampleRate <= 0 {
		return fmt.Errorf("invalid sample rate")
	}
	return t.PlayStream(ctx, audionode.NewSliceSource(samples, sampleRate))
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

// take is Acquire on a handle.
func (b *Brain) take(ctx context.Context, handle *NodeHandle, c focus.Claim) (*Turn, error) {
	grant, err := handle.Focus.Request(ctx, c)
	if err != nil {
		return nil, err
	}
	turn := &Turn{Handle: handle, grant: grant, ctx: grant.Context(), release: grant.Release}
	// A node connected on demand is connected now, for the whole turn: its
	// idle timeout only starts once the turn is released (for an intercom
	// call, once the node leaves the call).
	if od, ok := handle.Audio.(audionode.OnDemand); ok {
		done, err := od.EnsureReady(turn.ctx)
		if err != nil {
			err = focus.Reason(turn.ctx, err)
			grant.Release()
			return nil, err
		}
		turn.release = sync.OnceFunc(func() { grant.Release(); done() })
	}
	callee, ok := handle.Audio.(audionode.Callee)
	if !ok {
		return turn, nil
	}
	rings := !callee.Answered()
	if rings {
		handle.ringing.Add(1)
		handle.changed()
	}
	line, err := callee.Call(turn.ctx)
	if rings {
		handle.ringing.Add(-1)
		handle.changed()
	}
	if err != nil {
		err = focus.Reason(turn.ctx, err)
		turn.release()
		return nil, err
	}
	callCtx, cancel := context.WithCancelCause(turn.ctx)
	go func() {
		select {
		case <-line.Gone():
			cancel(audionode.ErrHungUp)
		case <-callCtx.Done():
		}
	}()
	inner := turn.release
	turn.ctx = callCtx
	turn.release = sync.OnceFunc(func() {
		cancel(nil)
		line.Release(c.Use == focus.Call) // a call that is over hangs up at once
		inner()
	})
	return turn, nil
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

// SynthesisStream begins synthesis without buffering the complete prompt.
func (b *Brain) SynthesisStream(ctx context.Context, text string, priority int) (ai.AudioStream, error) {
	return b.ttsEngine.SynthesizeToStream(ctx, text, ai.JobOptions{Priority: priority})
}

// voice plays src on the node's voice track, until it has been heard or ctx ends.
func (h *NodeHandle) voice(ctx context.Context, src audionode.PCM16Source, o audionode.PlayOptions) (heard time.Duration, err error) {
	return audionode.PlayAndWait(ctx, h.Output, audionode.Voice, src, o)
}

// PlayStream plays src on the turn's node, pulled as it is played.
func (t *Turn) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if src.SampleRate() <= 0 {
		return fmt.Errorf("invalid sample rate")
	}
	_, err := t.Handle.voice(ctx, src, audionode.PlayOptions{})
	return err
}

// Package runtime encapsulates the per-node orchestration that was previously
// inlined in main: it wires the capture pipeline (VAD -> wake word -> speaker-ID
// -> session capture), routes wake/speaker events and TTS replies through the
// brain, and owns the node's lifecycle. Moving this out of main keeps the entry
// point to flag parsing + dependency injection and makes the wiring testable.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"gocalis/internal/taskgroup"
	"log"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/ask"
	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/diagnostics"
	"gocalis/internal/localaudio"
	"gocalis/internal/logx"
	"gocalis/internal/node"
	"gocalis/internal/protocol"
	"gocalis/internal/session"
	"gocalis/internal/sound"
	"gocalis/internal/wakeflow"
	"gocalis/internal/wakematch"
	"gocalis/internal/webrtc"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

// AudioNodeFactory builds an AudioNode from a WebRTC client config. It is
// injectable so tests can substitute a stub for the concrete WebRTC transport.
type AudioNodeFactory func(cfg webrtc.Config) (audionode.AudioNode, error)

// SpeechGate tells speech from the rest of what a node captures.
type SpeechGate interface {
	// Speech takes the next chunk of audio (16 kHz mono) and tells whether
	// somebody is speaking in it.
	Speech(samples []float32) bool
	// Reset forgets what it heard, before audio that does not follow on.
	Reset()
	Close()
}

// NodeRuntime drives a single audio node end to end, whatever its transport:
// one it builds from the node's configuration ("local", "rtc_stream"), or one
// somebody else brings and owns (a plugin's). What differs between transports
// is what they declare (audionode.Callee, audionode.EchoFree, ...), not which
// code runs the node.
type NodeRuntime struct {
	node    config.NodeConfig
	global  *config.Config
	events  protocol.EventPublisher
	brain   *brain.Brain
	ask     *ask.Engine
	threads int

	newAudioNode AudioNodeFactory
	newGate      func() (SpeechGate, error)
	newDetector  func() (ai.WakeDetector, error)

	// transport, when set, is the node's transport, given rather than built:
	// its owner connects and closes it, and Run only listens to it.
	transport audionode.AudioNode
	// ready is closed once the node is in the brain and hears its transport.
	ready chan struct{}
}

// New creates the runtime of a configured node, which builds the node's
// transport from its configuration.
func New(
	nodeCfg config.NodeConfig,
	global *config.Config,
	events protocol.EventPublisher,
	b *brain.Brain,
	askEngine *ask.Engine,
	threads int,
) *NodeRuntime {
	return &NodeRuntime{
		node:    nodeCfg,
		global:  global,
		events:  events,
		brain:   b,
		ask:     askEngine,
		threads: threads,
		ready:   make(chan struct{}),
		newAudioNode: func(cfg webrtc.Config) (audionode.AudioNode, error) {
			return webrtc.NewClientWithConfig(cfg)
		},
		newGate: func() (SpeechGate, error) { return newSherpaGate(global, threads) },
		newDetector: func() (ai.WakeDetector, error) {
			return ai.NewWakeDetector(nodeCfg.KWS, nodeCfg.GetKWSNumThreads(threads))
		},
	}
}

// NewOnTransport creates the runtime of a node whose transport is somebody
// else's (a plugin's): the runtime neither connects nor closes it, and no
// audio may arrive from it once Run has returned.
func NewOnTransport(
	nodeCfg config.NodeConfig,
	transport audionode.AudioNode,
	global *config.Config,
	events protocol.EventPublisher,
	b *brain.Brain,
	askEngine *ask.Engine,
	threads int,
) *NodeRuntime {
	r := New(nodeCfg, global, events, b, askEngine, threads)
	r.transport = transport
	return r
}

// Ready is closed once the node is in the brain and hears its transport. It
// stays open when Run returns before that (a model that does not load).
func (r *NodeRuntime) Ready() <-chan struct{} { return r.ready }

// signalingURL converts a go2rtc HTTP api URL + stream name into the WebSocket
// signaling URL used to negotiate the WebRTC connection.
func signalingURL(apiURL, streamName string) (string, error) {
	u, err := url.Parse(apiURL)
	if err != nil {
		return "", err
	}
	scheme := "ws"
	if u.Scheme == "https" {
		scheme = "wss"
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("invalid go2rtc URL")
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/") + "/api/ws"
	u.RawQuery = url.Values{"src": {streamName}}.Encode()
	return u.String(), nil
}

// rtcConfig is the WebRTC client configuration of an rtc_stream node.
func rtcConfig(nodeCfg config.NodeConfig) (webrtc.Config, error) {
	sigURL, err := signalingURL(nodeCfg.RTCStream.ApiURL, nodeCfg.RTCStream.StreamName)
	if err != nil {
		return webrtc.Config{}, err
	}
	return webrtc.Config{
		SignalingURL:   sigURL,
		ICEServers:     nodeCfg.RTCStream.ICEServers,
		SendCodec:      "opus",
		APIBaseURL:     nodeCfg.RTCStream.ApiURL,
		TalkbackStream: nodeCfg.RTCStream.TalkbackStream,
		TalkbackIn:     nodeCfg.RTCStream.TalkbackInStream,
		TalkbackCodec:  nodeCfg.RTCStream.TalkbackCodec,
		TalkbackIdle:   seconds(nodeCfg.RTCStream.TalkbackIdleSeconds),
		OnDemand:       !nodeCfg.RTCStream.GetAutoWake(),
		IdleTimeout:    seconds(nodeCfg.RTCStream.GetIdleTimeoutSeconds()),
		ReadyTimeout:   seconds(nodeCfg.RTCStream.GetReadyTimeoutSeconds()),
	}, nil
}

// Run manages the life-cycle, signaling, ASR, TTS, and state transitions for the
// node. It blocks until ctx is cancelled, then tears everything down via defers.
func (r *NodeRuntime) Run(ctx context.Context) {
	nodeCfg := r.node
	pNode := node.NewPhysicalNode(nodeCfg.NodeID, nodeCfg.Type)
	defer pNode.Close()
	wakeTasks := taskgroup.New(ctx, 1)
	var wakePending atomic.Bool

	// Broadcast PhysicalNode state changes to all transports.
	pNode.OnStateChanged(func(oldState, newState node.NodeState) {
		log.Printf("[Node:%s] State changed: %s -> %s\n", pNode.NodeID, oldState, newState)
		r.events.Publish(protocol.Response{
			Event:  "state_changed",
			NodeID: pNode.NodeID,
			State:  string(newState),
		})
	})

	owned := r.transport == nil // the transport is built, connected and closed here
	var rtcCfg webrtc.Config
	if !owned {
		// The transport is its owner's.
	} else if nodeCfg.Type == "rtc_stream" {
		var err error
		if rtcCfg, err = rtcConfig(nodeCfg); err != nil {
			log.Printf("[Node:%s] Error parsing apiURL: %v\n", nodeCfg.NodeID, err)
			return
		}
	} else if nodeCfg.Type != "local" {
		log.Printf("[Node:%s] Skipping handler: node type '%s' is not supported in this version\n", nodeCfg.NodeID, nodeCfg.Type)
		return
	}

	// Initialize VoiceActivityDetector (VAD Gate)
	vadGate, err := r.newGate()
	if err != nil {
		log.Printf("[Node:%s] Failed to initialize the VAD gate: %v", nodeCfg.NodeID, err)
		return
	}
	defer vadGate.Close()

	// Initialize the Wake Word Detector (kws.engine);
	// a node without a wake word gets one that never fires.
	if nodeCfg.KWS.Enabled {
		log.Printf("[Node:%s] Loading Wake Word Detector (%s)...\n", nodeCfg.NodeID, nodeCfg.KWS.Describe())
	}
	wakeDetector, err := r.newDetector()
	if err != nil {
		log.Printf("[Node:%s] Failed to initialize Wake Word Detector: %v\n", nodeCfg.NodeID, err)
		return
	}
	defer wakeDetector.Close()

	// The wake word's second opinion, one breath and the VAD's gain (kws.verify,
	// kws.one_breath, kws.vad_gain). With none of them configured, a detection
	// goes straight to its turn, as it always has.
	var verifier *ai.WakeVerifier
	if r.ask != nil && nodeCfg.KWS.Enabled {
		verifier = ai.NewWakeVerifier(r.ask.ASR, nodeCfg.KWS.Verify, r.global.Models.ASR.Language, nodeCfg.KWS.Priority)
	}
	oneBreath := nodeCfg.KWS.OneBreath && nodeCfg.KWS.AutoAsk
	prerollSeconds := nodeCfg.KWS.Verify.PreRollSeconds
	if prerollSeconds <= 0 {
		prerollSeconds = 1.5
	}
	postrollSeconds := nodeCfg.KWS.Verify.PostRollSeconds
	if postrollSeconds <= 0 {
		postrollSeconds = 0.4
	}
	// preroll holds the audio the wake word detector last heard: the wake
	// word itself when it fires.
	preroll := audio.NewRing(wakeflow.SecondsToSamples(prerollSeconds))
	var vadGain wakeflow.Gain
	// floor is how loud speech has to be in a turn the wake word started.
	var floor wakeflow.Floor
	// continuing is set while an ask takes over a one-breath capture: the
	// state changes it makes do not reset the VAD in the middle of the command.
	var continuing atomic.Bool
	// kws.asr_fallback: the idle node's utterances, cut by the VAD, go to the
	// recognizer, one at a time (one arriving while it is busy is dropped).
	// With kws.wake_in_call so do those of the node in an intercom call.
	var cutter *utteranceCutter
	asrTasks := taskgroup.New(ctx, 1)
	if fallback := nodeCfg.KWS.ASRFallback; fallback.Enabled && verifier != nil {
		if err := fallback.Normalize(); err != nil {
			log.Printf("[Node:%s] kws.asr_fallback: %v\n", nodeCfg.NodeID, err)
			return
		}
		cutter = newUtteranceCutter(fallback)
		log.Printf("[Node:%s] The recognizer also listens for the wake word (kws.asr_fallback)\n", nodeCfg.NodeID)
	}

	// Initialize the audio transport (WebRTC/go2rtc or local audio device).
	var audioNode audionode.AudioNode
	if !owned {
		audioNode = r.transport
	} else if nodeCfg.Type == "local" {
		log.Printf("[Node:%s] Initializing local audio hardware transport...\n", nodeCfg.NodeID)
		audioNode = localaudio.New(nodeCfg)
	} else {
		log.Printf("[Node:%s] Initializing WebRTC audio transport...\n", nodeCfg.NodeID)
		var err error
		audioNode, err = r.newAudioNode(rtcCfg)
		if err != nil {
			log.Printf("[Node:%s] Failed to create WebRTC audio transport: %v\n", nodeCfg.NodeID, err)
			return
		}
	}
	var wakeStream ai.WakeStream
	// audioMu is held while a chunk is taken in, so that the teardown of a
	// transport that is not closed here can wait out the one under way.
	var audioMu sync.Mutex
	defer func() {
		asrTasks.Close() // it may start a wake turn: before wakeTasks
		wakeTasks.Close()
		if owned {
			_ = audioNode.Close()
		} else {
			audioNode.OnAudio(nil)
			audioMu.Lock()
			audioMu.Unlock() //nolint:staticcheck // only waiting for the chunk under way
		}
		if wakeStream != nil {
			wakeStream.Close()
		}
	}()

	// What the node shows of its turns, when it has a light to show it with.
	signs := newSigns(audioNode)
	defer signs.close()
	pNode.OnStateChanged(func(_, state node.NodeState) { signs.setState(state) })

	// Register this active connection with the central brain orchestrator.
	handle := &brain.NodeHandle{
		Node:   pNode,
		Audio:  audioNode,
		Config: nodeCfg,
	}
	if nodeCfg.Diagnostics.Enabled {
		handle.Recorder = diagnostics.NewRecorder(nodeCfg.Diagnostics.RecordingDir, nodeCfg.NodeID)
	}
	r.brain.RegisterNode(nodeCfg.NodeID, handle)
	// The node is up, with the settings that were set on its id (the "set"
	// command, state_file): say so, and say when it is gone again.
	r.events.Publish(protocol.NodeEvent("node_ready", nodeCfg.NodeID, handle.Settings()))
	defer func() {
		r.brain.UnregisterNode(nodeCfg.NodeID)
		r.events.Publish(protocol.NodeEvent("node_gone", nodeCfg.NodeID, handle.Settings()))
	}()

	speak := func(ctx context.Context, text string) error {
		return r.brain.Speak(ctx, nodeCfg.NodeID, text, nodeCfg.KWS.Priority, brain.CallNode)
	}

	// A node hears its own playback unless its transport declares otherwise
	// (audionode.EchoFree) or its configuration does (echo_cancellation).
	echoFree := audionode.IsEchoFree(audioNode)
	halfDuplex := !echoFree && !nodeCfg.CancelsEcho()
	// kws.wake_while_speaking: the wake word is heard over a tts too.
	wakeOverSpeech := nodeCfg.KWS.Enabled && nodeCfg.KWS.WakeWhileSpeaking
	if wakeOverSpeech && halfDuplex {
		log.Printf("[Node:%s] kws.wake_while_speaking is ignored: the node hears itself (see echo_cancellation, echo_free)\n", nodeCfg.NodeID)
		wakeOverSpeech = false
	}
	// ownVoice tells whether a detection in audio from from to to may be gocalis's
	// own voice, here or in another room: something it was saying then holds the
	// wake phrase. Echo cancellation takes out only what the node itself says.
	ownVoice := func(keyword string, from, to time.Time) bool {
		return slices.ContainsFunc(r.brain.SaidBetween(from, to), func(text string) bool {
			_, found := ai.StripWake(nodeCfg.KWS.Verify, keyword, text, r.global.Models.ASR.Language)
			return found
		})
	}
	// nodeState is the node's state and whether, calls aside, the wake word may
	// start a turn in it: the node is idle, or says something that can be cut.
	nodeState := func() (state node.NodeState, free bool) {
		state = pNode.GetState()
		if wakeOverSpeech && state != node.StateIdle {
			if handle.Speaking() {
				return state, state == node.StateProcessing || state == node.StateSpeaking
			}
			// An ask or a call. Or what it was saying ended just now.
			state = pNode.GetState()
		}
		return state, state == node.StateIdle
	}
	// interrupt is wakeTurn.interrupt, nil without kws.wake_while_speaking.
	var interrupt func(ctx context.Context) *brain.Turn
	if wakeOverSpeech {
		interrupt = func(ctx context.Context) *brain.Turn {
			if !nodeCfg.KWS.AutoAsk {
				handle.StopSpeech()
				return nil
			}
			turn, err := r.brain.AcquireNodeOverSpeech(ctx, nodeCfg.NodeID, nodeCfg.KWS.Priority)
			if err != nil {
				log.Printf("[Node:%s] The wake word could not take the node: %v\n", nodeCfg.NodeID, err)
				return nil
			}
			return turn
		}
	}

	// wakeHeard enters a detection among those of the other rooms.
	wakeHeard := func(from, to time.Time, wake []float32, inCall bool) *wakeflow.Claim {
		// In a call, a node that hears itself hears the others' wake words on
		// its speaker, maybe louder than they do: it answers if nobody else does.
		return r.brain.WakeHeard(nodeCfg.NodeID, from, to, wakeflow.WakeLevel(wake), inCall && halfDuplex)
	}

	// Create wake word audio stream
	wakeStream, err = wakeDetector.CreateStream(func(keyword string) {
		wakeCtx, finish, err := wakeTasks.Start(ctx)
		if err != nil {
			return
		}
		// Switched off (the "set" command): nothing happens.
		if !handle.WakeOn() {
			finish()
			log.Printf("[Node:%s] Wake word '%s' ignored: the wake word is off\n", nodeCfg.NodeID, keyword)
			return
		}
		// The wake word starts a turn on an idle node, or, where the node opted
		// in, over what it is saying (kws.wake_while_speaking) or in an
		// intercom call (kws.wake_in_call).
		state, free := nodeState()
		inCall := state == node.StateIntercom && nodeCfg.KWS.WakeInCall
		if !free && !inCall {
			finish()
			return
		}
		if !wakePending.CompareAndSwap(false, true) {
			finish()
			return
		}
		if oneBreath {
			signs.wake()
		}
		// This runs on the audio path, inside the detector: take the wake word's
		// audio now, and start keeping what follows it before the next chunk
		// arrives. follow is a capture from the detection on, for the second
		// opinion's look past the detection and for a command said in one breath.
		// In a call too: while it is registered the node's audio goes to it as
		// well as to the call.
		pre := preroll.Last(wakeflow.SecondsToSamples(prerollSeconds))
		var follow *session.Session
		if verifier != nil || oneBreath {
			follow = session.New(fmt.Sprintf("wake-%s-%d", nodeCfg.NodeID, time.Now().UnixNano()), nodeCfg.NodeID)
			follow.StartContinuation()
			r.brain.Sessions().Add(follow)
		}
		now := time.Now()
		began := now.Add(-wakeflow.RoomsWindow)
		turn := &wakeTurn{
			claim:      wakeHeard(began, now, wakeflow.WakeAudio(pre), inCall),
			ownVoice:   func() bool { return ownVoice(keyword, began, now) },
			overSpeech: !inCall && state != node.StateIdle,
			node:       nodeCfg,
			lang:       r.global.Models.ASR.Language,
			keyword:    keyword,
			pre:        pre,
			follow:     follow,
			inCall:     inCall,
			verifier:   verifier,
			postroll:   wakeflow.SecondsToSamples(postrollSeconds),
			oneBreath:  oneBreath,
			ask:        r.ask,
			sessions:   r.brain.Sessions(),
			events:     r.events,
			speak:      speak,
			interrupt:  interrupt,
			vadGain:    &vadGain,
			floor:      &floor,
			signs:      signs,
			continuing: &continuing,
		}
		go func() {
			defer finish()
			defer wakePending.Store(false)
			turn.run(wakeCtx)
		}()
	})
	if err != nil {
		log.Printf("[Node:%s] Failed to create Wake Word Stream: %v\n", nodeCfg.NodeID, err)
		return
	}

	// Subscribe incoming audio: wake word runs on the continuous stream while
	// speaker ID and ask/capture are routed through the VAD Gate.
	// Without a wake word nothing listens to the node between turns: the
	// gate then runs only while a turn is registered on the node.
	lazyGate := !nodeCfg.KWS.Enabled
	gateIdle := false
	previousState := node.StateIdle
	wasFree := true     // nodeState's free, on the last chunk
	wakeActive := false // whether the wake stream is currently being fed
	askInCall := false  // whether an ask was listening to the node on the last chunk of a call
	// The recognizer listens for the wake word in a call too (kws.asr_fallback
	// with kws.wake_in_call).
	cutInCall := cutter != nil && nodeCfg.KWS.WakeInCall
	// After an intercom call the device keeps playing the tail of the human's
	// voice from its jitter buffer for a moment; that echo must not reach the
	// wake word detector or a new ask either.
	intercomTail := time.Duration(nodeCfg.GetAutoAskCaptureDelaySeconds(1.5) * float64(time.Second))
	var intercomGuardUntil time.Time
	// What the wake word made of the call, told when it ends.
	var callWake callWakeTally
	// feedSessions runs the VAD on a chunk and hands it, with the VAD's verdict,
	// to the turns capturing on this node.
	var gainBuf []float32
	// It returns whether the VAD hears speech in the chunk.
	feedSessions := func(samples []float32, state node.NodeState) bool {
		if lazyGate && r.brain.Sessions().ActiveCount(nodeCfg.NodeID) == 0 {
			gateIdle = true
			return false
		}
		if gateIdle {
			// What the gate last heard does not lead up to this.
			vadGate.Reset()
			gateIdle = false
		}
		heard := samples
		// The gain is for the speaker the turn listens to: not for the reply,
		// the chime or the capture delay, when the node hears itself.
		listening := state == node.StateListening || state == node.StateIntercom
		if gain := vadGain.Get(); gain != 1 && listening {
			// Only the VAD's copy is raised; the turns keep the audio as it came.
			gainBuf = audio.Amplify(gainBuf, samples, gain)
			heard = gainBuf
		}
		speech := vadGate.Speech(heard)
		if !floor.Above(samples) {
			speech = false
		}
		r.brain.Sessions().FeedPCM(nodeCfg.NodeID, samples, speech)
		return speech
	}
	// asrWake transcribes an utterance the spotter did not fire on and, when it
	// holds a wake phrase, starts the turn the spotter would have started.
	lang := r.global.Models.ASR.Language
	asrWake := func(utt []float32) {
		ended := time.Now()
		err := asrTasks.Go(func(actx context.Context) {
			started := time.Now()
			text, err := r.ask.ASR.TranscribeSamples(actx, utt, captureRate, ai.JobOptions{Priority: nodeCfg.KWS.Priority})
			if err != nil {
				log.Printf("[Node:%s] ASR wake: transcription failed: %v\n", nodeCfg.NodeID, err)
				return
			}
			keyword, command, verdict, ok := asrWakeMatch(verifier, nodeCfg.KWS.Verify, text, lang)
			elapsed := time.Since(started).Round(time.Millisecond)
			if !ok {
				// Not what was said: the node may hear anybody passing by.
				logx.Debugf("[Node:%s] ASR wake: no wake phrase in %.1f s (%d words, %s, best %.2f, %s)\n", nodeCfg.NodeID,
					samplesToSeconds(len(utt)), len(wakematch.Words(text)), verdict.Reason, verdict.Similarity, elapsed)
				return
			}
			// As for the spotter: a turn on an idle node, or, where the node
			// opted in, over what it is saying (kws.wake_while_speaking), or in
			// an intercom call (kws.wake_in_call) where no other turn is
			// listening to it.
			state, free := nodeState()
			inCall := state == node.StateIntercom && nodeCfg.KWS.WakeInCall
			free = free || (inCall && r.brain.Sessions().ActiveCount(nodeCfg.NodeID) == 0)
			if !handle.WakeOn() || !free {
				log.Printf("[Node:%s] ASR wake: wake phrase heard, but the node is no longer free with its wake word on\n", nodeCfg.NodeID)
				return
			}
			wakeCtx, finish, err := wakeTasks.Start(ctx)
			if err != nil {
				return
			}
			if !wakePending.CompareAndSwap(false, true) {
				finish() // the spotter got there first
				return
			}
			log.Printf("[Node:%s] ASR wake: matched %q %.2f in %.1f s (%s)\n", nodeCfg.NodeID, verdict.Phrase, verdict.Similarity, samplesToSeconds(len(utt)), elapsed)
			logx.Debugf("[Node:%s] ASR wake heard %q\n", nodeCfg.NodeID, text)
			began := ended.Add(-time.Duration(len(utt)) * time.Second / captureRate)
			turn := &wakeTurn{
				claim: wakeHeard(began, ended, utt, inCall),
				// It may have come as late as another room's detection.
				ownVoice:   func() bool { return ownVoice(keyword, began.Add(-wakeflow.RoomsWindow), ended) },
				overSpeech: !inCall && state != node.StateIdle,
				node:       nodeCfg,
				lang:       lang,
				keyword:    keyword,
				pre:        utt,
				heard:      text,
				command:    command,
				inCall:     inCall,
				ask:        r.ask,
				sessions:   r.brain.Sessions(),
				events:     r.events,
				speak:      speak,
				interrupt:  interrupt,
				vadGain:    &vadGain,
				floor:      &floor,
				signs:      signs,
				continuing: &continuing,
			}
			go func() {
				defer finish()
				defer wakePending.Store(false)
				turn.run(wakeCtx)
			}()
		})
		if errors.Is(err, taskgroup.ErrBusy) {
			log.Printf("[Node:%s] ASR wake: the recognizer is still on the previous utterance; %.1f s dropped\n", nodeCfg.NodeID, samplesToSeconds(len(utt)))
		}
	}
	// The sound meter (the "sound" command): what the mic hears, a reading every
	// interval while it is on. It hears everything, the node's own voice too.
	// keepSoundMeter keeps an on-demand node connected meanwhile, and says when
	// the meter's time runs out.
	var meter *sound.Meter
	soundWasOn := false
	if nodeCfg.Sound.Enabled {
		meter = sound.NewMeter(sound.Config{IntervalMs: nodeCfg.Sound.IntervalMs, QuietDB: nodeCfg.Sound.QuietDB, BurstDB: nodeCfg.Sound.BurstDB}, time.Now)
	}
	audioNode.OnAudio(func(samples []float32) {
		audioMu.Lock()
		defer audioMu.Unlock()
		handle.Recorder.Add(samples)
		if len(samples) == 0 {
			return
		}
		if meter != nil {
			on := handle.SoundOn(time.Now().UnixMilli())
			if on {
				for _, rd := range meter.Add(samples) {
					r.events.Publish(protocol.Response{Event: "sound", NodeID: nodeCfg.NodeID, Sound: &rd})
				}
			} else if soundWasOn {
				meter.Reset() // the next time starts from nothing: not from minutes ago
			}
			soundWasOn = on
		}
		state, free := nodeState()
		// The wake word listens on while the node starts or stops saying
		// something (kws.wake_while_speaking), and so does all that serves it: a
		// command may be under way.
		listensOn := wakeOverSpeech && wasFree && free
		wasFree = free
		if state != previousState {
			// A one-breath turn moves the node to LISTENING while the command
			// is still being said: the VAD must not start over in its middle.
			if !listensOn && !(continuing.Load() && (state == node.StateListening || state == node.StateProcessing)) {
				vadGate.Reset()
			}
			if previousState == node.StateIntercom {
				if nodeCfg.KWS.WakeInCall {
					logx.Debugf("[Node:%s] In the call the wake word %s\n", nodeCfg.NodeID, callWake)
				}
				callWake = callWakeTally{}
				// A node that does not hear itself has no echo of the call
				// to hold back.
				if !echoFree {
					intercomGuardUntil = time.Now().Add(intercomTail)
				}
			}
			if cutter != nil && !listensOn {
				cutter.reset()
			}
			previousState = state
		}
		// Half-duplex gate: while the node is playing its own TTS, the microphone
		// picks up that audio. Without acoustic echo cancellation, feeding it to the
		// wake/speaker/barge-in/capture paths causes self-wake and self-barge-in.
		// Drop incoming audio while SPEAKING unless the device declares echo
		// cancellation (echo_cancellation: true, or a plugin's echo_free).
		if halfDuplex && state == node.StateSpeaking {
			return
		}

		// Intercom: while the node is in a call its microphone carries the people
		// talking on the intercom, including the echo of the others' voices on
		// the device speaker. It goes to the call, and by default to nothing
		// else: not to wake word detection, VAD/ask capture, ASR or the
		// assistant. The half-duplex gate above does not apply (the node is
		// INTERCOM, not SPEAKING), so the call stays full duplex.
		//
		// Two things reach the assistant from a call, both opted into. The wake
		// word, on a node with kws.wake_in_call. And what the node says while an
		// ask is listening to it inside the call (the one the wake word starts,
		// or one requested with call_mode), during which the call has set the
		// node aside.
		if state == node.StateIntercom {
			r.brain.ForwardRawAudio(nodeCfg.NodeID, samples)
			// As outside a call, the wake word is paused while a turn is
			// already listening to the node.
			listening := r.brain.Sessions().ActiveCount(nodeCfg.NodeID) > 0
			callWake.add(samples, listening, wakePending.Load())
			if nodeCfg.KWS.WakeInCall && !listening && !wakePending.Load() {
				if !wakeActive {
					wakeStream.Reset()
					preroll.Reset()
					wakeActive = true
				}
				wakeStream.AcceptAudio(samples)
				preroll.Write(samples)
			} else {
				wakeActive = false
			}
			if listening != askInCall && (listening || cutInCall) {
				// An ask starts: the VAD last ran before the call, for an
				// earlier ask or (below) on the call's talk. Or it ends, and
				// the VAD goes back to the call's talk.
				vadGate.Reset()
			}
			if listening {
				feedSessions(samples, state)
			}
			if cutInCall {
				// The utterances said into the node during the call, cut by
				// the VAD, go to the recognizer as those of an idle node do.
				// Not while a turn listens to the node (the wake word's own
				// ask, or one sent into the call), a detection is being
				// played out, or the wake word is off.
				if !listening && !wakePending.Load() && handle.WakeOn() {
					if utt := cutter.feed(samples, vadGate.Speech(samples)); utt != nil {
						asrWake(utt)
					}
				} else {
					cutter.reset()
				}
			}
			askInCall = listening
			return
		}
		if time.Now().Before(intercomGuardUntil) {
			wakeActive = false
			return
		}

		// Wake word detection runs on the CONTINUOUS audio stream, but only while the
		// node is IDLE (waiting for a fresh activation) or, with
		// kws.wake_while_speaking, says something that can be cut. The streaming
		// zipformer KWS needs future (right-context) frames to decode the final phonemes of a
		// keyword, and its featurizer holds back the last frames of every
		// AcceptWaveform call until more audio arrives. Feeding it isolated VAD
		// segments truncates the keyword tail — a short keyword like "Alfred" that
		// ends a segment is never decoded — so it must see the continuous stream.
		//
		// While any other turn is in progress (LISTENING/PROCESSING/SPEAKING/
		// CHALLENGING) the detector is paused: otherwise it re-fires on the user's
		// follow-up speech or the echo of its own backchannel TTS reply, spawning
		// overlapping AutoAsk sessions that abort each other (empty ASR results). On
		// the transition back to IDLE the stream is reset so stale audio buffered
		// during the previous turn cannot immediately re-trigger the wake word.
		if free && !wakePending.Load() {
			if !wakeActive {
				wakeStream.Reset()
				preroll.Reset()
				wakeActive = true
			}
			// The chunk goes into the pre-roll after the detector: should the
			// wake word fire on it, the follow capture gets it from the VAD path
			// below, and it must not be in both.
			wakeStream.AcceptAudio(samples)
			preroll.Write(samples)
		} else {
			wakeActive = false
		}

		speech := feedSessions(samples, state)
		if cutter != nil {
			// The spotter's detection (wakePending) or the wake word switched
			// off drops the utterance under way.
			if free && !wakePending.Load() && handle.WakeOn() {
				if utt := cutter.feed(samples, speech); utt != nil {
					asrWake(utt)
				}
			} else {
				cutter.reset()
			}
		}
	})

	// Whoever waits for the node has it now: in the brain and listening to
	// its transport. A failure before here took it out again, and is theirs
	// to report.
	close(r.ready)

	if !owned {
		log.Printf("[Node:%s] Registered (%s) on its owner's transport\n", nodeCfg.NodeID, nodeCfg.Type)
		<-ctx.Done()
		log.Printf("[Node:%s] Closing node handler...\n", nodeCfg.NodeID)
		return
	}

	// Connect to the transport.
	connectTarget := "local audio devices"
	if nodeCfg.Type == "rtc_stream" {
		connectTarget = fmt.Sprintf("WebRTC at %s", rtcCfg.SignalingURL)
		if rtcCfg.OnDemand {
			// Connect only registers the node; the brain connects it per turn.
			connectTarget += ", on demand"
		}
	}
	log.Printf("[Node:%s] Connecting to audio transport (%s)...\n", nodeCfg.NodeID, connectTarget)
	if err := audioNode.Connect(ctx); err != nil {
		log.Printf("[Node:%s] Failed to connect audio transport: %v\n", nodeCfg.NodeID, err)
		return
	}
	log.Printf("[Node:%s] Connection handshake complete. State machine is active!\n", nodeCfg.NodeID)

	if nodeCfg.Sound.Enabled {
		r.keepSoundMeter(ctx, handle)
	}
	// Block until context is cancelled
	<-ctx.Done()
	log.Printf("[Node:%s] Closing node handler...\n", nodeCfg.NodeID)
}

// soundTick: how often keepSoundMeter looks at the node's sound meter.
var soundTick = time.Second

// keepSoundMeter follows the node's sound meter until ctx ends. While it is on,
// a node connected on demand is held connected (its audio is what the meter
// hears); when its time runs out, a "sound_state" event says it is off. The
// "sound" command that switches it off says so itself.
func (r *NodeRuntime) keepSoundMeter(ctx context.Context, handle *brain.NodeHandle) {
	id := r.node.NodeID
	od, _ := handle.Audio.(audionode.OnDemand)
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	off := false
	wasOn := false
	tick := time.NewTicker(soundTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		until := handle.SoundUntil()
		on := until > time.Now().UnixMilli()
		if on && release == nil && od != nil {
			rel, err := od.EnsureReady(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Printf("[Node:%s] Sound meter: the node cannot be connected: %v\n", id, err)
				if handle.StopSound(until) {
					r.events.Publish(protocol.Response{Event: "error", NodeID: id, Status: "error", Message: "sound meter: the node cannot be connected: " + err.Error()})
					r.events.Publish(protocol.Response{Event: "sound_state", NodeID: id, Status: "success", Enabled: &off})
				}
				wasOn = false
				continue
			}
			release = rel
		}
		if !on && release != nil {
			release()
			release = nil
		}
		if wasOn && !on {
			if until != 0 {
				log.Printf("[Node:%s] Sound meter off: its time ran out\n", id)
				r.events.Publish(protocol.Response{Event: "sound_state", NodeID: id, Status: "success", Enabled: &off})
			} else {
				log.Printf("[Node:%s] Sound meter off\n", id)
			}
		}
		wasOn = on
	}
}

// callWakeTally is what reached the wake word in one intercom call: how much
// it heard and how loud, and how much it did not, because a turn was listening
// to the node or a detection was being checked.
type callWakeTally struct {
	heard, listening, pending int
	peak                      float32
}

func (c *callWakeTally) add(samples []float32, listening, pending bool) {
	switch {
	case listening:
		c.listening += len(samples)
	case pending:
		c.pending += len(samples)
	default:
		c.heard += len(samples)
		for _, s := range samples {
			c.peak = max(c.peak, s, -s)
		}
	}
}

func (c callWakeTally) String() string {
	return fmt.Sprintf("heard %.1f s (peak %.2f); not while a turn listened %.1f s, while a detection was checked %.1f s",
		samplesToSeconds(c.heard), c.peak, samplesToSeconds(c.listening), samplesToSeconds(c.pending))
}

// captureRate is the sample rate of what every node captures: transports
// deliver 16 kHz mono, which is what the models take.
const captureRate = 16000

func samplesToSeconds(n int) float64 { return float64(n) / captureRate }

// seconds converts a configured number of seconds to a duration.
func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// sherpaGate is the Silero VAD as a SpeechGate.
type sherpaGate struct {
	vad *sherpa.VoiceActivityDetector
}

func newSherpaGate(global *config.Config, threads int) (SpeechGate, error) {
	cfg := vadModelConfig(global, threads)
	vad := sherpa.NewVoiceActivityDetector(&cfg, 10.0)
	if vad == nil {
		return nil, fmt.Errorf("failed to initialize the VAD (model: %s)", global.Models.VAD.SileroOnnxPath)
	}
	return &sherpaGate{vad: vad}, nil
}

func (g *sherpaGate) Speech(samples []float32) bool {
	g.vad.AcceptWaveform(samples)
	speech := g.vad.IsSpeech()
	for !g.vad.IsEmpty() {
		g.vad.Pop()
	}
	return speech
}

func (g *sherpaGate) Reset() { g.vad.Reset() }

func (g *sherpaGate) Close() { sherpa.DeleteVoiceActivityDetector(g.vad) }

// vadModelConfig is how every node's speech gate is set up.
func vadModelConfig(global *config.Config, threads int) sherpa.VadModelConfig {
	return sherpa.VadModelConfig{
		SileroVad: sherpa.SileroVadModelConfig{
			Model:              global.Models.VAD.SileroOnnxPath,
			Threshold:          global.Models.VAD.Threshold,
			MinSilenceDuration: 0.032, // one VAD window; ask owns the turn endpoint
			MinSpeechDuration:  0.25,
			WindowSize:         512,
			MaxSpeechDuration:  ai.MaxAudioSeconds,
		},
		SampleRate: captureRate,
		NumThreads: threads,
		Provider:   "cpu",
		Debug:      0,
	}
}

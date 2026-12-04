// Package runtime encapsulates the per-node orchestration that was previously
// inlined in main: it wires the capture pipeline (VAD -> wake word -> speaker-ID
// -> session capture), routes wake/speaker events and TTS replies through the
// brain, and owns the node's lifecycle. Moving this out of main keeps the entry
// point to flag parsing + dependency injection and makes the wiring testable.
package runtime

import (
	"context"
	"encoding/base64"
	"fmt"
	"gocalis/internal/taskgroup"
	"log"
	"net/url"
	"strings"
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
	"gocalis/internal/node"
	"gocalis/internal/protocol"
	"gocalis/internal/session"
	"gocalis/internal/wakeflow"
	"gocalis/internal/wakematch"
	"gocalis/internal/webrtc"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

// AudioNodeFactory builds an AudioNode from a WebRTC client config. It is
// injectable so tests can substitute a stub for the concrete WebRTC transport.
type AudioNodeFactory func(cfg webrtc.Config) (audionode.AudioNode, error)

// NodeRuntime drives a single physical audio node end to end.
type NodeRuntime struct {
	node    config.NodeConfig
	global  *config.Config
	events  protocol.EventPublisher
	brain   *brain.Brain
	ask     *ask.Engine
	threads int

	newAudioNode AudioNodeFactory
}

// New creates a NodeRuntime with the default WebRTC audio-node factory.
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
		newAudioNode: func(cfg webrtc.Config) (audionode.AudioNode, error) {
			return webrtc.NewClientWithConfig(cfg)
		},
	}
}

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

	var rtcCfg webrtc.Config
	if nodeCfg.Type == "rtc_stream" {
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
	log.Printf("[Node:%s] Initializing VAD Gate (model: %s)...\n", nodeCfg.NodeID, r.global.Models.VAD.SileroOnnxPath)
	vadConfig := vadModelConfig(r.global, r.threads)
	vadGate := sherpa.NewVoiceActivityDetector(&vadConfig, 10.0)
	if vadGate == nil {
		log.Printf("[Node:%s] Failed to initialize VAD", nodeCfg.NodeID)
		return
	}
	defer sherpa.DeleteVoiceActivityDetector(vadGate)

	// Initialize Wake Word Detector (Sherpa-ONNX streaming KWS from config)
	log.Printf("[Node:%s] Loading Wake Word Detector (model: %s, keywords: %s)...\n", nodeCfg.NodeID, nodeCfg.KWS.Encoder, nodeCfg.KWS.KeywordsFile)
	wakeDetector, err := ai.NewSherpaONNXWakeDetector(nodeCfg.KWS, nodeCfg.GetKWSNumThreads(r.threads))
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
	// word itself when it fires. In an intercom call, where there is no follow
	// capture, it also keeps what comes after the detection for the check.
	preroll := audio.NewRing(wakeflow.SecondsToSamples(prerollSeconds + postrollSeconds))
	var vadGain wakeflow.Gain
	// continuing is set while an ask takes over a one-breath capture: the
	// state changes it makes do not reset the VAD in the middle of the command.
	var continuing atomic.Bool

	// Initialize the audio transport (WebRTC/go2rtc or local audio device).
	var audioNode audionode.AudioNode
	if nodeCfg.Type == "local" {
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
	defer func() {
		wakeTasks.Close()
		_ = audioNode.Close()
		if wakeStream != nil {
			wakeStream.Close()
		}
	}()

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
	defer r.brain.UnregisterNode(nodeCfg.NodeID)

	// Create wake word audio stream
	wakeStream, err = wakeDetector.CreateStream(func(keyword string) {
		wakeCtx, finish, err := wakeTasks.Start(ctx)
		if err != nil {
			return
		}
		// The wake word starts a turn on an idle node, or, where the node opted
		// in (kws.wake_in_call), on a node that is in an intercom call.
		state := pNode.GetState()
		inCall := state == node.StateIntercom && nodeCfg.KWS.WakeInCall
		if state != node.StateIdle && !inCall {
			finish()
			return
		}
		if !wakePending.CompareAndSwap(false, true) {
			finish()
			return
		}
		// This runs on the audio path, inside the detector: take the wake word's
		// audio now, and start keeping what follows it before the next chunk
		// arrives. follow is a capture from the detection on, for the second
		// opinion's look past the detection and for a command said in one breath.
		pre := preroll.Last(wakeflow.SecondsToSamples(prerollSeconds))
		mark := preroll.Total() // the chunk that fired is written after this
		var follow *session.Session
		if !inCall && (verifier != nil || oneBreath) {
			follow = session.New(fmt.Sprintf("wake-%s-%d", nodeCfg.NodeID, time.Now().UnixNano()), nodeCfg.NodeID)
			follow.StartContinuation()
			r.brain.Sessions().Add(follow)
		}
		go func() {
			defer finish()
			defer wakePending.Store(false)
			// The follow capture is dropped unless one breath hands it to the ask.
			dropFollow := func() {
				if follow != nil {
					follow.ToDone()
					r.brain.Sessions().Remove(follow)
					follow = nil
				}
			}
			defer dropFollow()
			log.Printf("[Node:%s] [WAKE WORD DETECTED] Match found: '%s'!\n", nodeCfg.NodeID, keyword)

			// The turn's VAD hears the node at the wake word's level.
			if nodeCfg.KWS.VADGain {
				gain := wakeflow.WakeGain(pre)
				vadGain.Set(gain)
				defer vadGain.Set(1)
				if gain > 1 {
					log.Printf("[Node:%s] VAD gain for this turn: x%.1f\n", nodeCfg.NodeID, gain)
				}
			}

			if verifier != nil {
				post := wakeflow.SecondsToSamples(postrollSeconds)
				var after []float32
				if follow != nil {
					wakeflow.WaitFed(wakeCtx, follow, post)
					after = follow.Snapshot()
				} else {
					// In a call: the audio path keeps writing the ring until the turn.
					wakeflow.WaitFor(wakeCtx, post, func() int { return int(preroll.Total() - mark) })
					after = preroll.Since(mark)
				}
				window := append(append(make([]float32, 0, len(pre)+len(after)), pre...), after...)
				verdict := verifier.Verify(wakeCtx, keyword, window)
				if verdict.Err != nil {
					log.Printf("[Node:%s] Wake check failed, accepting the detection: %v\n", nodeCfg.NodeID, verdict.Err)
				}
				log.Printf("[Node:%s] Wake check: %s (heard %q, %q %.2f, rival %q %.2f, %s)\n", nodeCfg.NodeID,
					verdict.Reason, verdict.Transcript, verdict.Phrase, verdict.Similarity, verdict.Rival, verdict.RivalSimilarity, verdict.Elapsed.Round(time.Millisecond))
				if !verdict.Accepted {
					r.events.Publish(protocol.Response{
						Event:     "wake_rejected",
						NodeID:    nodeCfg.NodeID,
						Keyword:   keyword,
						Reason:    verdict.Reason,
						Text:      verdict.Transcript,
						InCall:    inCall,
						Timestamp: time.Now().Unix(),
					})
					return
				}
			}

			// One breath: a command started straight after the wake word, so the
			// reply would talk over it. The turn takes over the follow capture.
			followed := false
			if oneBreath && follow != nil {
				wakeflow.WaitFed(wakeCtx, follow, wakeflow.Samples(wakeflow.FollowWindow))
				followed = wakeflow.SpeechFollows(follow)
			}
			if !followed {
				dropFollow()
			}

			// Trigger Spanish TTS Reply over the WebRTC talkback backchannel. When no
			// wake_responses are configured, there is no spoken reply: the ask flow below
			// still plays the listening chime, and the empty TTS pipeline is never run.
			replyText := ""
			if len(nodeCfg.KWS.WakeResponses) > 0 {
				replyText = nodeCfg.KWS.WakeResponses[0]
			}

			// When AutoAsk is configured, drive the wake reply THROUGH the ask flow so
			// that capture only begins once the prompt has finished playing (or, when
			// barge-in is enabled, once the user interrupts it). This makes the next
			// VAD-detected speech transition the node into listening, instead of racing
			// a fixed window against playback+jitter latency.
			//
			// A SINGLE combined "wake" event is raised per trigger: without AutoAsk it
			// carries only the device; with AutoAsk it is deferred until the ASR turn
			// completes and additionally carries the transcription, speaker, and an
			// optional base64 WAV recording.
			if nodeCfg.KWS.AutoAsk {
				func() {
					log.Printf("[Node:%s] AutoAsk: playing wake reply then listening for the next speech...\n", nodeCfg.NodeID)
					askCfg := ask.Config{
						Preroll:             pre,
						ContextID:           "autoask-" + nodeCfg.NodeID,
						NodeID:              nodeCfg.NodeID,
						TTSText:             replyText,
						BargeIn:             nodeCfg.KWS.AutoAskBargeIn,
						VADTimeoutSeconds:   nodeCfg.GetAutoAskTimeoutSeconds(10),
						CaptureDelaySeconds: nodeCfg.GetAutoAskCaptureDelaySeconds(1.5),
						Priority:            nodeCfg.KWS.Priority,
						InCall:              inCall,
					}
					var result ask.Result
					command := ""
					if followed {
						log.Printf("[Node:%s] AutoAsk: a command follows the wake word; listening on without a reply.\n", nodeCfg.NodeID)
						oneBreathCfg := askCfg
						oneBreathCfg.Continuation, follow = follow, nil // the ask removes it
						continuing.Store(true)
						result = r.ask.Run(wakeCtx, oneBreathCfg)
						continuing.Store(false)
						if result.Status == "success" {
							// The turn heard the wake word too: the command is what follows it.
							var found bool
							command, found = ai.StripWake(nodeCfg.KWS.Verify, keyword, result.Transcription, r.global.Models.ASR.Language)
							if !found {
								log.Printf("[Node:%s] AutoAsk: wake phrase not found in %q; passing it whole.\n", nodeCfg.NodeID, result.Transcription)
							}
							if len(wakematch.Words(command)) == 0 {
								// What followed the wake word was not a command (a cough,
								// a noise): answer as if they had paused.
								log.Printf("[Node:%s] AutoAsk: nothing said after the wake word (%q); replying and listening.\n", nodeCfg.NodeID, result.Transcription)
								followed = false
							}
						}
					}
					if !followed {
						result = r.ask.Run(wakeCtx, askCfg)
					}

					event := protocol.Response{
						Event:     "wake",
						NodeID:    nodeCfg.NodeID,
						Keyword:   keyword,
						AutoAsk:   true,
						Status:    result.Status,
						Text:      result.Transcription,
						Speaker:   result.Speaker,
						InCall:    result.InCall,
						Timestamp: time.Now().Unix(),
					}

					if followed && result.Status == "success" {
						event.Text = command
					}

					switch result.Status {
					case "success":
						log.Printf("[Node:%s] AutoAsk Result: \"%s\"\n", nodeCfg.NodeID, event.Text)
						if nodeCfg.KWS.AutoAskRecord && len(result.Audio) > 0 {
							sr := result.SampleRate
							if sr <= 0 {
								sr = 16000
							}
							event.Recording = base64.StdEncoding.EncodeToString(audio.EncodeWAVFloat32(result.Audio, sr))
							event.SampleRate = sr
						}
					case "silence_timeout":
						log.Printf("[Node:%s] AutoAsk: No speech captured (silence).\n", nodeCfg.NodeID)
					default:
						log.Printf("[Node:%s] AutoAsk: session ended with status '%s' (%s)\n", nodeCfg.NodeID, result.Status, result.ErrorMessage)
					}

					r.events.Publish(event)
				}()
				return
			}

			// No AutoAsk: raise the device-only wake event, then optionally play the reply.
			r.events.Publish(protocol.Response{
				Event:     "wake",
				NodeID:    pNode.NodeID,
				Keyword:   keyword,
				InCall:    inCall,
				Timestamp: time.Now().Unix(),
			})

			if replyText == "" {
				return
			}
			log.Printf("[Node:%s] TTS: Routing wake reply through brain: \"%s\"\n", nodeCfg.NodeID, replyText)
			// In a call the reply is for the node alone.
			if err := r.brain.Speak(wakeCtx, nodeCfg.NodeID, replyText, nodeCfg.KWS.Priority, brain.CallNode); err != nil {
				log.Printf("[Node:%s] TTS: Failed to play wake reply: %v\n", nodeCfg.NodeID, err)
			}
		}()
	})
	if err != nil {
		log.Printf("[Node:%s] Failed to create Wake Word Stream: %v\n", nodeCfg.NodeID, err)
		return
	}

	// Subscribe incoming audio: wake word runs on the continuous stream while
	// speaker ID and ask/capture are routed through the VAD Gate.
	halfDuplex := !nodeCfg.RTCStream.EchoCancellation
	previousState := node.StateIdle
	wakeActive := false // whether the wake stream is currently being fed
	askInCall := false  // whether an ask was listening to the node on the last chunk of a call
	// After an intercom call the device keeps playing the tail of the human's
	// voice from its jitter buffer for a moment; that echo must not reach the
	// wake word detector or a new ask either.
	intercomTail := time.Duration(nodeCfg.GetAutoAskCaptureDelaySeconds(1.5) * float64(time.Second))
	var intercomGuardUntil time.Time
	// feedSessions runs the VAD on a chunk and hands it, with the VAD's verdict,
	// to the turns capturing on this node.
	var gainBuf []float32
	feedSessions := func(samples []float32, state node.NodeState) {
		heard := samples
		// The gain is for the speaker the turn listens to: not for the reply,
		// the chime or the capture delay, when the node hears itself.
		listening := state == node.StateListening || state == node.StateIntercom
		if gain := vadGain.Get(); gain != 1 && listening {
			// Only the VAD's copy is raised; the turns keep the audio as it came.
			gainBuf = audio.Amplify(gainBuf, samples, gain)
			heard = gainBuf
		}
		vadGate.AcceptWaveform(heard)
		r.brain.Sessions().FeedPCM(nodeCfg.NodeID, samples, vadGate.IsSpeech())
		for !vadGate.IsEmpty() {
			vadGate.Pop()
		}
	}
	audioNode.OnAudio(func(samples []float32) {
		handle.Recorder.Add(samples)
		if len(samples) == 0 {
			return
		}
		state := pNode.GetState()
		if state != previousState {
			// A one-breath turn moves the node to LISTENING while the command
			// is still being said: the VAD must not start over in its middle.
			if !(continuing.Load() && (state == node.StateListening || state == node.StateProcessing)) {
				vadGate.Reset()
			}
			if previousState == node.StateIntercom {
				intercomGuardUntil = time.Now().Add(intercomTail)
			}
			previousState = state
		}
		// Half-duplex gate: while the node is playing its own TTS, the microphone
		// picks up that audio. Without acoustic echo cancellation, feeding it to the
		// wake/speaker/barge-in/capture paths causes self-wake and self-barge-in.
		// Drop incoming audio while SPEAKING unless the device declares echo
		// cancellation (rtc_stream.echo_cancellation: true).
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
			if nodeCfg.KWS.WakeInCall && !listening && !wakePending.Load() {
				if !wakeActive {
					wakeStream.Reset()
					preroll.Reset()
					wakeActive = true
				}
				wakeStream.AcceptAudio(samples)
				preroll.Write(samples)
			} else {
				if nodeCfg.KWS.WakeInCall && wakePending.Load() && !listening {
					// The wake word's check hears what came after the detection.
					preroll.Write(samples)
				}
				wakeActive = false
			}
			if listening {
				if !askInCall {
					// The VAD last ran before the call, or for an earlier ask.
					vadGate.Reset()
				}
				feedSessions(samples, state)
			}
			askInCall = listening
			return
		}
		if time.Now().Before(intercomGuardUntil) {
			wakeActive = false
			return
		}

		// Wake word detection runs on the CONTINUOUS audio stream, but only while the
		// node is IDLE (waiting for a fresh activation). The streaming zipformer KWS
		// needs future (right-context) frames to decode the final phonemes of a
		// keyword, and its featurizer holds back the last frames of every
		// AcceptWaveform call until more audio arrives. Feeding it isolated VAD
		// segments truncates the keyword tail — a short keyword like "Alfred" that
		// ends a segment is never decoded — so it must see the continuous stream.
		//
		// While a turn is already in progress (LISTENING/PROCESSING/SPEAKING/
		// CHALLENGING) the detector is paused: otherwise it re-fires on the user's
		// follow-up speech or the echo of its own backchannel TTS reply, spawning
		// overlapping AutoAsk sessions that abort each other (empty ASR results). On
		// the transition back to IDLE the stream is reset so stale audio buffered
		// during the previous turn cannot immediately re-trigger the wake word.
		if state == node.StateIdle && !wakePending.Load() {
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

		feedSessions(samples, state)
	})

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

	// Block until context is cancelled
	<-ctx.Done()
	log.Printf("[Node:%s] Closing node handler...\n", nodeCfg.NodeID)
}

// seconds converts a configured number of seconds to a duration.
func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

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
		SampleRate: 16000,
		NumThreads: threads,
		Provider:   "cpu",
		Debug:      0,
	}
}

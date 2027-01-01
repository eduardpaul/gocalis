package runtime

import (
	"context"
	"encoding/base64"
	"errors"
	"log"
	"sync/atomic"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/ask"
	"gocalis/internal/audio"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/focus"
	"gocalis/internal/logx"
	"gocalis/internal/protocol"
	"gocalis/internal/session"
	"gocalis/internal/wakeflow"
	"gocalis/internal/wakematch"
)

// asker runs an ask turn: the ask engine, or a stand-in in tests.
type asker interface {
	Run(ctx context.Context, cfg ask.Config) ask.Result
}

// wakeTurn is one wake word detection, from the moment its audio is in hand to
// its event: the second opinion (kws.verify), one breath (kws.one_breath) and
// the turn it starts. The detector's callback makes one per detection, on the
// audio path, and runs it off that path.
type wakeTurn struct {
	node    config.NodeConfig
	lang    string // the ASR's language
	keyword string

	// claim has one node answer when several heard the wake word.
	claim *wakeflow.Claim
	// ownVoice, when set, tells whether the wake word may be in what gocalis
	// itself was saying, here or in another room.
	ownVoice func() bool

	// pre is the audio before the detection, holding the wake word.
	pre []float32
	// follow is a capture from the detection on, registered in sessions, for
	// the second opinion's look past the detection and for a command said in
	// one breath; nil with neither option.
	follow *session.Session
	// inCall is set when the node was in an intercom call at the detection.
	inCall bool
	// overSpeech is set when the node was saying something at the detection
	// (kws.wake_while_speaking).
	overSpeech bool

	verifier  *ai.WakeVerifier // nil: no second opinion
	postroll  int              // samples after the detection the second opinion hears
	oneBreath bool

	// heard is set when the recognizer found the wake phrase (kws.asr_fallback)
	// instead of the spotter: the text of the utterance. command is what it
	// said after the phrase, "" when the wake phrase came alone.
	heard   string
	command string

	ask      asker
	sessions *session.Registry
	events   protocol.EventPublisher
	// speak plays the wake reply on the node when there is no AutoAsk.
	speak func(ctx context.Context, text string) error
	// interrupt, set with kws.wake_while_speaking, stops what the node is
	// saying once the wake word stands, and with AutoAsk returns the node, taken
	// for the turn, or why it could not be (focus.ErrStopped: it was told to stop
	// while it waited).
	interrupt func(ctx context.Context) (*brain.Turn, error)

	// vadGain is the gain of the node's VAD for the turn (kws.vad_gain),
	// floor how loud speech has to be in it (kws.ignore_quieter_db), and
	// continuing is set while an ask takes over a one-breath capture: all are
	// read by the node's audio path.
	vadGain    *wakeflow.Gain
	floor      *wakeflow.Floor
	continuing *atomic.Bool
	// signs is what the node shows of the turn.
	signs *signs
}

// What heard the wake word, as the "wake" and "wake_rejected" events tell it.
const (
	detectorSpotter    = "spotter"
	detectorRecognizer = "recognizer"
)

// reasonOwnVoice is the reason of a "wake_rejected" event when gocalis was saying
// the wake phrase itself, and reasonUnverified when the node was saying something
// and the second opinion failed, which on an idle node accepts the detection.
const (
	reasonOwnVoice   = "own_voice"
	reasonUnverified = "unverified"
)

// wakeAudio is the part of the pre-roll that holds the wake word.
func (t *wakeTurn) wakeAudio() []float32 {
	if t.heard != "" {
		return t.pre // the recognizer's utterance goes on after the wake word
	}
	return wakeflow.WakeAudio(t.pre)
}

// run plays the detection out: left to the node that heard it better, which
// raises no event, refused ("wake_rejected"), or the turn it starts and its
// "wake" event.
func (t *wakeTurn) run(wakeCtx context.Context) {
	// The follow capture is dropped unless one breath hands it to the ask.
	dropFollow := func() {
		if t.follow != nil {
			t.follow.ToDone()
			t.sessions.Remove(t.follow)
			t.follow = nil
		}
	}
	defer dropFollow()
	defer t.signs.done(false)
	defer t.claim.Done()
	detector := detectorSpotter
	if t.heard != "" {
		detector = detectorRecognizer
	}
	log.Printf("[Node:%s] [WAKE WORD DETECTED] Match found: '%s' by the %s\n", t.node.NodeID, t.keyword, detector)
	rejected := func(reason string) protocol.Response {
		return protocol.Response{
			Event:     "wake_rejected",
			NodeID:    t.node.NodeID,
			Keyword:   t.keyword,
			Detector:  detector,
			Reason:    reason,
			InCall:    t.inCall,
			Timestamp: time.Now().Unix(),
		}
	}
	if t.ownVoice != nil && t.ownVoice() {
		log.Printf("[Node:%s] Wake word ignored: gocalis was saying it\n", t.node.NodeID)
		t.events.Publish(rejected(reasonOwnVoice))
		return
	}

	// mine tells what came of the claim: another node may answer instead.
	mine := func(ok bool, other string) bool {
		if other != "" {
			log.Printf("[Node:%s] Wake word answered by '%s'\n", t.node.NodeID, other)
		}
		return ok
	}

	// The turn's VAD hears the node at the wake word's level.
	if t.node.KWS.VADGain {
		gain := wakeflow.WakeGain(t.pre)
		t.vadGain.Set(gain)
		defer t.vadGain.Set(1)
		if gain > 1 {
			log.Printf("[Node:%s] VAD gain for this turn: x%.1f\n", t.node.NodeID, gain)
		}
	}

	// Speech much quieter than the wake word is somebody else's.
	if db := t.node.KWS.IgnoreQuieterDB; db > 0 {
		level := t.floor.Set(t.wakeAudio(), db)
		defer t.floor.Clear()
		log.Printf("[Node:%s] Wake word at %.0f dBFS: speech below %.0f does not count in this turn\n", t.node.NodeID, level, level-db)
	}

	// What the second opinion heard after the wake phrase: a command said in
	// the same breath and already over by the time the check ran ("Ambrosio,
	// cuelga" in a call, where the spotter fires late). "" when none.
	spotted := ""
	if t.verifier != nil {
		wakeflow.WaitFed(wakeCtx, t.follow, t.postroll)
	}
	// The check is for the node that is to answer: the recognizer hears one
	// room at a time.
	if !mine(t.claim.First(wakeCtx)) {
		return
	}
	// sure: the recognizer did hear the wake word. Only then is what the node is
	// saying cut short.
	sure := t.heard != ""
	if t.verifier != nil {
		// Not what was said while it waited for a louder room: a command heard
		// by halves would count as one in hand.
		after := t.follow.Snapshot()
		after = after[:min(len(after), t.postroll)]
		window := append(append(make([]float32, 0, len(t.pre)+len(after)), t.pre...), after...)
		verdict := t.verifier.Verify(wakeCtx, t.keyword, window)
		if verdict.Err != nil {
			log.Printf("[Node:%s] Wake check failed, accepting the detection: %v\n", t.node.NodeID, verdict.Err)
		}
		log.Printf("[Node:%s] Wake check: %s (%q %.2f, rival %q %.2f, %s)\n", t.node.NodeID,
			verdict.Reason, verdict.Phrase, verdict.Similarity, verdict.Rival, verdict.RivalSimilarity, verdict.Elapsed.Round(time.Millisecond))
		// What was said near the node is not for the log, unless asked for.
		logx.Debugf("[Node:%s] Wake check heard %q\n", t.node.NodeID, verdict.Transcript)
		sure = verdict.Reason == ai.WakeMatch
		if !verdict.Accepted || t.overSpeech && !sure {
			t.signs.refuse()
			event := rejected(verdict.Reason)
			if verdict.Reason == ai.WakeFailOpen {
				event.Reason = reasonUnverified
			}
			event.Text = verdict.Transcript
			t.events.Publish(event)
			return
		}
		if verdict.Accepted && verdict.Transcript != "" {
			if after, found := ai.StripWake(t.node.KWS.Verify, t.keyword, verdict.Transcript, t.lang); found && len(wakematch.Words(after)) > 0 {
				spotted = after
			}
		}
	}

	// The recognizer found the wake phrase with a command after it, in the
	// utterance it has already transcribed: the command is in hand, so there
	// is nothing to reply to or listen for.
	inHand := t.heard != "" && len(wakematch.Words(t.command)) > 0

	// What the node is saying gives way to the wake word. The turn holds the
	// node from here on, so that nothing else waiting to be said starts over the
	// command.
	var held *brain.Turn
	waitCtx := wakeCtx
	if t.interrupt != nil && !t.inCall && sure {
		if !mine(t.claim.Answer(wakeCtx)) {
			return // before anything is cut
		}
		turn, err := t.interrupt(wakeCtx)
		if err != nil {
			log.Printf("[Node:%s] The wake word could not take the node: %v\n", t.node.NodeID, err)
		}
		if errors.Is(err, focus.ErrStopped) {
			// It ends as an ask that was stopped does: it does not ask for the
			// node again.
			t.signs.done(false)
			t.events.Publish(protocol.Response{
				Event:     "wake",
				NodeID:    t.node.NodeID,
				Keyword:   t.keyword,
				Detector:  detector,
				AutoAsk:   true,
				Status:    "stopped",
				Timestamp: time.Now().Unix(),
			})
			return
		}
		if held = turn; held != nil {
			defer held.Release()
			waitCtx = held.Context()
		}
	}

	// One breath: a command started straight after the wake word, so the
	// reply would talk over it. The turn takes over the follow capture.
	followed := false
	if t.oneBreath && t.follow != nil {
		wakeflow.WaitFed(waitCtx, t.follow, wakeflow.Samples(wakeflow.FollowWindow))
		followed = wakeflow.SpeechFollows(t.wakeAudio(), t.follow, spotted != "")
	}
	// Only now: a louder room's detection may have come late, and one breath
	// has waited for it anyway.
	if !mine(t.claim.Answer(wakeCtx)) {
		return
	}
	if !followed {
		dropFollow()
	}
	// Nothing follows, but the check already heard a command after the wake
	// word: it is in hand, as the recognizer's would be.
	if !inHand && !followed && spotted != "" {
		log.Printf("[Node:%s] AutoAsk: the wake check heard a command with the wake word, said before the detection settled.\n", t.node.NodeID)
		t.command, inHand = spotted, true
	}

	// The spoken reply to the wake word, played on the node. When no
	// wake_responses are configured, there is no spoken reply: the ask flow below
	// still plays the listening chime, and the empty TTS pipeline is never run.
	replyText := ""
	if len(t.node.KWS.WakeResponses) > 0 {
		replyText = t.node.KWS.WakeResponses[0]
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
	if t.node.KWS.AutoAsk {
		func() {
			askCfg := ask.Config{
				Preroll:             t.pre,
				ContextID:           "autoask-" + t.node.NodeID,
				NodeID:              t.node.NodeID,
				TTSText:             replyText,
				BargeIn:             t.node.KWS.AutoAskBargeIn,
				VADTimeoutSeconds:   t.node.GetAutoAskTimeoutSeconds(10),
				CaptureDelaySeconds: t.node.GetAutoAskCaptureDelaySeconds(1.5),
				Priority:            t.node.KWS.Priority,
				InCall:              t.inCall,
				Turn:                held,
			}
			var result ask.Result
			command := ""
			if inHand {
				// As after one breath: the stop chime, then the event.
				log.Printf("[Node:%s] AutoAsk: the command came in the same utterance as the wake word; no reply, no listening.\n", t.node.NodeID)
				heardCfg := askCfg
				heardCfg.Captured, heardCfg.Transcript = t.pre, t.command
				result = t.ask.Run(wakeCtx, heardCfg)
			} else if followed {
				log.Printf("[Node:%s] AutoAsk: a command follows the wake word; listening on without a reply.\n", t.node.NodeID)
				oneBreathCfg := askCfg
				oneBreathCfg.Continuation, t.follow = t.follow, nil // the ask removes it
				// The turn heard the wake word too: the command is what follows it.
				afterWake := func(text string) (command string, found bool) {
					return ai.StripWake(t.node.KWS.Verify, t.keyword, text, t.lang)
				}
				// Without one the turn goes on to the reply, so it has not ended.
				oneBreathCfg.Answered = func(text string) bool {
					command, _ := afterWake(text)
					return len(wakematch.Words(command)) > 0
				}
				t.continuing.Store(true)
				result = t.ask.Run(wakeCtx, oneBreathCfg)
				t.continuing.Store(false)
				if result.Status == "success" {
					var found bool
					command, found = afterWake(result.Transcription)
					if !found {
						log.Printf("[Node:%s] AutoAsk: wake phrase not found in %q; passing it whole.\n", t.node.NodeID, result.Transcription)
					}
					if len(wakematch.Words(command)) == 0 {
						// What followed the wake word was not a command (a cough,
						// a noise): answer as if they had paused.
						log.Printf("[Node:%s] AutoAsk: nothing said after the wake word (%q); replying and listening.\n", t.node.NodeID, result.Transcription)
						followed = false
					}
				}
			}
			if !followed && !inHand {
				log.Printf("[Node:%s] AutoAsk: playing wake reply then listening for the next speech...\n", t.node.NodeID)
				result = t.ask.Run(wakeCtx, askCfg)
			}

			event := protocol.Response{
				Event:     "wake",
				NodeID:    t.node.NodeID,
				Keyword:   t.keyword,
				Detector:  detector,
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
				log.Printf("[Node:%s] AutoAsk Result: \"%s\"\n", t.node.NodeID, event.Text)
				if t.node.KWS.AutoAskRecord && len(result.Audio) > 0 {
					sr := result.SampleRate
					if sr <= 0 {
						sr = captureRate
					}
					event.Recording = base64.StdEncoding.EncodeToString(audio.EncodeWAVFloat32(result.Audio, sr))
					event.SampleRate = sr
				}
			case "silence_timeout":
				log.Printf("[Node:%s] AutoAsk: No speech captured (silence).\n", t.node.NodeID)
			default:
				log.Printf("[Node:%s] AutoAsk: session ended with status '%s' (%s)\n", t.node.NodeID, result.Status, result.ErrorMessage)
			}

			// Before the event: the answer may come at once.
			t.signs.done(result.Status == "success" && event.Text != "")
			t.events.Publish(event)
		}()
		return
	}

	// No AutoAsk: raise the device-only wake event, then optionally play the
	// reply. A command the recognizer already heard with the wake word goes
	// with the event rather than being lost: nothing will listen for it again.
	wake := protocol.Response{
		Event:     "wake",
		NodeID:    t.node.NodeID,
		Keyword:   t.keyword,
		Detector:  detector,
		InCall:    t.inCall,
		Timestamp: time.Now().Unix(),
	}
	if inHand {
		wake.Text = t.command
	}
	t.signs.done(inHand)
	t.events.Publish(wake)

	if replyText == "" {
		return
	}
	log.Printf("[Node:%s] TTS: Routing wake reply through brain: \"%s\"\n", t.node.NodeID, replyText)
	// In a call the reply is for the node alone.
	if err := t.speak(wakeCtx, replyText); err != nil && !errors.Is(err, focus.ErrStopped) {
		log.Printf("[Node:%s] TTS: Failed to play wake reply: %v\n", t.node.NodeID, err)
	}
}

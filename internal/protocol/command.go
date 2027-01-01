package protocol

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/ask"
	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/intercom"
	"gocalis/internal/playback"
	"gocalis/internal/plugin"
	"gocalis/internal/taskgroup"
)

// Executor runs actions requested by any transport adapter using the central brain
// and the AI engines, then publishes the results back through EventPublisher.
type Executor struct {
	Tasks          *taskgroup.Group
	Brain          *brain.Brain
	ASREngine      ai.Transcriber
	SpeakerEngine  ai.SpeakerIdentifier
	Publisher      EventPublisher
	AskEngine      *ask.Engine
	IntercomEngine *intercom.Engine
	Playbacks      *playback.Manager
	// Plugins is set by StartPlugins; nil when no plugin is configured.
	Plugins *plugin.Manager

	// AudioBaseDir constrains where transport-supplied audio_file paths may point.
	// It defaults to the process working directory. Requests referencing paths
	// outside this directory are rejected to prevent arbitrary file reads.
	AudioBaseDir string
}

// NewExecutor creates a command executor backed by the given engines and publisher.
func NewExecutor(ctx context.Context, brain *brain.Brain, asr ai.Transcriber, speaker ai.SpeakerIdentifier, publisher EventPublisher, speakerIDCfg config.SpeakerIDConfig, intercomCfg config.IntercomConfig) *Executor {
	e := &Executor{
		Tasks:         taskgroup.New(ctx, 32),
		Brain:         brain,
		ASREngine:     asr,
		SpeakerEngine: speaker,
		Publisher:     publisher,
		AskEngine:     ask.NewEngine(brain, asr, speaker, speakerIDCfg),
		AudioBaseDir:  ".",
	}
	// The intercom engine reports the life of its calls asynchronously;
	// translate its events onto the shared event bus.
	e.IntercomEngine = intercom.NewEngine(brain, intercomCfg, func(ev intercom.Event) {
		e.Publisher.Publish(Response{
			StateKey:             intercomStateKey,
			Event:                ev.Event,
			RequestID:            ev.RequestID,
			CallID:               ev.CallID,
			NodeIDs:              ev.NodeIDs,
			RemoteIDs:            ev.RemoteIDs,
			RingingIDs:           ev.RingingIDs,
			WaitRemainingSeconds: ev.WaitRemaining,
			ParticipantID:        ev.ParticipantID,
			Status:               ev.Status,
			Reason:               ev.Reason,
			Message:              ev.Message,
			DurationSeconds:      ev.DurationSeconds,
			RemainingSeconds:     ev.RemainingSeconds,
		})
	}, intercom.NewSpeexEchoCanceller)
	e.Playbacks = playback.New(brain, func(ev playback.Event) {
		r := Response{
			StateKey:   playbacksStateKey,
			Event:      ev.Name,
			RequestID:  ev.RequestID,
			PlaybackID: ev.PlaybackID,
			Role:       string(ev.Role),
			NodeIDs:    ev.NodeIDs,
			Status:     ev.Status,
			Reason:     ev.Reason,
			Message:    ev.Message,
		}
		if len(ev.NodeIDs) == 1 {
			r.NodeID = ev.NodeIDs[0]
		}
		log.Printf("[Executor] %s %s (%s on %s, request %q): %s %s %s\n", ev.Name, ev.PlaybackID, ev.Role, strings.Join(ev.NodeIDs, ", "), ev.RequestID, ev.Status, ev.Reason, ev.Message)
		if ev.Name == "play_completed" {
			r.PlayedSeconds = tenths(ev.Played)
		}
		e.Publisher.Publish(r)
	})
	return e
}

// StartPlugins builds the configured plugins and runs them until ctx ends. They
// report on this executor's event bus; addNode registers the nodes they bring
// (see plugin.Services).
func (e *Executor) StartPlugins(ctx context.Context, cfgs []config.PluginConfig, addNode func(cfg config.NodeConfig, audio audionode.AudioNode) (func(), error)) error {
	if len(cfgs) == 0 {
		return nil
	}
	manager, err := plugin.Start(ctx, cfgs, plugin.Services{
		AddNode: addNode,
		Publish: func(pluginID string, ev plugin.Event) {
			e.Publisher.Publish(Response{
				Event:   ev.Name,
				Plugin:  pluginID,
				NodeID:  ev.NodeID,
				Status:  ev.Status,
				Reason:  ev.Reason,
				Message: ev.Message,
				Data:    ev.Data,
			})
		},
	})
	if err != nil {
		return err
	}
	e.Plugins = manager
	return nil
}

// resolveAudioFile validates a transport-supplied audio file path and returns a
// cleaned absolute path confined to AudioBaseDir. It rejects empty paths and any
// path that escapes the base directory (e.g. via "..").
func (e *Executor) resolveAudioFile(audioFile string) (string, error) {
	if audioFile == "" {
		return "", fmt.Errorf("missing 'audio_file' parameter")
	}

	base := e.AudioBaseDir
	if base == "" {
		base = "."
	}
	baseAbs, err := filepath.Abs(base)
	if err != nil {
		return "", fmt.Errorf("invalid audio base directory: %w", err)
	}

	resolved := audioFile
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(baseAbs, resolved)
	}
	resolved = filepath.Clean(resolved)

	rel, err := filepath.Rel(baseAbs, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("audio_file path is outside the allowed directory")
	}

	return resolved, nil
}

// action is one command of the API.
type action struct {
	// control marks a command that only changes state at once (a setting, a
	// stop): Submit runs it before it returns, so two of them take effect in
	// the order they were sent, and also when the service is busy. The others
	// are work (speech, a call), which Submit queues.
	control bool
	run     func(e *Executor, ctx context.Context, req Request)
}

// actions is every command, by the name requests and MQTT topics use.
var actions = map[string]action{
	"tts":              {run: (*Executor).executeTTS},
	"asr":              {run: (*Executor).executeASR},
	"speaker_id":       {run: (*Executor).executeSpeakerID},
	"ask":              {run: (*Executor).executeAsk},
	"play":             {control: true, run: func(e *Executor, _ context.Context, req Request) { e.executePlay(req) }},
	"play_stop":        {control: true, run: func(e *Executor, _ context.Context, req Request) { e.executePlayStop(req) }},
	"intercom":         {run: func(e *Executor, _ context.Context, req Request) { e.executeIntercom(req) }},
	"intercom_leave":   {run: func(e *Executor, _ context.Context, req Request) { e.executeIntercomLeave(req) }},
	"intercom_extend":  {run: func(e *Executor, _ context.Context, req Request) { e.executeIntercomExtend(req) }},
	"intercom_stop":    {run: func(e *Executor, _ context.Context, req Request) { e.executeIntercomStop(req) }},
	"plugin":           {run: (*Executor).executePlugin},
	"conversation_end": {control: true, run: func(e *Executor, _ context.Context, req Request) { e.executeConversationEnd(req) }},
	"set":              {control: true, run: func(e *Executor, _ context.Context, req Request) { e.executeSet(req) }},
	"sound":            {control: true, run: func(e *Executor, _ context.Context, req Request) { e.executeSound(req) }},
	"stop":             {control: true, run: func(e *Executor, _ context.Context, req Request) { e.executeStop(req) }},
}

// Actions lists the commands of the API, sorted: what a transport that has
// one address per command (an MQTT topic) listens on.
func Actions() []string {
	names := make([]string, 0, len(actions))
	for name := range actions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Execute dispatches a request to the appropriate handler based on Action.
func (e *Executor) Execute(ctx context.Context, req Request) {
	if req.RequestID != "" {
		own := *e
		own.Publisher = named{e.Publisher, req.RequestID}
		e = &own
	}
	if err := req.Validate(); err != nil {
		e.publishError(req.NodeID, err.Error())
		return
	}
	if err := ctx.Err(); err != nil {
		e.publishError(req.NodeID, err.Error())
		return
	}
	// Validate refused an action that is not in the table.
	actions[req.Action].run(e, ctx, req)
}

func (e *Executor) executeTTS(ctx context.Context, req Request) {
	if req.Text == "" {
		e.publishError(req.NodeID, "missing 'text' parameter")
		return
	}
	if req.NodeID == "" {
		e.publishError("", "missing 'node_id' parameter")
		return
	}

	var err error
	if req.NodeID == "all" {
		log.Printf("[Executor] TTS to all nodes: \"%s\"\n", req.Text)
		err = e.Brain.SpeakAll(ctx, req.Text, req.Priority, req.callMode())
	} else if req.ConversationID != "" {
		log.Printf("[Executor] TTS to node '%s' in %s: \"%s\"\n", req.NodeID, req.ConversationID, req.Text)
		err = e.Brain.Answer(ctx, req.ConversationID, req.NodeID, req.Text, req.Priority, req.callMode())
	} else {
		log.Printf("[Executor] TTS to node '%s': \"%s\"\n", req.NodeID, req.Text)
		err = e.Brain.Speak(ctx, req.NodeID, req.Text, req.Priority, req.callMode())
	}

	e.publishSpoken("tts_completed", req.NodeID, err)
}

// playback is the "play" as the playbacks take it.
func (r Request) playback() (playback.Request, error) {
	p := playback.Request{
		RequestID: r.RequestID,
		Role:      playback.Role(r.Role),
		Max:       time.Duration(r.MaxSeconds * float64(time.Second)),
		Volume:    100,
		FadeIn:    time.Duration(r.FadeInSeconds * float64(time.Second)),
		Priority:  r.Priority,
		InCall:    r.callMode(),
	}
	if p.Role == "" {
		p.Role = playback.Announcement
	}
	if r.Volume != nil {
		p.Volume = *r.Volume
	}
	if r.Loop != nil {
		p.Loop = &playback.Loop{Pause: time.Duration(r.Loop.PauseSeconds * float64(time.Second))}
	}
	nodes := r.NodeIDs
	if r.NodeID != "" {
		nodes = append([]string{r.NodeID}, nodes...)
	}
	if len(nodes) == 0 {
		return p, fmt.Errorf("play requires node_id or node_ids, and items")
	}
	for _, id := range nodes {
		if id == "" || len(id) > 256 {
			return p, fmt.Errorf("play: node_ids must be non-empty identifiers")
		}
		if !slices.Contains(p.NodeIDs, id) {
			p.NodeIDs = append(p.NodeIDs, id)
		}
	}
	if slices.Contains(nodes, "all") {
		p.NodeIDs = nil
	}
	size := 0
	for _, i := range r.Items {
		size += len(i.AudioBase64)
		data, err := base64.StdEncoding.DecodeString(i.AudioBase64)
		if err != nil {
			return p, fmt.Errorf("play: audio_base64 is not valid base64")
		}
		p.Items = append(p.Items, playback.Item{Audio: data, Text: i.Text})
	}
	if size > 8<<20 {
		return p, fmt.Errorf("audio payload exceeds 8 MiB")
	}
	return p, nil
}

// executePlay begins a playback, which tells of itself from then on.
func (e *Executor) executePlay(req Request) {
	play, err := req.playback()
	if err == nil && e.Playbacks == nil {
		err = errors.New("no playbacks")
	}
	if err == nil {
		_, err = e.Playbacks.Start(play)
	}
	if err != nil {
		e.publishError(req.NodeID, err.Error())
	}
}

// executePlayStop ends the playbacks that the request names, and answers as a stop
// does. What was stopped completes on its own.
func (e *Executor) executePlayStop(req Request) {
	var stopped []playback.Info
	if e.Playbacks != nil {
		stopped = e.Playbacks.Stop(req.PlaybackID, req.RequestID)
	}
	var nodes []string
	for _, p := range stopped {
		nodes = append(nodes, p.NodeIDs...)
	}
	e.stopped(req, len(stopped) > 0, nodes)
}

// stopped answers a "stop" or "play_stop".
func (e *Executor) stopped(req Request, any bool, nodes []string) {
	log.Printf("[Executor] %s '%s%s%s' (layer=%q, queued=%v): %v, on [%s]\n", req.Action, req.NodeID, req.ConversationID, req.PlaybackID, req.Layer, req.Queued, any, strings.Join(nodes, ", "))
	e.Publisher.Publish(Response{Event: "stop_completed", NodeID: req.NodeID, NodeIDs: nodes, PlaybackID: req.PlaybackID, ConversationID: req.ConversationID, Status: "success", Stopped: &any})
}

// inlineASRPieceSeconds is the longest piece of an inline recording (asr with
// audio_base64) transcribed as one job. The ASR has one worker: a wake word's
// check or a spoken command waits behind a piece, not the whole recording.
const inlineASRPieceSeconds = 8

func (e *Executor) executeASR(ctx context.Context, req Request) {
	fail := func(message string) {
		log.Printf("[Executor] Error (node: %s): %s\n", req.NodeID, message)
		e.Publisher.Publish(Response{Event: "error", NodeID: req.NodeID, ContextID: req.ContextID, Status: "error", Message: message})
	}
	var text string
	if req.AudioBase64 != "" {
		data, err := base64.StdEncoding.DecodeString(req.AudioBase64)
		if err != nil {
			fail("audio_base64 is not valid base64")
			return
		}
		samples, rate, err := audio.DecodeAudio(data, ai.MaxAudioSeconds)
		if err != nil {
			fail("ASR: " + err.Error())
			return
		}
		// one job per piece: a spoken command waits for one piece at most, not the whole recording
		pieces := audio.SplitAtPauses(samples, rate, inlineASRPieceSeconds)
		log.Printf("[Executor] ASR for %.1f s of audio in %d piece(s) (node: %s)\n", float64(len(samples))/float64(rate), len(pieces), req.NodeID)
		var texts []string
		for _, piece := range pieces {
			t, err := e.ASREngine.TranscribeSamples(ctx, piece, rate, ai.JobOptions{Priority: req.Priority})
			if err != nil {
				fail("ASR transcription failed: " + err.Error())
				return
			}
			if t = strings.TrimSpace(t); t != "" {
				texts = append(texts, t)
			}
		}
		text = strings.Join(texts, " ")
	} else {
		audioFile, err := e.resolveAudioFile(req.AudioFile)
		if err != nil {
			fail(err.Error())
			return
		}
		log.Printf("[Executor] ASR for file '%s' (node: %s)\n", audioFile, req.NodeID)
		if text, err = e.ASREngine.TranscribeFile(ctx, audioFile, ai.JobOptions{Priority: req.Priority}); err != nil {
			fail("ASR transcription failed: " + err.Error())
			return
		}
	}

	e.Publisher.Publish(Response{
		Event:     "asr_completed",
		NodeID:    req.NodeID,
		ContextID: req.ContextID,
		Status:    "success",
		Text:      text,
	})
}

// executeSet changes settings of a node (or of every node that has them,
// node_id "all") and answers with a "settings_changed" event per node, which
// carries the node's settings now.
func (e *Executor) executeSet(req Request) {
	if e.Brain == nil {
		e.publishError(req.NodeID, "no nodes")
		return
	}
	change, err := req.nodeSettings()
	if err != nil {
		e.publishError(req.NodeID, err.Error())
		return
	}
	changed, err := e.Brain.Set(req.NodeID, change)
	if err != nil {
		e.publishError(req.NodeID, err.Error())
		return
	}
	for _, n := range changed {
		log.Printf("[Executor] Settings of '%s' (ready: %v): %s\n", n.NodeID, n.Ready, mustJSON(n.Settings))
		e.Publisher.Publish(NodeEvent("settings_changed", n.NodeID, n.Settings))
	}
}

// NodeEvent is an event about a node itself ("node_ready", "node_gone",
// "settings_changed"): it carries the node's settings and tells the transports
// that the node's retained state changed.
func NodeEvent(event, nodeID string, settings brain.NodeSettings) Response {
	return Response{Event: event, NodeID: nodeID, Status: "success", Settings: &settings, StateKey: NodeStateKey(nodeID)}
}

// The retained states (see Response.StateKey): the intercom calls in
// progress, the playbacks, and each node.
const (
	intercomStateKey  = "intercom"
	playbacksStateKey = "playbacks"
)

// NodeStateKey is the key of a node's retained state.
func NodeStateKey(nodeID string) string { return "node/" + nodeID }

// StateKeys lists the retained states there are now.
func (e *Executor) StateKeys() []string {
	keys := []string{intercomStateKey, playbacksStateKey}
	if e.Brain != nil {
		for _, id := range e.Brain.NodeIDs() {
			keys = append(keys, NodeStateKey(id))
		}
	}
	return keys
}

// State is the value of a retained state now: the calls in progress
// ({"calls": [...]}) for "intercom", what plays or waits to
// ({"playbacks": [...]}) for "playbacks", the node
// (brain.NodeStatus) for "node/<id>". ok is false for a key there is no state for.
func (e *Executor) State(key string) (value any, ok bool) {
	if key == intercomStateKey {
		calls := []intercom.CallInfo{}
		if e.IntercomEngine != nil {
			calls = append(calls, e.IntercomEngine.Calls()...)
		}
		return map[string]any{"calls": calls}, true
	}
	if key == playbacksStateKey {
		list := []playback.Info{}
		if e.Playbacks != nil {
			list = e.Playbacks.List()
		}
		return map[string]any{"playbacks": list}, true
	}
	if id, isNode := strings.CutPrefix(key, "node/"); isNode && e.Brain != nil {
		return e.Brain.NodeStatus(id)
	}
	return nil, false
}

// OfflineState is what a retained state is left as when gocalis goes away: no
// calls, no playbacks, and no state at all (nil) for a node.
func (e *Executor) OfflineState(key string) any {
	if key == playbacksStateKey {
		return map[string]any{"playbacks": []playback.Info{}}
	}
	if key == intercomStateKey {
		return map[string]any{"calls": []intercom.CallInfo{}}
	}
	return nil
}

// NodesOf lists the nodes a command is about: those it names, and those of the
// playback or the conversation it names. It is what a client that may only use some
// nodes is checked by.
func (e *Executor) NodesOf(req Request) []string {
	nodes := slices.Clone(req.NodeIDs)
	if req.NodeID != "" {
		nodes = append(nodes, req.NodeID)
	}
	playbackID, requestID := req.PlaybackID, req.RequestID
	if req.ConversationID != "" && e.Brain != nil {
		if nodeID, over, ok := e.Brain.SaidOver(req.ConversationID); ok {
			nodes = append(nodes, nodeID)
			if over != nil {
				playbackID = over.PlaybackID
			}
		}
	}
	if (req.Action == "play_stop" || req.Action == "stop") && e.Playbacks != nil {
		for _, p := range e.Playbacks.List() {
			if playbackID != "" && p.PlaybackID == playbackID || req.Action == "play_stop" && playbackID == "" && p.RequestID == requestID {
				nodes = append(nodes, p.NodeIDs...)
			}
		}
	}
	return nodes
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

const defaultSoundSeconds, maxSoundSeconds = 600, 4 * 3600

// executeSound switches a node's sound meter on (for Seconds) or off, and says
// so in a "sound_state" event.
func (e *Executor) executeSound(req Request) {
	if e.Brain == nil {
		e.publishError(req.NodeID, "no nodes")
		return
	}
	h := e.Brain.GetNodeHandle(req.NodeID)
	if h == nil {
		e.publishError(req.NodeID, fmt.Sprintf("unknown node %q", req.NodeID))
		return
	}
	if !h.Config.Sound.Enabled {
		e.publishError(req.NodeID, "the node has no sound meter (sound.enabled is false)")
		return
	}
	on := *req.Enabled
	seconds := 0.0
	if on {
		seconds = req.Seconds
		if seconds == 0 {
			seconds = defaultSoundSeconds
		}
		h.SetSound(time.Now().Add(time.Duration(seconds * float64(time.Second))).UnixMilli())
	} else {
		h.SetSound(0)
	}
	log.Printf("[Executor] Sound meter on %s: %v (%v s)\n", req.NodeID, on, seconds)
	e.Publisher.Publish(Response{Event: "sound_state", NodeID: req.NodeID, Status: "success", Enabled: &on, Seconds: seconds})
}

// executeStop cuts short what a node, or with "all" every node, sounds, or what the
// wake word of a conversation was said over, and answers with a "stop_completed"
// event that tells whether there was anything to stop. What was stopped completes
// on its own.
func (e *Executor) executeStop(req Request) {
	if e.Brain == nil {
		e.publishError(req.NodeID, "no nodes")
		return
	}
	if req.ConversationID != "" {
		nodeID, over, ok := e.Brain.SaidOver(req.ConversationID)
		if !ok {
			e.publishError(req.NodeID, fmt.Sprintf("unknown conversation %q", req.ConversationID))
			return
		}
		// What is said the wake word has cut already; an alert and media go on
		// under the conversation, if they have not ended meanwhile.
		any := over != nil
		if any && over.PlaybackID != "" && e.Playbacks != nil {
			ended := e.Playbacks.Stop(over.PlaybackID, "")
			any = len(ended) > 0 || over.Layer == "announcement"
		} else if any && (over.Layer == "media" || over.Layer == "alert") {
			nodes, _ := e.Brain.Stop(nodeID, over.Layer, false)
			any = len(nodes) > 0
		}
		var nodes []string
		if any {
			nodes = []string{nodeID}
		}
		e.stopped(req, any, nodes)
		return
	}
	nodes, err := e.Brain.Stop(req.NodeID, req.Layer, req.Queued)
	if err != nil {
		e.publishError(req.NodeID, err.Error())
		return
	}
	e.stopped(req, len(nodes) > 0, nodes)
}

// executeConversationEnd ends a conversation for which no answer is coming. There
// may be none left to end, which is no error.
func (e *Executor) executeConversationEnd(req Request) {
	if e.Brain != nil {
		log.Printf("[Executor] Conversation %s ends: %v\n", req.ConversationID, e.Brain.EndConversation(req.ConversationID))
	}
}

func (e *Executor) executeSpeakerID(ctx context.Context, req Request) {
	audioFile, err := e.resolveAudioFile(req.AudioFile)
	if err != nil {
		e.publishError(req.NodeID, err.Error())
		return
	}

	log.Printf("[Executor] SpeakerID for file '%s' (node: %s)\n", audioFile, req.NodeID)
	speaker, err := e.SpeakerEngine.IdentifyFile(audioFile)
	if err != nil {
		e.publishError(req.NodeID, "Speaker ID failed: "+err.Error())
		return
	}

	e.Publisher.Publish(Response{
		Event:   "speaker_id_completed",
		NodeID:  req.NodeID,
		Status:  "success",
		Speaker: speaker,
	})
}

func (e *Executor) executeAsk(ctx context.Context, req Request) {
	if req.NodeID == "" {
		e.publishError("", "missing 'node_id' parameter")
		return
	}

	cfg := e.AskConfig(req)
	log.Printf("[Executor] Ask on node '%s' (barge_in=%v, capture_delay=%.2fs)\n", req.NodeID, req.BargeIn, cfg.CaptureDelaySeconds)

	result := e.AskEngine.Run(ctx, cfg)

	resp := Response{
		Event:   "ask_completed",
		NodeID:  req.NodeID,
		Status:  result.Status,
		Speaker: result.Speaker,
		Message: result.ErrorMessage,
		InCall:  result.InCall,

		ConversationID: result.ConversationID,
	}

	switch req.OutputFormat {
	case "audio":
		if len(result.Audio) > 0 {
			resp.AudioWavBase64 = base64.StdEncoding.EncodeToString(audio.EncodeWAVFloat32(result.Audio, result.SampleRate))
		}
	case "text":
		resp.Text = result.Transcription
	default:
		resp.Text = result.Transcription
		if len(result.Audio) > 0 {
			resp.AudioWavBase64 = base64.StdEncoding.EncodeToString(audio.EncodeWAVFloat32(result.Audio, result.SampleRate))
		}
	}

	e.Publisher.Publish(resp)
}

// executeIntercom puts the nodes in 'node_ids' (two or more) in a call
// together: it starts one, or brings the nodes that are not in a call into the
// one the others are in. 'node_ids' may name a remote (an app) that is in a
// call, to bring the nodes into its call. 'wait' has a new call wait for an
// answer (then a single node will do), 'wait_seconds' bounds how long a call
// that waits does, and 'wait_tone' plays a ring-back tone to its nodes
// meanwhile. The call runs in the background and the engine announces what
// happens to it ("intercom_started", "intercom_joined", ...).
func (e *Executor) executeIntercom(req Request) {
	opts := intercom.CallOptions{
		Duration:    time.Duration(req.DurationSeconds * float64(time.Second)),
		Wait:        req.Wait,
		WaitTimeout: time.Duration(req.WaitSeconds * float64(time.Second)),
		WaitTone:    req.WaitTone,
		Attended:    req.Attended,
		RequestID:   req.RequestID,
	}
	log.Printf("[Executor] Intercom among [%s] (duration=%v, wait=%v, wait timeout=%v, wait tone=%v)\n", strings.Join(req.NodeIDs, ", "), opts.Duration, opts.Wait, opts.WaitTimeout, opts.WaitTone)
	if err := e.IntercomEngine.Connect(req.NodeIDs, opts); err != nil {
		e.publishError(req.NodeIDs[0], err.Error())
	}
}

// executeIntercomLeave takes node_id out of the call it is in; the call goes on
// for the others unless fewer than two remain.
func (e *Executor) executeIntercomLeave(req Request) {
	log.Printf("[Executor] Intercom leave requested for '%s'\n", req.NodeID)
	if !e.IntercomEngine.Leave(req.NodeID) {
		e.publishError(req.NodeID, "no active intercom call for node")
	}
}

// executeIntercomStop ends the whole intercom call that node_id is in.
func (e *Executor) executeIntercomStop(req Request) {
	log.Printf("[Executor] Intercom stop requested for '%s'\n", req.NodeID)
	if !e.IntercomEngine.Stop(req.NodeID) {
		e.publishError(req.NodeID, "no active intercom call for node")
	}
}

// executeIntercomExtend has the call node_id is in last at least
// 'duration_seconds' more. "intercom_extended" answers it, with the time left.
func (e *Executor) executeIntercomExtend(req Request) {
	d := time.Duration(req.DurationSeconds * float64(time.Second))
	log.Printf("[Executor] Intercom extend requested for '%s' (%v)\n", req.NodeID, d)
	if !e.IntercomEngine.ExtendAndTell(req.NodeID, d) {
		e.publishError(req.NodeID, "no active intercom call for node")
	}
}

// executePlugin hands the command to the plugin. The plugin reports what comes
// of it with its own events; a command it refuses is answered with an "error"
// event that carries the plugin's id.
func (e *Executor) executePlugin(ctx context.Context, req Request) {
	log.Printf("[Executor] Plugin '%s' command '%s' (node: %s)\n", req.Plugin, req.Command, req.NodeID)
	err := fmt.Errorf("no plugin '%s'", req.Plugin)
	if e.Plugins != nil {
		err = e.Plugins.Command(ctx, req.Plugin, plugin.Command{Name: req.Command, NodeID: req.NodeID, Args: req.Args})
	}
	if err != nil {
		log.Printf("[Executor] Plugin '%s' refused '%s': %v\n", req.Plugin, req.Command, err)
		e.Publisher.Publish(Response{
			Event:   "error",
			Plugin:  req.Plugin,
			NodeID:  req.NodeID,
			Status:  "error",
			Message: err.Error(),
		})
	}
}

func (e *Executor) publishError(nodeID string, message string) {
	log.Printf("[Executor] Error (node: %s): %s\n", nodeID, message)
	e.Publisher.Publish(Response{
		Event:   "error",
		NodeID:  nodeID,
		Status:  "error",
		Message: message,
	})
}

// tenths is d in seconds, to one decimal.
func tenths(d time.Duration) *float64 {
	seconds := math.Round(d.Seconds()*10) / 10
	return &seconds
}

// publishSpoken reports how a tts came out: event when it was said, or stopped, and
// otherwise the error.
func (e *Executor) publishSpoken(event, nodeID string, err error) {
	resp := Response{Event: event, NodeID: nodeID, Status: "success"}
	var stopped *brain.StoppedError
	switch {
	case errors.As(err, &stopped):
		log.Printf("[Executor] %s (node: %s): %v\n", event, nodeID, err)
		resp.Status, resp.PlayedSeconds = "stopped", tenths(stopped.Played)
	case err != nil:
		e.publishFailure(nodeID, err)
		return
	}
	e.Publisher.Publish(resp)
}

// publishFailure reports why a tts did not happen. On a node somebody
// has to answer the error also says, in reason, that nobody did ("unanswered")
// or that they left before it was through ("hung_up").
func (e *Executor) publishFailure(nodeID string, err error) {
	log.Printf("[Executor] Error (node: %s): %v\n", nodeID, err)
	resp := Response{Event: "error", NodeID: nodeID, Status: "error", Message: err.Error()}
	switch {
	case errors.Is(err, audionode.ErrUnanswered):
		resp.Reason = "unanswered"
	case errors.Is(err, audionode.ErrHungUp):
		resp.Reason = "hung_up"
	}
	e.Publisher.Publish(resp)
}

// Submit admits detached commands into the application's bounded task lifetime.
func (e *Executor) Submit(req Request) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if actions[req.Action].control {
		// Done here, in the order the commands came: an "off" followed by an
		// "on" must not end off because their goroutines swapped places. And
		// whatever the service is busy with: it may be what a stop is for.
		ctx, finish, err := e.Tasks.StartBrief(context.Background())
		if err != nil {
			return err
		}
		defer finish()
		e.Execute(ctx, req)
		return nil
	}
	return e.Tasks.Go(func(parent context.Context) {
		ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
		defer cancel()
		e.Execute(ctx, req)
	})
}

// AskConfig converts the request into an ask configuration. An omitted
// capture_delay_seconds yields 0 here; use Executor.AskConfig to apply the
// node's configured default.
func (r Request) AskConfig() ask.Config {
	var captureDelay float64
	if r.CaptureDelaySeconds != nil {
		captureDelay = *r.CaptureDelaySeconds
	}
	return ask.Config{ContextID: r.ContextID, ConversationID: r.ConversationID, NodeID: r.NodeID, TTSText: r.Text, BargeIn: r.BargeIn, RequireSpeakerID: r.RequireSpeakerID, VADTimeoutSeconds: r.VADTimeoutSeconds, PostSpeechSilenceSeconds: r.PostSpeechSilenceSeconds, CaptureDelaySeconds: captureDelay, Priority: r.Priority, InCall: r.CallMode == "node"}
}

// callMode converts the request's call_mode for the brain.
func (r Request) callMode() brain.CallMode {
	switch r.CallMode {
	case "node":
		return brain.CallNode
	case "all":
		return brain.CallAll
	}
	return brain.CallReject
}

// AskConfig resolves an ask request for execution. When the request omits
// capture_delay_seconds, the node's auto_ask_capture_delay_seconds applies, so
// API asks get the same post-prompt guard as wake-triggered asks (it keeps a
// half-duplex device from re-capturing its own prompt/chime tail). An explicit
// value, including 0, always wins.
func (e *Executor) AskConfig(req Request) ask.Config {
	cfg := req.AskConfig()
	if req.CaptureDelaySeconds == nil && e.Brain != nil {
		if h := e.Brain.GetNodeHandle(req.NodeID); h != nil {
			cfg.CaptureDelaySeconds = h.Config.GetAutoAskCaptureDelaySeconds(1.5)
		}
	}
	return cfg
}

// nodeSettings reads the settings of a "set" request. A key that is not a
// setting is an error, so a misspelled one is not silently ignored.
func (r Request) nodeSettings() (brain.NodeSettings, error) {
	var settings brain.NodeSettings
	if len(bytes.TrimSpace(r.Settings)) == 0 {
		return settings, fmt.Errorf("set requires node_id and settings")
	}
	dec := json.NewDecoder(bytes.NewReader(r.Settings))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&settings); err != nil {
		return settings, fmt.Errorf("invalid settings: %w", err)
	}
	if settings.Empty() {
		return settings, fmt.Errorf("settings has nothing to change")
	}
	return settings, nil
}

func (r Request) Validate() error {
	if len(r.Text) > ai.MaxTextBytes {
		return fmt.Errorf("text exceeds %d bytes", ai.MaxTextBytes)
	}
	if len(r.ContextID) > 256 || len(r.ConversationID) > 256 || len(r.RequestID) > 256 || len(r.PlaybackID) > 256 || len(r.NodeID) > 256 || len(r.AudioFile) > 4096 {
		return fmt.Errorf("request identifier or path is too long")
	}
	if r.OutputFormat != "" && r.OutputFormat != "text" && r.OutputFormat != "audio" && r.OutputFormat != "both" {
		return fmt.Errorf("output_format must be text, audio or both")
	}
	switch r.CallMode {
	case "", "node":
	case "all":
		if r.Action == "ask" {
			return fmt.Errorf("an ask in a call is for its node: call_mode must be node")
		}
	default:
		return fmt.Errorf("call_mode must be node or all")
	}
	switch r.Action {
	case "tts":
		if r.NodeID == "" || strings.TrimSpace(r.Text) == "" {
			return fmt.Errorf("tts requires node_id and text")
		}
	case "play":
		play, err := r.playback()
		if err != nil {
			return err
		}
		return play.Validate()
	case "play_stop":
		if r.PlaybackID == "" && r.RequestID == "" {
			return fmt.Errorf("play_stop requires playback_id or request_id")
		}
	case "asr":
		if (r.AudioFile == "") == (r.AudioBase64 == "") {
			return fmt.Errorf("asr requires audio_file or audio_base64")
		}
		if len(r.AudioBase64) > 8<<20 {
			return fmt.Errorf("audio payload exceeds 8 MiB")
		}
	case "speaker_id":
		if r.AudioFile == "" {
			return fmt.Errorf("audio_file is required")
		}
	case "ask":
		return r.AskConfig().Validate()
	case "intercom":
		if len(r.NodeIDs) < 2 && !(r.Wait && len(r.NodeIDs) == 1) {
			return fmt.Errorf("intercom requires at least two node_ids, or one with wait")
		}
		if len(r.NodeIDs) > intercom.MaxParticipants {
			return fmt.Errorf("intercom supports at most %d participants", intercom.MaxParticipants)
		}
		for _, id := range r.NodeIDs {
			if id == "" || len(id) > 256 {
				return fmt.Errorf("intercom node_ids must be non-empty identifiers")
			}
		}
		if r.DurationSeconds < 0 {
			return fmt.Errorf("duration_seconds must not be negative")
		}
		if r.WaitSeconds < 0 {
			return fmt.Errorf("wait_seconds must not be negative")
		}
	case "intercom_leave", "intercom_stop", "intercom_extend":
		if r.NodeID == "" {
			return fmt.Errorf("%s requires node_id", r.Action)
		}
		if r.DurationSeconds < 0 {
			return fmt.Errorf("duration_seconds must not be negative")
		}
	case "set":
		if r.NodeID == "" {
			return fmt.Errorf("set requires node_id and settings")
		}
		if _, err := r.nodeSettings(); err != nil {
			return err
		}
	case "conversation_end":
		if r.ConversationID == "" {
			return fmt.Errorf("conversation_end requires conversation_id")
		}
	case "stop":
		if r.NodeID == "" && r.ConversationID == "" {
			return fmt.Errorf("stop requires node_id or conversation_id")
		}
		if !brain.IsLayer(r.Layer) {
			return fmt.Errorf("stop: no layer %q", r.Layer)
		}
	case "sound":
		if r.NodeID == "" || r.Enabled == nil {
			return fmt.Errorf("sound requires node_id and enabled")
		}
		if r.Seconds < 0 || r.Seconds > maxSoundSeconds {
			return fmt.Errorf("sound: seconds goes from 0 (the default, %v) to %v", defaultSoundSeconds, maxSoundSeconds)
		}
	case "plugin":
		if r.Plugin == "" || r.Command == "" {
			return fmt.Errorf("plugin requires plugin and command")
		}
		if len(r.Plugin) > 64 || len(r.Command) > 64 {
			return fmt.Errorf("plugin or command name is too long")
		}
		if len(r.Args) > 64<<10 {
			return fmt.Errorf("args exceed 64 KiB")
		}
		if args := bytes.TrimSpace(r.Args); len(args) > 0 && args[0] != '{' {
			return fmt.Errorf("args must be a JSON object")
		}
	default:
		return fmt.Errorf("unknown action: %s", r.Action)
	}
	return nil
}

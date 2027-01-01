// Package protocol defines the shared request/response types and event publishing
// abstraction used by all transport adapters (WebSocket, MQTT, etc.).
package protocol

import (
	"encoding/json"
	"sync"

	"gocalis/internal/brain"
	"gocalis/internal/sound"
)

// Request defines the structure of incoming commands from any transport.
type Request struct {
	Action string `json:"action"` // one of Actions()
	// RequestID is the client's own name for the request. Every event that comes of
	// it repeats it: also those of a call that an "intercom" began, and not those of
	// a plugin. In "play_stop" it names the playback to stop, by the "play" that
	// began it.
	RequestID string `json:"request_id,omitempty"`
	NodeID    string `json:"node_id"`
	Text      string `json:"text,omitempty"`       // For TTS
	AudioFile string `json:"audio_file,omitempty"` // For ASR and Speaker ID
	Priority  int    `json:"priority,omitempty"`   // For TTS/ASR priority sorting

	// AudioBase64 carries the audio to transcribe (action == "asr") in place of
	// audio_file: a base64 WAV (PCM16) or Ogg Opus file, such as a Telegram
	// voice note. NodeID need not be a node: it only names the request in the
	// answer, which also repeats ContextID.
	AudioBase64 string `json:"audio_base64,omitempty"`

	// Settings changes settings of NodeID while gocalis runs (action ==
	// "set"; NodeID "all": every node that has them): a JSON object with the
	// keys of brain.NodeSettings, e.g. {"wake": false}. A key it does not
	// know is an error. What is set is kept by node id: it can be sent before
	// the node is up, and with state_file it is kept across restarts.
	Settings json.RawMessage `json:"settings,omitempty"`

	// Enabled switches NodeID's sound meter on or off (action == "sound"), and
	// Seconds says for how long it stays on (default 600, at most 4 h). Sent
	// again, it starts over.
	Enabled *bool   `json:"enabled,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`

	// Play has the Items heard one after the other (action == "play") on NodeID,
	// on NodeIDs, or with "all" on every node that is always there, at Priority
	// among what waits for a node.
	//
	// Role is "announcement" (the default), which is said in its turn, or "alert",
	// what somebody has to react to: it sounds at once, under what is said, and is
	// silent while somebody speaks to the node. An alert can be repeated with Loop.
	// MaxSeconds ends the playback so long after its first sound (0: when it is
	// over, and a loop after 600). Volume is in percent of full (the default), to
	// which it rises over FadeInSeconds.
	//
	// It is answered with "play_waiting", "play_started" and "play_completed"
	// events. "play_stop" ends the playback that PlaybackID, or RequestID, names.
	Items         []PlayItem `json:"items,omitempty"`
	Role          string     `json:"role,omitempty"`
	Loop          *PlayLoop  `json:"loop,omitempty"`
	MaxSeconds    float64    `json:"max_seconds,omitempty"`
	Volume        *int       `json:"volume,omitempty"`
	FadeInSeconds float64    `json:"fade_in_seconds,omitempty"`
	PlaybackID    string     `json:"playback_id,omitempty"`

	// CallMode says what "tts", "play" and "ask" do when the node is in an
	// intercom call, where the call owns the node. Omitted, the request fails
	// with "node is in an intercom call". "node" runs it inside the call for
	// that node alone: a tts/play is heard by the node on top of the call, an
	// ask sets the node aside from the call while it prompts and listens.
	// "all" (tts/play only) plays it for everyone in the call. It has no effect
	// on a node that is not in a call.
	CallMode string `json:"call_mode,omitempty"`

	// ConversationID has a tts or an ask be part of a conversation: the answer to
	// what a "wake" or an "ask_completed" with that id brought. It then plays at
	// once; a tts without it waits until no conversation is on. "conversation_end"
	// ends the conversation: no answer is coming.
	ConversationID string `json:"conversation_id,omitempty"`

	// Ask-specific fields (used when action == "ask").
	ContextID         string  `json:"context_id,omitempty"`
	BargeIn           bool    `json:"barge_in,omitempty"`
	RequireSpeakerID  bool    `json:"require_speaker_id,omitempty"`
	OutputFormat      string  `json:"output_format,omitempty"`
	VADTimeoutSeconds float64 `json:"vad_timeout_seconds,omitempty"`
	// CaptureDelaySeconds is a pointer so an explicit 0 (no delay) can be told
	// apart from "omitted" (use the node's auto_ask_capture_delay_seconds).
	CaptureDelaySeconds      *float64 `json:"capture_delay_seconds,omitempty"`
	PostSpeechSilenceSeconds float64  `json:"post_speech_silence_seconds,omitempty"`

	// Intercom fields. action == "intercom" puts NodeIDs (two or more) in a call
	// together: a new call when none of them is in one, otherwise the others
	// join the call some already are in. DurationSeconds is how long the call
	// lasts from now at least (0 = the configured default), counted from when
	// it starts.
	//
	// A new call waits for an answer when Wait asks for it (then NodeIDs may be
	// a single node: a doorbell waiting for somebody at home), or when one of
	// its nodes is one somebody has to answer and nobody is on (that node is
	// rung). It starts once a rung node answers or any other participant joins
	// it. WaitSeconds is how long it waits before it ends unanswered (0 = with
	// Wait, the configured default_wait_seconds; without it, as long as a node
	// is rung); a call that waits with a deadline goes on waiting when a rung
	// node is not answered. WaitTone has a call that waits play a ring-back
	// tone (425 Hz, 1.5 s on, 3 s off) to its nodes that are not rung; other
	// turns on those nodes (tts, play, ask) go ahead of it. Wait, WaitSeconds
	// and WaitTone do nothing on a call that does not wait, or for nodes that
	// join a call already there.
	//
	// "intercom_leave" takes NodeID out of its call; "intercom_stop" ends the
	// whole call NodeID is in; "intercom_extend" has it last at least
	// DurationSeconds more (0 = the configured default).
	NodeIDs         []string `json:"node_ids,omitempty"`
	DurationSeconds float64  `json:"duration_seconds,omitempty"`
	Wait            bool     `json:"wait,omitempty"`
	WaitSeconds     float64  `json:"wait_seconds,omitempty"`
	WaitTone        bool     `json:"wait_tone,omitempty"`
	// Attended names the nodes of NodeIDs somebody is at although nobody is as
	// a rule (intercom.unattended): where the call was asked for by voice.
	Attended []string `json:"attended,omitempty"`

	// "stop" ends what NodeID, or with "all" every node, sounds: the topmost of
	// "conversation", "alert", "announcement" and "media", or the Layer of these
	// that is named, or "all" of them. Queued has it also drop what waits for the
	// node. With ConversationID it ends instead what the wake word of that
	// conversation was said over ("over" in "wake"), which is what a person means
	// by it. A call is never ended by it.
	Layer  string `json:"layer,omitempty"`
	Queued bool   `json:"queued,omitempty"`

	// Plugin fields. action == "plugin" sends Command to the plugin whose id
	// (from the configuration) is Plugin. NodeID is the node the command is
	// about, when it is about one; Args is a JSON object with the command's
	// own parameters. The commands and their args belong to each plugin type.
	Plugin  string          `json:"plugin,omitempty"`
	Command string          `json:"command,omitempty"`
	Args    json.RawMessage `json:"args,omitempty"`
}

// PlayItem is one part of what a "play" has heard: a recording or a text.
type PlayItem struct {
	AudioBase64 string `json:"audio_base64,omitempty"` // a WAV (PCM16) or Ogg Opus file
	Text        string `json:"text,omitempty"`
}

// PlayLoop has the items of a "play" heard again and again.
type PlayLoop struct {
	PauseSeconds float64 `json:"pause_seconds,omitempty"` // silence in between
}

// Response defines the structure of outgoing events and command responses.
type Response struct {
	Event     string `json:"event"` // "tts_completed", "asr_completed", "speaker_id_completed", "wake", "speaker_identified", "node_ready", "node_gone", "node_state", "settings_changed", "sound", "sound_state", "stop_completed", "error"
	NodeID    string `json:"node_id"`
	ContextID string `json:"context_id,omitempty"` // the request's context_id (asr)
	RequestID string `json:"request_id,omitempty"` // the request's

	// PlaybackID and Role are of a playback, on the "play_…" events. NodeIDs is
	// where it is heard, or ["all"]. "play_completed" tells in Status how it ended:
	// "success", "stopped", "expired" (max_seconds), "unavailable", "refused" or
	// "error"; in Reason why: "not_ready" (no such node, or not up), "unanswered",
	// "hung_up" or "call" (the node is in an intercom call, or was taken by one);
	// and in PlayedSeconds about how much was heard.
	PlaybackID string `json:"playback_id,omitempty"`
	Role       string `json:"role,omitempty"`

	// Settings is the node's settings now, on "node_ready" (the node is up
	// and takes commands), "settings_changed" (the answer to "set") and
	// "node_state".
	Settings *brain.NodeSettings `json:"settings,omitempty"`

	// NodeActivity is what the node is doing now, on "node_state": raised at every
	// change of it.
	*brain.NodeActivity

	// ConversationID names the conversation that a "wake" began, or that a tts or
	// ask was part of. A tts or ask that is the answer carries it back.
	ConversationID string `json:"conversation_id,omitempty"`

	// Over is, on a "wake", what the node was sounding when the wake word was said.
	Over *brain.Over `json:"over,omitempty"`

	// StateKey names the retained state this event changed, for a transport
	// that keeps such states for clients that come and go (MQTT's
	// <prefix>/state/<key>): it reads the state's value from Executor.State.
	// Whoever raises the event sets it; transports do not go by event names.
	StateKey string `json:"-"`

	Status         string `json:"status,omitempty"`           // "success", "error"; "stopped" for a tts or ask the "stop" command cut short
	Text           string `json:"text,omitempty"`             // For ASR result
	AudioWavBase64 string `json:"audio_wav_base64,omitempty"` // base64 PCM16 WAV recording
	Speaker        string `json:"speaker,omitempty"`          // For Speaker ID result
	Keyword        string `json:"keyword,omitempty"`          // For Wake Word event
	Message        string `json:"message,omitempty"`          // For error messages
	AudioFile      string `json:"audio_file,omitempty"`       // For TTS output

	// Detector tells what heard the wake word of a "wake" or "wake_rejected"
	// event: "spotter" (the keyword spotter) or "recognizer" (the speech
	// recognizer, kws.asr_fallback).
	Detector string `json:"detector,omitempty"`

	// Combined wake event fields. When a wake word triggers AutoAsk, a single
	// "wake" event carries the device (NodeID/Keyword) plus the captured ASR
	// result (Text/Speaker/Status) and, optionally, the recorded audio.
	AutoAsk    bool   `json:"auto_ask,omitempty"`    // true when the wake event includes an ASR turn
	Recording  string `json:"recording,omitempty"`   // base64-encoded WAV (PCM16) of the captured speech
	SampleRate int    `json:"sample_rate,omitempty"` // sample rate of the recording
	Timestamp  int64  `json:"timestamp,omitempty"`   // unix seconds when the event was raised

	// Stopped answers the "stop" command ("stop_completed"): whether there was
	// anything to stop, NodeIDs being where. PlayedSeconds is, on a "stopped"
	// tts, about how much of it was heard.
	Stopped       *bool    `json:"stopped,omitempty"`
	PlayedSeconds *float64 `json:"played_seconds,omitempty"`

	// InCall marks a "wake" or "ask_completed" event that happened while the
	// node was in an intercom call: the wake word was said in the call, or the
	// ask ran inside it.
	InCall bool `json:"in_call,omitempty"`

	// Intercom event fields (event == "intercom_ringing" / "intercom_started" /
	// "intercom_joined" / "intercom_left" / "intercom_ended"). NodeIDs and
	// RemoteIDs (intercom pages) list who is in the call after the event,
	// NodeIDs including the nodes still being rung, which RingingIDs lists;
	// ParticipantID is who joined or left. "intercom_ringing" tells that a node
	// somebody has to answer is being rung: for a new call, which waits for an
	// answer, or, with ParticipantID, to join a running one. A call that waits
	// starts ("intercom_started") once that node answers or anybody else joins
	// it; ParticipantID then says who started it, and a node still being rung
	// goes on ringing to join it ("intercom_joined" when answered,
	// "intercom_left" with reason "unanswered" when not). Reason is why the
	// call ended ("timeout", "stopped", "left", "unanswered", "shutdown",
	// "error") and DurationSeconds how long it lasted; on "intercom_left" it is
	// "unanswered" or "hung_up" for a node somebody had to answer. The other
	// events carry RemainingSeconds, the time left to its deadline (while the
	// call waits, its whole length, which counts from the answer), and, while
	// a call waits with a deadline, WaitRemainingSeconds, the time left until
	// it gives up. Every call that waits is announced with "intercom_ringing"
	// when it is created, RingingIDs empty when it rings nobody.
	//
	// Reason is also set on the "error" that answers a tts for a node
	// somebody has to answer: "unanswered" when nobody did, "hung_up" when they
	// left before it was through. An ask reports the same two as its Status.
	//
	// CallID identifies the call ("call-1", ...) on every intercom event, and
	// "intercom_extended" tells that the call's deadline was pushed back.
	CallID               string   `json:"call_id,omitempty"`
	NodeIDs              []string `json:"node_ids,omitempty"`
	RemoteIDs            []string `json:"remote_ids,omitempty"`
	RingingIDs           []string `json:"ringing_ids,omitempty"`
	WaitRemainingSeconds float64  `json:"wait_remaining_seconds,omitempty"`
	ParticipantID        string   `json:"participant_id,omitempty"`
	Reason               string   `json:"reason,omitempty"`
	DurationSeconds      float64  `json:"duration_seconds,omitempty"`
	RemainingSeconds     float64  `json:"remaining_seconds,omitempty"`

	// Plugin is the id of the plugin an event comes from: one of its own
	// events, whose name and Data belong to the plugin type, or the "error"
	// that answers a command it refused.
	Plugin string         `json:"plugin,omitempty"`
	Data   map[string]any `json:"data,omitempty"`

	// Sound is a reading of the node's sound meter (event == "sound"). The
	// "sound_state" event answers the "sound" command, and says when the
	// meter's time ran out: Enabled, and Seconds it stays on.
	Sound   *sound.Reading `json:"sound,omitempty"`
	Enabled *bool          `json:"enabled,omitempty"`
	Seconds float64        `json:"seconds,omitempty"`
}

// EventPublisher is the common interface for broadcasting events to transports.
type EventPublisher interface {
	Publish(event Response)
}

// MultiPublisher fans out events to every registered publisher.
type MultiPublisher struct {
	mu         sync.RWMutex
	publishers []EventPublisher
}

// NewMultiPublisher creates an empty multi-publisher.
func NewMultiPublisher() *MultiPublisher {
	return &MultiPublisher{}
}

// Add registers a new event publisher.
func (m *MultiPublisher) Add(p EventPublisher) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publishers = append(m.publishers, p)
}

// Publish sends the event to all registered publishers.
func (m *MultiPublisher) Publish(event Response) {
	m.mu.RLock()
	publishers := append([]EventPublisher(nil), m.publishers...)
	m.mu.RUnlock()
	for _, p := range publishers {
		p.Publish(event)
	}
}

// named is a publisher of the events that come of one request.
type named struct {
	EventPublisher
	requestID string
}

func (n named) Publish(event Response) {
	if event.RequestID == "" {
		event.RequestID = n.requestID
	}
	n.EventPublisher.Publish(event)
}

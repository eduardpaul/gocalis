package config

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"gocalis/internal/wakematch"
)

// Config holds the main application configuration.
type Config struct {
	GlobalNumThreads int `yaml:"global_num_threads"`
	// LogLevel is "info" (the default) or "debug", which adds what is only of
	// use when looking for a fault: per-stream audio levels, the transcripts
	// the wake word's checks read, what the recognizer made of each utterance.
	LogLevel string `yaml:"log_level"`
	// StateFile keeps what the "set" command changed (a node's wake word
	// switched off, ...) across restarts. Empty: nothing is kept, and gocalis
	// starts every node from this configuration.
	StateFile string         `yaml:"state_file"`
	Models    ModelsConfig   `yaml:"models"`
	MQTT      MQTTConfig     `yaml:"mqtt"`
	Security  SecurityConfig `yaml:"security"`
	Intercom  IntercomConfig `yaml:"intercom"`
	Plugins   []PluginConfig `yaml:"plugins"`
	Nodes     []NodeConfig   `yaml:"nodes"`
}

// PluginConfig switches one plugin on. ID is how API requests address it; Type
// selects the plugin code compiled into this build; Settings belong to that
// type, which reads them with DecodeSettings. Node is what the node the plugin
// adds is set up with, the same block a configured node has (kws,
// diagnostics): whatever the transport, a node is run the same way.
type PluginConfig struct {
	ID       string       `yaml:"id"`
	Type     string       `yaml:"type"`
	Settings yaml.Node    `yaml:"settings"`
	Node     NodeSettings `yaml:"node"`
}

// NodeConfig is the configuration of the node the plugin adds: the plugin's
// id and type, and its node block.
func (p PluginConfig) NodeConfig() NodeConfig {
	return NodeConfig{NodeID: p.ID, Type: p.Type, NodeSettings: p.Node}
}

// DecodeSettings reads the plugin's settings into its own struct. Like the
// rest of the configuration, a key the struct does not have is an error.
// Without settings the struct is left as it is.
func (p PluginConfig) DecodeSettings(into any) error {
	if p.Settings.Kind == 0 {
		return nil
	}
	raw, err := yaml.Marshal(&p.Settings)
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	return nil
}

// IntercomConfig holds settings for intercom calls: conferences that nodes and
// intercom web pages (/intercom) join and leave.
type IntercomConfig struct {
	// DefaultTimeoutSeconds is how long a call lasts after the last join when
	// the request does not say. A call always ends by its deadline unless it
	// ends earlier. Defaults to 60s when unset (<=0).
	DefaultTimeoutSeconds float64 `yaml:"default_timeout_seconds"`

	// DefaultWaitSeconds is how long a call asked to wait for an answer
	// ("wait") waits when the request does not say ("wait_seconds"): nobody
	// answering or joining it by then ends it unanswered. Defaults to 60s when
	// unset (<=0).
	DefaultWaitSeconds float64 `yaml:"default_wait_seconds"`

	// EchoCancellation controls the software acoustic echo canceller applied to
	// each node's mic before it is mixed into the call, so a device without
	// hardware echo cancellation does not feed its own speaker output (the
	// others' voices) back into the call.
	EchoCancellation IntercomAECConfig `yaml:"echo_cancellation"`

	// Unattended lists the nodes nobody is at unless somebody happens to pass
	// by: a camera, a doorbell. In a call that somebody else is or has been in
	// (any other node, an app, a page) they do not hear each other, only the
	// others do, since devices in earshot of each other, without echo
	// cancellation between them, howl; and the call ends when the last of the
	// others leaves, instead of going on among devices. A call that only such
	// nodes have been in is like any other.
	Unattended []string `yaml:"unattended"`

	// Viewers maps a node id to the go2rtc page the intercom web page embeds to
	// show and play that node's camera and microphone, e.g.
	// "https://go2rtc.example/stream.html?src=doorbell_tv&mode=webrtc". The page
	// is a plain go2rtc viewer (go2rtc fans the stream out); gocalis does not
	// relay that node's audio or video to the page, only the rest of the call.
	// It must be reachable from the browser (over HTTPS when the intercom page
	// is). Optional: a node without a viewer is heard through gocalis.
	Viewers map[string]string `yaml:"viewers"`

	// ResumeSeconds is how long an app or page whose connection dropped
	// without hanging up (a phone moving from Wi-Fi to mobile data) keeps its
	// place in the call, so it can come back to it. Nil: 15 seconds; 0: it
	// leaves the call at once.
	ResumeSeconds *float64 `yaml:"resume_seconds"`

	// ICEServers are the STUN/TURN servers of the WebRTC transport apps join
	// calls with (/api/intercom/rtc). Nil: a public STUN server; an explicit
	// empty list: none (host candidates only, enough on a LAN or a VPN).
	ICEServers []ICEServer `yaml:"ice_servers"`

	// ICETCPPort, when set, makes that WebRTC transport take media over TCP
	// on this one port as well (ICE-TCP, passive), for apps that can only
	// reach gocalis over TCP (through a tunnel that carries TCP only). Every
	// call shares the port. 0 (the default): UDP only.
	ICETCPPort int `yaml:"ice_tcp_port"`

	// ICEIPs, when set, are the only addresses of the host that WebRTC
	// transport offers as its host candidates (UDP and TCP), instead of every
	// one (Docker bridges included). With a single address, the ICE-TCP port
	// listens on that address only. Empty: every address. The public address
	// a STUN server finds is still offered unless ice_servers is [].
	ICEIPs []string `yaml:"ice_ips"`
}

// GetResumeSeconds returns how long a dropped remote keeps its place in a
// call (default 15s).
func (c IntercomConfig) GetResumeSeconds() float64 {
	if c.ResumeSeconds == nil {
		return 15
	}
	return *c.ResumeSeconds
}

// IntercomAECConfig configures the per-node software echo canceller.
type IntercomAECConfig struct {
	// Enabled turns the software echo canceller on. When false, mics are bridged
	// verbatim (safe only when the devices do hardware AEC or are acoustically
	// isolated).
	Enabled bool `yaml:"enabled"`
	// TailMs is the adaptive-filter length in milliseconds: the echo-path delay
	// budget (network + speaker + acoustic + mic). Defaults to 250ms when unset.
	TailMs int `yaml:"tail_ms"`
	// FrameMs is the processing frame size in milliseconds. Defaults to 20ms.
	FrameMs int `yaml:"frame_ms"`
}

// GetDefaultTimeoutSeconds returns the configured default intercom timeout,
// falling back to 60s when unset (<=0).
func (c IntercomConfig) GetDefaultTimeoutSeconds() float64 {
	if c.DefaultTimeoutSeconds > 0 {
		return c.DefaultTimeoutSeconds
	}
	return 60
}

// GetDefaultWaitSeconds returns how long a call asked to wait for an answer
// waits by default, falling back to 60s when unset (<=0).
func (c IntercomConfig) GetDefaultWaitSeconds() float64 {
	if c.DefaultWaitSeconds > 0 {
		return c.DefaultWaitSeconds
	}
	return 60
}

// GetTailMs returns the configured AEC filter tail length, defaulting to 250ms.
func (a IntercomAECConfig) GetTailMs() int {
	if a.TailMs > 0 {
		return a.TailMs
	}
	return 250
}

// GetFrameMs returns the configured AEC frame size, defaulting to 20ms.
func (a IntercomAECConfig) GetFrameMs() int {
	if a.FrameMs > 0 {
		return a.FrameMs
	}
	return 20
}

// SecurityConfig holds transport hardening settings for the HTTP/WebSocket APIs.
type SecurityConfig struct {
	// AuthToken, when non-empty, is required on controls and event sockets (via
	// "Authorization: Bearer <token>", "X-Auth-Token: <token>" header, or a
	// "token" query parameter). When empty, control endpoints are unauthenticated.
	AuthToken string `yaml:"auth_token"`

	// AllowedOrigins is the list of Origin header values permitted to open a
	// WebSocket connection. When empty, only same-origin and localhost origins
	// are allowed. Use ["*"] to allow any origin (not recommended).
	AllowedOrigins []string `yaml:"allowed_origins"`

	// Clients are callers with a token of their own (a phone with the app),
	// each limited to what its scopes and nodes allow. Optional: with neither
	// clients nor auth_token the API is open to everybody.
	Clients []ClientConfig `yaml:"clients"`
}

// ClientConfig is one caller of the HTTP/WebSocket API with a token of its own.
type ClientConfig struct {
	// Name identifies the client. In an intercom call it is the participant id
	// (letters, digits, '-' and '_', at most 32).
	Name string `yaml:"name"`
	// Token is the client's bearer token, at least 16 characters.
	Token string `yaml:"token"`
	// Scopes is what the client may do: "*" (everything, the default) or
	// "intercom" (take part in intercom calls and list nodes and calls only).
	Scopes []string `yaml:"scopes"`
	// Nodes limits the nodes the client may use in intercom calls. Empty (the
	// default) or "*": every node. Only for a client with scopes [intercom].
	Nodes []string `yaml:"nodes"`
}

// ModelsConfig contains the global configurations for different models.
type ModelsConfig struct {
	VAD       VADConfig       `yaml:"vad"`
	ASR       ASRConfig       `yaml:"asr"`
	SpeakerID SpeakerIDConfig `yaml:"speaker_id"`
	TTS       TTSConfig       `yaml:"tts"`
}

// VADConfig contains Voice Activity Detection model configurations.
type VADConfig struct {
	SileroOnnxPath       string  `yaml:"silero_onnx_path"`
	Threshold            float32 `yaml:"threshold"`
	MinSilenceDurationMs int     `yaml:"min_silence_duration_ms"`
}

// ASRConfig contains global Speech-to-Text configurations.
type ASRConfig struct {
	Engine   string `yaml:"engine"` // whisper, moonshine (merged decoder), nemo_transducer or tinyasr
	Language string `yaml:"language"`
	Encoder  string `yaml:"encoder"`
	Decoder  string `yaml:"decoder"`
	Joiner   string `yaml:"joiner"` // nemo_transducer only
	Tokens   string `yaml:"tokens"`

	// The rest is for tinyasr only, which takes none of the four files above.
	Model    string `yaml:"model"`     // the language pack, unpacked (.tzf)
	VADModel string `yaml:"vad_model"` // the Silero VAD that comes with it

	// Hotwords are words the recognizer should lean towards, such as the wake
	// word, which it may otherwise miss or misspell in quiet audio.
	Hotwords []string `yaml:"hotwords"`
	// HotwordsScore is how hard it leans, (0,20]. Default 7: tinyasr's own
	// default (1.3) and 4 changed nothing for "Ambrosio" on quiet 8 kHz
	// speech, 7 recovered every one, and at 9 to 12 it starts writing the
	// hotword where another word was said.
	HotwordsScore float64 `yaml:"hotwords_score"`
}

// files are the model files the engine needs, by their key under models.asr.
func (a ASRConfig) files() map[string]string {
	if a.Engine == "tinyasr" {
		return map[string]string{"model": a.Model, "vad_model": a.VADModel}
	}
	files := map[string]string{"encoder": a.Encoder, "decoder": a.Decoder, "tokens": a.Tokens}
	if a.Engine == "nemo_transducer" {
		files["joiner"] = a.Joiner
	}
	return files
}

// SpeakerIDConfig contains speaker identification and challenge configurations.
type SpeakerIDConfig struct {
	Model                   string   `yaml:"model"`
	EmbeddingsDir           string   `yaml:"embeddings_dir"`
	MinAudioDurationSeconds float32  `yaml:"min_audio_duration_seconds"`
	ConfidenceThreshold     float32  `yaml:"confidence_threshold"`
	ChallengeFailedPrompt   string   `yaml:"challenge_failed_prompt"`
	ChallengeInitPrompt     string   `yaml:"challenge_init_prompt"`
	ChallengePrompts        []string `yaml:"challenge_prompts"`
}

// MQTTConfig contains MQTT broker and topic settings.
type MQTTConfig struct {
	Enabled       bool   `yaml:"enabled"`
	Broker        string `yaml:"broker"`
	ClientID      string `yaml:"client_id"`
	Username      string `yaml:"username"`
	Password      string `yaml:"password"`
	TopicPrefix   string `yaml:"topic_prefix"`
	QoS           int    `yaml:"qos"`
	AutoReconnect bool   `yaml:"auto_reconnect"`
}

// TTSConfig contains global Text-to-Speech configurations.
type TTSConfig struct {
	Engine   string `yaml:"engine"`
	ModelDir string `yaml:"model_dir"`
	Model    string `yaml:"model"`
	Tokens   string `yaml:"tokens"`
	DataDir  string `yaml:"data_dir"`
	// Generation parameters applied to every synthesized utterance.
	// Sid selects the voice/speaker id, NumSteps controls the diffusion steps
	// (Supertonic), Speed scales the utterance duration (1.0 = normal) and Lang
	// is forwarded to the engine as the {"lang": ...} extra hint.
	Sid         int         `yaml:"sid"`
	NumSteps    int         `yaml:"num_steps"`
	Speed       float32     `yaml:"speed"`
	Lang        string      `yaml:"lang"`
	CacheConfig CacheConfig `yaml:"cache"`
}

// CacheConfig holds cache configurations for TTS.
type CacheConfig struct {
	Enabled     bool     `yaml:"enabled"`
	Dir         string   `yaml:"dir"`
	PreGenerate []string `yaml:"pre_generate"`
}

// DiagnosticsConfig is opt-in; recording_dir retains two bounded WAVs per node.
type DiagnosticsConfig struct {
	Enabled      bool   `yaml:"enabled"`
	RecordingDir string `yaml:"recording_dir"`
}

// NodeSettings is what a node is set up with whatever its transport: a
// configured node has these keys beside its transport's, and a plugin's entry
// has them under "node:" for the node the plugin adds.
type NodeSettings struct {
	KWS         KWSConfig         `yaml:"kws"`
	Diagnostics DiagnosticsConfig `yaml:"diagnostics"`
}

// NodeConfig holds the configuration of one audio node: its transport ("local"
// or "rtc_stream" for a configured node; a plugin's node has the plugin's
// type) and the settings every node has.
type NodeConfig struct {
	NodeID       string          `yaml:"node_id"`
	Type         string          `yaml:"type"` // "local" or "rtc_stream"
	Audio        AudioConfig     `yaml:"audio"`
	RTCStream    RTCStreamConfig `yaml:"rtc_stream"`
	Sound        SoundConfig     `yaml:"sound"`
	NodeSettings `yaml:",inline"`
}

// SoundConfig: the node's sound meter (internal/sound), for lights that follow the music. With
// enabled, the "sound" command switches it on for a while; it then publishes a "sound" event
// every interval_ms with what the mic hears.
type SoundConfig struct {
	Enabled    bool    `yaml:"enabled"`
	IntervalMs int     `yaml:"interval_ms"` // default 250; a multiple of 10
	QuietDB    float64 `yaml:"quiet_db"`    // below this (dBFS) it is quiet; default -50
	BurstDB    float64 `yaml:"burst_db"`    // this many dB over the last 3 s is a burst; default 9
}

// AudioConfig holds settings for local audio hardware.
type AudioConfig struct {
	InputDeviceIndex  string  `yaml:"input_device_index"`
	OutputDeviceIndex string  `yaml:"output_device_index"`
	SampleRate        int     `yaml:"sample_rate"`
	Gain              float32 `yaml:"gain"`
}

// RTCStreamConfig holds settings for WebRTC connections.
type ICEServer struct {
	URLs       []string `yaml:"urls"`
	Username   string   `yaml:"username"`
	Credential string   `yaml:"credential"`
}

type RTCStreamConfig struct {
	// Nil preserves the default STUN server; an explicit empty list disables it.
	ICEServers   []ICEServer `yaml:"ice_servers"`
	ApiURL       string      `yaml:"api_url"`
	StreamName   string      `yaml:"stream_name"`
	OutputGainDb float32     `yaml:"output_gain_db"`

	// TalkbackStream, when set, routes outbound audio to a device's
	// backchannel via the go2rtc streams API (an ffmpeg source transcoding to
	// TalkbackCodec, posted to this stream) instead of sending Opus over the
	// WebRTC track. HomeKit doorbells only accept AAC-ELD talkback on their raw
	// HomeKit stream (e.g. "doorbell_raw_homekit"), and many cameras only
	// G.711 on theirs; Opus over WebRTC is silently dropped by both. The
	// WebRTC connection is then used for receive only.
	TalkbackStream string `yaml:"talkback_stream"`

	// TalkbackInStream is the intermediate go2rtc stream that the outbound audio
	// is pushed into over a WebRTC WHIP producer before go2rtc transcodes it
	// for TalkbackStream. Defaults to "talkback_in" when empty.
	TalkbackInStream string `yaml:"talkback_in_stream"`

	// TalkbackCodec is the go2rtc ffmpeg audio preset the talkback is
	// transcoded to for TalkbackStream's backchannel: whatever the device
	// takes. Empty: "eld" (AAC-ELD, what HomeKit doorbells take). "pcma" is
	// G.711 A-law at 8 kHz (many IP cameras), and "pcmu", "opus"... are
	// go2rtc's other presets.
	TalkbackCodec string `yaml:"talkback_codec"`

	// TalkbackIdleSeconds, when above 0, opens the talkback backchannel only to
	// play and closes it this long after the last sound. 0 (the default) keeps
	// it open, fed with silence, as long as the node is connected, which a
	// bridge that is slow to start needs (AAC-ELD to a HomeKit doorbell). Set
	// it for a device whose speaker makes a noise while its backchannel is
	// open; the cost is the route's set-up, about half a second, before the
	// first sound after the close.
	TalkbackIdleSeconds float64 `yaml:"talkback_idle_seconds"`

	// EchoCancellation indicates the device (or transport) performs acoustic echo
	// cancellation. When false (default), the brain runs in half-duplex mode and
	// mutes the capture/VAD path while the node is SPEAKING so the microphone does
	// not pick up the node's own TTS output (preventing self-wake / self-barge-in).
	EchoCancellation bool `yaml:"echo_cancellation"`

	// AutoWake connects the node at start and keeps it connected until
	// shutdown, reconnecting forever: the default (unset means true). With
	// autowake: false the node is connected on demand: it holds no connection
	// to go2rtc while idle (no receive WebRTC connection, no talkback producer,
	// no route), so go2rtc has no consumer of its streams and can close the
	// device's session (a HomeKit doorbell's, say). Every say, play, ask or
	// intercom call on the node connects it first, waits until its audio flows
	// (at most ReadyTimeoutSeconds) and fails with an error if it cannot; it
	// is disconnected IdleTimeoutSeconds after the last of them ended. The
	// node's wake word only hears while it is connected.
	AutoWake *bool `yaml:"autowake"`

	// IdleTimeoutSeconds is how long an on-demand node (autowake: false) stays
	// connected after its last say, play, ask or intercom call ended, so that a
	// reply following shortly does not connect again. Defaults to 30 s.
	IdleTimeoutSeconds float64 `yaml:"idle_timeout_seconds"`

	// ReadyTimeoutSeconds bounds how long a request on an on-demand node waits
	// for the node to connect before it fails. Defaults to 20 s.
	ReadyTimeoutSeconds float64 `yaml:"ready_timeout_seconds"`
}

// GetAutoWake reports whether the node is connected from start to shutdown
// (true, the default) or only while it is used (autowake: false).
func (r RTCStreamConfig) GetAutoWake() bool {
	return r.AutoWake == nil || *r.AutoWake
}

// GetIdleTimeoutSeconds returns the on-demand idle teardown delay (default 30 s).
func (r RTCStreamConfig) GetIdleTimeoutSeconds() float64 {
	if r.IdleTimeoutSeconds > 0 {
		return r.IdleTimeoutSeconds
	}
	return 30
}

// GetReadyTimeoutSeconds returns the on-demand connect bound (default 20 s).
func (r RTCStreamConfig) GetReadyTimeoutSeconds() float64 {
	if r.ReadyTimeoutSeconds > 0 {
		return r.ReadyTimeoutSeconds
	}
	return 20
}

// KWSConfig holds Wake Word / Keyword Spotting parameters for a node.
type KWSConfig struct {
	Enabled bool `yaml:"enabled"`

	// Engine is what listens for the wake word: "sherpa" (the default), an
	// English keyword spotter told its spellings (encoder, decoder, joiner,
	// tokens, keywords_file), or "livekit", a network trained for the wake
	// word (model, keyword).
	Engine string `yaml:"engine"`
	// Model is LiveKit's network, and Keyword the name its wake word goes by in
	// the events and in verify.phrases.
	Model   string `yaml:"model"`
	Keyword string `yaml:"keyword"`

	Encoder      string `yaml:"encoder"`
	Decoder      string `yaml:"decoder"`
	Joiner       string `yaml:"joiner"`
	Tokens       string `yaml:"tokens"`
	KeywordsFile string `yaml:"keywords_file"`
	// Threshold is how sure the engine has to be: 0.25 when unset for sherpa,
	// 0.5 for livekit. The two are not on one scale.
	Threshold float32 `yaml:"threshold"`
	AutoAsk   bool    `yaml:"auto_ask"`

	// AutoAskBargeIn enables interruption of the wake reply: when true, the user
	// may start speaking over the prompt to interrupt it and go straight to
	// listening. Only meaningful when the transport does acoustic echo
	// cancellation (echo_cancellation: true); in half-duplex the mic is muted
	// during playback so the wake reply always plays out fully before listening.
	AutoAskBargeIn bool `yaml:"auto_ask_barge_in"`

	// AutoAskTimeoutSeconds is how long to wait for the user to start speaking
	// after the wake reply finishes (or is interrupted) before giving up.
	// Defaults to 10s when unset.
	AutoAskTimeoutSeconds float64 `yaml:"auto_ask_timeout_seconds"`

	// AutoAskCaptureDelaySeconds delays the start of user-speech capture after
	// the wake reply finishes playing. In half-duplex transports (no echo
	// cancellation) the doorbell keeps playing the tail of the prompt for a
	// short jitter-buffer window after gocalis has drained the audio; without a
	// delay the mic re-captures that TTS tail and ASR returns empty. None when
	// unset.
	AutoAskCaptureDelaySeconds float64 `yaml:"auto_ask_capture_delay_seconds"`

	// PostSpeechSilenceSeconds is the trailing silence required to conclude an
	// ask turn after speech has started. Lower values reduce the gap between the
	// user stopping and the stop chime. Defaults to 1.5s when unset.
	PostSpeechSilenceSeconds float64 `yaml:"post_speech_silence_seconds"`

	// AutoAskRecord, when true, attaches a base64-encoded WAV recording of the
	// captured user speech to the combined wake event (published to MQTT/WS/etc).
	AutoAskRecord bool `yaml:"auto_ask_record"`

	// WakeInCall keeps the wake word armed while the node is in an intercom
	// call. Saying it sets the node aside from the call (the others stop hearing
	// it, and it stops hearing them) while the assistant listens to the command,
	// as it would outside a call; the "wake" event then carries in_call. Off by
	// default: enable it only on nodes whose microphone does not pick up their
	// own speaker (hardware echo cancellation), or anyone in the call can wake
	// the assistant through that speaker.
	WakeInCall bool `yaml:"wake_in_call"`

	// Verify is the wake word's second opinion: the recognizer transcribes the
	// audio around each detection and the detection stands only if the text
	// holds the wake phrase. Off unless enabled.
	Verify WakeVerifyConfig `yaml:"verify"`

	// OneBreath lets a command follow the wake word without a pause ("Hey
	// Alfred, enciende la luz"). When speech carries on after the detection, the
	// AutoAsk turn skips its reply and chime and keeps listening from the
	// wake word on; the command is what the recognizer wrote after the wake
	// phrase. Needs auto_ask.
	OneBreath bool `yaml:"one_breath"`

	// VADGain raises what the voice activity detector hears during a turn the
	// wake word started, to the wake word's own level (its loudest 32 ms
	// brought to -30 dBFS, at most 16x; never lowered). A quiet or distant
	// speaker on a device without automatic gain control is otherwise heard
	// too late or not at all. Only the detector's copy is raised: what the
	// recognizer hears is unchanged.
	VADGain bool `yaml:"vad_gain"`

	// IgnoreQuieterDB, when above 0, keeps speech more than this many dB below
	// the wake word from counting as speech in the turn it started, so that a
	// television talking in the room does not keep the turn open. What the
	// recognizer hears is unchanged. Too small a value ends the turn on a
	// speaker who lowers their voice.
	IgnoreQuieterDB float64 `yaml:"ignore_quieter_db"`

	// ASRFallback makes the speech recognizer a second spotter, for a
	// microphone the keyword spotter hears badly. Off unless enabled.
	ASRFallback ASRFallbackConfig `yaml:"asr_fallback"`

	Priority      int      `yaml:"priority"`
	WakeResponses []string `yaml:"wake_responses"`
	NumThreads    int      `yaml:"num_threads"`
}

// The wake word engines (kws.engine).
const (
	WakeEngineSherpa  = "sherpa"
	WakeEngineLivekit = "livekit"
)

// modelFiles is what the engine reads.
func (k *KWSConfig) modelFiles() []string {
	if k.Engine == WakeEngineLivekit {
		return []string{k.Model}
	}
	return []string{k.Encoder, k.Decoder, k.Joiner, k.Tokens, k.KeywordsFile}
}

// Describe says what listens for the wake word, for the log.
func (k *KWSConfig) Describe() string {
	if k.Engine == WakeEngineLivekit {
		return fmt.Sprintf("%s, model: %s, keyword: %s", k.Engine, k.Model, k.Keyword)
	}
	return fmt.Sprintf("%s, model: %s, keywords: %s", WakeEngineSherpa, k.Encoder, k.KeywordsFile)
}

// ASRFallbackConfig configures the recognizer as a second spotter
// (kws.asr_fallback), for audio the keyword spotter hears badly (a narrowband
// camera microphone, say): every utterance the voice activity detector hears
// while the node is idle and its wake word is on, and the spotter did not fire
// on, is transcribed and judged like the second opinion judges a detection
// (verify.phrases, confusables, min_similarity). A wake phrase in it starts
// the turn: with a command in the same utterance the stop chime plays and the
// wake event carries the command at once; with the wake phrase alone the turn
// replies and listens, as after the spotter. It costs a recognizer run per
// utterance said near the node, it transcribes whoever speaks there, and the
// turn starts when the utterance ends. Needs verify.enabled with phrases.
//
// With WakeInCall it also listens while the node is in an intercom call, to
// what the node's microphone sends into the call.
type ASRFallbackConfig struct {
	Enabled bool `yaml:"enabled"`

	// MaxSeconds is the longest utterance transcribed, the audio before its
	// onset included: a longer one is cut there and the rest is judged as the
	// next utterance. Default 6.
	MaxSeconds float64 `yaml:"max_seconds"`

	// EndSilenceSeconds is the silence that ends an utterance. Default 0.7.
	EndSilenceSeconds float64 `yaml:"end_silence_seconds"`

	// PreRollSeconds is how much audio before the voice activity detector's
	// onset an utterance keeps: the detector reports speech a moment in, and
	// the wake word's first syllable must not be lost. Default 0.6.
	PreRollSeconds float64 `yaml:"pre_roll_seconds"`

	// MinSpeechSeconds is the least speech worth a recognizer run: anything
	// shorter (a door, a cough) is dropped. Default 0.3.
	MinSpeechSeconds float64 `yaml:"min_speech_seconds"`
}

// Normalize fills in defaults and bounds the fallback's settings.
func (a *ASRFallbackConfig) Normalize() error {
	defaults := []struct {
		value       *float64
		def, lo, hi float64
		name        string
	}{
		{&a.MaxSeconds, 6, 1, 30, "max_seconds"},
		{&a.EndSilenceSeconds, 0.7, 0.1, 5, "end_silence_seconds"},
		{&a.PreRollSeconds, 0.6, 0.1, 3, "pre_roll_seconds"},
		{&a.MinSpeechSeconds, 0.3, 0.05, 5, "min_speech_seconds"},
	}
	for _, d := range defaults {
		if *d.value == 0 {
			*d.value = d.def
		}
		if !validNumber(*d.value, d.lo, d.hi) {
			return fmt.Errorf("%s must be in [%g,%g]", d.name, d.lo, d.hi)
		}
	}
	return nil
}

// WakeVerifyConfig configures the recognizer's second opinion on the wake
// word (kws.verify).
type WakeVerifyConfig struct {
	Enabled bool `yaml:"enabled"`

	// Phrases maps a keyword, as the spotter reports it (the @label of its
	// keywords file line, or its text), to the ways the recognizer may write
	// it. A keyword not listed is matched as its own lower-cased text. List
	// every spelling a speaker's accent or the recognizer produces: a phrase
	// missing here is a real wake word refused.
	Phrases map[string][]string `yaml:"phrases"`

	// Confusables are phrases that must not count as the wake word. The
	// detection is refused when one of them matches the text clearly better
	// than the wake phrase does. Leave out anything your own way of saying
	// the wake word may be written as.
	Confusables []string `yaml:"confusables"`

	// MinSimilarity is how closely (0..1, phonetic edit distance) the text
	// must hold a wake phrase. Default 0.75.
	MinSimilarity float64 `yaml:"min_similarity"`

	// ConfusableMargin is how much better than the wake phrase a confusable
	// must match to refuse the detection. Default 0.1.
	ConfusableMargin *float64 `yaml:"confusable_margin"`

	// PreRollSeconds is how much audio before the detection is transcribed.
	// It must hold the whole wake phrase. Default 1.5. The recognizer's time
	// grows with the window (Moonshine base: ~0.25 s a call plus ~0.4 s per
	// second of speech on 4 threads of a small x86 VM).
	PreRollSeconds float64 `yaml:"pre_roll_seconds"`

	// PostRollSeconds is how much audio after the detection is transcribed
	// with it: the spotter can fire before the last sound is over. Default 0.4.
	PostRollSeconds float64 `yaml:"post_roll_seconds"`

	// TimeoutSeconds bounds the check. A check that does not finish in time,
	// or fails, accepts the detection: a device that no longer answers its
	// name is worse than one that sometimes answers the television.
	// Default 3.
	TimeoutSeconds float64 `yaml:"timeout_seconds"`

	// RejectEmpty refuses a detection when the recognizer wrote nothing at
	// all. Off by default: on the evaluation corpus Moonshine wrote nothing
	// for 11% of real "Hey Alfred"s said alone, and for 0.3% of other speech.
	RejectEmpty bool `yaml:"reject_empty"`
}

// LoadConfig reads and parses a YAML configuration file.
func LoadConfig(filePath string) (*Config, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}

	var cfg Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, err
	}

	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("configuration must contain one YAML document")
	}
	if err := cfg.normalizeAndValidate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// validateKWS checks a wake word configuration, of a node or of the node a
// plugin adds; owner names it in the errors.
// validateSound checks a node's sound meter settings (zero takes the default).
// The meter reads in whole 10 ms frames, so interval_ms is a multiple of 10.
func validateSound(nodeID string, s SoundConfig) error {
	if s.IntervalMs != 0 && (s.IntervalMs < 50 || s.IntervalMs > 5000 || s.IntervalMs%10 != 0) {
		return fmt.Errorf("node %s: sound.interval_ms must be a multiple of 10 in [50,5000]", nodeID)
	}
	if !validNumber(s.QuietDB, -120, 0) {
		return fmt.Errorf("node %s: sound.quiet_db must be in [-120,0] dBFS", nodeID)
	}
	if !validNumber(s.BurstDB, 0, 60) {
		return fmt.Errorf("node %s: sound.burst_db must be in [0,60] dB", nodeID)
	}
	return nil
}

func (c *Config) validateKWS(owner string, k *KWSConfig) error {
	if k.Enabled {
		defaultThreshold := float32(0.25)
		switch k.Engine {
		case "", WakeEngineSherpa:
			k.Engine = WakeEngineSherpa
			if k.Model != "" || k.Keyword != "" {
				return fmt.Errorf("%s: kws.model and kws.keyword need kws.engine: %s", owner, WakeEngineLivekit)
			}
			if slices.Contains(k.modelFiles(), "") {
				return fmt.Errorf("%s: all KWS model paths are required", owner)
			}
		case WakeEngineLivekit:
			defaultThreshold = 0.5
			if k.Model == "" || k.Keyword == "" {
				return fmt.Errorf("%s: kws.engine: %s needs kws.model and kws.keyword", owner, WakeEngineLivekit)
			}
			if k.Encoder != "" || k.Decoder != "" || k.Joiner != "" || k.Tokens != "" || k.KeywordsFile != "" {
				return fmt.Errorf("%s: kws.encoder, decoder, joiner, tokens and keywords_file need kws.engine: %s", owner, WakeEngineSherpa)
			}
		default:
			return fmt.Errorf("%s: kws.engine must be %s or %s", owner, WakeEngineSherpa, WakeEngineLivekit)
		}
		if k.Threshold == 0 {
			k.Threshold = defaultThreshold
		}
		if !validNumber(float64(k.Threshold), 0.01, 1) {
			return fmt.Errorf("%s: invalid KWS threshold", owner)
		}
	}
	if k.ASRFallback.Enabled && (!k.Enabled || !k.Verify.Enabled || len(k.Verify.Phrases) == 0) {
		return fmt.Errorf("%s: kws.asr_fallback needs kws.enabled and kws.verify.enabled with phrases", owner)
	}
	if err := k.ASRFallback.Normalize(); err != nil {
		return fmt.Errorf("%s: kws.asr_fallback: %w", owner, err)
	}
	if k.NumThreads < 0 || k.NumThreads > c.GlobalNumThreads {
		return fmt.Errorf("%s: KWS threads exceed global thread budget", owner)
	}
	if !validNumber(k.AutoAskTimeoutSeconds, 0, 120) || !validNumber(k.PostSpeechSilenceSeconds, 0, 20) || !validNumber(k.AutoAskCaptureDelaySeconds, -1, 20) {
		return fmt.Errorf("%s: invalid ask duration", owner)
	}
	if !validNumber(k.IgnoreQuieterDB, 0, 60) {
		return fmt.Errorf("%s: kws.ignore_quieter_db must be between 0 and 60", owner)
	}
	if err := k.Verify.Normalize(); err != nil {
		return fmt.Errorf("%s: kws.verify: %w", owner, err)
	}
	if err := k.Verify.CheckPhrases(c.Models.ASR.Language); err != nil {
		return fmt.Errorf("%s: kws.verify: %w", owner, err)
	}
	for _, text := range k.WakeResponses {
		if len(text) > 4000 {
			return fmt.Errorf("%s: wake response exceeds 4000 bytes", owner)
		}
	}
	return nil
}

// GetKWSNumThreads returns the node-specific KWS num threads, falling back to a default value if not specified (<=0).
func (n *NodeConfig) GetKWSNumThreads(defaultVal int) int {
	if n.KWS.NumThreads > 0 {
		return n.KWS.NumThreads
	}
	return defaultVal
}

// GetAutoAskTimeoutSeconds returns the node-specific AutoAsk listening timeout,
// falling back to defaultVal when not specified (<=0).
func (n *NodeConfig) GetAutoAskTimeoutSeconds(defaultVal float64) float64 {
	if n.KWS.AutoAskTimeoutSeconds > 0 {
		return n.KWS.AutoAskTimeoutSeconds
	}
	return defaultVal
}

// GetAutoAskCaptureDelaySeconds returns the normalized capture delay.
// Zero disables the delay; negative values select the supplied default.
func (n *NodeConfig) GetAutoAskCaptureDelaySeconds(defaultVal float64) float64 {
	if n.KWS.AutoAskCaptureDelaySeconds < 0 {
		return defaultVal
	}
	return n.KWS.AutoAskCaptureDelaySeconds
}

// GetPostSpeechSilenceSeconds returns the node-specific trailing silence needed
// to close an ask turn after speech has started, falling back to defaultVal
// when not specified (<=0).
func (n *NodeConfig) GetPostSpeechSilenceSeconds(defaultVal float64) float64 {
	if n.KWS.PostSpeechSilenceSeconds > 0 {
		return n.KWS.PostSpeechSilenceSeconds
	}
	return defaultVal
}

// defaultConfusableMargin is kws.verify.confusable_margin when unset.
const defaultConfusableMargin = 0.1

// Margin is how much better than the wake phrase a confusable must match to
// refuse a detection (confusable_margin, 0.1 when unset).
func (v WakeVerifyConfig) Margin() float64 {
	if v.ConfusableMargin == nil {
		return defaultConfusableMargin
	}
	return *v.ConfusableMargin
}

// Normalize fills in defaults and bounds the verifier's settings.
func (v *WakeVerifyConfig) Normalize() error {
	defaults := []struct {
		value       *float64
		def, lo, hi float64
		name        string
	}{
		{&v.MinSimilarity, 0.75, 0.01, 1, "min_similarity"},
		{&v.PreRollSeconds, 1.5, 0.5, 5, "pre_roll_seconds"},
		{&v.PostRollSeconds, 0.4, 0.05, 3, "post_roll_seconds"},
		{&v.TimeoutSeconds, 3, 0.1, 30, "timeout_seconds"},
	}
	for _, d := range defaults {
		if *d.value == 0 {
			*d.value = d.def
		}
		if !validNumber(*d.value, d.lo, d.hi) {
			return fmt.Errorf("%s must be in [%g,%g]", d.name, d.lo, d.hi)
		}
	}
	// 0 is a margin, not "unset": unset is a missing key.
	if v.ConfusableMargin == nil {
		m := defaultConfusableMargin
		v.ConfusableMargin = &m
	}
	if !validNumber(*v.ConfusableMargin, 0, 1) {
		return fmt.Errorf("confusable_margin must be in [0,1]")
	}
	for keyword, phrases := range v.Phrases {
		if len(phrases) == 0 {
			return fmt.Errorf("phrases for %q are empty", keyword)
		}
	}
	return nil
}

// CheckPhrases rejects a wake phrase or confusable that has nothing to match
// in lang: no words ("", "¡!"), or only letters the language does not sound
// ("h" in Spanish). The matcher would skip it, so a keyword whose phrases
// are all such would refuse every wake word without saying why.
func (v WakeVerifyConfig) CheckPhrases(lang string) error {
	sounds := func(phrase string) bool {
		for _, w := range wakematch.Words(phrase) {
			if wakematch.Key(w, lang) != "" {
				return true
			}
		}
		return false
	}
	for keyword, phrases := range v.Phrases {
		for _, p := range phrases {
			if !sounds(p) {
				return fmt.Errorf("phrases for %q: %q has no word to match", keyword, p)
			}
		}
	}
	for _, p := range v.Confusables {
		if !sounds(p) {
			return fmt.Errorf("confusables: %q has no word to match", p)
		}
	}
	return nil
}

func (c *Config) normalizeAndValidate() error {
	if c.GlobalNumThreads == 0 {
		c.GlobalNumThreads = 4
	}
	if c.GlobalNumThreads < 1 || c.GlobalNumThreads > 256 {
		return fmt.Errorf("global_num_threads must be in [1,256]")
	}
	switch c.LogLevel {
	case "":
		c.LogLevel = "info"
	case "info", "debug":
	default:
		return fmt.Errorf("log_level must be info or debug")
	}
	switch c.Models.ASR.Engine {
	case "whisper", "moonshine", "nemo_transducer":
		if a := c.Models.ASR; a.Model != "" || a.VADModel != "" || len(a.Hotwords) > 0 || a.HotwordsScore != 0 {
			return fmt.Errorf("models.asr.model, vad_model, hotwords and hotwords_score need engine tinyasr")
		}
	case "tinyasr":
		if a := c.Models.ASR; a.Encoder != "" || a.Decoder != "" || a.Joiner != "" || a.Tokens != "" {
			return fmt.Errorf("engine tinyasr takes models.asr.model and vad_model, not encoder, decoder, joiner or tokens")
		}
		for _, w := range c.Models.ASR.Hotwords {
			if strings.TrimSpace(w) == "" || strings.ContainsRune(w, 0) {
				return fmt.Errorf("models.asr.hotwords holds an empty or invalid entry")
			}
		}
		if c.Models.ASR.HotwordsScore == 0 {
			c.Models.ASR.HotwordsScore = 7
		}
		if !validNumber(c.Models.ASR.HotwordsScore, 0.1, 20) {
			return fmt.Errorf("models.asr.hotwords_score must be in [0.1,20]")
		}
	default:
		return fmt.Errorf("models.asr.engine must be whisper, moonshine, nemo_transducer or tinyasr")
	}
	if c.Models.ASR.Language == "" {
		c.Models.ASR.Language = "es"
	}
	if c.Models.TTS.Engine != "vits" && c.Models.TTS.Engine != "supertonic" {
		return fmt.Errorf("models.tts.engine must be vits or supertonic")
	}
	paths := map[string]string{"models.vad.silero_onnx_path": c.Models.VAD.SileroOnnxPath, "models.speaker_id.model": c.Models.SpeakerID.Model}
	for name, path := range c.Models.ASR.files() {
		paths["models.asr."+name] = path
	}
	if c.Models.TTS.Engine == "supertonic" {
		paths["models.tts.model_dir"] = c.Models.TTS.ModelDir
	} else {
		paths["models.tts.model"] = c.Models.TTS.Model
		paths["models.tts.tokens"] = c.Models.TTS.Tokens
		paths["models.tts.data_dir"] = c.Models.TTS.DataDir
	}
	for name, path := range paths {
		if strings.TrimSpace(path) == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	if c.Models.VAD.Threshold == 0 {
		c.Models.VAD.Threshold = 0.5
	}
	if !validNumber(float64(c.Models.VAD.Threshold), 0.01, 1) {
		return fmt.Errorf("VAD threshold must be in (0,1]")
	}
	if c.Models.VAD.MinSilenceDurationMs == 0 {
		c.Models.VAD.MinSilenceDurationMs = 700
	}
	if c.Models.VAD.MinSilenceDurationMs < 1 || c.Models.VAD.MinSilenceDurationMs > 20000 {
		return fmt.Errorf("VAD silence duration must be in [1,20000] ms")
	}
	if !validNumber(float64(c.Models.SpeakerID.ConfidenceThreshold), 0, 1) || !validNumber(float64(c.Models.SpeakerID.MinAudioDurationSeconds), 0, 120) {
		return fmt.Errorf("invalid speaker confidence or duration")
	}
	if c.Models.TTS.Speed == 0 {
		c.Models.TTS.Speed = 1
	}
	if !validNumber(float64(c.Models.TTS.Speed), 0.1, 10) || c.Models.TTS.Sid < 0 || c.Models.TTS.NumSteps < 0 || c.Models.TTS.NumSteps > 100 {
		return fmt.Errorf("invalid TTS speed, speaker or step count")
	}
	if c.Models.TTS.CacheConfig.Enabled && c.Models.TTS.CacheConfig.Dir == "" {
		return fmt.Errorf("TTS cache directory is required when caching is enabled")
	}
	for _, text := range append(append([]string{}, c.Models.TTS.CacheConfig.PreGenerate...), c.Models.SpeakerID.ChallengePrompts...) {
		if len(text) > 4000 {
			return fmt.Errorf("configured phrase exceeds 4000 bytes")
		}
	}
	if c.MQTT.QoS < 0 || c.MQTT.QoS > 2 {
		return fmt.Errorf("mqtt.qos must be in [0,2]")
	}
	if c.MQTT.Enabled {
		u, err := url.Parse(c.MQTT.Broker)
		if err != nil || u.Host == "" || (u.Scheme != "tcp" && u.Scheme != "ssl" && u.Scheme != "ws" && u.Scheme != "wss") {
			return fmt.Errorf("invalid MQTT broker URL")
		}
	}
	ids := make(map[string]bool)
	for i := range c.Nodes {
		n := &c.Nodes[i]
		if strings.TrimSpace(n.NodeID) == "" || n.NodeID == "all" || ids[n.NodeID] {
			return fmt.Errorf("node IDs must be unique, nonempty and cannot be all: %q", n.NodeID)
		}
		ids[n.NodeID] = true
		if n.Type != "local" && n.Type != "rtc_stream" {
			return fmt.Errorf("unsupported node type %q", n.Type)
		}
		if n.Type == "local" {
			if n.Audio.SampleRate == 0 {
				n.Audio.SampleRate = 16000
			}
			if n.Audio.SampleRate != 16000 {
				return fmt.Errorf("node %s: capture sample_rate must be 16000", n.NodeID)
			}
			if n.Audio.Gain == 0 {
				n.Audio.Gain = 1
			}
			if !validNumber(float64(n.Audio.Gain), 0.01, 100) {
				return fmt.Errorf("node %s: invalid capture gain", n.NodeID)
			}
		} else {
			u, err := url.Parse(n.RTCStream.ApiURL)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
				return fmt.Errorf("node %s: invalid go2rtc API URL", n.NodeID)
			}
			if n.RTCStream.StreamName == "" {
				return fmt.Errorf("node %s: stream_name is required", n.NodeID)
			}
			if !validNumber(n.RTCStream.IdleTimeoutSeconds, 0, 86400) || !validNumber(n.RTCStream.ReadyTimeoutSeconds, 0, 120) {
				return fmt.Errorf("node %s: idle_timeout_seconds must be in [0,86400] and ready_timeout_seconds in [0,120]", n.NodeID)
			}
			if !validNumber(n.RTCStream.TalkbackIdleSeconds, 0, 3600) {
				return fmt.Errorf("node %s: talkback_idle_seconds must be in [0,3600]", n.NodeID)
			}
			if !validTalkbackCodec(n.RTCStream.TalkbackCodec) {
				return fmt.Errorf("node %s: talkback_codec %q is not a go2rtc audio preset name (lowercase letters, digits, '/' and '_')", n.NodeID, n.RTCStream.TalkbackCodec)
			}
		}
		if !validNumber(float64(n.RTCStream.OutputGainDb), -60, 30) {
			return fmt.Errorf("node %s: invalid output gain", n.NodeID)
		}
		if err := c.validateKWS("node "+n.NodeID, &n.KWS); err != nil {
			return err
		}
		if err := validateSound(n.NodeID, n.Sound); err != nil {
			return err
		}
	}
	pluginIDs := make(map[string]bool)
	for i := range c.Plugins {
		p := &c.Plugins[i]
		if p.ID == "" || len(p.ID) > 64 || strings.ContainsAny(p.ID, " \t/#+") {
			return fmt.Errorf("plugin %d: id is required, without spaces or any of / # +", i)
		}
		// Like a node's: "all" addresses a broadcast.
		if p.ID == "all" {
			return fmt.Errorf("plugin %d: id must not be \"all\"", i)
		}
		if pluginIDs[p.ID] {
			return fmt.Errorf("plugin %s: id is used twice", p.ID)
		}
		pluginIDs[p.ID] = true
		// A plugin can add a node, whose id is the plugin's.
		for _, n := range c.Nodes {
			if n.NodeID == p.ID {
				return fmt.Errorf("plugin %s: id is also the id of a node", p.ID)
			}
		}
		if p.Type == "" {
			return fmt.Errorf("plugin %s: type is required", p.ID)
		}
		if err := c.validateKWS("plugin "+p.ID+": node", &p.Node.KWS); err != nil {
			return err
		}
	}
	if c.Intercom.ResumeSeconds != nil && !validNumber(*c.Intercom.ResumeSeconds, 0, 300) {
		return fmt.Errorf("intercom.resume_seconds must be in [0,300]")
	}
	if c.Intercom.ICETCPPort < 0 || c.Intercom.ICETCPPort > 65535 {
		return fmt.Errorf("intercom.ice_tcp_port must be in [1,65535], or 0 for none")
	}
	for _, s := range c.Intercom.ICEIPs {
		ip := net.ParseIP(s)
		if ip == nil || ip.IsUnspecified() || ip.IsMulticast() {
			return fmt.Errorf("intercom.ice_ips: %q is not an address of the host", s)
		}
	}
	for _, id := range c.Intercom.Unattended {
		if !ids[id] && !pluginIDs[id] {
			return fmt.Errorf("intercom.unattended: %q is not a node", id)
		}
	}
	return c.validateClients(ids, pluginIDs)
}

// clientNameChars are the characters a client name may have: it becomes an
// intercom participant id and an MQTT payload value.
const clientNameChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"

// validateClients checks security.clients against the nodes and plugins.
func (c *Config) validateClients(nodeIDs, pluginIDs map[string]bool) error {
	names := map[string]bool{}
	tokens := map[string]bool{}
	for i, cl := range c.Security.Clients {
		if cl.Name == "" || len(cl.Name) > 32 || strings.Trim(cl.Name, clientNameChars) != "" {
			return fmt.Errorf("security.clients[%d]: name is required: letters, digits, - and _, at most 32", i)
		}
		if names[cl.Name] || nodeIDs[cl.Name] || pluginIDs[cl.Name] || cl.Name == "all" {
			return fmt.Errorf("client %s: name is used twice, or by a node or plugin", cl.Name)
		}
		// Pages that give no name are web-1, web-2, ...
		if strings.HasPrefix(cl.Name, "web-") {
			return fmt.Errorf("client %s: names starting with web- are kept for intercom pages", cl.Name)
		}
		names[cl.Name] = true
		if len(cl.Token) < 16 {
			return fmt.Errorf("client %s: token must have at least 16 characters", cl.Name)
		}
		if tokens[cl.Token] || cl.Token == c.Security.AuthToken {
			return fmt.Errorf("client %s: token is used twice", cl.Name)
		}
		tokens[cl.Token] = true
		all := len(cl.Scopes) == 0
		for _, s := range cl.Scopes {
			if s != "*" && s != "intercom" {
				return fmt.Errorf("client %s: unknown scope %q (want \"*\" or \"intercom\")", cl.Name, s)
			}
			all = all || s == "*"
		}
		// Only intercom requests are checked against nodes: a client that may do
		// everything could reach any node through the rest of the API.
		if all && len(cl.Nodes) > 0 && !slices.Contains(cl.Nodes, "*") {
			return fmt.Errorf("client %s: nodes limits a client with scopes [intercom] only", cl.Name)
		}
		for _, n := range cl.Nodes {
			if n != "*" && !nodeIDs[n] && !pluginIDs[n] {
				return fmt.Errorf("client %s: no node %q", cl.Name, n)
			}
		}
	}
	return nil
}

// CaptureNodes is how many nodes run capture models of their own (the voice
// activity detector, the wake word): the configured nodes and the nodes of
// plugins that have a wake word. The thread budget is shared among them.
func (c *Config) CaptureNodes() int {
	n := len(c.Nodes)
	for _, p := range c.Plugins {
		if p.Node.KWS.Enabled {
			n++
		}
	}
	return max(n, 1)
}

// WakeNodes lists the ids of the nodes that have a wake word, the ones
// plugins add included.
func (c *Config) WakeNodes() map[string]bool {
	ids := map[string]bool{}
	for _, n := range c.Nodes {
		ids[n.NodeID] = n.KWS.Enabled
	}
	for _, p := range c.Plugins {
		if p.Node.KWS.Enabled {
			ids[p.ID] = true
		}
	}
	return ids
}

func validNumber(value, lo, hi float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= lo && value <= hi
}

// ValidateModelFiles checks paths before entering native model constructors.
func (c *Config) ValidateModelFiles(mode, nodeID string) error {
	files := []string{}
	dirs := []string{}
	asr, tts, speaker, vad, kws := false, false, false, false, false
	switch mode {
	case "webrtc":
		asr, tts, speaker, vad, kws = true, true, true, true, true
	case "demo":
		asr, tts, speaker = true, true, true
	case "asr-file":
		asr = true
	case "wake-file":
		kws = true
	case "wake-file-vad":
		kws, vad = true, true
	case "rtc-say":
		tts = true
	case "rtc-record", "rtc-loopback":
	default:
		return fmt.Errorf("unsupported channel mode %q", mode)
	}
	if asr {
		for _, path := range c.Models.ASR.files() {
			files = append(files, path)
		}
	}
	if speaker {
		files = append(files, c.Models.SpeakerID.Model)
	}
	if vad {
		files = append(files, c.Models.VAD.SileroOnnxPath)
	}
	if tts && c.Models.TTS.Engine == "supertonic" {
		for _, name := range []string{"duration_predictor.int8.onnx", "text_encoder.int8.onnx", "vector_estimator.int8.onnx", "vocoder.int8.onnx", "tts.json", "unicode_indexer.bin", "voice.bin"} {
			files = append(files, filepath.Join(c.Models.TTS.ModelDir, name))
		}
	} else if tts {
		files = append(files, c.Models.TTS.Model, c.Models.TTS.Tokens)
		dirs = append(dirs, c.Models.TTS.DataDir)
	}
	for _, n := range c.Nodes {
		if kws && n.KWS.Enabled && (mode == "webrtc" || n.NodeID == nodeID) {
			files = append(files, n.KWS.modelFiles()...)
		}
	}
	for _, p := range c.Plugins {
		if k := p.Node.KWS; kws && k.Enabled && mode == "webrtc" {
			files = append(files, k.modelFiles()...)
		}
	}
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("model file %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("model path %s must be a regular file", path)
		}
	}
	for _, path := range dirs {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("model path %s must be a directory", path)
		}
	}
	return nil
}

// validTalkbackCodec accepts an empty codec (the default) or a go2rtc preset name
// such as eld, pcma, pcmu/16000 or opus: it goes into an ffmpeg: source after
// "#audio=", so nothing that could start another parameter ('#', '&', '=').
func validTalkbackCodec(c string) bool {
	if len(c) > 32 {
		return false
	}
	for _, r := range c {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '/' || r == '_') {
			return false
		}
	}
	return true
}

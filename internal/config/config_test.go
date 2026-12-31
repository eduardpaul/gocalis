package config

import (
	"gopkg.in/yaml.v3"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const minimalConfig = `models:
  vad:
    silero_onnx_path: vad.onnx
  asr:
    engine: moonshine
    encoder: encoder.ort
    decoder: decoder.ort
    tokens: tokens.txt
  speaker_id:
    model: speaker.onnx
  tts:
    engine: supertonic
    model_dir: tts
nodes:
  - node_id: room
    type: local
`

func loadText(t *testing.T, text string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

func TestConfigurationDefaultsAndExplicitModelFamily(t *testing.T) {
	cfg, err := loadText(t, minimalConfig)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GlobalNumThreads != 4 || cfg.Models.ASR.Language != "es" || cfg.Nodes[0].Audio.SampleRate != 16000 || cfg.Models.TTS.Speed != 1 {
		t.Fatalf("defaults = %+v", cfg)
	}
	cfg, err = LoadConfig("../../config.yaml")
	if err != nil {
		t.Fatalf("checked-in configuration: %v", err)
	}
	if cfg.Models.ASR.Engine != "moonshine" {
		t.Fatal("checked-in model family is not explicit")
	}
}

func TestRejectInvalidConfiguration(t *testing.T) {
	for name, text := range map[string]string{
		"unknown key":             minimalConfig + "misspelled_threads: 4\n",
		"unknown nested key":      strings.Replace(minimalConfig, "    model: speaker.onnx", "    model: speaker.onnx\n    challenge_init_promt: old", 1),
		"duplicate nodes":         minimalConfig + "  - node_id: room\n    type: local\n",
		"unknown transport":       strings.Replace(minimalConfig, "type: local", "type: unknown", 1),
		"unsupported sample rate": minimalConfig + "    audio:\n      sample_rate: 48000\n",
		"unknown model":           strings.Replace(minimalConfig, "engine: moonshine", "engine: guessed", 1),
		"nan duration":            minimalConfig + "    kws:\n      auto_ask_timeout_seconds: .nan\n",
		"thread count":            "global_num_threads: -1\n" + minimalConfig,
		"multiple documents":      minimalConfig + "---\n{}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadText(t, text); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

// nemoConfig selects the NeMo transducer, which needs a joiner as well.
var nemoConfig = strings.Replace(strings.Replace(minimalConfig, "engine: moonshine", "engine: nemo_transducer", 1),
	"    tokens: tokens.txt", "    joiner: joiner.onnx\n    tokens: tokens.txt", 1)

func TestNemoTransducerNeedsItsJoiner(t *testing.T) {
	cfg, err := loadText(t, nemoConfig)
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Models.ASR; a.Engine != "nemo_transducer" || a.Joiner != "joiner.onnx" || a.Language != "es" {
		t.Fatalf("asr = %+v", a)
	}
	if _, err := loadText(t, strings.Replace(nemoConfig, "    joiner: joiner.onnx\n", "", 1)); err == nil || !strings.Contains(err.Error(), "models.asr.joiner") {
		t.Fatalf("missing joiner: err = %v", err)
	}
	// Only the transducer needs a joiner: Moonshine without one loads.
	if _, err := loadText(t, minimalConfig); err != nil {
		t.Fatal(err)
	}
}

func TestNemoTransducerModelFilesIncludeTheJoiner(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"encoder.onnx", "decoder.onnx", "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := loadText(t, nemoConfig)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Models.ASR.Encoder = filepath.Join(dir, "encoder.onnx")
	cfg.Models.ASR.Decoder = filepath.Join(dir, "decoder.onnx")
	cfg.Models.ASR.Tokens = filepath.Join(dir, "tokens.txt")
	cfg.Models.ASR.Joiner = filepath.Join(dir, "joiner.onnx")
	if err := cfg.ValidateModelFiles("asr-file", "room"); err == nil || !strings.Contains(err.Error(), "joiner.onnx") {
		t.Fatalf("missing joiner file: err = %v", err)
	}
	if err := os.WriteFile(cfg.Models.ASR.Joiner, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateModelFiles("asr-file", "room"); err != nil {
		t.Fatal(err)
	}
}

// tinyConfig selects tinyasr, which has model files of its own.
var tinyConfig = strings.Replace(minimalConfig, `    engine: moonshine
    encoder: encoder.ort
    decoder: decoder.ort
    tokens: tokens.txt
`, `    engine: tinyasr
    model: es.tzf
    vad_model: tiny_vad.onnx
    hotwords: ["Ambrosio"]
`, 1)

func TestTinyASRConfiguration(t *testing.T) {
	cfg, err := loadText(t, tinyConfig)
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Models.ASR; a.Model != "es.tzf" || a.HotwordsScore != 7 || len(a.Hotwords) != 1 || a.Language != "es" {
		t.Fatalf("asr = %+v", a)
	}
	for name, c := range map[string]struct{ text, want string }{
		"no model":             {strings.Replace(tinyConfig, "    model: es.tzf\n", "", 1), "models.asr.model is required"},
		"no VAD":               {strings.Replace(tinyConfig, "    vad_model: tiny_vad.onnx\n", "", 1), "models.asr.vad_model is required"},
		"another engine's":     {strings.Replace(tinyConfig, "    model: es.tzf\n", "    model: es.tzf\n    tokens: tokens.txt\n", 1), "not encoder"},
		"empty hotword":        {strings.Replace(tinyConfig, `"Ambrosio"`, `" "`, 1), "hotwords"},
		"score out of range":   {strings.Replace(tinyConfig, "    model: es.tzf\n", "    model: es.tzf\n    hotwords_score: 50\n", 1), "hotwords_score"},
		"hotwords for another": {strings.Replace(minimalConfig, "    tokens: tokens.txt\n", "    tokens: tokens.txt\n    hotwords: [\"Ambrosio\"]\n", 1), "need engine tinyasr"},
	} {
		if _, err := loadText(t, c.text); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}

	dir := t.TempDir()
	cfg.Models.ASR.Model, cfg.Models.ASR.VADModel = filepath.Join(dir, "es.tzf"), filepath.Join(dir, "vad.onnx")
	if err := os.WriteFile(cfg.Models.ASR.Model, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateModelFiles("asr-file", "room"); err == nil || !strings.Contains(err.Error(), "vad.onnx") {
		t.Fatalf("missing VAD file: err = %v", err)
	}
	if err := os.WriteFile(cfg.Models.ASR.VADModel, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateModelFiles("asr-file", "room"); err != nil {
		t.Fatal(err)
	}
}

func TestZeroCaptureDelayIsHonored(t *testing.T) {
	n := NodeConfig{}
	if got := n.GetAutoAskCaptureDelaySeconds(1.5); got != 0 {
		t.Fatalf("zero delay = %v", got)
	}
	n.KWS.AutoAskCaptureDelaySeconds = -1
	if got := n.GetAutoAskCaptureDelaySeconds(1.5); got != 1.5 {
		t.Fatalf("default delay = %v", got)
	}
}

func TestDiagnosticModeValidatesOnlyItsModelFiles(t *testing.T) {
	cfg, err := loadText(t, minimalConfig)
	if err != nil {
		t.Fatal(err)
	}
	// A recording diagnostic must work even before any model has been downloaded.
	if err := cfg.ValidateModelFiles("rtc-record", "room"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateModelFiles("asr-file", "room"); err == nil {
		t.Fatal("missing ASR model was not reported")
	}
}

func TestICEConfigurationPresence(t *testing.T) {
	for _, tc := range []struct {
		text  string
		empty bool
	}{
		{"api_url: http://localhost:11984\nstream_name: kitchen\n", false},
		{"api_url: http://localhost:11984\nstream_name: kitchen\nice_servers: []\n", true},
	} {
		var cfg RTCStreamConfig
		if err := yaml.Unmarshal([]byte(tc.text), &cfg); err != nil {
			t.Fatal(err)
		}
		if (cfg.ICEServers != nil) != tc.empty {
			t.Fatalf("ICE presence lost: %+v", cfg)
		}
	}
}

func TestPluginsAreListedWithTheirOwnSettings(t *testing.T) {
	cfg, err := loadText(t, minimalConfig+`plugins:
  - id: door
    type: example
    settings:
      greeting: hola
      times: 2
  - id: bare
    type: example
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Plugins) != 2 || cfg.Plugins[0].ID != "door" || cfg.Plugins[0].Type != "example" {
		t.Fatalf("unexpected plugins: %+v", cfg.Plugins)
	}

	type settings struct {
		Greeting string `yaml:"greeting"`
		Times    int    `yaml:"times"`
	}
	var got settings
	if err := cfg.Plugins[0].DecodeSettings(&got); err != nil {
		t.Fatal(err)
	}
	if got.Greeting != "hola" || got.Times != 2 {
		t.Fatalf("unexpected settings: %+v", got)
	}

	// A key the plugin does not know is refused, like anywhere else in the file.
	var narrow struct {
		Greeting string `yaml:"greeting"`
	}
	if err := cfg.Plugins[0].DecodeSettings(&narrow); err == nil || !strings.Contains(err.Error(), "times") {
		t.Fatalf("expected the unknown key to be refused, got %v", err)
	}

	// No settings leaves the defaults alone.
	untouched := settings{Greeting: "default"}
	if err := cfg.Plugins[1].DecodeSettings(&untouched); err != nil || untouched.Greeting != "default" {
		t.Fatalf("expected defaults to stay, got %+v, %v", untouched, err)
	}
}

func TestRejectInvalidPlugins(t *testing.T) {
	for name, plugins := range map[string]string{
		"no id":         "plugins:\n  - type: example\n",
		"no type":       "plugins:\n  - id: door\n",
		"id twice":      "plugins:\n  - id: door\n    type: example\n  - id: door\n    type: example\n",
		"id with slash": "plugins:\n  - id: a/b\n    type: example\n",
		"unknown key":   "plugins:\n  - id: door\n    type: example\n    colour: red\n",
		"id of a node":  "plugins:\n  - id: room\n    type: example\n",
		"id all":        "plugins:\n  - id: all\n    type: example\n",
		// The node a plugin adds is held to a configured node's wake word rules.
		"kws without models":          "plugins:\n  - id: door\n    type: example\n    node:\n      kws:\n        enabled: true\n",
		"asr_fallback without verify": "plugins:\n  - id: door\n    type: example\n    node:\n      kws:\n        asr_fallback:\n          enabled: true\n",
		// A node's settings go under "node:", not beside the plugin's own.
		"kws beside settings": "plugins:\n  - id: door\n    type: example\n    kws:\n      enabled: false\n",
	} {
		if _, err := loadText(t, minimalConfig+plugins); err == nil {
			t.Errorf("%s: expected the configuration to be refused", name)
		}
	}
}

func TestPluginWakeWord(t *testing.T) {
	cfg, err := loadText(t, minimalConfig+`plugins:
  - id: door
    type: example
    node:
      kws:
        enabled: true
        encoder: e.onnx
        decoder: d.onnx
        joiner: j.onnx
        tokens: tokens.txt
        keywords_file: keywords.txt
        wake_in_call: true
      diagnostics:
        enabled: true
        recording_dir: ./recordings
`)
	if err != nil {
		t.Fatal(err)
	}
	n := cfg.Plugins[0].NodeConfig()
	if n.NodeID != "door" || n.Type != "example" || !n.KWS.Enabled || !n.KWS.WakeInCall || n.KWS.Threshold != 0.25 || !n.Diagnostics.Enabled {
		t.Fatalf("plugin node = %+v; want the plugin's id and type, its wake word armed in calls with the default threshold, and diagnostics", n)
	}
	if cfg.CaptureNodes() != 2 || !cfg.WakeNodes()["door"] || cfg.WakeNodes()["room"] {
		t.Fatalf("capture nodes %d, wake nodes %v", cfg.CaptureNodes(), cfg.WakeNodes())
	}
}

func TestOnDemandRTCStreamKeys(t *testing.T) {
	node := func(extra string) string {
		return minimalConfig + `  - node_id: door
    type: rtc_stream
    rtc_stream:
      api_url: http://127.0.0.1:1984
      stream_name: doorbell
` + extra
	}
	cfg, err := loadText(t, node(""))
	if err != nil {
		t.Fatal(err)
	}
	door := cfg.Nodes[1].RTCStream
	if !door.GetAutoWake() || door.GetIdleTimeoutSeconds() != 30 || door.GetReadyTimeoutSeconds() != 20 {
		t.Fatalf("defaults: autowake %v, idle %v, ready %v; want always connected, 30, 20", door.GetAutoWake(), door.GetIdleTimeoutSeconds(), door.GetReadyTimeoutSeconds())
	}

	cfg, err = loadText(t, node("      autowake: false\n      idle_timeout_seconds: 45\n      ready_timeout_seconds: 10\n"))
	if err != nil {
		t.Fatal(err)
	}
	door = cfg.Nodes[1].RTCStream
	if door.GetAutoWake() || door.GetIdleTimeoutSeconds() != 45 || door.GetReadyTimeoutSeconds() != 10 {
		t.Fatalf("on demand: autowake %v, idle %v, ready %v", door.GetAutoWake(), door.GetIdleTimeoutSeconds(), door.GetReadyTimeoutSeconds())
	}

	cfg, err = loadText(t, node("      autowake: true\n"))
	if err != nil || !cfg.Nodes[1].RTCStream.GetAutoWake() {
		t.Fatalf("explicit autowake: true: %v", err)
	}

	for _, bad := range []string{"      idle_timeout_seconds: -1\n", "      ready_timeout_seconds: 500\n"} {
		if _, err := loadText(t, node(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestSecurityClientsAndIntercomTransport(t *testing.T) {
	cfg, err := loadText(t, "security:\n  clients:\n    - name: maria\n      token: maria-token-0123456789\n      scopes: [intercom]\n      nodes: [room]\n    - name: admin\n      token: admin-token-0123456789\nintercom:\n  resume_seconds: 0\n  ice_servers: []\n"+minimalConfig)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Security.Clients) != 2 || cfg.Intercom.GetResumeSeconds() != 0 || cfg.Intercom.ICEServers == nil {
		t.Fatalf("security = %+v, intercom = %+v", cfg.Security, cfg.Intercom)
	}
	cfg, err = loadText(t, minimalConfig)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Intercom.GetResumeSeconds() != 15 || cfg.Intercom.ICEServers != nil || len(cfg.Security.Clients) != 0 {
		t.Fatalf("defaults: %+v", cfg.Intercom)
	}

	client := func(lines string) string { return "security:\n  clients:\n" + lines + minimalConfig }
	for name, text := range map[string]string{
		"no name":        client("    - token: maria-token-0123456789\n"),
		"bad name":       client("    - name: maria phone\n      token: maria-token-0123456789\n"),
		"node name":      client("    - name: room\n      token: maria-token-0123456789\n"),
		"short token":    client("    - name: maria\n      token: short\n"),
		"same token":     client("    - name: a\n      token: maria-token-0123456789\n    - name: b\n      token: maria-token-0123456789\n"),
		"same name":      client("    - name: a\n      token: maria-token-0123456789\n    - name: a\n      token: other-token-0123456789\n"),
		"unknown scope":  client("    - name: a\n      token: maria-token-0123456789\n      scopes: [tts]\n"),
		"unknown node":   client("    - name: a\n      token: maria-token-0123456789\n      scopes: [intercom]\n      nodes: [garage]\n"),
		"nodes with *":   client("    - name: a\n      token: maria-token-0123456789\n      nodes: [room]\n"),
		"web- name":      client("    - name: web-1\n      token: maria-token-0123456789\n"),
		"resume too big": "intercom:\n  resume_seconds: 1000\n" + minimalConfig,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadText(t, text); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

func TestICETCPPortAndIPs(t *testing.T) {
	cfg, err := loadText(t, "intercom:\n  ice_tcp_port: 8556\n  ice_ips: [\"192.168.50.10\", \"fd00::1\"]\n"+minimalConfig)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Intercom.ICETCPPort != 8556 || len(cfg.Intercom.ICEIPs) != 2 {
		t.Fatalf("intercom = %+v", cfg.Intercom)
	}
	for name, text := range map[string]string{
		"port too big": "intercom:\n  ice_tcp_port: 70000\n" + minimalConfig,
		"negative":     "intercom:\n  ice_tcp_port: -1\n" + minimalConfig,
		"bad ip":       "intercom:\n  ice_ips: [\"house\"]\n" + minimalConfig,
		"unspecified":  "intercom:\n  ice_ips: [\"0.0.0.0\"]\n" + minimalConfig,
		"multicast":    "intercom:\n  ice_ips: [\"224.0.0.1\"]\n" + minimalConfig,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadText(t, text); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

func TestWakeVerifyPhrasesMustHaveWords(t *testing.T) {
	node := func(verify string) string {
		return minimalConfig + "    kws:\n      verify:\n        enabled: true\n" + verify
	}
	if _, err := loadText(t, node("        phrases:\n          AMBROSIO: [\"hey ambrosio\", \"ella en procio\"]\n        confusables: [\"ambrosía\"]\n")); err != nil {
		t.Fatalf("valid phrases refused: %v", err)
	}
	for name, verify := range map[string]string{
		"empty phrase":       "        phrases:\n          AMBROSIO: [\"\"]\n",
		"punctuation only":   "        phrases:\n          AMBROSIO: [\"hey ambrosio\", \"¡!\"]\n",
		"silent letter only": "        phrases:\n          AMBROSIO: [\"h\"]\n",
		"empty confusable":   "        confusables: [\" \"]\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadText(t, node(verify)); err == nil {
				t.Fatal("a phrase with no word to match was accepted")
			}
		})
	}
}

// rtcConfig is minimalConfig with an rtc_stream node, plus extra rtc_stream lines.
func rtcConfig(extra string) string {
	return minimalConfig + "  - node_id: door\n    type: rtc_stream\n    rtc_stream:\n      api_url: http://127.0.0.1:1984\n      stream_name: door\n" + extra
}

func TestTalkbackCodec(t *testing.T) {
	cfg, err := loadText(t, rtcConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	// Unset: the transport's default (go2rtc.DefaultAudioPreset).
	if got := cfg.Nodes[1].RTCStream.TalkbackCodec; got != "" {
		t.Errorf("unset talkback codec = %q, want it left empty", got)
	}
	for _, codec := range []string{"pcma", "pcmu/16000", "opus"} {
		cfg, err := loadText(t, rtcConfig("      talkback_codec: "+codec+"\n"))
		if err != nil {
			t.Fatalf("%s: %v", codec, err)
		}
		if got := cfg.Nodes[1].RTCStream.TalkbackCodec; got != codec {
			t.Errorf("talkback codec = %q, want %q", got, codec)
		}
	}
	for _, codec := range []string{`"pcma#video=h264"`, `"pcma&x=1"`, "PCMA", `"a=b"`} {
		if _, err := loadText(t, rtcConfig("      talkback_codec: "+codec+"\n")); err == nil {
			t.Errorf("talkback_codec %s accepted", codec)
		}
	}
}

func TestTalkbackIdleSeconds(t *testing.T) {
	cfg, err := loadText(t, rtcConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Nodes[1].RTCStream.TalkbackIdleSeconds; got != 0 {
		t.Errorf("default talkback_idle_seconds = %v, want 0 (always open)", got)
	}
	cfg, err = loadText(t, rtcConfig("      talkback_idle_seconds: 5\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Nodes[1].RTCStream.TalkbackIdleSeconds; got != 5 {
		t.Errorf("talkback_idle_seconds = %v, want 5", got)
	}
	for _, v := range []string{"-1", "3601", ".nan"} {
		if _, err := loadText(t, rtcConfig("      talkback_idle_seconds: "+v+"\n")); err == nil {
			t.Errorf("talkback_idle_seconds %s accepted", v)
		}
	}
}

func TestWakeEngines(t *testing.T) {
	sherpa := "      encoder: e\n      decoder: d\n      joiner: j\n      tokens: t\n      keywords_file: k\n"
	livekit := "      engine: livekit\n      model: ambrosio.onnx\n      keyword: AMBROSIO\n"
	kws := minimalConfig + "    kws:\n      enabled: true\n"
	for name, tc := range map[string]struct {
		keys, engine string
		threshold    float32
		missing      string // the first file ValidateModelFiles asks for
	}{
		"sherpa by default": {sherpa, WakeEngineSherpa, 0.25, "model file e:"},
		"sherpa named":      {"      engine: sherpa\n" + sherpa, WakeEngineSherpa, 0.25, "model file e:"},
		"livekit":           {livekit, WakeEngineLivekit, 0.5, "model file ambrosio.onnx:"},
		"livekit threshold": {livekit + "      threshold: 0.4\n", WakeEngineLivekit, 0.4, "model file ambrosio.onnx:"},
	} {
		cfg, err := loadText(t, kws+tc.keys)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if k := cfg.Nodes[0].KWS; k.Engine != tc.engine || k.Threshold != tc.threshold {
			t.Errorf("%s: engine %q at %v, want %q at %v", name, k.Engine, k.Threshold, tc.engine, tc.threshold)
		}
		if err := cfg.ValidateModelFiles("wake-file", "room"); err == nil || !strings.Contains(err.Error(), tc.missing) {
			t.Errorf("%s: ValidateModelFiles = %v, want %q", name, err, tc.missing)
		}
	}
	for name, keys := range map[string]string{
		"another engine":            "      engine: porcupine\n" + sherpa,
		"livekit without a model":   "      engine: livekit\n      keyword: AMBROSIO\n",
		"livekit without a keyword": "      engine: livekit\n      model: ambrosio.onnx\n",
		"livekit with sherpa's":     livekit + "      keywords_file: k\n",
		"a model for sherpa":        sherpa + "      model: ambrosio.onnx\n",
	} {
		if _, err := loadText(t, kws+keys); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestASRFallbackNeedsTheWakePhrases(t *testing.T) {
	kws := "    kws:\n      enabled: true\n      encoder: e\n      decoder: d\n      joiner: j\n      tokens: t\n      keywords_file: k\n"
	fallback := "      asr_fallback:\n        enabled: true\n"
	if _, err := loadText(t, minimalConfig+kws+fallback); err == nil {
		t.Error("asr_fallback without verify.phrases accepted")
	}
	verify := "      verify:\n        enabled: true\n        phrases:\n          AMBROSIO: [ambrosio]\n"
	cfg, err := loadText(t, minimalConfig+kws+verify+fallback)
	if err != nil {
		t.Fatal(err)
	}
	want := ASRFallbackConfig{Enabled: true, MaxSeconds: 6, EndSilenceSeconds: 0.7, PreRollSeconds: 0.6, MinSpeechSeconds: 0.3}
	if got := cfg.Nodes[0].KWS.ASRFallback; got != want {
		t.Errorf("asr_fallback defaults: %+v, want %+v", got, want)
	}
	for _, bad := range []string{"max_seconds: 60", "end_silence_seconds: -1", "pre_roll_seconds: 9", "min_speech_seconds: .nan"} {
		if _, err := loadText(t, minimalConfig+kws+verify+fallback+"        "+bad+"\n"); err == nil {
			t.Errorf("asr_fallback %s accepted", bad)
		}
	}
	// The flat keys of before are refused, not ignored.
	if _, err := loadText(t, minimalConfig+kws+verify+"      asr_fallback: true\n"); err == nil {
		t.Error("asr_fallback: true (not a block) accepted")
	}
}

func TestLogLevelAndStateFile(t *testing.T) {
	cfg, err := loadText(t, minimalConfig)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogLevel != "info" || cfg.StateFile != "" {
		t.Errorf("defaults: log_level %q, state_file %q", cfg.LogLevel, cfg.StateFile)
	}
	if cfg, err = loadText(t, "log_level: debug\nstate_file: state.json\n"+minimalConfig); err != nil || cfg.LogLevel != "debug" || cfg.StateFile != "state.json" {
		t.Errorf("log_level debug, state_file: %+v, %v", cfg, err)
	}
	if _, err := loadText(t, "log_level: loud\n"+minimalConfig); err == nil {
		t.Error("log_level loud accepted")
	}
}

func TestSoundMeterSettings(t *testing.T) {
	cfg, err := loadText(t, minimalConfig+"    sound:\n      enabled: true\n      interval_ms: 500\n      quiet_db: -45\n      burst_db: 6\n")
	if err != nil {
		t.Fatal(err)
	}
	if s := cfg.Nodes[0].Sound; !s.Enabled || s.IntervalMs != 500 || s.QuietDB != -45 || s.BurstDB != 6 {
		t.Errorf("sound = %+v", s)
	}
	for _, bad := range []string{"interval_ms: 5", "interval_ms: 125", "interval_ms: 6000", "quiet_db: 3", "quiet_db: .nan", "burst_db: -1", "burst_db: 90"} {
		if _, err := loadText(t, minimalConfig+"    sound:\n      enabled: true\n      "+bad+"\n"); err == nil {
			t.Errorf("sound.%s accepted", bad)
		}
	}
}

func TestIgnoreQuieterBounds(t *testing.T) {
	for value, ok := range map[string]bool{"0": true, "12": true, "60": true, "-1": false, "61": false, ".nan": false} {
		_, err := loadText(t, minimalConfig+"    kws: {enabled: true, encoder: e, decoder: d, joiner: j, tokens: t, keywords_file: k, ignore_quieter_db: "+value+"}\n")
		if (err == nil) != ok {
			t.Errorf("ignore_quieter_db %s: %v", value, err)
		}
	}
}

func TestUnattendedNodesMustExist(t *testing.T) {
	cfg, err := loadText(t, "intercom:\n  unattended: [room]\n"+minimalConfig)
	if err != nil || len(cfg.Intercom.Unattended) != 1 {
		t.Fatalf("intercom = %+v, %v", cfg, err)
	}
	if _, err := loadText(t, "intercom:\n  unattended: [porch]\nplugins:\n  - id: porch\n    type: satellite\n"+minimalConfig); err != nil {
		t.Fatalf("a plugin's node was refused: %v", err)
	}
	if _, err := loadText(t, "intercom:\n  unattended: [rom]\n"+minimalConfig); err == nil {
		t.Fatal("a node that is not there was accepted")
	}
}

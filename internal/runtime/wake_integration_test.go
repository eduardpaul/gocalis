package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/ask"
	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/protocol"
	"gocalis/internal/wakematch"
	"gocalis/internal/webrtc"
)

// These tests run a node end to end on real models and synthesized speech,
// in real time. They need the models and a corpus made by tools/wakeeval:
//
//	GOCALIS_WAKE_MODELS=<dir holding the KWS, Moonshine-es and silero_vad models>
//	GOCALIS_WAKE_CORPUS=<dir written by `wakeeval gen`>
const (
	kwsModel = "sherpa-onnx-kws-zipformer-gigaspeech-3.3M-2024-01-01"
	asrModel = "sherpa-onnx-moonshine-base-es-quantized-2026-02-27"
)

type corpusClip struct {
	File, Kind, Text, Command string
	Voice                     int
}

type eventLog struct {
	mu     sync.Mutex
	events []protocol.Response
	ch     chan protocol.Response
}

func (e *eventLog) Publish(r protocol.Response) {
	e.mu.Lock()
	e.events = append(e.events, r)
	e.mu.Unlock()
	if r.Event == "wake" || r.Event == "wake_rejected" {
		e.ch <- r
	}
}

type recordingTTS struct {
	mu    sync.Mutex
	texts []string
}

func (t *recordingTTS) SynthesizeToStream(_ context.Context, text string, _ ai.JobOptions) (ai.AudioStream, error) {
	t.mu.Lock()
	t.texts = append(t.texts, text)
	t.mu.Unlock()
	return audionode.NewSliceSource(make([]int16, 1600), 16000), nil
}
func (t *recordingTTS) SynthesizeToFile(context.Context, string, string, ai.JobOptions) error {
	return nil
}
func (t *recordingTTS) Close() {}

func (t *recordingTTS) spoken() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.texts...)
}

type wakeHarness struct {
	t      *testing.T
	stub   *audionode.Stub
	events *eventLog
	tts    *recordingTTS
	cancel context.CancelFunc
	done   chan struct{}
}

func startWakeNode(t *testing.T, models string, kws config.KWSConfig) *wakeHarness {
	t.Helper()
	kws, global, asr := wakeModels(t, models, kws, "▁HE Y ▁A L F RE D @HEY_ALFRED\n")

	h := &wakeHarness{t: t, stub: &audionode.Stub{}, events: &eventLog{ch: make(chan protocol.Response, 8)}, tts: &recordingTTS{}, done: make(chan struct{})}
	b := brain.New(h.tts)
	nodeCfg := config.NodeConfig{NodeID: "door", Type: "rtc_stream"}
	nodeCfg.KWS = kws
	nodeCfg.RTCStream.ApiURL = "http://127.0.0.1:1984"
	nodeCfg.RTCStream.StreamName = "door"
	nodeCfg.RTCStream.EchoCancellation = true // the stub plays nothing back into the microphone
	rt := New(nodeCfg, global, h.events, b, ask.NewEngine(b, asr, nil, config.SpeakerIDConfig{}), 1)
	rt.newAudioNode = func(webrtc.Config) (audionode.AudioNode, error) { return h.stub, nil }
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() {
		defer close(h.done)
		rt.Run(ctx)
	}()
	// Wait for the node to be wired to the transport.
	deadline := time.Now().Add(30 * time.Second)
	for {
		h.stub.Emit(make([]float32, 320))
		if b.GetNodeHandle("door") != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("node did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Cleanup(func() {
		h.cancel()
		<-h.done
	})
	return h
}

// wakeModels completes kws with the models in models and, for sherpa's
// spotter, the given keywords, and loads the recognizer the turns use.
func wakeModels(t *testing.T, models string, kws config.KWSConfig, keywords string) (config.KWSConfig, *config.Config, ai.Transcriber) {
	t.Helper()
	kws.Enabled = true
	if kws.Engine != config.WakeEngineLivekit {
		kwFile := filepath.Join(t.TempDir(), "keywords.txt")
		if err := os.WriteFile(kwFile, []byte(keywords), 0o644); err != nil {
			t.Fatal(err)
		}
		kws.Encoder = filepath.Join(models, kwsModel, "encoder-epoch-12-avg-2-chunk-16-left-64.int8.onnx")
		kws.Decoder = filepath.Join(models, kwsModel, "decoder-epoch-12-avg-2-chunk-16-left-64.int8.onnx")
		kws.Joiner = filepath.Join(models, kwsModel, "joiner-epoch-12-avg-2-chunk-16-left-64.int8.onnx")
		kws.Tokens = filepath.Join(models, kwsModel, "tokens.txt")
		kws.KeywordsFile = kwFile
		kws.Threshold = 0.25
	}
	kws.AutoAsk = true
	kws.PostSpeechSilenceSeconds = 1.0
	if err := kws.Verify.Normalize(); err != nil {
		t.Fatal(err)
	}

	global := &config.Config{}
	global.Models.VAD.SileroOnnxPath = filepath.Join(models, "silero_vad.onnx")
	global.Models.VAD.Threshold = 0.5
	global.Models.ASR = config.ASRConfig{Engine: "moonshine", Language: "es",
		Encoder: filepath.Join(models, asrModel, "encoder_model.ort"),
		Decoder: filepath.Join(models, asrModel, "decoder_model_merged.ort"),
		Tokens:  filepath.Join(models, asrModel, "tokens.txt")}
	asr, err := ai.NewTranscriber(global.Models.ASR, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(asr.Close)
	return kws, global, asr
}

// play emits x in 20 ms chunks at the pace a transport delivers them.
func (h *wakeHarness) play(x []float32) {
	next := time.Now()
	for pos := 0; pos+320 <= len(x); pos += 320 {
		h.stub.Emit(x[pos : pos+320])
		next = next.Add(20 * time.Millisecond)
		time.Sleep(time.Until(next))
	}
}

// awaitWake keeps the room quiet until a wake event arrives.
func (h *wakeHarness) awaitWake(timeout time.Duration) (protocol.Response, bool) {
	deadline := time.Now().Add(timeout)
	silence := make([]float32, 320)
	for time.Now().Before(deadline) {
		select {
		case ev := <-h.events.ch:
			return ev, true
		default:
		}
		h.stub.Emit(silence)
		time.Sleep(20 * time.Millisecond)
	}
	return protocol.Response{}, false
}

func loadCorpus(t *testing.T) (string, string, []corpusClip) {
	models, corpus := os.Getenv("GOCALIS_WAKE_MODELS"), os.Getenv("GOCALIS_WAKE_CORPUS")
	if models == "" || corpus == "" {
		t.Skip("set GOCALIS_WAKE_MODELS and GOCALIS_WAKE_CORPUS to run the wake word integration tests")
	}
	f, err := os.Open(filepath.Join(corpus, "manifest.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var clips []corpusClip
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var c corpusClip
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		clips = append(clips, c)
	}
	return models, corpus, clips
}

func readClip(t *testing.T, corpus string, c corpusClip) []float32 {
	data, err := os.ReadFile(filepath.Join(corpus, c.File))
	if err != nil {
		t.Fatal(err)
	}
	pcm, _, err := audio.DecodeWAVPCM16(data)
	if err != nil {
		t.Fatal(err)
	}
	return audio.PCM16ToFloat(pcm)
}

func sameWords(a, b string) bool {
	return strings.Join(wakematch.Words(a), " ") == strings.Join(wakematch.Words(b), " ")
}

// "Hey Alfred, enciende la luz del salón" in one breath: the node skips its
// reply and hands on the command alone.
func TestWakeOneBreathHandsOnTheCommand(t *testing.T) {
	models, corpus, clips := loadCorpus(t)
	h := startWakeNode(t, models, config.KWSConfig{
		OneBreath:     true,
		VADGain:       true,
		Verify:        config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"HEY_ALFRED": {"hey alfred", "alfred"}}},
		WakeResponses: []string{"¿Qué desea?"},
	})
	tried := 0
	for _, c := range clips {
		if c.Kind != "wake_cmd" || c.Command != "enciende la luz del salón" {
			continue
		}
		tried++
		h.play(readClip(t, corpus, c))
		ev, ok := h.awaitWake(12 * time.Second)
		if !ok {
			t.Logf("voice %d: the spotter did not fire; trying the next voice", c.Voice)
			continue
		}
		if ev.Event != "wake" || !ev.AutoAsk || ev.Status != "success" {
			t.Fatalf("voice %d: event %+v", c.Voice, ev)
		}
		if !sameWords(ev.Text, c.Command) {
			t.Fatalf("voice %d: command handed on = %q, want %q", c.Voice, ev.Text, c.Command)
		}
		if spoken := h.tts.spoken(); len(spoken) != 0 {
			t.Fatalf("voice %d: the reply %q was spoken over the command", c.Voice, spoken)
		}
		return
	}
	t.Fatalf("the spotter fired on none of %d voices", tried)
}

// "Hey Alfred." then a pause: the node replies, then listens for the command.
func TestWakeAloneStillReplies(t *testing.T) {
	models, corpus, clips := loadCorpus(t)
	h := startWakeNode(t, models, config.KWSConfig{
		OneBreath:                  true,
		VADGain:                    true,
		AutoAskCaptureDelaySeconds: 0.2,
		Verify:                     config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"HEY_ALFRED": {"hey alfred", "alfred"}}},
		WakeResponses:              []string{"¿Qué desea?"},
	})
	var cmd corpusClip
	for _, c := range clips {
		if c.Kind == "cmd" && c.Command == "apaga todas las luces" && c.Voice == 0 {
			cmd = c
		}
	}
	for _, c := range clips {
		if c.Kind != "wake" || !strings.HasSuffix(c.Text, ".") {
			continue
		}
		before := len(h.tts.spoken())
		h.play(readClip(t, corpus, c))
		// Wait for the reply, which shows the wake word was taken, then speak.
		deadline := time.Now().Add(6 * time.Second)
		for len(h.tts.spoken()) == before && time.Now().Before(deadline) {
			h.play(make([]float32, 320))
		}
		if len(h.tts.spoken()) == before {
			t.Logf("voice %d: no reply (not detected or refused); trying the next voice", c.Voice)
			h.awaitWake(3 * time.Second) // drain a rejection
			continue
		}
		h.play(make([]float32, 16000/2))
		h.play(readClip(t, corpus, cmd))
		ev, ok := h.awaitWake(12 * time.Second)
		if !ok || ev.Event != "wake" || ev.Status != "success" {
			t.Fatalf("voice %d: event %+v (received %v)", c.Voice, ev, ok)
		}
		if !sameWords(ev.Text, cmd.Command) {
			t.Fatalf("voice %d: command = %q, want %q", c.Voice, ev.Text, cmd.Command)
		}
		return
	}
	t.Fatal("no voice's wake word was taken")
}

// A detection whose audio the recognizer does not write as the wake phrase is
// refused with a wake_rejected event, and no turn starts. The spotter almost
// never fires on the corpus's other speech (see docs/wake-word.md), so the
// test fires it on a real "Hey Alfred" and tells the check to expect a phrase
// the recognizer will not write: the runtime's refusal path, not the
// matching, is what is under test here (tools/wakeeval measures that).
func TestWakeRefusesWhatIsNotTheWakeWord(t *testing.T) {
	models, corpus, clips := loadCorpus(t)
	h := startWakeNode(t, models, config.KWSConfig{
		OneBreath: true,
		// Past its time the check accepts, and Moonshine takes over 3 s on a busy Pi.
		Verify: config.WakeVerifyConfig{Enabled: true, RejectEmpty: true, TimeoutSeconds: 15,
			Phrases: map[string][]string{"HEY_ALFRED": {"abracadabra"}}},
		WakeResponses: []string{"¿Qué desea?"},
	})
	for _, c := range clips {
		if c.Kind != "wake_cmd" || c.Command != "enciende la luz del salón" {
			continue
		}
		h.play(readClip(t, corpus, c))
		ev, ok := h.awaitWake(18 * time.Second)
		if !ok {
			t.Logf("voice %d: the spotter did not fire; trying the next voice", c.Voice)
			continue
		}
		if ev.Event != "wake_rejected" {
			t.Fatalf("voice %d: want wake_rejected, got %+v", c.Voice, ev)
		}
		if ev.Reason != string(ai.WakeNoMatch) && ev.Reason != string(ai.WakeEmpty) {
			t.Fatalf("voice %d: reason %q", c.Voice, ev.Reason)
		}
		// No turn: no reply, and no further event while the room is quiet.
		if late, ok := h.awaitWake(3 * time.Second); ok {
			t.Fatalf("voice %d: a turn followed the refusal: %+v", c.Voice, late)
		}
		if spoken := h.tts.spoken(); len(spoken) != 0 {
			t.Fatalf("voice %d: a refused wake word still got a reply: %q", c.Voice, spoken)
		}
		return
	}
	t.Fatal("the spotter fired on no voice")
}

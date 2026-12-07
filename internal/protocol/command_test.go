package protocol

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/intercom"
	"gocalis/internal/node"
	"gocalis/internal/plugin"
)

func TestResolveAudioFile(t *testing.T) {
	base := t.TempDir()
	e := &Executor{AudioBaseDir: base}

	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"empty", "", true},
		{"simple relative", "received_audio.wav", false},
		{"nested relative", "sub/clip.wav", false},
		{"parent traversal", "../secret.wav", true},
		{"deep traversal", "a/../../secret.wav", true},
		{"absolute outside", "/etc/passwd", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := e.resolveAudioFile(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got path %q", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.input, err)
			}
			baseAbs, _ := filepath.Abs(base)
			rel, relErr := filepath.Rel(baseAbs, got)
			if relErr != nil || rel == ".." || filepath.IsAbs(rel) {
				t.Fatalf("resolved path %q escaped base %q", got, baseAbs)
			}
		})
	}
}

// Validate gates Execute, so every dispatched action must be accepted here or
// it is unreachable over the API.
func TestValidateIntercomActions(t *testing.T) {
	tests := []struct {
		name    string
		req     Request
		wantErr bool
	}{
		{"intercom node_ids", Request{Action: "intercom", NodeIDs: []string{"a", "b"}}, false},
		{"intercom single node", Request{Action: "intercom", NodeIDs: []string{"a"}}, true},
		{"intercom empty node id", Request{Action: "intercom", NodeIDs: []string{"a", ""}}, true},
		{"intercom with duration", Request{Action: "intercom", NodeIDs: []string{"a", "b"}, DurationSeconds: 30}, false},
		{"intercom negative duration", Request{Action: "intercom", NodeIDs: []string{"a", "b"}, DurationSeconds: -1}, true},
		{"intercom too many nodes", Request{Action: "intercom", NodeIDs: make([]string, intercom.MaxParticipants+1)}, true},
		{"intercom_leave", Request{Action: "intercom_leave", NodeID: "a"}, false},
		{"intercom_leave without node", Request{Action: "intercom_leave"}, true},
		{"intercom_stop", Request{Action: "intercom_stop", NodeID: "a"}, false},
		{"intercom_stop without node", Request{Action: "intercom_stop"}, true},
		{"tts in call for the node", Request{Action: "tts", NodeID: "a", Text: "hi", CallMode: "node"}, false},
		{"tts in call for all", Request{Action: "tts", NodeID: "a", Text: "hi", CallMode: "all"}, false},
		{"tts unknown call mode", Request{Action: "tts", NodeID: "a", Text: "hi", CallMode: "everyone"}, true},
		{"ask in call", Request{Action: "ask", NodeID: "a", CallMode: "node"}, false},
		{"ask in call for all", Request{Action: "ask", NodeID: "a", CallMode: "all"}, true},
		{"plugin command", Request{Action: "plugin", Plugin: "tg", Command: "call", NodeID: "a", Args: []byte(`{"ring_seconds":30}`)}, false},
		{"plugin command without args", Request{Action: "plugin", Plugin: "tg", Command: "hangup"}, false},
		{"plugin without command", Request{Action: "plugin", Plugin: "tg"}, true},
		{"plugin without plugin", Request{Action: "plugin", Command: "call"}, true},
		{"plugin args not an object", Request{Action: "plugin", Plugin: "tg", Command: "call", Args: []byte(`[1]`)}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// An omitted capture_delay_seconds takes the node's configured default; an
// explicit value (including 0) always wins.
func TestExecutorAskConfigCaptureDelay(t *testing.T) {
	b := brain.New(nil)
	cfg := config.NodeConfig{NodeID: "door"}
	cfg.KWS.AutoAskCaptureDelaySeconds = 0.8
	b.RegisterNode("door", &brain.NodeHandle{Node: node.NewPhysicalNode("door", "rtc_stream"), Audio: &audionode.Stub{}, Config: cfg})
	e := &Executor{Brain: b}

	zero, one := 0.0, 1.0
	tests := []struct {
		name string
		req  Request
		want float64
	}{
		{"omitted uses node default", Request{NodeID: "door"}, 0.8},
		{"explicit zero wins", Request{NodeID: "door", CaptureDelaySeconds: &zero}, 0},
		{"explicit value wins", Request{NodeID: "door", CaptureDelaySeconds: &one}, 1},
		{"unknown node", Request{NodeID: "nope"}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := e.AskConfig(tc.req).CaptureDelaySeconds; got != tc.want {
				t.Fatalf("CaptureDelaySeconds = %v, want %v", got, tc.want)
			}
		})
	}
}

// recorder collects what the executor publishes.
type recorder struct {
	mu     sync.Mutex
	events []Response
}

func (r *recorder) Publish(ev Response) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *recorder) last(t *testing.T) Response {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.events) == 0 {
		t.Fatal("nothing was published")
	}
	return r.events[len(r.events)-1]
}

// knock is a plugin type for the test: "knock" reports on the node it names,
// if it is told how many times.
type knock struct{ host plugin.Host }

func init() {
	plugin.Register("knock", func(_ config.PluginConfig, host plugin.Host) (plugin.Plugin, error) {
		return &knock{host: host}, nil
	})
}

func (k *knock) Run(ctx context.Context) error { <-ctx.Done(); return nil }
func (k *knock) Status() plugin.Status         { return plugin.Status{Ready: true} }
func (k *knock) Command(_ context.Context, cmd plugin.Command) error {
	if cmd.Name != "knock" {
		return fmt.Errorf("unknown command: %s", cmd.Name)
	}
	var args struct {
		Times int `json:"times"`
	}
	if err := cmd.Decode(&args); err != nil {
		return err
	}
	if args.Times < 1 {
		return fmt.Errorf("knock at least once")
	}
	k.host.Emit(plugin.Event{Name: "knock_heard", NodeID: cmd.NodeID, Status: "success", Data: map[string]any{"times": args.Times}})
	return nil
}

// A "plugin" request reaches the plugin it names; the plugin's events go out
// marked with its id, and so does the error for a command it refuses.
func TestExecutorRunsPluginCommands(t *testing.T) {
	b := brain.New(nil)
	b.RegisterNode("door", &brain.NodeHandle{Node: node.NewPhysicalNode("door", "rtc_stream"), Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "door"}})
	out := &recorder{}
	e := &Executor{Brain: b, Publisher: out}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Without plugins the request is refused.
	e.Execute(ctx, Request{Action: "plugin", Plugin: "bell", Command: "knock", NodeID: "door"})
	if ev := out.last(t); ev.Event != "error" || ev.Plugin != "bell" {
		t.Fatalf("expected an error for the unknown plugin, got %+v", ev)
	}

	if err := e.StartPlugins(ctx, []config.PluginConfig{{ID: "bell", Type: "knock"}}, nil); err != nil {
		t.Fatal(err)
	}

	e.Execute(ctx, Request{Action: "plugin", Plugin: "bell", Command: "knock", NodeID: "door", Args: []byte(`{"times":2}`)})
	if ev := out.last(t); ev.Event != "knock_heard" || ev.Plugin != "bell" || ev.NodeID != "door" || ev.Status != "success" || ev.Data["times"] != 2 {
		t.Fatalf("unexpected plugin event: %+v", ev)
	}

	e.Execute(ctx, Request{Action: "plugin", Plugin: "bell", Command: "knock", NodeID: "garden"})
	if ev := out.last(t); ev.Event != "error" || ev.Plugin != "bell" || ev.NodeID != "garden" || !strings.Contains(ev.Message, "at least once") {
		t.Fatalf("expected the refusal as an error event, got %+v", ev)
	}

	cancel()
	e.Plugins.Wait()
}

// fakeASR records what it is asked to transcribe; each job is a word of its own.
type fakeASR struct {
	samples int
	rate    int
	prio    int
	jobs    int
}

func (f *fakeASR) TranscribeSamples(_ context.Context, samples []float32, rate int, opts ai.JobOptions) (string, error) {
	f.samples, f.rate, f.prio = f.samples+len(samples), rate, opts.Priority
	f.jobs++
	return []string{"apaga la calefacción", " y enciende ", "", "la luz"}[(f.jobs-1)%4], nil
}
func (f *fakeASR) TranscribeFile(context.Context, string, ai.JobOptions) (string, error) {
	return "", fmt.Errorf("no files here")
}
func (f *fakeASR) CreateStream() (ai.TranscriptionStream, error) {
	return nil, fmt.Errorf("no streams")
}
func (f *fakeASR) Close() {}

func TestExecutorTranscribesInlineAudio(t *testing.T) {
	ogg, err := os.ReadFile("../audio/testdata/tone-mono.ogg")
	if err != nil {
		t.Fatal(err)
	}
	asr := &fakeASR{}
	out := &recorder{}
	e := &Executor{ASREngine: asr, Publisher: out}
	ctx := context.Background()

	// a Telegram voice note (Ogg Opus): decoded in memory, answered with its context_id
	e.Execute(ctx, Request{Action: "asr", NodeID: "telegram_voice", ContextID: "v-1", Priority: -1, AudioBase64: base64.StdEncoding.EncodeToString(ogg)})
	ev := out.last(t)
	if ev.Event != "asr_completed" || ev.ContextID != "v-1" || ev.NodeID != "telegram_voice" || ev.Text != "apaga la calefacción" {
		t.Fatalf("unexpected answer: %+v", ev)
	}
	if asr.rate != 48000 || asr.samples < 47000 || asr.samples > 49000 || asr.prio != -1 {
		t.Fatalf("transcriber got %d samples at %d Hz, priority %d", asr.samples, asr.rate, asr.prio)
	}

	// what cannot be decoded is an error that names the request
	e.Execute(ctx, Request{Action: "asr", NodeID: "telegram_voice", ContextID: "v-2", AudioBase64: base64.StdEncoding.EncodeToString([]byte("not audio"))})
	if ev := out.last(t); ev.Event != "error" || ev.ContextID != "v-2" || !strings.Contains(ev.Message, "unknown audio format") {
		t.Fatalf("expected an error for v-2, got %+v", ev)
	}
	e.Execute(ctx, Request{Action: "asr", NodeID: "telegram_voice", ContextID: "v-3", AudioBase64: "%%%"})
	if ev := out.last(t); ev.Event != "error" || ev.ContextID != "v-3" {
		t.Fatalf("expected an error for v-3, got %+v", ev)
	}

	// one source, not both nor none
	// 20 s of WAV: three jobs (at most 8 s each) at the request's priority, their words joined
	asr.samples, asr.jobs = 0, 0
	long := make([]int16, 20*16000)
	e.Execute(ctx, Request{Action: "asr", NodeID: "telegram_voice", ContextID: "v-4", Priority: -1, AudioBase64: base64.StdEncoding.EncodeToString(audio.EncodeWAVPCM16(long, 16000))})
	if ev := out.last(t); ev.Text != "apaga la calefacción y enciende" || asr.jobs != 3 || asr.samples != len(long) {
		t.Fatalf("got %q from %d jobs over %d samples", ev.Text, asr.jobs, asr.samples)
	}

	if err := (Request{Action: "asr", NodeID: "x"}).Validate(); err == nil {
		t.Fatal("asr without audio was accepted")
	}
	if err := (Request{Action: "asr", NodeID: "x", AudioFile: "a.wav", AudioBase64: "AAAA"}).Validate(); err == nil {
		t.Fatal("asr with both audio_file and audio_base64 was accepted")
	}
}

func TestExecutorSwitchesTheWakeWord(t *testing.T) {
	b := brain.New(nil)
	room := &brain.NodeHandle{Node: node.NewPhysicalNode("living_room", "local"), Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "living_room", KWS: config.KWSConfig{Enabled: true}}}
	kitchen := &brain.NodeHandle{Node: node.NewPhysicalNode("kitchen", "local"), Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "kitchen", KWS: config.KWSConfig{Enabled: true}}}
	door := &brain.NodeHandle{Node: node.NewPhysicalNode("front_door", "rtc_stream"), Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "front_door"}}
	for _, h := range []*brain.NodeHandle{room, kitchen, door} {
		b.RegisterNode(h.Node.NodeID, h)
	}
	out := &recorder{}
	e := &Executor{Brain: b, Publisher: out}
	ctx := context.Background()
	off, on := false, true

	if !room.WakeOn() || door.WakeOn() {
		t.Fatal("at start: the configured wake words are on, a node without one is off")
	}
	e.Execute(ctx, Request{Action: "wake", NodeID: "living_room", Enabled: &off})
	if ev := out.last(t); ev.Event != "wake_state" || ev.NodeID != "living_room" || ev.Enabled == nil || *ev.Enabled {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if room.WakeOn() || !kitchen.WakeOn() {
		t.Fatal("only the living room is off")
	}
	for _, n := range b.ListNodes() {
		want := map[string]*bool{"living_room": &off, "kitchen": &on, "front_door": nil}[n.NodeID]
		if (want == nil) != (n.Wake == nil) || (want != nil && *want != *n.Wake) {
			t.Fatalf("ListNodes: %s wake %v", n.NodeID, n.Wake)
		}
	}

	// all: every node that has a wake word, one event each
	before := len(out.events)
	e.Execute(ctx, Request{Action: "wake", NodeID: "all", Enabled: &on})
	if got := len(out.events) - before; got != 2 || !room.WakeOn() || !kitchen.WakeOn() {
		t.Fatalf("all: %d events, living_room %v, kitchen %v", got, room.WakeOn(), kitchen.WakeOn())
	}

	// refused: a node without a wake word, an unknown node, no enabled
	e.Execute(ctx, Request{Action: "wake", NodeID: "front_door", Enabled: &on})
	if ev := out.last(t); ev.Event != "error" || !strings.Contains(ev.Message, "no wake word") || door.WakeOn() {
		t.Fatalf("front_door: %+v", ev)
	}
	e.Execute(ctx, Request{Action: "wake", NodeID: "garage", Enabled: &off})
	if ev := out.last(t); ev.Event != "error" || !strings.Contains(ev.Message, "unknown node") {
		t.Fatalf("garage: %+v", ev)
	}
	if err := (Request{Action: "wake", NodeID: "living_room"}).Validate(); err == nil {
		t.Fatal("wake without enabled was accepted")
	}
	// all, with no node up that has a wake word: answered, not ignored
	empty := &Executor{Brain: brain.New(nil), Publisher: out}
	empty.Execute(ctx, Request{Action: "wake", NodeID: "all", Enabled: &off})
	if ev := out.last(t); ev.Event != "error" {
		t.Fatalf("all without nodes: %+v", ev)
	}
}

func TestExecutorSwitchesTheSoundMeter(t *testing.T) {
	b := brain.New(nil)
	yard := &brain.NodeHandle{Node: node.NewPhysicalNode("camara-patio-trasero", "rtc_stream"), Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "camara-patio-trasero", Sound: config.SoundConfig{Enabled: true}}}
	door := &brain.NodeHandle{Node: node.NewPhysicalNode("front_door", "rtc_stream"), Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "front_door"}}
	for _, h := range []*brain.NodeHandle{yard, door} {
		b.RegisterNode(h.Node.NodeID, h)
	}
	out := &recorder{}
	e := &Executor{Brain: b, Publisher: out}
	ctx := context.Background()
	off, on := false, true
	now := time.Now().UnixMilli()

	if yard.SoundOn(now) {
		t.Fatal("off until it is asked for")
	}
	e.Execute(ctx, Request{Action: "sound", NodeID: "camara-patio-trasero", Enabled: &on})
	if ev := out.last(t); ev.Event != "sound_state" || ev.Enabled == nil || !*ev.Enabled || ev.Seconds != 600 {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if !yard.SoundOn(now) || !yard.SoundOn(now+590_000) || yard.SoundOn(now+610_000) {
		t.Fatal("on for the default 10 min")
	}
	e.Execute(ctx, Request{Action: "sound", NodeID: "camara-patio-trasero", Enabled: &on, Seconds: 30})
	if yard.SoundOn(now + 40_000) {
		t.Fatal("sent again, it starts over: 30 s")
	}
	e.Execute(ctx, Request{Action: "sound", NodeID: "camara-patio-trasero", Enabled: &off})
	if ev := out.last(t); ev.Event != "sound_state" || *ev.Enabled || yard.SoundOn(now) {
		t.Fatalf("off: %+v", ev)
	}
	e.Execute(ctx, Request{Action: "sound", NodeID: "front_door", Enabled: &on})
	if ev := out.last(t); ev.Event != "error" || !strings.Contains(ev.Message, "no sound meter") || door.SoundOn(now) {
		t.Fatalf("front_door: %+v", ev)
	}
	if err := (Request{Action: "sound", NodeID: "x", Enabled: &on, Seconds: 5 * 3600}).Validate(); err == nil {
		t.Fatal("5 h accepted")
	}
}

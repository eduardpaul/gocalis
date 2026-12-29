package protocol

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	"gocalis/internal/taskgroup"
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
		{"intercom single node with wait", Request{Action: "intercom", NodeIDs: []string{"a"}, Wait: true}, false},
		{"intercom single node with wait_seconds only", Request{Action: "intercom", NodeIDs: []string{"a"}, WaitSeconds: 30}, true},
		{"intercom negative wait_seconds", Request{Action: "intercom", NodeIDs: []string{"a"}, Wait: true, WaitSeconds: -1}, true},
		{"intercom too many nodes", Request{Action: "intercom", NodeIDs: make([]string, intercom.MaxParticipants+1)}, true},
		{"intercom_leave", Request{Action: "intercom_leave", NodeID: "a"}, false},
		{"intercom_leave without node", Request{Action: "intercom_leave"}, true},
		{"intercom_extend", Request{Action: "intercom_extend", NodeID: "a", DurationSeconds: 300}, false},
		{"intercom_extend without node", Request{Action: "intercom_extend", DurationSeconds: 300}, true},
		{"intercom_extend negative", Request{Action: "intercom_extend", NodeID: "a", DurationSeconds: -1}, true},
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

// wakeNode is a registered node handle, with or without a wake word.
func wakeNode(b *brain.Brain, id string, hasWake bool) *brain.NodeHandle {
	cfg := config.NodeConfig{NodeID: id}
	cfg.KWS.Enabled = hasWake
	h := &brain.NodeHandle{Node: node.NewPhysicalNode(id, "local"), Audio: &audionode.Stub{}, Config: cfg}
	b.RegisterNode(id, h)
	return h
}

func set(nodeID, settings string) Request {
	return Request{Action: "set", NodeID: nodeID, Settings: json.RawMessage(settings)}
}

func TestExecutorSetsTheWakeWord(t *testing.T) {
	b := brain.New(nil)
	room := wakeNode(b, "living_room", true)
	kitchen := wakeNode(b, "kitchen", true)
	door := wakeNode(b, "front_door", false)
	out := &recorder{}
	e := &Executor{Brain: b, Publisher: out}
	ctx := context.Background()

	if !room.WakeOn() || door.WakeOn() {
		t.Fatal("at start: the configured wake words are on, a node without one is off")
	}
	e.Execute(ctx, set("living_room", `{"wake": false}`))
	ev := out.last(t)
	if ev.Event != "settings_changed" || ev.NodeID != "living_room" || ev.Settings == nil || ev.Settings.Wake == nil || *ev.Settings.Wake {
		t.Fatalf("unexpected event: %+v", ev)
	}
	// The event says which retained state it changed; transports go by that.
	if ev.StateKey != "node/living_room" {
		t.Fatalf("state key %q", ev.StateKey)
	}
	if room.WakeOn() || !kitchen.WakeOn() {
		t.Fatal("only the living room is off")
	}
	for _, n := range b.ListNodes() {
		want, has := map[string]bool{"living_room": false, "kitchen": true}[n.NodeID]
		if has != (n.Settings.Wake != nil) || (has && want != *n.Settings.Wake) {
			t.Fatalf("ListNodes: %s settings %+v", n.NodeID, n.Settings)
		}
	}

	// all: every node that has a wake word, one event each
	before := len(out.events)
	e.Execute(ctx, set("all", `{"wake": true}`))
	if got := len(out.events) - before; got != 2 || !room.WakeOn() || !kitchen.WakeOn() {
		t.Fatalf("all: %d events, living_room %v, kitchen %v", got, room.WakeOn(), kitchen.WakeOn())
	}

	// refused: a node without a wake word, an unknown node, no or unknown settings
	e.Execute(ctx, set("front_door", `{"wake": true}`))
	if ev := out.last(t); ev.Event != "error" || !strings.Contains(ev.Message, "no wake word") || door.WakeOn() {
		t.Fatalf("front_door: %+v", ev)
	}
	e.Execute(ctx, set("garage", `{"wake": false}`))
	if ev := out.last(t); ev.Event != "error" || !strings.Contains(ev.Message, "unknown node") {
		t.Fatalf("garage: %+v", ev)
	}
	for name, req := range map[string]Request{
		"no settings":      {Action: "set", NodeID: "living_room"},
		"empty settings":   set("living_room", `{}`),
		"unknown setting":  set("living_room", `{"wake": false, "volume": 3}`),
		"not an object":    set("living_room", `true`),
		"no node":          set("", `{"wake": false}`),
		"the old command":  {Action: "wake", NodeID: "living_room"},
		"wake not boolean": set("living_room", `{"wake": "off"}`),
	} {
		if err := req.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// all, with no node that has a wake word: answered, not ignored
	empty := &Executor{Brain: brain.New(nil), Publisher: out}
	empty.Execute(ctx, set("all", `{"wake": false}`))
	if ev := out.last(t); ev.Event != "error" {
		t.Fatalf("all without nodes: %+v", ev)
	}
}

// A setting is kept by node id: it is taken before the node is up, the node
// starts with it, and it is still there when the node comes back.
func TestSetBeforeTheNodeIsUp(t *testing.T) {
	b := brain.New(nil)
	b.Declare("camera", true)
	out := &recorder{}
	e := &Executor{Brain: b, Publisher: out, Tasks: taskgroup.New(context.Background(), 4)}
	defer e.Tasks.Close()

	// Submit runs a control command before it returns.
	if err := e.Submit(set("camera", `{"wake": false}`)); err != nil {
		t.Fatal(err)
	}
	if ev := out.last(t); ev.Event != "settings_changed" || ev.Settings.Wake == nil || *ev.Settings.Wake {
		t.Fatalf("set before the node is up: %+v", ev)
	}
	state, ok := e.State("node/camera")
	if status := state.(brain.NodeStatus); !ok || status.Ready || *status.Settings.Wake {
		t.Fatalf("state before the node is up: %+v", state)
	}

	camera := wakeNode(b, "camera", true)
	if camera.WakeOn() {
		t.Fatal("the node did not start with what was set")
	}
	if state, _ := e.State("node/camera"); !state.(brain.NodeStatus).Ready {
		t.Fatalf("state with the node up: %+v", state)
	}
	b.UnregisterNode("camera")
	if again := wakeNode(b, "camera", true); again.WakeOn() {
		t.Fatal("the setting was lost when the node came back")
	}

	// Off then on, in the order sent: on.
	for _, v := range []string{`{"wake": false}`, `{"wake": true}`} {
		if err := e.Submit(set("camera", v)); err != nil {
			t.Fatal(err)
		}
	}
	if h := b.GetNodeHandle("camera"); !h.WakeOn() {
		t.Fatal("off then on ended off")
	}
}

func TestRetainedStates(t *testing.T) {
	b := brain.New(nil)
	wakeNode(b, "living_room", true)
	e := &Executor{Brain: b, Publisher: &recorder{}}
	if keys := e.StateKeys(); !slices.Equal(keys, []string{"intercom", "node/living_room"}) {
		t.Fatalf("state keys %v", keys)
	}
	calls, ok := e.State("intercom")
	if data, _ := json.Marshal(calls); !ok || string(data) != `{"calls":[]}` {
		t.Fatalf("intercom state %s", data)
	}
	node, ok := e.State("node/living_room")
	if data, _ := json.Marshal(node); !ok || string(data) != `{"node_id":"living_room","ready":true,"settings":{"wake":true}}` {
		t.Fatalf("node state %s", data)
	}
	if _, ok := e.State("node/garage"); ok {
		t.Fatal("a state for a node there is not")
	}
	if e.OfflineState("node/living_room") != nil {
		t.Fatal("a node keeps a retained state with gocalis gone")
	}
	if !slices.Contains(Actions(), "set") || slices.Contains(Actions(), "wake") {
		t.Fatalf("actions %v", Actions())
	}
	// Every command of the table is one Validate knows.
	for _, name := range Actions() {
		if err := (Request{Action: name}).Validate(); err != nil && strings.Contains(err.Error(), "unknown action") {
			t.Errorf("action %q is in the table but Validate does not know it", name)
		}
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

// An intercom request with wait_tone reaches the engine, and the events tell
// who is still being rung.
func TestIntercomRequestWithWaitTone(t *testing.T) {
	var req Request
	if err := json.Unmarshal([]byte(`{"action": "intercom", "node_ids": ["front_door", "telegram"], "wait_tone": true}`), &req); err != nil {
		t.Fatal(err)
	}
	if !req.WaitTone {
		t.Fatal("wait_tone was not read")
	}

	b := brain.New(nil)
	doorNode := node.NewPhysicalNode("front_door", "local")
	rang := make(chan struct{})
	var once sync.Once
	doorNode.OnStateChanged(func(_, now node.NodeState) {
		if now == node.StateSpeaking {
			once.Do(func() { close(rang) })
		}
	})
	b.RegisterNode("front_door", &brain.NodeHandle{Node: doorNode, Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "front_door"}})
	b.RegisterNode("telegram", &brain.NodeHandle{Node: node.NewPhysicalNode("telegram", "phone"), Audio: &audionode.PhoneStub{}, Config: config.NodeConfig{NodeID: "telegram"}})
	out := &recorder{}
	e := NewExecutor(t.Context(), b, nil, nil, out, config.SpeakerIDConfig{}, config.IntercomConfig{})
	t.Cleanup(e.IntercomEngine.Shutdown)
	if err := e.Submit(req); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		out.mu.Lock()
		i := slices.IndexFunc(out.events, func(ev Response) bool { return ev.Event == "intercom_ringing" })
		var ringing Response
		if i >= 0 {
			ringing = out.events[i]
		}
		out.mu.Unlock()
		if i >= 0 {
			if !slices.Equal(ringing.RingingIDs, []string{"telegram"}) || !slices.Equal(ringing.NodeIDs, []string{"front_door", "telegram"}) {
				t.Fatalf("ringing event = %+v", ringing)
			}
			if data, _ := json.Marshal(ringing); !strings.Contains(string(data), `"ringing_ids":["telegram"]`) {
				t.Fatalf("ringing event on the wire: %s", data)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no intercom_ringing event")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The door plays the ring-back tone while the group is rung.
	select {
	case <-rang:
	case <-time.After(3 * time.Second):
		t.Fatal("the door did not ring back")
	}
}

// A door waits alone for an answer: "wait" and "wait_seconds" reach the engine,
// and the events say how long it still waits.
func TestIntercomRequestToWaitAlone(t *testing.T) {
	var req Request
	if err := json.Unmarshal([]byte(`{"action": "intercom", "node_ids": ["front_door"], "wait": true, "wait_seconds": 30}`), &req); err != nil {
		t.Fatal(err)
	}
	if !req.Wait || req.WaitSeconds != 30 {
		t.Fatalf("request = %+v", req)
	}

	b := brain.New(nil)
	b.RegisterNode("front_door", &brain.NodeHandle{Node: node.NewPhysicalNode("front_door", "local"), Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "front_door"}})
	out := &recorder{}
	e := NewExecutor(t.Context(), b, nil, nil, out, config.SpeakerIDConfig{}, config.IntercomConfig{})
	t.Cleanup(e.IntercomEngine.Shutdown)
	if err := e.Submit(Request{Action: "intercom", NodeIDs: []string{"front_door"}}); err == nil {
		t.Fatal("a single node without wait was accepted")
	}
	if err := e.Submit(req); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		out.mu.Lock()
		i := slices.IndexFunc(out.events, func(ev Response) bool { return ev.Event == "intercom_ringing" })
		var ringing Response
		if i >= 0 {
			ringing = out.events[i]
		}
		out.mu.Unlock()
		if i >= 0 {
			if !slices.Equal(ringing.NodeIDs, []string{"front_door"}) || ringing.WaitRemainingSeconds < 29 || ringing.WaitRemainingSeconds > 30 {
				t.Fatalf("ringing event = %+v", ringing)
			}
			if data, _ := json.Marshal(ringing); !strings.Contains(string(data), `"wait_remaining_seconds":`) {
				t.Fatalf("ringing event on the wire: %s", data)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no intercom_ringing event")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if calls := e.IntercomEngine.Calls(); len(calls) != 1 || !calls[0].Ringing {
		t.Fatalf("calls = %+v", calls)
	}
}

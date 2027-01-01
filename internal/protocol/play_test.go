package protocol

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
)

// realtime takes as long over a sound as it lasts.
type realtime struct{ audionode.Stub }

func (*realtime) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	for {
		chunk, err := src.ReadPCM16(ctx, src.SampleRate()/10)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-time.After(time.Duration(len(chunk)) * time.Second / time.Duration(src.SampleRate())):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// home is an executor with a kitchen and a bedroom, on a virtual clock. do sends
// a command as a program does: as JSON.
type home struct {
	*Executor
	t   *testing.T
	out *recorder
}

func atHome(t *testing.T, test func(h home)) {
	synctest.Test(t, func(t *testing.T) {
		out := &recorder{}
		b := brain.New(shortTTS{})
		e := NewExecutor(context.Background(), b, nil, nil, out, config.SpeakerIDConfig{}, config.IntercomConfig{})
		defer e.Tasks.Close()
		defer e.Playbacks.Close()
		for _, id := range []string{"kitchen", "bedroom"} {
			b.RegisterNode(id, &brain.NodeHandle{Audio: &realtime{}, Config: config.NodeConfig{NodeID: id}})
			defer b.UnregisterNode(id)
		}
		test(home{e, t, out})
	})
}

func (h home) do(action string, request any) {
	h.t.Helper()
	data, err := json.Marshal(request)
	if err != nil {
		h.t.Fatal(err)
	}
	req := Request{Action: action}
	if err := json.Unmarshal(data, &req); err != nil {
		h.t.Fatal(err)
	}
	if err := h.Submit(req); err != nil {
		h.t.Fatalf("%s: %v", action, err)
	}
	synctest.Wait()
}

// told lists the events of a request, and forgets every event.
func (h home) told(requestID string) (names []string, last Response) {
	h.out.mu.Lock()
	defer h.out.mu.Unlock()
	for _, ev := range h.out.events {
		if ev.RequestID == requestID {
			names, last = append(names, ev.Event), ev
		}
	}
	h.out.events = nil
	return names, last
}

func (h home) playing() int {
	h.t.Helper()
	v, _ := h.State("playbacks")
	var state struct {
		Playbacks []struct {
			RequestID string `json:"request_id"`
			State     string `json:"state"`
		} `json:"playbacks"`
	}
	data, _ := json.Marshal(v)
	if err := json.Unmarshal(data, &state); err != nil {
		h.t.Fatal(err)
	}
	return len(state.Playbacks)
}

type object = map[string]any

var bell = object{"audio_base64": base64.StdEncoding.EncodeToString(audio.EncodeWAVPCM16(make([]int16, 16000), 16000))}

// The alarm of another program: it rings until the person says "stop", and the
// program stops what the person said it over, not what it believes is on.
func TestAnAlarmFromAnotherProgram(t *testing.T) {
	atHome(t, func(h home) {
		h.do("play", object{"request_id": "alarm-7", "node_id": "kitchen", "role": "alert", "items": []any{bell, object{"text": "the pasta"}}, "loop": object{"pause_seconds": 1}, "max_seconds": 300})
		names, ev := h.told("alarm-7")
		if !slices.Equal(names, []string{"play_waiting", "play_started"}) || ev.PlaybackID == "" || ev.Role != "alert" || ev.NodeID != "kitchen" {
			t.Fatalf("%v, last %+v", names, ev)
		}
		if h.playing() != 1 {
			t.Fatal("the alarm is not in the retained state")
		}
		time.Sleep(20 * time.Second)

		// Somebody says the wake word and "stop".
		c := h.Brain.Detect(h.Brain.GetNodeHandle("kitchen"), false, false)
		if c.Over == nil || c.Over.PlaybackID != ev.PlaybackID || c.Over.RequestID != "alarm-7" {
			t.Fatalf("the wake word was said over %+v", c.Over)
		}
		c.Await()
		c.End()
		h.do("stop", object{"request_id": "s1", "conversation_id": c.ID})
		if _, ev := h.told("s1"); ev.Event != "stop_completed" || !*ev.Stopped || !slices.Equal(ev.NodeIDs, []string{"kitchen"}) {
			t.Fatalf("stop: %+v", ev)
		}
		h.do("conversation_end", object{"conversation_id": c.ID})
		if h.playing() != 0 {
			t.Fatal("the alarm still plays")
		}
		// Once more: there is nothing left of it.
		h.do("stop", object{"request_id": "s2", "conversation_id": c.ID})
		if _, ev := h.told("s2"); ev.Event != "stop_completed" || *ev.Stopped {
			t.Fatalf("second stop: %+v", ev)
		}
		h.do("stop", object{"request_id": "s3", "conversation_id": "another"})
		if _, ev := h.told("s3"); ev.Event != "error" {
			t.Fatalf("stop by an unknown conversation: %+v", ev)
		}
	})
}

// Each program hears what came of its own request.
func TestRequestsOfTwoPrograms(t *testing.T) {
	atHome(t, func(h home) {
		h.do("tts", object{"request_id": "a", "node_id": "kitchen", "text": "one"})
		h.do("tts", object{"request_id": "b", "node_id": "kitchen", "text": "two"})
		h.do("play", object{"request_id": "c", "node_id": "kitchen", "items": []any{bell}})
		h.do("play", object{"request_id": "d", "node_id": "garage", "items": []any{bell}})
		h.do("tts", object{"request_id": "e", "node_id": "garage", "text": "three"})
		time.Sleep(10 * time.Second)
		synctest.Wait()
		h.out.mu.Lock()
		events := slices.Clone(h.out.events)
		h.out.mu.Unlock()
		got := map[string][]string{}
		for _, ev := range events {
			got[ev.RequestID] = append(got[ev.RequestID], ev.Event+" "+ev.Status+" "+ev.Reason)
		}
		for id, want := range map[string][]string{
			"a": {"tts_completed success "},
			"b": {"tts_completed success "},
			"c": {"play_waiting success ", "play_started success ", "play_completed success "},
			"d": {"play_waiting success ", "play_completed unavailable not_ready"},
			"e": {"error error "},
		} {
			if !slices.Equal(got[id], want) {
				t.Errorf("request %s: %q, want %q", id, got[id], want)
			}
		}
		if len(got) != 5 {
			t.Errorf("events of other requests: %v", got)
		}
	})
}

// Without a layer a stop ends the topmost of what sounds.
func TestStopByLayer(t *testing.T) {
	atHome(t, func(h home) {
		alarm := object{"request_id": "alarm", "node_id": "kitchen", "role": "alert", "items": []any{bell}, "loop": object{}}
		speech := object{"request_id": "speech", "node_id": "kitchen", "items": []any{bell, bell, bell, bell, bell}}
		for _, c := range []struct {
			stop          object
			alarm, speech bool // what goes on
		}{
			{object{}, false, true},
			{object{"layer": "announcement"}, true, false},
			{object{"layer": "media"}, true, true},
			{object{"layer": "all"}, false, false},
		} {
			h.do("play", alarm)
			h.do("play", speech)
			time.Sleep(time.Second)
			h.told("")
			c.stop["node_id"] = "kitchen"
			h.do("stop", c.stop)
			time.Sleep(100 * time.Millisecond)
			h.out.mu.Lock()
			alarm, speech := true, true
			for _, ev := range h.out.events {
				if ev.Event == "play_completed" {
					alarm, speech = alarm && ev.RequestID != "alarm", speech && ev.RequestID != "speech"
				}
			}
			h.out.mu.Unlock()
			if alarm != c.alarm || speech != c.speech {
				t.Errorf("stop %v: the alarm goes on %v, the speech %v", c.stop, alarm, speech)
			}
			h.do("play_stop", object{"request_id": "alarm"})
			h.do("play_stop", object{"request_id": "speech"})
			time.Sleep(time.Second)
			if h.playing() != 0 {
				t.Fatal("play_stop left something")
			}
		}
	})
}

// A playback in two rooms is one: it is stopped as one, or in one room.
func TestAPlaybackInTwoRooms(t *testing.T) {
	atHome(t, func(h home) {
		play := object{"request_id": "p", "node_ids": []string{"kitchen", "bedroom"}, "role": "alert", "items": []any{bell}, "loop": object{}}
		h.do("play", play)
		h.do("stop", object{"node_id": "kitchen"})
		time.Sleep(time.Second)
		if h.playing() != 1 {
			t.Fatal("a stop in one room ended it in the other")
		}
		if on, _ := h.Brain.GetNodeHandle("kitchen").Output.Audible(); on {
			t.Fatal("it still sounds where it was stopped")
		}
		h.told("")
		h.do("play_stop", object{"request_id": "p"})
		time.Sleep(time.Second)
		if h.playing() != 0 {
			t.Fatal("it goes on")
		}
		names, _ := h.told("p")
		slices.Sort(names)
		if !slices.Equal(names, []string{"play_completed", "stop_completed"}) {
			t.Fatalf("events %v", names)
		}
	})
}

func TestValidatePlay(t *testing.T) {
	item := []PlayItem{{Text: "up"}}
	half, loud := 50, 101
	for _, c := range []struct {
		name string
		req  Request
		ok   bool
	}{
		{"one node", Request{NodeID: "kitchen", Items: item}, true},
		{"two nodes", Request{NodeIDs: []string{"kitchen", "bedroom"}, Items: item, Volume: &half}, true},
		{"everywhere", Request{NodeID: "all", Items: item}, true},
		{"nowhere", Request{Items: item}, false},
		{"nothing", Request{NodeID: "kitchen"}, false},
		{"what is not base64", Request{NodeID: "kitchen", Items: []PlayItem{{AudioBase64: "?"}}}, false},
		{"too loud", Request{NodeID: "kitchen", Items: item, Volume: &loud}, false},
		{"another role", Request{NodeID: "kitchen", Items: item, Role: "music"}, false},
		{"a negative fade", Request{NodeID: "kitchen", Items: item, FadeInSeconds: -1}, false},
		{"a negative pause", Request{NodeID: "kitchen", Items: item, Role: "alert", Loop: &PlayLoop{PauseSeconds: -1}}, false},
	} {
		c.req.Action = "play"
		if err := c.req.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if (Request{Action: "play_stop"}).Validate() == nil {
		t.Error("a play_stop of nothing is valid")
	}
	if (Request{Action: "stop", NodeID: "kitchen", Layer: "bass"}).Validate() == nil {
		t.Error("a stop of an unknown layer is valid")
	}
}

// A command that names a playback or a conversation is about the nodes of these.
func TestNodesOf(t *testing.T) {
	atHome(t, func(h home) {
		h.do("play", object{"request_id": "both", "node_ids": []string{"kitchen", "bedroom"}, "role": "alert", "items": []any{bell}, "loop": object{}})
		h.do("play", object{"request_id": "everywhere", "node_id": "all", "items": []any{bell}})
		_, ev := h.told("both")
		c := h.Brain.Detect(h.Brain.GetNodeHandle("kitchen"), false, false)
		c.Await()
		c.End()
		for _, c := range []struct {
			req  Request
			want []string
		}{
			{Request{Action: "play_stop", RequestID: "both"}, []string{"bedroom", "kitchen"}},
			{Request{Action: "play_stop", PlaybackID: ev.PlaybackID}, []string{"bedroom", "kitchen"}},
			{Request{Action: "play_stop", RequestID: "everywhere"}, []string{"all"}},
			{Request{Action: "play_stop", RequestID: "another"}, nil},
			{Request{Action: "stop", NodeID: "bedroom", RequestID: "both"}, []string{"bedroom"}},
			{Request{Action: "stop", ConversationID: c.ID}, []string{"bedroom", "kitchen"}},
			{Request{Action: "conversation_end", ConversationID: c.ID}, []string{"kitchen"}},
			{Request{Action: "tts", NodeID: "bedroom", Text: "no", ConversationID: c.ID}, []string{"bedroom", "kitchen"}},
			{Request{Action: "intercom", NodeIDs: []string{"kitchen", "bedroom"}}, []string{"bedroom", "kitchen"}},
		} {
			got := h.NodesOf(c.req)
			slices.Sort(got)
			if got = slices.Compact(got); !slices.Equal(got, c.want) {
				t.Errorf("%s %+v: %v, want %v", c.req.Action, c.req, got, c.want)
			}
		}
	})
}

package protocol

import (
	"context"
	"slices"
	"testing"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/node"
	"gocalis/internal/taskgroup"
)

// endless takes a little of what it is to play, and plays until it is stopped.
type endless struct {
	audionode.Stub
	playing chan struct{}
}

func (n *endless) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	if _, err := src.ReadPCM16(ctx, 1600); err != nil {
		return err
	}
	n.playing <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

type shortTTS struct{}

func (shortTTS) SynthesizeToStream(context.Context, string, ai.JobOptions) (ai.AudioStream, error) {
	return audionode.NewSliceSource(make([]int16, 16000), 16000), nil
}
func (shortTTS) SynthesizeToFile(context.Context, string, string, ai.JobOptions) error { return nil }
func (shortTTS) Close()                                                                {}

// find returns the last of the events so named.
func (r *recorder) find(names ...string) (Response, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ev := range slices.Backward(r.events) {
		if slices.Contains(names, ev.Event) {
			return ev, true
		}
	}
	return Response{}, false
}

func TestStopCommand(t *testing.T) {
	b := brain.New(shortTTS{})
	kitchen := &endless{playing: make(chan struct{}, 1)}
	b.RegisterNode("kitchen", &brain.NodeHandle{Node: node.NewPhysicalNode("kitchen", "local"), Audio: kitchen, Config: config.NodeConfig{NodeID: "kitchen"}})
	defer b.UnregisterNode("kitchen")
	out := &recorder{}
	// One task is all there is room for, and the speech is it: busy.
	e := &Executor{Brain: b, Publisher: out, Tasks: taskgroup.New(context.Background(), 1)}
	defer e.Tasks.Close()

	if err := (Request{Action: "stop"}).Validate(); err == nil {
		t.Error("stop without a node_id is valid")
	}
	if !slices.Contains(Actions(), "stop") {
		t.Error("stop is not among the actions")
	}
	stop := func(nodeID string) Response {
		t.Helper()
		if err := e.Submit(Request{Action: "stop", NodeID: nodeID}); err != nil {
			t.Fatalf("stop was refused: %v", err)
		}
		ev, ok := out.find("stop_completed", "error")
		if !ok {
			t.Fatal("stop was not answered")
		}
		return ev
	}

	if err := e.Submit(Request{Action: "tts", NodeID: "kitchen", Text: "a long story"}); err != nil {
		t.Fatal(err)
	}
	<-kitchen.playing
	time.Sleep(110 * time.Millisecond) // it took 0.1 s of it
	if ev := stop("kitchen"); ev.Event != "stop_completed" || ev.Stopped == nil || !*ev.Stopped || !slices.Equal(ev.NodeIDs, []string{"kitchen"}) {
		t.Fatalf("stop: %+v", ev)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		ev, ok := out.find("tts_completed")
		if ok {
			if ev.Status != "stopped" || ev.PlayedSeconds == nil || *ev.PlayedSeconds != 0.1 {
				t.Fatalf("the speech: %+v", ev)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the speech never completed")
		}
		time.Sleep(time.Millisecond)
	}
	if ev := stop("kitchen"); ev.Event != "stop_completed" || ev.Stopped == nil || *ev.Stopped {
		t.Fatalf("stop on an idle node: %+v", ev)
	}
	if ev := stop("nowhere"); ev.Event != "error" {
		t.Fatalf("stop on an unknown node: %+v", ev)
	}
}

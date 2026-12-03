package brain

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"gocalis/internal/audionode"
	"gocalis/internal/node"
)

// demandNode is a node connected on demand: it counts the holds the brain
// takes on it and whether it was held while it played.
type demandNode struct {
	audionode.Stub
	mu             sync.Mutex
	err            error // EnsureReady fails with it
	ensures, holds int
	playedUnheld   bool
}

func (d *demandNode) EnsureReady(context.Context) (func(), error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ensures++
	if d.err != nil {
		return nil, d.err
	}
	d.holds++
	var once sync.Once
	return func() {
		once.Do(func() {
			d.mu.Lock()
			d.holds--
			d.mu.Unlock()
		})
	}, nil
}

func (d *demandNode) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	d.mu.Lock()
	if d.holds == 0 {
		d.playedUnheld = true
	}
	d.mu.Unlock()
	return d.Stub.PlayStream(ctx, src)
}

func (d *demandNode) Play(ctx context.Context, pcm []int16, rate int) error {
	return d.PlayStream(ctx, audionode.NewSliceSource(pcm, rate))
}

func (d *demandNode) counts() (ensures, holds int, unheld bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ensures, d.holds, d.playedUnheld
}

func registerDemand(t *testing.T, b *Brain, id string) (*demandNode, *node.PhysicalNode) {
	t.Helper()
	d := &demandNode{}
	p := node.NewPhysicalNode(id, "rtc_stream")
	b.RegisterNode(id, &NodeHandle{Node: p, Audio: d})
	t.Cleanup(func() {
		b.UnregisterNode(id)
		p.Close()
	})
	return d, p
}

func TestSpeakConnectsAnOnDemandNodeForTheTurn(t *testing.T) {
	b := New(&countingTTS{})
	d, _ := registerDemand(t, b, "door")
	if err := b.Speak(context.Background(), "door", "hola", 0, CallReject); err != nil {
		t.Fatal(err)
	}
	if err := b.PlaySamples(context.Background(), "door", []int16{1, 2, 3}, 16000, 0, CallReject); err != nil {
		t.Fatal(err)
	}
	ensures, holds, unheld := d.counts()
	if ensures != 2 || holds != 0 || unheld || len(d.Played) != 2 {
		t.Fatalf("ensures %d, holds left %d, played unheld %v, played %d; want each turn held while it played and released", ensures, holds, unheld, len(d.Played))
	}
}

func TestSpeakFailsWhenAnOnDemandNodeCannotConnect(t *testing.T) {
	b := New(&countingTTS{})
	d, p := registerDemand(t, b, "door")
	d.err = errors.New("connect on demand: no audio within 20s")
	err := b.Speak(context.Background(), "door", "hola", 0, CallReject)
	if err == nil || !strings.Contains(err.Error(), "door") || !errors.Is(err, d.err) {
		t.Fatalf("Speak = %v; want the connect error, naming the node", err)
	}
	if len(d.Played) != 0 || p.GetState() != node.StateIdle {
		t.Fatalf("played %d, state %s after a failed connect", len(d.Played), p.GetState())
	}
	// The node's turn slot was given back.
	d.mu.Lock()
	d.err = nil
	d.mu.Unlock()
	if err := b.Speak(context.Background(), "door", "hola", 0, CallReject); err != nil {
		t.Fatal(err)
	}
}

// An ask and an intercom call hold the node from the moment they take it until
// they release it: the idle timeout cannot run during them.
func TestAskAndIntercomTurnsHoldAnOnDemandNode(t *testing.T) {
	b := New(&countingTTS{})
	d, _ := registerDemand(t, b, "door")

	turn, err := b.AcquireNode(context.Background(), "door", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, holds, _ := d.counts(); holds != 1 {
		t.Fatalf("ask turn: %d holds, want 1", holds)
	}
	turn.Release()
	turn.Release() // a second release changes nothing
	if _, holds, _ := d.counts(); holds != 0 {
		t.Fatalf("after the ask: %d holds", holds)
	}

	call, err := b.AcquireNodeIntercom(context.Background(), "door")
	if err != nil {
		t.Fatal(err)
	}
	if _, holds, _ := d.counts(); holds != 1 {
		t.Fatalf("intercom: %d holds, want 1", holds)
	}
	if err := call.Play(call.Context(), []int16{1, 2}, 16000); err != nil {
		t.Fatal(err)
	}
	call.Release()
	if ensures, holds, unheld := d.counts(); holds != 0 || ensures != 2 || unheld {
		t.Fatalf("after the call: %d ensures, %d holds, played unheld %v", ensures, holds, unheld)
	}
}

// A broadcast reaches an on-demand node (it is not one somebody has to
// answer) and connects it like any turn.
func TestBroadcastConnectsOnDemandNodes(t *testing.T) {
	b := New(&countingTTS{})
	d, _ := registerDemand(t, b, "door")
	room := &audionode.Stub{}
	p := node.NewPhysicalNode("room", "local")
	defer p.Close()
	b.RegisterNode("room", &NodeHandle{Node: p, Audio: room})
	defer b.UnregisterNode("room")

	if err := b.SpeakAll(context.Background(), "hola", 0, CallReject); err != nil {
		t.Fatal(err)
	}
	if ensures, holds, unheld := d.counts(); ensures != 1 || holds != 0 || unheld || len(d.Played) != 1 || len(room.Played) != 1 {
		t.Fatalf("broadcast: door ensures %d holds %d unheld %v played %d, room played %d", ensures, holds, unheld, len(d.Played), len(room.Played))
	}
}

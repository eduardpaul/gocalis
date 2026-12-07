package runtime

import (
	"context"
	"fmt"

	"gocalis/internal/ask"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/protocol"
)

// Endpoints runs the nodes that are not in the "nodes:" configuration: the
// ones plugins bring. Such a node has a transport of its own, which the plugin
// owns, and is otherwise run like a configured node (NodeRuntime), with the
// settings it is added with (the plugin's "node:" block): a place in the brain, so tts, play,
// ask and intercom reach it, its state on the event bus, its captured audio
// taken to the asks and calls on it and, when the block has one, a wake word.
type Endpoints struct {
	ctx     context.Context
	global  *config.Config
	events  protocol.EventPublisher
	brain   *brain.Brain
	ask     *ask.Engine
	threads int

	// newGate, when set, replaces the configured VAD model.
	newGate func() (SpeechGate, error)
}

// NewEndpoints prepares to run plugin nodes, until ctx ends, with the
// configured models.
func NewEndpoints(ctx context.Context, global *config.Config, events protocol.EventPublisher, b *brain.Brain, askEngine *ask.Engine, threads int) *Endpoints {
	return &Endpoints{ctx: ctx, global: global, events: events, brain: b, ask: askEngine, threads: threads}
}

// NewEndpointsWithGate is NewEndpoints with a speech gate of the caller's and
// no models configured, for tests.
func NewEndpointsWithGate(events protocol.EventPublisher, b *brain.Brain, newGate func() (SpeechGate, error)) *Endpoints {
	return &Endpoints{ctx: context.Background(), global: &config.Config{}, events: events, brain: b, threads: 1, newGate: newGate}
}

// Add runs audio as the node cfg describes (a plugin's id and type, and its
// "node:" block: config.PluginConfig.NodeConfig) and returns what takes it out
// again. It returns once the node is in the brain. Whoever adds the node owns
// its transport: Add neither connects nor closes it, and no audio may arrive
// from it once the returned function is called.
func (e *Endpoints) Add(cfg config.NodeConfig, audio audionode.AudioNode) (func(), error) {
	if e.brain.GetNodeHandle(cfg.NodeID) != nil {
		return nil, fmt.Errorf("a node '%s' already exists", cfg.NodeID)
	}
	rt := NewOnTransport(cfg, audio, e.global, e.events, e.brain, e.ask, e.threads)
	if e.newGate != nil {
		rt.newGate = e.newGate
	}
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.Run(ctx)
	}()
	select {
	case <-rt.Ready():
		return func() {
			cancel()
			<-done
		}, nil
	case <-done:
		cancel()
		return nil, fmt.Errorf("node '%s' could not be started (see the log)", cfg.NodeID)
	}
}

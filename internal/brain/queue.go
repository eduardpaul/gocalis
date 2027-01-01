package brain

import (
	"container/heap"
	"context"
	"errors"
	"math"
	"slices"
	"sync"

	"gocalis/internal/audionode"
)

// ErrIntercomActive is returned to a turn request (speak, play, ask, wake reply)
// for a node that is in an intercom call. Such requests are rejected instead of
// queued: a human is talking through the node, and a reply that only plays once
// the call is over would be stale.
var ErrIntercomActive = errors.New("node is in an intercom call")

// ErrPreempted is the cancellation cause of a turn cut off by an intercom call:
// the human voice takes the node's speaker over TTS and assistant turns.
var ErrPreempted = errors.New("interrupted by an intercom call")

// ErrYielded is the cancellation cause of a background turn that gave way to
// another turn requested for its node.
var ErrYielded = errors.New("gave way to another turn")

// ErrStopped is the cancellation cause of a turn that was told to stop (the
// "stop" command), and the error of one dropped while it waited.
var ErrStopped = errors.New("stopped")

// exclusivePriority orders an exclusive (intercom) waiter ahead of every
// ordinary one, and backgroundPriority a background waiter behind every one.
const (
	exclusivePriority  = math.MaxInt
	backgroundPriority = math.MinInt
)

// turnKind is how a turn shares its node with the others.
type turnKind int

const (
	// ordinaryTurn waits for its node in priority/FIFO order.
	ordinaryTurn turnKind = iota
	// exclusiveTurn (an intercom call) takes the node over: it preempts the
	// holder and rejects every ordinary request until it is released.
	exclusiveTurn
	// backgroundTurn (sound that only fills a gap, such as a ring-back tone)
	// waits behind every other request and gives way to any that arrives
	// while it holds the node: it is cut off with ErrYielded.
	backgroundTurn
	// speechTurn is an ordinary turn that only says a text (tts).
	speechTurn
	// overSpeechTurn is an ordinary turn that does not wait for what the node
	// is saying: a speechTurn that holds the node is stopped (ErrStopped), those
	// waiting go after it whatever their priority, and the turn goes ahead of the
	// others with its own priority. Any other holder is waited for.
	overSpeechTurn
)

// ordinary tells whether a turn of the kind waits for its node like the rest,
// and can be stopped.
func (k turnKind) ordinary() bool { return k != exclusiveTurn && k != backgroundTurn }

// nodeQueue serializes access to a single node's audio output so that at most
// one "turn" owns the device at a time. A turn is either a speak utterance
// (synthesize + play) or a full ask flow (prompt -> listen -> ASR). Everything
// that wants to drive a node's audio acquires the queue first, runs its turn,
// then releases it.
//
// Waiters are admitted highest-Priority-first; ties break FIFO by arrival
// order. This is what lets a wake-triggered ask (high priority) jump ahead of a
// queued broadcast (default priority) while a plain speak simply waits its turn
// instead of being dropped or cutting in.
//
// An exclusive acquire (an intercom call) is different: it cancels the current
// holder's turn context with ErrPreempted, and from the moment it is requested
// until it is released every ordinary turn request, queued or new, fails with
// ErrIntercomActive.
//
// A background acquire is the opposite: it is admitted only when nobody else
// waits, and any request that arrives while it holds the node cancels its turn
// context with ErrYielded, so the newcomer gets the node as soon as the
// background turn has let go.
type nodeQueue struct {
	mu        sync.Mutex
	cond      *sync.Cond
	pq        waiterPQ
	seq       uint64
	busy      bool
	closed    bool
	exclusive bool                    // an exclusive turn holds or is taking over the node
	holder    turnKind                // what the current holder is, while busy
	turn      context.Context         // the current holder's turn context
	preempt   context.CancelCauseFunc // cancels it
	expected  map[*expectedTurn]bool  // turns announced but not requested yet
}

func newNodeQueue() *nodeQueue {
	q := &nodeQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// acquire blocks until the caller owns the node or ctx is cancelled. On success
// it returns the turn's context (ctx, cancelled with cause ErrPreempted if an
// exclusive turn takes the node over) and a release func that MUST be called
// exactly once to hand the node to the next waiter; release also cancels the
// turn context. On failure it returns a nil context, a nil release and the
// error (ctx.Err(), ErrIntercomActive, or a closed/full queue error).
func (q *nodeQueue) acquire(ctx context.Context, priority int) (context.Context, func(), error) {
	return q.acquireMode(ctx, priority, ordinaryTurn)
}

// acquireExclusive takes the node over for an exclusive turn: the current
// holder (if any) is preempted, ordinary waiters are rejected, and the call
// blocks only until the preempted holder has released the node.
func (q *nodeQueue) acquireExclusive(ctx context.Context) (context.Context, func(), error) {
	return q.acquireMode(ctx, exclusivePriority, exclusiveTurn)
}

// acquireBackground reserves the node for a background turn: it waits until
// no other turn holds or waits for the node, and its turn context is cancelled
// (cause ErrYielded) as soon as another turn is requested.
func (q *nodeQueue) acquireBackground(ctx context.Context) (context.Context, func(), error) {
	return q.acquireMode(ctx, backgroundPriority, backgroundTurn)
}

func (q *nodeQueue) acquireMode(ctx context.Context, priority int, kind turnKind) (context.Context, func(), error) {
	exclusive := kind == exclusiveTurn
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil, nil, errors.New("node is closed")
	}
	if q.exclusive {
		q.mu.Unlock()
		return nil, nil, ErrIntercomActive
	}
	if !exclusive && len(q.pq) >= 32 {
		q.mu.Unlock()
		return nil, nil, errors.New("node turn queue is full")
	}
	if exclusive {
		q.exclusive = true
		if q.busy {
			q.preempt(ErrPreempted)
		}
		// Ordinary waiters must notice the takeover and leave.
		q.cond.Broadcast()
	} else if kind.ordinary() && q.busy && q.holder == backgroundTurn {
		// A background turn gives way to every other.
		q.preempt(ErrYielded)
	} else if kind == overSpeechTurn && q.busy && q.holder == speechTurn {
		q.preempt(ErrStopped)
	}

	q.seq++
	w := &waiter{kind: kind, priority: priority, seq: q.seq}
	if kind == overSpeechTurn {
		w.seq = 0
	}
	heap.Push(&q.pq, w)

	// Wake parked waiters without a watcher goroutine per queued turn.
	stop := context.AfterFunc(ctx, func() {
		q.mu.Lock()
		q.cond.Broadcast()
		q.mu.Unlock()
	})
	defer stop()

	for {
		err := ctx.Err()
		if err == nil && q.closed {
			err = errors.New("node is closed")
		}
		if err == nil && !exclusive && q.exclusive {
			err = ErrIntercomActive
		}
		if err == nil && w.stopped {
			err = ErrStopped
		}
		if err != nil {
			if w.index >= 0 {
				heap.Remove(&q.pq, w.index)
			}
			if exclusive {
				q.exclusive = false // the takeover was abandoned
			}
			q.cond.Broadcast()
			q.mu.Unlock()
			return nil, nil, err
		}
		if !q.busy && q.next() == w {
			heap.Remove(&q.pq, w.index)
			q.busy = true
			turnCtx, cancel := context.WithCancelCause(ctx)
			q.holder, q.turn, q.preempt = kind, turnCtx, cancel
			q.mu.Unlock()

			var once sync.Once
			return turnCtx, func() {
				once.Do(func() {
					q.mu.Lock()
					q.busy = false
					q.turn, q.preempt = nil, nil
					if exclusive {
						q.exclusive = false
					}
					q.cond.Broadcast()
					q.mu.Unlock()
					cancel(nil)
				})
			}, nil
		}
		q.cond.Wait()
	}
}

// next is the waiter that gets the node once it is free, nil without one: the
// first in order, but no speechTurn while an overSpeechTurn waits. q.mu is held.
func (q *nodeQueue) next() *waiter {
	over := slices.ContainsFunc(q.pq, func(w *waiter) bool { return w.kind == overSpeechTurn })
	var first *waiter
	for i, w := range q.pq {
		if over && w.kind == speechTurn {
			continue
		}
		if first == nil || q.pq.Less(i, first.index) {
			first = w
		}
	}
	return first
}

// stop ends the ordinary turn that holds the node (cause ErrStopped), only a
// speechTurn with speechOnly, and, with queued, the ordinary ones that wait for
// it. An intercom call and its tones are left alone. It tells whether there was
// anything to stop.
func (q *nodeQueue) stop(speechOnly, queued bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	stopped := false
	if q.busy && q.turn.Err() == nil && (q.holder == speechTurn || !speechOnly && q.holder.ordinary()) {
		q.preempt(ErrStopped)
		stopped = true
	}
	if queued {
		for _, w := range q.pq {
			if w.kind.ordinary() && !w.stopped {
				w.stopped, stopped = true, true
			}
		}
		for e := range q.expected {
			e.dropped()
			stopped = true
		}
		clear(q.expected)
		q.cond.Broadcast()
	}
	return stopped
}

// speaking tells whether a speechTurn holds the node.
func (q *nodeQueue) speaking() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.busy && q.holder == speechTurn
}

// expectedTurn is a turn whose audio is still being made: a broadcast takes its
// nodes only once it has it. A stop of what waits for the node drops it too.
type expectedTurn struct {
	q       *nodeQueue
	dropped func() // called when a stop drops it, with the queue locked
}

func (q *nodeQueue) expect(dropped func()) *expectedTurn {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := &expectedTurn{q: q, dropped: dropped}
	if q.expected == nil {
		q.expected = make(map[*expectedTurn]bool)
	}
	q.expected[e] = true
	return e
}

// over ends the expectation: the turn is requested now, or never will be. It
// tells whether it still stood.
func (e *expectedTurn) over() bool {
	e.q.mu.Lock()
	defer e.q.mu.Unlock()
	stood := e.q.expected[e]
	delete(e.q.expected, e)
	return stood
}

// turnErr reports the error of a turn that was cut short as what cut it: an
// intercom call taking the node over (ErrPreempted), the far side of a node
// hanging up (audionode.ErrHungUp), a stop (ErrStopped), or, for a background
// turn, another turn (ErrYielded), so callers see why instead of a bare "context
// canceled".
func turnErr(turnCtx context.Context, err error) error {
	if err == nil || turnCtx == nil {
		return err
	}
	if cause := context.Cause(turnCtx); errors.Is(cause, ErrPreempted) || errors.Is(cause, audionode.ErrHungUp) || errors.Is(cause, ErrStopped) || errors.Is(cause, ErrYielded) {
		return cause
	}
	return err
}

type waiter struct {
	kind     turnKind
	stopped  bool // dropped by a stop
	priority int
	seq      uint64
	index    int
}

// waiterPQ is a max-priority heap (highest priority first, FIFO on ties).
type waiterPQ []*waiter

func (pq waiterPQ) Len() int { return len(pq) }

func (pq waiterPQ) Less(i, j int) bool {
	if pq[i].priority != pq[j].priority {
		return pq[i].priority > pq[j].priority
	}
	return pq[i].seq < pq[j].seq
}

func (pq waiterPQ) Swap(i, j int) {
	pq[i], pq[j] = pq[j], pq[i]
	pq[i].index = i
	pq[j].index = j
}

func (pq *waiterPQ) Push(x any) {
	w := x.(*waiter)
	w.index = len(*pq)
	*pq = append(*pq, w)
}

func (pq *waiterPQ) Pop() any {
	old := *pq
	n := len(old)
	w := old[n-1]
	old[n-1] = nil
	w.index = -1
	*pq = old[:n-1]
	return w
}

// close ends the queue of a node that is gone, and the turn that has it: there
// is nobody left to speak or listen to, and a node that comes back under the
// same id has a queue of its own.
func (q *nodeQueue) close() {
	q.mu.Lock()
	q.closed = true
	if q.busy {
		q.preempt(audionode.ErrHungUp)
	}
	q.cond.Broadcast()
	q.mu.Unlock()
}

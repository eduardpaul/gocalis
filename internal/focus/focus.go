package focus

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"sync"

	"gocalis/internal/audionode"
)

// maxWaiting is how many claims may wait for one node.
const maxWaiting = 32

// Claim asks for a node.
type Claim struct {
	Use Use
	// Priority orders what waits: the highest goes first, and of those the one
	// that came first. A Call goes before all others, then a Woken, then a
	// Replying; a Tone after.
	Priority int
	// Tag is whatever the claimant wants to be known by (Holder).
	Tag any
}

// Focus is who uses one node. It holds its lock only to decide, and calls
// nothing meanwhile.
type Focus struct {
	mu       sync.Mutex
	closed   bool
	seq      uint64
	held     []*Grant
	waiting  []*claim
	expected map[*Expected]bool
	changes  chan struct{}
}

// New is the focus of a node nobody uses.
func New() *Focus {
	return &Focus{expected: make(map[*Expected]bool), changes: make(chan struct{}, 1)}
}

// Changes gives something after the uses have changed: once for several changes
// that came together.
func (f *Focus) Changes() <-chan struct{} { return f.changes }

type claim struct {
	Claim
	ctx    context.Context
	seq    uint64
	result chan result // takes one
}

type result struct {
	grant *Grant
	err   error
}

// Grant is the use of a node, until Release.
type Grant struct {
	f       *Focus
	ctx     context.Context
	cancel  context.CancelCauseFunc
	use     Use // changes with SetUse
	tag     any
	effect  Kind
	effects chan Kind
}

// Context ends with the grant: when it is released, when the context it was
// requested on ends, or, with the cause, when something ends it (ErrPreempted,
// ErrStopped, ErrYielded, ErrReplaced, or audionode.ErrHungUp when the node goes).
func (g *Grant) Context() context.Context { return g.ctx }

// Effects tells what the holder is to do with its sound, at every change from
// Full on. Only the latest is kept. An End is told by Context.
func (g *Grant) Effects() <-chan Kind { return g.effects }

// SetUse tells that the grant is used for something else now: a conversation
// that begins or stops listening. What the new use does to the others holds from
// now on; it does not wait for anybody.
func (g *Grant) SetUse(u Use) {
	g.f.mu.Lock()
	defer g.f.mu.Unlock()
	g.use = u
	g.f.settle()
}

// Release lets the node go. It may be called more than once.
func (g *Grant) Release() {
	g.f.mu.Lock()
	if i := slices.Index(g.f.held, g); i >= 0 {
		g.f.held = slices.Delete(g.f.held, i, i+1)
		g.f.settle()
	}
	g.f.mu.Unlock()
	g.cancel(nil)
}

// Request waits until the rules let the claim in. It fails at once when they
// refuse it, with ErrStopped when it is dropped while it waits, and with ctx's
// error when that ends first. The grant must be released.
func (f *Focus) Request(ctx context.Context, c Claim) (*Grant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := &claim{Claim: c, ctx: ctx, result: make(chan result, 1)}
	if c.Use == Tone {
		w.Priority = math.MinInt
	}
	f.mu.Lock()
	switch {
	case f.closed:
		f.mu.Unlock()
		return nil, ErrClosed
	case len(f.waiting) >= maxWaiting && c.Use.rank() == 0:
		f.mu.Unlock()
		return nil, errors.New("too much waits for the node already")
	}
	f.seq++
	w.seq = f.seq
	f.waiting = append(f.waiting, w)
	slices.SortFunc(f.waiting, before)
	f.settle()
	f.mu.Unlock()

	select {
	case r := <-w.result:
		return r.grant, r.err
	case <-ctx.Done():
	}
	f.mu.Lock()
	if i := slices.Index(f.waiting, w); i >= 0 {
		f.waiting = slices.Delete(f.waiting, i, i+1)
		f.settle()
	}
	f.mu.Unlock()
	select {
	case r := <-w.result: // it was let in meanwhile
		if r.grant != nil {
			r.grant.Release()
		}
	default:
	}
	return nil, ctx.Err()
}

// before is the order in which claims are let in.
func before(a, b *claim) int {
	return cmp.Or(cmp.Compare(b.Use.rank(), a.Use.rank()), cmp.Compare(b.Priority, a.Priority), cmp.Compare(a.seq, b.seq))
}

// settle carries out the rules after any change: it ends what has to go, refuses
// and lets in claims, and tells the holders what to do. f.mu is held.
func (f *Focus) settle() {
	for changed := true; changed; {
		changed = false
		for _, w := range slices.Clone(f.waiting) {
			// A claim ends what it has to before it is let in.
			for _, g := range f.held {
				if r := rules[w.Use][g.use]; r.does == End {
					g.end(r.why)
				}
			}
			switch lets, why := f.lets(w); lets {
			case in:
				f.drop(w)
				w.result <- result{grant: f.grant(w)}
				changed = true
			case refuse:
				f.drop(w)
				w.result <- result{err: why}
				changed = true
			}
			if changed {
				break // from the start, with what holds now
			}
		}
	}
	for _, g := range f.held {
		g.tell(f.effect(g))
	}
	select {
	case f.changes <- struct{}{}:
	default:
	}
}

// grant lets the claim in. f.mu is held.
func (f *Focus) grant(w *claim) *Grant {
	ctx, cancel := context.WithCancelCause(w.ctx)
	g := &Grant{f: f, ctx: ctx, cancel: cancel, use: w.Use, tag: w.Tag, effects: make(chan Kind, 1)}
	f.held = append(f.held, g)
	return g
}

// Try is Request for a claim that is let in now or not at all: nil then, and
// nothing was ended for it.
func (f *Focus) Try(ctx context.Context, c Claim) *Grant {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := &claim{Claim: c, ctx: ctx}
	if verdict, _ := f.lets(w); f.closed || ctx.Err() != nil || verdict != in {
		return nil
	}
	g := f.grant(w)
	f.settle()
	return g
}

// lets is what becomes of the claim now: what holds the node decides, and what
// waits before it and goes first.
func (f *Focus) lets(w *claim) (entry, error) {
	verdict, why := in, error(nil)
	consider := func(u Use) {
		if r := rules[u][w.Use]; r.lets > verdict {
			verdict, why = r.lets, r.since
		}
	}
	for _, g := range f.held {
		consider(g.use)
		if verdict == in && rules[w.Use][g.use].does == End {
			verdict = waits // for what it has ended to let go
		}
	}
	for _, other := range f.waiting {
		if other == w {
			break
		}
		if other.Use.rank() > 0 {
			consider(other.Use)
		}
	}
	return verdict, why
}

// effect is the strongest of what the others do to g.
func (f *Focus) effect(g *Grant) Kind {
	k := Full
	for _, other := range f.held {
		if other == g {
			continue
		}
		r := rules[other.use][g.use]
		if r.does == End {
			g.end(r.why)
		}
		k = max(k, r.does)
	}
	return k
}

func (f *Focus) drop(w *claim) {
	i := slices.Index(f.waiting, w)
	f.waiting = slices.Delete(f.waiting, i, i+1)
}

// end ends the grant for why. Its holder lets go as soon as it has noticed.
func (g *Grant) end(why error) { g.cancel(why) }

// tell passes the effect on, unless it is what the holder does already.
func (g *Grant) tell(k Kind) {
	if k == End || k == g.effect {
		return
	}
	g.effect = k
	select {
	case <-g.effects:
	default:
	}
	g.effects <- k
}

// Set is several uses.
type Set uint32

// Has tells whether any of the uses is in the set.
func (s Set) Has(any ...Use) bool {
	for _, u := range any {
		if s&(1<<u) != 0 {
			return true
		}
	}
	return false
}

// Uses tells what the node is used for now.
func (f *Focus) Uses() Set {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s Set
	for _, g := range f.held {
		if g.ctx.Err() == nil {
			s |= 1 << g.use
		}
	}
	return s
}

// Holder is the tag of the claim that has the node for the use, nil when nobody
// has, or has no tag.
func (f *Focus) Holder(u Use) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, g := range f.held {
		if g.use == u && g.ctx.Err() == nil {
			return g.tag
		}
	}
	return nil
}

// Waiting is how many claims wait.
func (f *Focus) Waiting() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.waiting)
}

// Stop ends the grants that are used for one of these, with ErrStopped. It tells
// whether there was any.
func (f *Focus) Stop(uses ...Use) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	stopped := false
	for _, g := range f.held {
		if slices.Contains(uses, g.use) && g.ctx.Err() == nil {
			g.end(ErrStopped)
			stopped = true
		}
	}
	return stopped
}

// Drop is Stop for the claims for one of these that wait, and those that are
// expected.
func (f *Focus) Drop(uses ...Use) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	dropped := false
	for _, w := range slices.Clone(f.waiting) {
		if slices.Contains(uses, w.Use) {
			f.drop(w)
			w.result <- result{err: ErrStopped}
			dropped = true
		}
	}
	for e := range f.expected {
		if slices.Contains(uses, e.use) {
			delete(f.expected, e)
			e.dropped()
			dropped = true
		}
	}
	f.settle()
	return dropped
}

// Expected is a claim that is still to come, while its sound is made: a
// broadcast claims its nodes only once it has it. A Drop drops it too.
type Expected struct {
	f       *Focus
	use     Use
	dropped func()
}

// Expect announces a claim. dropped is called when it is dropped, with the node
// locked: it must not use the focus.
func (f *Focus) Expect(u Use, dropped func()) *Expected {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := &Expected{f: f, use: u, dropped: dropped}
	f.expected[e] = true
	return e
}

// Over ends the expectation: the claim is made now, or never will be. It tells
// whether it still stood.
func (e *Expected) Over() bool {
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	stood := e.f.expected[e]
	delete(e.f.expected, e)
	return stood
}

// Close ends the focus of a node that is gone, and all that uses it: there is
// nobody left to speak or listen to, and a node that comes back under the same id
// has a focus of its own.
func (f *Focus) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for _, g := range f.held {
		g.end(audionode.ErrHungUp)
	}
	for _, w := range f.waiting {
		w.result <- result{err: ErrClosed}
	}
	f.waiting = nil
}

// Reason is the error of something that ran on a grant's context: what ended the
// grant, when that did, so that callers see why instead of a bare "context
// canceled".
func Reason(ctx context.Context, err error) error {
	if err == nil || ctx == nil {
		return err
	}
	cause := context.Cause(ctx)
	for _, why := range []error{ErrPreempted, ErrStopped, ErrYielded, ErrReplaced, audionode.ErrHungUp} {
		if errors.Is(cause, why) {
			return cause
		}
	}
	return err
}

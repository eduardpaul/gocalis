package brain

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/focus"
)

// AnswerWait is how long a conversation waits for the answer to what was said.
// Whoever answers does so with a request of their own, and may not answer at all.
const AnswerWait = 20 * time.Second

const (
	// closingWait is how long a conversation that seems over is kept, for a next
	// question or answer.
	closingWait = 1500 * time.Millisecond
	// answerableFor is how long after its end a conversation can still be answered.
	answerableFor = 10 * time.Minute
)

// ConversationState is where a conversation is.
type ConversationState string

const (
	// Detected: the wake word was heard, and nothing has come of it yet.
	Detected ConversationState = "detected"
	// Speaking: gocalis says something in it, a question or an answer.
	Speaking ConversationState = "speaking"
	// Listening: what the person says now is heard.
	Listening ConversationState = "listening"
	// Thinking: what they said is being made into text.
	Thinking ConversationState = "thinking"
	// Awaiting: somebody else works on the answer.
	Awaiting ConversationState = "awaiting"
	// Closing: it is over unless something follows at once.
	Closing ConversationState = "closing"
	// over: it can still be answered, and is nowhere now.
	over ConversationState = ""
)

// Conversation is one exchange with a person at one node, from the wake word or a
// question to the end of the answer. It holds the node meanwhile, unless the node
// is in an intercom call, which has it then.
//
// Whoever has one leads it: who detected the wake word, or asks. One party at a
// time does, up to Await, Close or End; after that its methods do nothing.
type Conversation struct {
	// ID names it in events, and in the requests that belong to it.
	ID string
	// Over is what the node was sounding when the wake word was heard, nil if
	// nothing.
	Over *Over

	*exchange
	left bool // it is not led by this one any more; guarded by h.talk.mu
}

// exchange is what a conversation is between those who lead it.
type exchange struct {
	h    *NodeHandle
	lead chan struct{} // holds one while somebody leads
	over *Over         // Conversation.Over, set before anybody else has it

	// The rest is guarded by h.talk.mu.
	state    ConversationState
	inCall   bool
	shown    bool         // the detection is shown before it is confirmed
	heard    *focus.Grant // while it is only detected
	turn     *Turn
	timer    *time.Timer // ends it, while it awaits or closes
	stops    int         // how often it was stopped
	lastSeen time.Time
}

// Over is what a node was sounding when somebody said the wake word.
type Over struct {
	// Layer is "alert", "announcement", "conversation" (an answer was being
	// given) or "media".
	Layer string `json:"layer"`
	PlaybackRef
}

// PlaybackRef names a playback. It is the tag of its claims.
type PlaybackRef struct {
	PlaybackID string `json:"playback_id,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
}

// talk is the conversations of one node.
type talk struct {
	mu sync.Mutex
	// current is the one that has the node, or that goes on in its call.
	current *exchange
	// detecting is one that the wake word may have begun.
	detecting *exchange
	// id is that of current.
	id string
}

// conversations are those of all nodes, by id, as long as they can be answered.
type conversations struct {
	mu  sync.Mutex
	all map[string]*exchange
}

// newConversation is one that is led by the caller, and nowhere yet.
func (b *Brain) newConversation(h *NodeHandle) *Conversation {
	var random [6]byte
	_, _ = rand.Read(random[:])
	c := &Conversation{
		ID:       "c-" + hex.EncodeToString(random[:]),
		exchange: &exchange{h: h, lead: make(chan struct{}, 1), lastSeen: time.Now()},
	}
	c.lead <- struct{}{}
	s := &b.conversations
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, x := range s.all {
		x.h.talk.mu.Lock()
		gone := x.state == over && len(x.lead) == 0 && time.Since(x.lastSeen) > answerableFor
		x.h.talk.mu.Unlock()
		if gone {
			delete(s.all, id)
		}
	}
	s.all[c.ID] = c.exchange
	return c
}

// exchange is the conversation with the id if it is on the node, nil otherwise.
func (b *Brain) exchange(id string, h *NodeHandle) *exchange {
	s := &b.conversations
	s.mu.Lock()
	defer s.mu.Unlock()
	if x := s.all[id]; x != nil && x.h == h {
		return x
	}
	return nil
}

// Detect begins a conversation with a wake word that may have been heard at the
// node. inCall: in the node's intercom call. shown: the node shows at once that it
// listens. It does not block.
func (b *Brain) Detect(h *NodeHandle, inCall, shown bool) *Conversation {
	c := b.newConversation(h)
	if !inCall {
		c.Over = h.sounding()
		c.over = c.Over
		c.heard = h.Focus.Try(context.Background(), focus.Claim{Use: focus.Heard})
	}
	h.talk.mu.Lock()
	c.state, c.inCall, c.shown = Detected, inCall, shown
	h.talk.detecting = c.exchange
	h.talk.mu.Unlock()
	h.changed()
	return c
}

// sounding is what of several sounds a person means who talks to the node.
func (h *NodeHandle) sounding() *Over {
	uses := h.Focus.Uses()
	for _, layer := range []struct {
		name string
		uses []focus.Use
	}{
		{"alert", []focus.Use{focus.Alert}},
		{"conversation", []focus.Use{focus.Replying}},
		{"announcement", []focus.Use{focus.Announcement, focus.Clip}},
		{"media", []focus.Use{focus.Media}},
	} {
		for _, u := range layer.uses {
			if uses.Has(u) {
				over := &Over{Layer: layer.name}
				over.PlaybackRef, _ = h.Focus.Holder(u).(PlaybackRef)
				return over
			}
		}
	}
	return nil
}

// Take has the conversation that the wake word began take the node, which ends
// what the node was saying. In a call that the node is still in there is nothing
// to take.
func (c *Conversation) Take(ctx context.Context, priority int) error {
	if c.inCall && c.h.brain.CallLine(c.h.ID) != nil {
		c.begin(nil)
		return nil
	}
	return c.take(ctx, focus.Claim{Use: focus.Woken, Priority: priority})
}

// take waits for the node as long as ctx lasts. The conversation then keeps it for
// longer: it outlives the request that began it.
func (c *Conversation) take(ctx context.Context, claim focus.Claim) error {
	life, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	waits := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	turn, err := c.h.brain.take(life, c.h, claim)
	if !waits() && err == nil {
		turn.Release()
		err = ctx.Err()
	}
	if err != nil {
		cancel(nil)
		return err
	}
	c.begin(turn)
	// Ended while nobody leads it, it has nobody to notice.
	context.AfterFunc(turn.ctx, func() {
		c.endIf(c.ID, func() bool { return c.turn == turn })
	})
	return nil
}

// begin makes it the node's conversation, with the node, or in its call with nil.
func (c *Conversation) begin(turn *Turn) {
	c.h.talk.mu.Lock()
	c.turn, c.inCall = turn, turn == nil
	c.settled()
	c.h.talk.current, c.h.talk.id = c.exchange, c.ID
	if c.state == over {
		c.state = Awaiting // an answer that came late
	}
	c.h.talk.mu.Unlock()
	c.h.changed()
}

// settled: it is known what came of the detection. The lock is held.
func (x *exchange) settled() {
	if x.h.talk.detecting == x {
		x.h.talk.detecting = nil
	}
	if x.heard != nil {
		x.heard.Release()
		x.heard = nil
	}
}

// Ask begins a conversation with a question for the person at the node, or goes on
// with the one that has the id, when it is on that node. With inCall the node is
// not taken: it is in an intercom call, in which it is asked.
func (b *Brain) Ask(ctx context.Context, nodeID, id string, priority int, inCall bool) (*Conversation, error) {
	h := b.GetNodeHandle(nodeID)
	if h == nil {
		return nil, notRegistered(nodeID)
	}
	var c *Conversation
	if x := b.exchange(id, h); x != nil {
		var err error
		if c, err = x.takeLead(ctx, id); err != nil {
			return nil, fmt.Errorf("node '%s': %w", nodeID, err)
		}
	} else {
		c = b.newConversation(h)
	}
	if inCall {
		c.begin(nil)
	} else if err := c.resume(ctx, focus.Claim{Use: focus.Asked, Priority: priority}); err != nil {
		c.End()
		return nil, fmt.Errorf("node '%s': %w", nodeID, err)
	}
	c.Speaks()
	return c, nil
}

// takeLead waits until nobody leads the conversation, and leads it. It fails with
// ErrStopped when the conversation is stopped meanwhile.
func (x *exchange) takeLead(ctx context.Context, id string) (*Conversation, error) {
	stops := x.stopped()
	select {
	case x.lead <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if x.stopped() != stops {
		<-x.lead
		return nil, focus.ErrStopped
	}
	return &Conversation{ID: id, exchange: x}, nil
}

func (x *exchange) stopped() int {
	x.h.talk.mu.Lock()
	defer x.h.talk.mu.Unlock()
	return x.stops
}

// resume has the conversation go on, with the node it has or taking it.
func (c *Conversation) resume(ctx context.Context, claim focus.Claim) error {
	c.h.talk.mu.Lock()
	c.stopTimer()
	old := c.turn
	if old != nil && old.ctx.Err() == nil {
		old.grant.SetUse(claim.Use)
		c.h.talk.mu.Unlock()
		return nil
	}
	c.turn = nil
	c.h.talk.mu.Unlock()
	if old != nil {
		old.Release()
	}
	return c.take(ctx, claim)
}

// Turn is its hold of the node, nil in a call and before it has the node.
func (c *Conversation) Turn() *Turn {
	c.h.talk.mu.Lock()
	defer c.h.talk.mu.Unlock()
	return c.turn
}

// Context is for something done in the conversation for a request with ctx: it ends
// with either, and with the conversation's cause. In a call it is ctx.
func (c *Conversation) Context(ctx context.Context) (context.Context, context.CancelFunc) {
	turn := c.Turn()
	if turn == nil {
		return context.WithCancel(ctx)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	off := context.AfterFunc(turn.ctx, func() { cancel(context.Cause(turn.ctx)) })
	return ctx, func() { off(); cancel(nil) }
}

// move has it in a state, and using the node for u.
func (c *Conversation) move(s ConversationState, u focus.Use) {
	c.h.talk.mu.Lock()
	if !c.left {
		c.set(s, u)
	}
	c.h.talk.mu.Unlock()
	c.h.changed()
}

// set is move with the lock held.
func (x *exchange) set(s ConversationState, u focus.Use) {
	x.state, x.lastSeen = s, time.Now()
	x.stopTimer()
	if x.turn != nil {
		x.turn.grant.SetUse(u)
	}
}

func (x *exchange) stopTimer() {
	if x.timer != nil {
		x.timer.Stop()
		x.timer = nil
	}
}

// Speaks: a question is being asked. It is not cut by the wake word.
func (c *Conversation) Speaks() { c.move(Speaking, focus.Asked) }

// Listens: the person is being listened to.
func (c *Conversation) Listens() { c.move(Listening, focus.Listening) }

// Thinks: what the person said is being worked out.
func (c *Conversation) Thinks() { c.move(Thinking, focus.Asked) }

// Await has it wait for the answer to what was said, AnswerWait at most. In a
// call, where it holds nothing, it is over.
func (c *Conversation) Await() { c.leave(Awaiting, focus.Awaiting, AnswerWait) }

// Close has it end unless something follows at once. On a node somebody has
// answered it just ends: whoever is there decides how long the line stays.
func (c *Conversation) Close() {
	if _, callee := c.h.Audio.(audionode.Callee); callee {
		c.End()
		return
	}
	c.leave(Closing, focus.Closing, closingWait)
}

// leave has it in a state, until it ends after a while, with nobody leading it.
func (c *Conversation) leave(s ConversationState, u focus.Use, after time.Duration) {
	turn := c.Turn()
	if turn == nil || turn.ctx.Err() != nil {
		c.End()
		return
	}
	c.h.talk.mu.Lock()
	if c.left {
		c.h.talk.mu.Unlock()
		return
	}
	c.left = true
	c.set(s, u)
	var timer *time.Timer
	timer = time.AfterFunc(after, func() {
		c.endIf(c.ID, func() bool { return c.timer == timer })
	})
	c.timer = timer
	c.h.talk.mu.Unlock()
	<-c.lead
	c.h.changed()
	if turn.ctx.Err() != nil { // it ended in between, and nobody noticed
		c.endIf(c.ID, func() bool { return c.turn == turn })
	}
}

// End ends it and lets the node go. It can still be answered, which begins it
// again.
func (c *Conversation) End() {
	c.h.talk.mu.Lock()
	if c.left {
		c.h.talk.mu.Unlock()
		return
	}
	c.left = true
	turn := c.turn
	if turn != nil && turn.Stopped() {
		c.stops++
	}
	c.turn, c.state, c.lastSeen = nil, over, time.Now()
	c.stopTimer()
	c.settled()
	if c.h.talk.current == c.exchange {
		c.h.talk.current = nil
	}
	c.h.talk.mu.Unlock()
	if turn != nil {
		turn.Release()
	}
	<-c.lead
	c.h.changed()
}

// endIf ends it if nobody leads it and it is as is tells, which is asked with the
// lock held. It tells whether it did.
func (x *exchange) endIf(id string, is func() bool) bool {
	select {
	case x.lead <- struct{}{}:
	default:
		return false
	}
	x.h.talk.mu.Lock()
	ok := is()
	x.h.talk.mu.Unlock()
	if !ok {
		<-x.lead
		return false
	}
	(&Conversation{ID: id, exchange: x}).End()
	return true
}

// EndConversation ends the conversation with the id, for which no answer is
// coming, unless somebody leads it. It tells whether there was one to end.
func (b *Brain) EndConversation(id string) bool {
	b.conversations.mu.Lock()
	x := b.conversations.all[id]
	b.conversations.mu.Unlock()
	return x != nil && x.endIf(id, func() bool { return x.state != over })
}

// SaidOver tells at which node the conversation with the id was begun, and over what
// (Conversation.Over). ok is false when there is no such conversation (any more).
func (b *Brain) SaidOver(id string) (nodeID string, sounding *Over, ok bool) {
	b.conversations.mu.Lock()
	defer b.conversations.mu.Unlock()
	x := b.conversations.all[id]
	if x == nil {
		return "", nil, false
	}
	return x.h.ID, x.over, true
}

// Answer says a text in the conversation with the id. Where that is unknown, or
// was with another node, it is a Speak. Of several answers each waits for the one
// before, and all that wait go when the conversation is stopped.
func (b *Brain) Answer(ctx context.Context, id, nodeID, text string, priority int, inCall CallMode) error {
	h := b.GetNodeHandle(nodeID)
	if h == nil || strings.TrimSpace(text) == "" || b.CallLine(nodeID) != nil {
		return b.Speak(ctx, nodeID, text, priority, inCall)
	}
	x := b.exchange(id, h)
	if x == nil {
		return b.Speak(ctx, nodeID, text, priority, inCall)
	}
	var heard time.Duration
	c, err := x.takeLead(ctx, id)
	if err == nil {
		err = c.answer(ctx, text, priority, &heard)
	}
	if err = stopped(err, heard); err != nil {
		return fmt.Errorf("node '%s': %w", nodeID, err)
	}
	return nil
}

func (c *Conversation) answer(ctx context.Context, text string, priority int, heard *time.Duration) error {
	if err := c.resume(ctx, focus.Claim{Use: focus.Replying, Priority: priority}); err != nil {
		c.End()
		return err
	}
	turn := c.Turn()
	ctx, cancel := c.Context(ctx)
	defer cancel()
	// Until something of it is heard, the answer is being waited for.
	begun := func() { c.move(Speaking, focus.Replying) }
	if err := c.h.brain.speakToHandle(ctx, c.h, text, priority, heard, begun); err != nil {
		err = focus.Reason(turn.ctx, err)
		c.End()
		return err
	}
	c.Close()
	return nil
}

// Activity is what a node is doing, in one word.
type Activity string

const (
	Idle    Activity = "idle"
	Ringing Activity = "ringing" // a claim waits for somebody to answer the node
	Talking Activity = "talking" // it says or plays something, or is about to
	Hearing Activity = "hearing" // it listens to somebody
	Working Activity = "working" // on what it heard
	OnCall  Activity = "on_call" // it is in an intercom call
)

// Activity tells what the node is doing. Music, alerts, and a conversation that
// waits for its answer leave it Idle: it can be talked to.
func (h *NodeHandle) Activity() Activity {
	uses := h.Focus.Uses()
	h.talk.mu.Lock()
	state := over
	if c := h.talk.current; c != nil {
		state = c.state
	}
	h.talk.mu.Unlock()
	switch {
	case h.ringing.Load() > 0:
		return Ringing
	case uses.Has(focus.Call):
		return OnCall
	case state == Listening:
		return Hearing
	case state == Detected || state == Thinking:
		return Working
	case state == Speaking || uses.Has(focus.Announcement, focus.Clip, focus.Asked, focus.Woken, focus.Replying, focus.Tone):
		return Talking
	}
	return Idle
}

// Sign is what the node shows, when it has something to show it with.
func (h *NodeHandle) Sign() audionode.Sign {
	activity := h.Activity()
	if activity == OnCall {
		return audionode.SignOff
	}
	h.talk.mu.Lock()
	defer h.talk.mu.Unlock()
	if d := h.talk.detecting; d != nil && d.shown && activity == Idle {
		return audionode.SignListening
	}
	if c := h.talk.current; c != nil {
		switch c.state {
		case Detected:
			if c.shown {
				return audionode.SignListening
			}
		case Listening:
			return audionode.SignListening
		case Thinking, Awaiting:
			return audionode.SignThinking
		}
	}
	return audionode.SignOff
}

// ConversationInfo is a conversation as others see it.
type ConversationInfo struct {
	ID    string            `json:"id"`
	State ConversationState `json:"state"`
}

// NodeActivity is what a node is doing, as others see it.
type NodeActivity struct {
	// Ready: the node is up.
	Ready bool `json:"ready"`
	// Conversation is the one the node has now. One that the wake word may have
	// begun is not, until it is known.
	Conversation *ConversationInfo `json:"conversation,omitempty"`
	// Sounding is what sounds on the node, or is about to: "conversation",
	// "announcement", "alert", "media". Not what is said in a call.
	Sounding []string `json:"sounding,omitempty"`
	// Call is "live" in an intercom call, and "ringing" while somebody is to
	// answer the node.
	Call string `json:"call,omitempty"`
	// Roles are what the node can play.
	Roles []string `json:"roles,omitempty"`
}

// String is for the log.
func (a NodeActivity) String() string {
	var parts []string
	if c := a.Conversation; c != nil {
		parts = append(parts, fmt.Sprintf("%s (%s)", c.State, c.ID))
	}
	if len(a.Sounding) > 0 {
		parts = append(parts, "sounding "+strings.Join(a.Sounding, ", "))
	}
	if a.Call != "" {
		parts = append(parts, "call "+a.Call)
	}
	if len(parts) == 0 {
		return "idle"
	}
	return strings.Join(parts, "; ")
}

// State is what the node is doing now, as others see it.
func (h *NodeHandle) State() NodeActivity {
	a := NodeActivity{Ready: true, Roles: []string{"announcement", "alert"}}
	uses, activity := h.Focus.Uses(), h.Activity()
	h.talk.mu.Lock()
	if c := h.talk.current; c != nil {
		a.Conversation = &ConversationInfo{ID: h.talk.id, State: c.state}
		if c.state == Speaking && !c.inCall {
			a.Sounding = append(a.Sounding, "conversation")
		}
	}
	h.talk.mu.Unlock()
	if uses.Has(focus.Announcement, focus.Clip) && activity != Ringing {
		a.Sounding = append(a.Sounding, "announcement")
	}
	if uses.Has(focus.Alert) {
		a.Sounding = append(a.Sounding, "alert")
	}
	if uses.Has(focus.Media) {
		a.Sounding = append(a.Sounding, "media")
	}
	switch activity {
	case OnCall:
		a.Call = "live"
	case Ringing:
		a.Call = "ringing"
	}
	return a
}

// Watch calls f now, and after every change of what the node is doing until ctx
// ends: once for several changes that came together.
func (h *NodeHandle) Watch(ctx context.Context, f func()) {
	for {
		f()
		select {
		case <-h.changes:
		case <-h.Focus.Changes():
		case <-ctx.Done():
			return
		}
	}
}

func (h *NodeHandle) changed() {
	select {
	case h.changes <- struct{}{}:
	default:
	}
}

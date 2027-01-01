// Package playback plays what programs ask to hear: a clip, a text, several of
// them one after the other, once or again and again. A playback has a role, which
// decides what it does to what else sounds, and a life of its own: it goes on when
// the request that began it is long over.
package playback

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/focus"
)

// Role is what a playback is to the people in the room.
type Role string

const (
	// Announcement says something once, in its turn.
	Announcement Role = "announcement"
	// Alert is what somebody has to react to: an alarm, a timer. It sounds at once,
	// under what is said, and is silent while somebody speaks to the node.
	Alert Role = "alert"
)

// limits of a request.
const (
	maxItems  = 16
	maxActive = 32
	// DefaultMax is how long a loop goes on without a limit of its own.
	DefaultMax = 10 * time.Minute
	// LongestMax is the longest one may ask for.
	LongestMax = 4 * time.Hour
)

const (
	// awayFor is how long an alert waits for a node that went away while it
	// sounded.
	awayFor = time.Minute
	// lookAgain is how often it looks for it.
	lookAgain = time.Second
)

// How an alert gets quieter, and back.
const (
	duckDB   = -20
	duckRamp = 100 * time.Millisecond
	backRamp = 500 * time.Millisecond
)

// errExpired ends a playback that has gone on for as long as it may.
var errExpired = errors.New("it went on for as long as it may")

// Item is one part of what is heard: a recording or a text.
type Item struct {
	Audio []byte // a WAV (PCM16) or Ogg Opus file
	Text  string
}

// Loop has the items heard again and again.
type Loop struct {
	Pause time.Duration // silence in between
}

// Request asks for a playback.
type Request struct {
	RequestID string   // the client's own name for it
	NodeIDs   []string // nil: every node that is always there
	Role      Role
	Items     []Item
	Loop      *Loop
	Max       time.Duration // how long it may go on, from its first sound; 0: until it is over
	Volume    int           // percent of full
	FadeIn    time.Duration // from silence to there
	Priority  int           // among what waits
	InCall    brain.CallMode
}

// Validate refuses what makes no sense, before anything is played.
func (r Request) Validate() error {
	switch {
	case r.Role != Announcement && r.Role != Alert:
		return fmt.Errorf("role must be %s or %s", Announcement, Alert)
	case len(r.Items) == 0 || len(r.Items) > maxItems:
		return fmt.Errorf("play takes 1 to %d items", maxItems)
	case r.Loop != nil && r.Role != Alert:
		return fmt.Errorf("only an %s can loop", Alert)
	case r.Loop != nil && (r.Loop.Pause < 0 || r.Loop.Pause > time.Minute):
		return fmt.Errorf("the pause of a loop is 0 to 60 seconds")
	case r.Max < 0 || r.Max > LongestMax:
		return fmt.Errorf("max_seconds is 0 to %.0f", LongestMax.Seconds())
	case r.Volume < 0 || r.Volume > 100:
		return fmt.Errorf("volume is 0 to 100")
	case r.FadeIn < 0 || r.FadeIn > 10*time.Minute:
		return fmt.Errorf("fade_in_seconds is 0 to 600")
	case r.Role == Alert && r.InCall != brain.CallReject:
		return fmt.Errorf("an %s is heard in a call by itself: no call_mode", Alert)
	}
	for _, i := range r.Items {
		if (len(i.Audio) == 0) == (strings.TrimSpace(i.Text) == "") {
			return fmt.Errorf("an item is either audio or a text")
		}
		if len(i.Text) > ai.MaxTextBytes {
			return fmt.Errorf("a text exceeds %d bytes", ai.MaxTextBytes)
		}
	}
	return nil
}

// State is where a playback is.
type State string

const (
	Waiting State = "waiting" // it is being made, or waits for its turn
	Playing State = "playing" // it can be heard, or is between two times of a loop
)

// Info is a playback as others see it.
type Info struct {
	PlaybackID string   `json:"playback_id"`
	RequestID  string   `json:"request_id,omitempty"`
	Role       Role     `json:"role"`
	State      State    `json:"state"`
	NodeIDs    []string `json:"node_ids"`
}

// Event tells of a playback: "play_waiting" (it was taken), "play_started" and
// "play_completed".
type Event struct {
	Name string
	Info
	// On "play_completed":
	// Status is how it ended: "success" (heard to its end), "stopped", "expired"
	// (Request.Max), "unavailable" (no such node now, or nobody answered it),
	// "refused" (by the rules) or "error".
	Status  string
	Reason  string
	Message string
	Played  time.Duration // about how much of it was heard, where the most was
}

// Manager is every playback there is.
type Manager struct {
	brain *brain.Brain
	emit  func(Event)
	ctx   context.Context
	close context.CancelCauseFunc
	wg    sync.WaitGroup

	mu     sync.Mutex
	active []*playing
}

// New creates a Manager that tells of its playbacks to emit, which must not call it.
func New(b *brain.Brain, emit func(Event)) *Manager {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Manager{brain: b, emit: emit, ctx: ctx, close: cancel}
}

// Close ends every playback and waits for it.
func (m *Manager) Close() {
	m.mu.Lock()
	m.close(focus.ErrStopped)
	m.mu.Unlock()
	m.wg.Wait()
}

// playing is one playback.
type playing struct {
	Request
	m      *Manager
	id     string
	ctx    context.Context
	cancel context.CancelCauseFunc
	begun  func()

	state State // guarded by m.mu
}

// Start begins a playback and returns its id. It does not wait for any of it.
func (m *Manager) Start(r Request) (string, error) {
	if err := r.Validate(); err != nil {
		return "", err
	}
	if r.Loop != nil && r.Max == 0 {
		r.Max = DefaultMax
	}
	var random [6]byte
	_, _ = rand.Read(random[:])
	p := &playing{Request: r, m: m, id: "p-" + hex.EncodeToString(random[:]), state: Waiting}
	m.mu.Lock()
	switch {
	case m.ctx.Err() != nil:
		m.mu.Unlock()
		return "", errors.New("gocalis is shutting down")
	case len(m.active) >= maxActive:
		m.mu.Unlock()
		return "", errors.New("too many playbacks at once")
	}
	p.ctx, p.cancel = context.WithCancelCause(m.ctx)
	p.begun = sync.OnceFunc(p.start)
	m.active = append(m.active, p)
	m.wg.Add(1)
	info := p.info()
	m.mu.Unlock()
	m.emit(Event{Name: "play_waiting", Info: info, Status: "success"})
	go func() {
		defer m.wg.Done()
		defer p.cancel(nil)
		played, err := p.run()
		m.mu.Lock()
		m.active = slices.DeleteFunc(m.active, func(q *playing) bool { return q == p })
		info := p.info()
		m.mu.Unlock()
		ev := Event{Name: "play_completed", Info: info, Played: played}
		ev.Status, ev.Reason = outcome(err)
		if err != nil {
			ev.Message = err.Error()
		}
		m.emit(ev)
	}()
	return p.id, nil
}

// List is every playback there is, the oldest first.
func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	infos := make([]Info, 0, len(m.active))
	for _, p := range m.active {
		infos = append(infos, p.info())
	}
	return infos
}

// Stop ends the playback with that id, or those a client named so. It returns what
// there was to stop.
func (m *Manager) Stop(playbackID, requestID string) []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	var stopped []Info
	for _, p := range m.active {
		if playbackID != "" && p.id == playbackID || playbackID == "" && requestID != "" && p.RequestID == requestID {
			p.cancel(focus.ErrStopped)
			stopped = append(stopped, p.info())
		}
	}
	return stopped
}

// info needs m.mu.
func (p *playing) info() Info {
	nodes := slices.Clone(p.NodeIDs)
	if nodes == nil {
		nodes = []string{"all"}
	}
	return Info{PlaybackID: p.id, RequestID: p.RequestID, Role: p.Role, State: p.state, NodeIDs: nodes}
}

// start: something of it can be heard now.
func (p *playing) start() {
	if p.Max > 0 {
		timer := time.AfterFunc(p.Max, func() { p.cancel(errExpired) })
		context.AfterFunc(p.ctx, func() { timer.Stop() })
	}
	p.m.mu.Lock()
	p.state = Playing
	info := p.info()
	p.m.mu.Unlock()
	p.m.emit(Event{Name: "play_started", Info: info, Status: "success"})
}

func outcome(err error) (status, reason string) {
	switch {
	case err == nil:
		return "success", ""
	case errors.Is(err, errExpired):
		return "expired", ""
	case errors.Is(err, focus.ErrPreempted):
		return "stopped", "call"
	case errors.Is(err, focus.ErrStopped):
		return "stopped", ""
	case errors.Is(err, focus.ErrIntercomActive):
		return "refused", "call"
	case errors.Is(err, audionode.ErrUnanswered):
		return "unavailable", "unanswered"
	case errors.Is(err, audionode.ErrHungUp):
		return "unavailable", "hung_up"
	case errors.Is(err, brain.ErrNotRegistered):
		return "unavailable", "not_ready"
	}
	return "error", ""
}

// why is the error of something that ran on ctx: what ended that, if it did.
func why(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

func (p *playing) run() (time.Duration, error) {
	if p.Role == Alert {
		return p.alert()
	}
	claim := focus.Claim{Use: focus.Clip, Priority: p.Priority, Tag: p.ref()}
	if !slices.ContainsFunc(p.Items, func(i Item) bool { return i.Text == "" }) {
		claim.Use = focus.Announcement // the wake word may cut what is only said
	}
	var length time.Duration
	err := p.m.brain.PlayOn(p.ctx, p.NodeIDs, claim, p.InCall, func(ctx context.Context) (brain.Sound, error) {
		sound, err := p.make(ctx)
		sound.PCM = p.shape(sound, 0)
		length = duration(sound)
		return sound, err
	}, p.begun)
	var stopped *brain.StoppedError
	if errors.As(err, &stopped) {
		length = stopped.Played
	} else if err != nil {
		if length = 0; errors.Is(context.Cause(p.ctx), errExpired) {
			length = p.Max
		}
	}
	return length, why(p.ctx, err)
}

func (p *playing) ref() brain.PlaybackRef {
	return brain.PlaybackRef{PlaybackID: p.id, RequestID: p.RequestID}
}

func duration(s brain.Sound) time.Duration {
	if s.Rate <= 0 {
		return 0
	}
	return time.Duration(len(s.PCM)) * time.Second / time.Duration(s.Rate)
}

// make is the items as one sound.
func (p *playing) make(ctx context.Context) (brain.Sound, error) {
	var parts []brain.Sound
	var whole brain.Sound
	var says []string
	for n, i := range p.Items {
		var part brain.Sound
		if i.Text != "" {
			pcm, rate, err := p.m.brain.Synthesize(ctx, i.Text, p.Priority)
			if err != nil {
				return whole, err
			}
			part = brain.Sound{PCM: pcm, Rate: rate}
			says = append(says, i.Text)
		} else {
			samples, rate, err := audio.DecodeAudio(i.Audio, ai.MaxAudioSeconds)
			if err != nil {
				return whole, fmt.Errorf("item %d: %w", n+1, err)
			}
			part = brain.Sound{PCM: audio.FloatToPCM16(samples), Rate: rate}
		}
		whole.Rate = max(whole.Rate, part.Rate)
		parts = append(parts, part)
	}
	for _, part := range parts {
		if part.Rate > 0 && part.Rate != whole.Rate {
			part.PCM = audio.ResampleInt16(part.PCM, part.Rate, whole.Rate)
		}
		whole.PCM = append(whole.PCM, part.PCM...)
	}
	whole.Says = strings.Join(says, " ")
	if len(whole.PCM) == 0 {
		return whole, errors.New("there is nothing to hear in it")
	}
	return whole, nil
}

// shape is the sound at its volume, at from the beginning of the playback.
func (p *playing) shape(s brain.Sound, at time.Duration) []int16 {
	if p.Volume == 100 && at >= p.FadeIn {
		return s.PCM
	}
	// Half the volume is to sound half as loud: the level goes with its square.
	full := float64(p.Volume) / 100
	out := make([]int16, len(s.PCM))
	first, fade := at.Seconds()*float64(s.Rate), p.FadeIn.Seconds()*float64(s.Rate)
	for i, x := range s.PCM {
		v := full
		if t := first + float64(i); t < fade {
			v *= t / fade
		}
		out[i] = int16(float64(x) * v * v)
	}
	return out
}

// alert has it sound on each of its nodes, which do not wait for one another.
func (p *playing) alert() (time.Duration, error) {
	nodes := p.NodeIDs
	if nodes == nil {
		for _, n := range p.m.brain.ListNodes() {
			if !p.m.brain.IsCallee(n.NodeID) {
				nodes = append(nodes, n.NodeID)
			}
		}
	}
	if !slices.ContainsFunc(nodes, func(id string) bool { return p.m.brain.GetNodeHandle(id) != nil }) {
		return 0, fmt.Errorf("node '%s' %w", strings.Join(nodes, "', '"), brain.ErrNotRegistered)
	}
	sound, err := p.make(p.ctx)
	if err != nil {
		return 0, why(p.ctx, err)
	}
	played, errs := make([]time.Duration, len(nodes)), make([]error, len(nodes))
	var wg sync.WaitGroup
	for i, id := range nodes {
		wg.Go(func() { played[i], errs[i] = p.ring(id, sound) })
	}
	wg.Wait()
	// It went as it did where it went best.
	order := []string{"success", "expired", "stopped"}
	rank := func(err error) int {
		status, _ := outcome(err)
		if i := slices.Index(order, status); i >= 0 {
			return i
		}
		return len(order)
	}
	return slices.Max(played), slices.MinFunc(errs, func(a, b error) int { return rank(a) - rank(b) })
}

// ring has the alert sound on one node, and waits for one that goes away
// meanwhile.
func (p *playing) ring(nodeID string, sound brain.Sound) (played time.Duration, err error) {
	// Whoever hung up is not to be called again.
	callee := p.m.brain.IsCallee(nodeID)
	began := false
	var lost time.Time
	for {
		turn, err := p.m.brain.Acquire(p.ctx, nodeID, focus.Claim{Use: focus.Alert, Priority: p.Priority, Tag: p.ref()})
		if err == nil {
			before := played
			err = p.sound(turn, sound, &played)
			turn.Release()
			if err == nil {
				return played, nil
			}
			if played > before {
				began, lost = true, time.Time{}
			}
		}
		if p.ctx.Err() != nil {
			return played, context.Cause(p.ctx)
		}
		if lost.IsZero() {
			lost = time.Now()
		}
		if errors.Is(err, focus.ErrStopped) || callee || !began {
			return played, err
		}
		if time.Since(lost) > awayFor {
			return played, fmt.Errorf("node '%s' went away: %w", nodeID, brain.ErrNotRegistered)
		}
		select {
		case <-time.After(lookAgain):
		case <-p.ctx.Done():
		}
	}
}

// sound plays the alert on a node it has, and follows what the others do to it. It
// adds to played how much was heard.
func (p *playing) sound(turn *brain.Turn, sound brain.Sound, played *time.Duration) error {
	out, paused := turn.Handle.Output, false
	var pb audionode.Playback
	out.SetGain(audionode.Alert, 0, 0)
	follow := func(k focus.Kind) {
		switch k {
		case focus.Full:
			out.SetGain(audionode.Alert, 0, backRamp)
		case focus.Duck:
			out.SetGain(audionode.Alert, duckDB, duckRamp)
		case focus.Mute:
			out.SetGain(audionode.Alert, audionode.Silent, duckRamp)
		}
		if paused = k == focus.Pause; pb != nil && paused {
			pb.Pause()
		} else if pb != nil {
			pb.Resume()
		}
	}
	// wait waits for done, or the end of the turn.
	wait := func(done <-chan struct{}) bool {
		for {
			select {
			case <-done:
				return true
			case k := <-turn.Effects():
				follow(k)
			case <-turn.Context().Done():
				return false
			}
		}
	}
	for {
		said := p.m.brain.Saying(sound.Says)
		pb = out.Play(audionode.Alert, audionode.NewSliceSource(p.shape(sound, *played), sound.Rate), audionode.PlayOptions{})
		if paused {
			pb.Pause()
		}
		p.begun()
		if !wait(pb.Done()) {
			pb.Stop()
			<-pb.Done()
		}
		said()
		*played += pb.Heard()
		err := focus.Reason(turn.Context(), pb.Err())
		if err != nil || p.Loop == nil {
			return err
		}
		pb = nil
		gap, over := context.WithTimeout(context.Background(), p.Loop.Pause)
		on := wait(gap.Done())
		over()
		if !on {
			return focus.Reason(turn.Context(), turn.Context().Err())
		}
	}
}

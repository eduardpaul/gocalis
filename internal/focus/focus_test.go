package focus

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audionode"
)

// asked requests in the background.
type asked struct {
	grant *Grant
	err   error
	done  chan struct{}
}

func ask(ctx context.Context, f *Focus, c Claim) *asked {
	a := &asked{done: make(chan struct{})}
	before := f.Waiting()
	go func() {
		a.grant, a.err = f.Request(ctx, c)
		close(a.done)
	}()
	for range 2000 {
		select {
		case <-a.done:
			return a
		default:
		}
		if f.Waiting() > before {
			return a
		}
		time.Sleep(100 * time.Microsecond)
	}
	return a
}

func (a *asked) answered() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

func (a *asked) get(t *testing.T) *Grant {
	t.Helper()
	select {
	case <-a.done:
		if a.err != nil {
			t.Fatal(a.err)
		}
		return a.grant
	case <-time.After(time.Second):
		t.Fatal("the claim still waits")
		return nil
	}
}

func hold(t *testing.T, f *Focus, u Use) *Grant {
	t.Helper()
	g, err := f.Request(context.Background(), Claim{Use: u})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// What becomes of two uses of a node. The row is there first, the column comes.
// Each cell says what the row does from then on (full, duck, mute, pause, or why
// it ended), and what becomes of the column: in (with what it does), wait, or why
// it was refused.
const table = `
             | media         | announcement | clip         | alert        | heard        | asked        | woken        | replying     | tone         | call
media        | replaced wait | duck in      | duck in      | duck in      | duck in      | pause in     | pause in     | pause in     | pause in     | pause in
announcement | full in:duck  | full wait    | full wait    | full in:duck | full in      | full wait    | stopped wait | full wait    | full wait    | preempted wait
clip         | full in:duck  | full wait    | full wait    | full in:duck | full in      | full wait    | full wait    | full wait    | full wait    | preempted wait
alert        | full in:duck  | duck in      | duck in      | full wait    | duck in      | duck in      | duck in      | duck in      | full wait    | duck in
heard        | full in:duck  | full wait    | full wait    | full in:duck | full wait    | full wait    | full in      | full wait    | full wait    | preempted wait
asked        | full in:pause | full wait    | full wait    | full in:duck | full in      | full wait    | full wait    | full wait    | full wait    | preempted wait
woken        | full in:pause | full wait    | full wait    | full in:duck | full in      | full wait    | full wait    | full wait    | full wait    | preempted wait
listening    | full in:pause | full wait    | full wait    | full in:mute | full in      | full wait    | full wait    | full wait    | full wait    | preempted wait
awaiting     | full in:pause | full wait    | full wait    | full in:duck | full in      | full wait    | stopped wait | full wait    | full wait    | preempted wait
replying     | full in:pause | full wait    | full wait    | full in:duck | full in      | full wait    | stopped wait | full wait    | full wait    | preempted wait
closing      | full in:pause | full in      | full in      | full in      | full in      | stopped wait | stopped wait | stopped wait | full wait    | preempted wait
tone         | full in:pause | yielded wait | yielded wait | yielded wait | yielded wait | yielded wait | yielded wait | yielded wait | full wait    | preempted wait
call         | full in:pause | full refused | full refused | full in:duck | full refused | full refused | full refused | full refused | full refused | full refused
`

func TestEveryRule(t *testing.T) {
	byName := make(map[string]Use)
	for u := range uses {
		byName[u.String()] = u
	}
	whys := map[string]error{"replaced": ErrReplaced, "stopped": ErrStopped, "preempted": ErrPreempted, "yielded": ErrYielded}
	lines := strings.Split(strings.TrimSpace(table), "\n")
	columns := strings.Split(lines[0], "|")[1:]
	if len(lines) != int(uses)+1 || len(columns) != int(uses)-3 { // nobody claims a node to listen, wait or close
		t.Fatalf("the table has %d rows and %d columns", len(lines)-1, len(columns))
	}
	now := func(g *Grant) string {
		if cause := context.Cause(g.Context()); cause != nil {
			for name, why := range whys {
				if errors.Is(cause, why) {
					return name
				}
			}
			return cause.Error()
		}
		kind := Full
		select {
		case kind = <-g.Effects():
		default:
		}
		return kind.String()
	}
	for _, line := range lines[1:] {
		cells := strings.Split(line, "|")
		row := strings.TrimSpace(cells[0])
		for i, cell := range cells[1:] {
			column := strings.TrimSpace(columns[i])
			t.Run(row+" then "+column, func(t *testing.T) {
				f := New()
				var there *Grant
				if u := byName[row]; u == Listening || u == Awaiting || u == Closing {
					there = hold(t, f, Asked)
					there.SetUse(u)
				} else {
					there = hold(t, f, u)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				comes := ask(ctx, f, Claim{Use: byName[column]})
				got := now(there) + " "
				switch {
				case !comes.answered():
					got += "wait"
				case errors.Is(comes.err, ErrIntercomActive):
					got += "refused"
				case comes.err != nil:
					t.Fatal(comes.err)
				default:
					got += "in"
					if k := now(comes.grant); k != "full" {
						got += ":" + k
					}
				}
				if want := strings.TrimSpace(cell); got != want {
					t.Errorf("%s, want %s", got, want)
				}
				// What waits gets in once the other has gone.
				if strings.HasSuffix(got, "wait") {
					there.Release()
					comes.get(t).Release()
				}
			})
		}
	}
}

func TestEffectsComeAndGo(t *testing.T) {
	f := New()
	music := hold(t, f, Media)
	next := func(want Kind) {
		t.Helper()
		select {
		case k := <-music.Effects():
			if k != want {
				t.Fatalf("the music is told %v, want %v", k, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("the music is never told %v", want)
		}
	}
	heard := hold(t, f, Heard)
	next(Duck)
	woken := hold(t, f, Woken) // the strongest counts
	next(Pause)
	heard.Release()
	if len(music.Effects()) != 0 {
		t.Fatal("told again what it does already")
	}
	alarm := hold(t, f, Alert)
	if k := <-alarm.Effects(); k != Duck {
		t.Fatalf("the alarm is told %v", k)
	}
	woken.SetUse(Listening)
	if k := <-alarm.Effects(); k != Mute {
		t.Fatalf("the alarm is told %v while somebody speaks", k)
	}
	woken.Release()
	next(Duck)
	// Only the latest is kept.
	alarm.Release()
	call := hold(t, f, Call)
	next(Pause)
	call.Release()
	next(Full)
}

// What waits goes by priority, then by arrival; texts and questions alike, so
// that a client's own order is kept. A conversation begun by the wake word goes
// before all of it, and a call before that.
func TestTheOrderOfWhatWaits(t *testing.T) {
	f := New()
	first := hold(t, f, Asked)
	names := []string{"low", "text", "question", "high", "woken"}
	waiting := map[string]*asked{
		"low":      ask(context.Background(), f, Claim{Use: Announcement, Priority: 1}),
		"text":     ask(context.Background(), f, Claim{Use: Announcement, Priority: 5}),
		"question": ask(context.Background(), f, Claim{Use: Asked, Priority: 5}),
		"high":     ask(context.Background(), f, Claim{Use: Announcement, Priority: 9}),
		"woken":    ask(context.Background(), f, Claim{Use: Woken}),
	}
	before := first
	for _, want := range []string{"woken", "high", "text", "question", "low"} {
		before.Release()
		before = waiting[want].get(t)
		for _, name := range names {
			if w := waiting[name]; name != want && w.answered() && w.grant.Context().Err() == nil {
				t.Fatalf("%s got in with %s", name, want)
			}
		}
	}
	before.Release()
}

func TestACallTakesTheNodeOver(t *testing.T) {
	f := New()
	speech := hold(t, f, Announcement)
	queued := ask(context.Background(), f, Claim{Use: Asked, Priority: 1000})
	call := ask(context.Background(), f, Claim{Use: Call})
	if !errors.Is(context.Cause(speech.Context()), ErrPreempted) {
		t.Fatal("the speech goes on")
	}
	<-queued.done
	if !errors.Is(queued.err, ErrIntercomActive) {
		t.Fatalf("what waited: %v", queued.err)
	}
	// Refused from the moment the call wants the node, not only once it has it.
	if _, err := f.Request(context.Background(), Claim{Use: Announcement}); !errors.Is(err, ErrIntercomActive) {
		t.Fatalf("a new one: %v", err)
	}
	if call.answered() {
		t.Fatal("the call got the node before the speech had let go")
	}
	speech.Release()
	call.get(t).Release()
	hold(t, f, Announcement).Release()
}

func TestAnAbandonedTakeoverLeavesNothing(t *testing.T) {
	f := New()
	speech := hold(t, f, Announcement)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := f.Request(ctx, Claim{Use: Call}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	next := ask(context.Background(), f, Claim{Use: Announcement})
	speech.Release()
	next.get(t).Release()
}

func TestACanceledClaim(t *testing.T) {
	f := New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if g, err := f.Request(ctx, Claim{}); g != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("%v, %v", g, err)
	}
	g := hold(t, f, Announcement)
	ctx, cancel = context.WithCancel(context.Background())
	w := ask(ctx, f, Claim{Use: Announcement, Priority: 10})
	cancel()
	<-w.done
	if !errors.Is(w.err, context.Canceled) || f.Waiting() != 0 {
		t.Fatalf("%v, %d wait", w.err, f.Waiting())
	}
	g.Release()
	g.Release() // more than once
	hold(t, f, Announcement).Release()
}

func TestANodeThatGoes(t *testing.T) {
	f := New()
	g := hold(t, f, Announcement)
	w := ask(context.Background(), f, Claim{Use: Announcement})
	f.Close()
	<-w.done
	if !errors.Is(w.err, ErrClosed) || !errors.Is(context.Cause(g.Context()), audionode.ErrHungUp) {
		t.Fatalf("%v, %v", w.err, context.Cause(g.Context()))
	}
	if _, err := f.Request(context.Background(), Claim{}); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestStop(t *testing.T) {
	f := New()
	music, speech := hold(t, f, Media), hold(t, f, Announcement)
	queued := ask(context.Background(), f, Claim{Use: Announcement})
	dropped := false
	e := f.Expect(Announcement, func() { dropped = true })

	if !f.Stop(Asked, Announcement) || !errors.Is(context.Cause(speech.Context()), ErrStopped) {
		t.Fatal("the speech goes on")
	}
	if queued.answered() || dropped || music.Context().Err() != nil {
		t.Fatal("more was stopped than was asked for")
	}
	if f.Stop(Asked, Announcement) {
		t.Fatal("stopped twice")
	}
	if !f.Drop(Asked, Announcement) || !dropped || e.Over() {
		t.Fatal("what was to come was not dropped")
	}
	<-queued.done
	if !errors.Is(queued.err, ErrStopped) {
		t.Fatal(queued.err)
	}
	speech.Release()
	music.Release()
}

// Claims of every kind at random moments, given up or stopped at random: nobody
// is left waiting, and no two that exclude each other are in at once.
func TestNobodyIsLeftWaiting(t *testing.T) {
	f := New()
	var mu sync.Mutex
	in := make(map[Use]int)
	check := func() {
		if talk := in[Announcement] + in[Clip] + in[Asked] + in[Woken] + in[Replying] + in[Call] + in[Tone]; talk > 1 || in[Media] > 1 || in[Alert] > 1 {
			t.Errorf("in at once: %v", in)
		}
	}
	var wg sync.WaitGroup
	var admitted int
	for i := range 400 {
		r := rand.New(rand.NewSource(int64(i)))
		u := []Use{Media, Announcement, Clip, Alert, Heard, Asked, Woken, Replying, Tone, Call}[r.Intn(10)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(r.Intn(300)) * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if r.Intn(4) == 0 {
				time.AfterFunc(time.Duration(r.Intn(20))*time.Millisecond, cancel)
			}
			g, err := f.Request(ctx, Claim{Use: u, Priority: r.Intn(3)})
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("%v was left waiting", u)
				}
				return
			}
			mu.Lock()
			admitted++
			in[u]++
			check()
			mu.Unlock()
			if u == Asked || u == Woken {
				g.SetUse(Listening)
			}
			if u == Replying {
				g.SetUse([]Use{Awaiting, Replying}[r.Intn(2)])
			}
			select {
			case <-time.After(time.Duration(r.Intn(8)) * time.Millisecond):
			case <-g.Context().Done():
			}
			if r.Intn(10) == 0 {
				all := []Use{Media, Announcement, Clip, Alert, Asked, Woken, Listening, Awaiting, Replying, Call, Tone}
				if r.Intn(2) == 0 {
					f.Drop(all...)
				}
				f.Stop(all...)
			}
			mu.Lock()
			in[u]--
			mu.Unlock()
			g.Release()
		}()
	}
	wg.Wait()
	if n := f.Waiting(); n != 0 || f.Uses() != 0 {
		t.Fatalf("%d wait, in use for %v", n, f.Uses())
	}
	if admitted < 100 {
		t.Fatalf("only %d got in: nothing was tested", admitted)
	}
}

// A claim that would have to wait, or end something, is not tried.
func TestTry(t *testing.T) {
	f := New()
	ctx := context.Background()
	g := hold(t, f, Awaiting)
	heard := f.Try(ctx, Claim{Use: Heard, Tag: "me"})
	if heard == nil || f.Holder(Heard) != "me" || !f.Uses().Has(Heard) {
		t.Fatal("not let in, or not known")
	}
	if f.Try(ctx, Claim{Use: Woken}) != nil || g.Context().Err() != nil {
		t.Fatal("it ended the other")
	}
	heard.Release()
	if f.Holder(Heard) != nil {
		t.Fatal("still there")
	}
	select {
	case <-f.Changes():
	default:
		t.Fatal("nobody was told of a change")
	}
}

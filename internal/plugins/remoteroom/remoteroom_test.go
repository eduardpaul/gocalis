package remoteroom

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gopkg.in/yaml.v3"

	"gocalis/internal/audionode"
	"gocalis/internal/config"
	"gocalis/internal/plugin"
)

func settings(t *testing.T, text string) config.PluginConfig {
	t.Helper()
	cfg := config.PluginConfig{ID: "telegram", Type: "remote_room"}
	if err := yaml.Unmarshal([]byte(text), &cfg.Settings); err != nil {
		t.Fatal(err)
	}
	cfg.Settings = *cfg.Settings.Content[0]
	return cfg
}

func start(t *testing.T) (*Plugin, string) {
	t.Helper()
	p, err := New(settings(t, "{listen: '127.0.0.1:0', token: secret, echo_free: true}"), plugin.Host{ID: "telegram"})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("the plugin did not stop")
		}
	})
	return p, "ws://" + ln.Addr().String()
}

// program is the other side of the wire.
type program struct {
	t     *testing.T
	conn  *websocket.Conn
	texts chan message
	audio chan []byte
	over  chan struct{}
}

func connect(t *testing.T, p *Plugin, url string) *program {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": {"Bearer secret"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	pr := &program{t: t, conn: conn, texts: make(chan message, 10), audio: make(chan []byte, 1000), over: make(chan struct{})}
	go func() {
		defer close(pr.over)
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.BinaryMessage {
				pr.audio <- data
				continue
			}
			var m message
			if json.Unmarshal(data, &m) == nil {
				pr.texts <- m
			}
		}
	}()
	until(t, "the program is there", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.current != nil && p.current.conn.RemoteAddr().String() == conn.LocalAddr().String()
	})
	return pr
}

func (pr *program) tell(m message) {
	pr.t.Helper()
	if err := pr.conn.WriteJSON(m); err != nil {
		pr.t.Fatal(err)
	}
}

func (pr *program) next(kind string) message {
	pr.t.Helper()
	select {
	case m := <-pr.texts:
		if m.Type != kind {
			pr.t.Fatalf("got %+v, want a %q", m, kind)
		}
		return m
	case <-time.After(3 * time.Second):
		pr.t.Fatalf("no %q", kind)
	}
	return message{}
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("not so in 3 s: %s", what)
}

type called struct {
	line audionode.Line
	err  error
}

func call(ctx context.Context, p *Plugin) chan called {
	out := make(chan called, 1)
	go func() {
		l, err := p.Call(ctx)
		out <- called{l, err}
	}()
	return out
}

func result(t *testing.T, c chan called) called {
	t.Helper()
	select {
	case r := <-c:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal("the call did not come out")
	}
	return called{}
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	case <-time.After(3 * time.Second):
		return false
	}
}

func TestCallAnsweredTalkedAndReleased(t *testing.T) {
	p, url := start(t)
	heard := make(chan []float32, 10)
	p.OnAudio(func(s []float32) { heard <- s })
	pr := connect(t, p, url)

	c := call(context.Background(), p)
	id := pr.next("call").ID
	if p.Answered() {
		t.Error("answered while it rings")
	}
	pr.tell(message{Type: "line", Open: true})
	pr.tell(message{Type: "answered", ID: id})
	r := result(t, c)
	if r.err != nil || !p.Answered() {
		t.Fatalf("err %v, answered %v", r.err, p.Answered())
	}

	frame := make([]byte, 640)
	binary.LittleEndian.PutUint16(frame, 16384)
	if err := pr.conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-heard:
		if len(s) != 320 || s[0] != 0.5 {
			t.Errorf("heard %d samples, the first %v", len(s), s[0])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the room was not heard")
	}

	began := time.Now()
	if err := p.PlayStream(context.Background(), audionode.NewSliceSource(make([]int16, 4800), 24000)); err != nil { // 200 ms
		t.Fatal(err)
	}
	if took := time.Since(began); took < 150*time.Millisecond || took > 600*time.Millisecond {
		t.Errorf("200 ms played in %v", took)
	}
	until(t, "ten frames arrive", func() bool { return len(pr.audio) == 10 })
	if f := <-pr.audio; len(f) != 640 {
		t.Errorf("a frame of %d bytes", len(f))
	}

	r.line.Release(true)
	r.line.Release(true)
	if m := pr.next("release"); m.ID != id || !m.HangUp {
		t.Errorf("released %+v", m)
	}
	pr.tell(message{Type: "line"})
	if !closed(r.line.Gone()) {
		t.Error("the line is not gone")
	}
	if err := p.PlayStream(context.Background(), audionode.NewSliceSource(make([]int16, 320), 16000)); !errors.Is(err, audionode.ErrHungUp) {
		t.Errorf("playing to nobody: %v", err)
	}
	if len(pr.texts) != 0 {
		t.Errorf("released twice: %+v", <-pr.texts)
	}
}

func TestHowACallFails(t *testing.T) {
	p, url := start(t)
	if _, err := p.Call(context.Background()); !errors.Is(err, errAway) {
		t.Errorf("without the program: %v", err)
	}
	pr := connect(t, p, url)
	for _, c := range []struct {
		reply message
		want  string
	}{
		{message{Type: "failed", Reason: "unanswered"}, audionode.ErrUnanswered.Error()},
		{message{Type: "failed", Reason: "hung_up"}, audionode.ErrHungUp.Error()},
		{message{Type: "failed", Reason: "error", Message: "no Telegram"}, "no Telegram"},
		{message{Type: "answered"}, audionode.ErrHungUp.Error()}, // with the line closed
	} {
		out := call(context.Background(), p)
		c.reply.ID = pr.next("call").ID
		pr.tell(c.reply)
		if r := result(t, out); r.err == nil || r.err.Error() != c.want {
			t.Errorf("%+v: %v", c.reply, r.err)
		}
	}
}

func TestGivingUpTellsTheProgram(t *testing.T) {
	p, url := start(t)
	pr := connect(t, p, url)
	ctx, cancel := context.WithCancel(context.Background())
	out := call(ctx, p)
	id := pr.next("call").ID
	cancel()
	if r := result(t, out); !errors.Is(r.err, context.Canceled) {
		t.Errorf("gave up: %v", r.err)
	}
	if m := pr.next("release"); m.ID != id {
		t.Errorf("released %d, not %d", m.ID, id)
	}
	pr.tell(message{Type: "answered", ID: id}) // too late: no harm
}

// The program going, or coming back on a new connection, ends what was going on.
// The intercom lets a turn go with its lock held: a program that has stopped
// reading must not hold up every call of the house.
func TestAStalledProgramDoesNotHoldUpARelease(t *testing.T) {
	p, url := start(t)
	pr := connect(t, p, url)
	c := call(context.Background(), p)
	id := pr.next("call").ID
	pr.tell(message{Type: "line", Open: true})
	pr.tell(message{Type: "answered", ID: id})
	got := result(t, c)
	if got.err != nil {
		t.Fatal(got.err)
	}
	p.mu.Lock()
	s := p.current
	p.mu.Unlock()
	s.writeMu.Lock() // a write that does not get through
	released := make(chan struct{})
	go func() { got.line.Release(true); close(released) }()
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Error("the release waited for the program")
	}
	s.writeMu.Unlock()
	if m := pr.next("release"); m.ID != id || !m.HangUp {
		t.Errorf("released with %+v", m)
	}
}

func TestConnectionLost(t *testing.T) {
	p, url := start(t)
	pr := connect(t, p, url)
	pr.tell(message{Type: "line", Open: true})
	until(t, "the line is open", p.Answered)
	out := call(context.Background(), p)
	pr.tell(message{Type: "answered", ID: pr.next("call").ID})
	r := result(t, out)
	if r.err != nil {
		t.Fatal(r.err)
	}
	ringing := call(context.Background(), p)
	pr.next("call")
	played := make(chan error, 1)
	go func() {
		played <- p.PlayStream(context.Background(), audionode.NewSliceSource(make([]int16, 16000*5), 16000))
	}()
	time.Sleep(50 * time.Millisecond)

	again := connect(t, p, url)
	if !closed(r.line.Gone()) || !closed(pr.over) {
		t.Fatal("the old connection still counts")
	}
	if err := result(t, ringing).err; !errors.Is(err, errAway) {
		t.Errorf("the call that rang: %v", err)
	}
	select {
	case err := <-played:
		if !errors.Is(err, audionode.ErrHungUp) {
			t.Errorf("what was playing: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("it goes on playing")
	}
	if p.Answered() {
		t.Error("the line is open on a new connection")
	}
	again.conn.Close()
	until(t, "the program is gone", func() bool { return !p.Status().Ready })
}

func TestWrongTokenIsRefused(t *testing.T) {
	_, url := start(t)
	_, res, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": {"Bearer guess"}})
	if err == nil || res == nil || res.StatusCode != http.StatusUnauthorized {
		t.Errorf("%v, %v", res, err)
	}
}

func TestSettings(t *testing.T) {
	for _, text := range []string{"{token: a}", "{listen: here, token: a}", "{listen: ':9096'}", "{listen: ':9096', token: a, chat: x}"} {
		if _, err := New(settings(t, text), plugin.Host{}); err == nil {
			t.Errorf("%s was taken", text)
		}
	}
}

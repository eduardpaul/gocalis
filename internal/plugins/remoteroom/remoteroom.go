// Package remoteroom is the "remote_room" plugin: a node of gocalis whose sound
// is another program's, and which somebody has to answer. telecall, which puts
// the node in a Telegram group's voice chat, is the program it is made for.
//
// The program connects to the plugin over a WebSocket and stays connected. The
// node, whose id is the plugin's, is there all the time; without the program,
// calling it fails. gocalis says when it needs somebody on the node ("call")
// and when it is done with them ("release"); the program rings, hangs up, and
// tells whether anybody is on the line. gocalis knows nothing of how.
//
// The wire is binary messages of 20 ms of mono 16 kHz PCM16, little endian, in
// both directions, at the pace they play, and text messages with a JSON
// object (message):
//
//	gocalis -> program   {"type":"call","id":7}                   have somebody on the line for turn 7
//	                     {"type":"release","id":7,"hang_up":true} turn 7 is over, or gave up waiting
//	program -> gocalis   {"type":"line","open":true}              somebody is on the line now, or nobody any more
//	                     {"type":"answered","id":7}               turn 7 has them (the line is open)
//	                     {"type":"failed","id":7,"reason":"unanswered"|"hung_up"|"error","message":"..."}
//
// The line counts as closed when the program connects. Closing it ends every
// turn on it: they are not released one by one. The program proves who it is
// with "Authorization: Bearer <token>".
package remoteroom

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/config"
	"gocalis/internal/plugin"
)

func init() {
	plugin.Register("remote_room", func(cfg config.PluginConfig, host plugin.Host) (plugin.Plugin, error) {
		return New(cfg, host)
	})
}

const (
	wireRate     = 16000
	frameTime    = 20 * time.Millisecond
	frameSamples = wireRate / 50

	pingEvery    = 5 * time.Second
	readTimeout  = 15 * time.Second
	writeTimeout = 5 * time.Second
	// The text messages that can wait for a program that is slow to read them.
	outboxSize = 64
	// The largest message taken from the program: a second of audio.
	maxMessage = wireRate * 2
)

// listenRetry is how long until another try when the address to listen on is
// not there (yet): after a power cut gocalis may start before the network is up.
var listenRetry = 5 * time.Second

var errAway = errors.New("the program behind this room is not connected")

// Settings is the plugin's part of the configuration.
type Settings struct {
	// Listen is the address the program connects to, "127.0.0.1:9096" say.
	Listen string `yaml:"listen"`
	// Token is the secret the program shows.
	Token string `yaml:"token"`
	// EchoFree says that what is heard from the room never carries what gocalis
	// plays in it, as in a voice chat, which sends each member the others only.
	EchoFree bool `yaml:"echo_free"`
}

// Plugin is one configured remote room.
type Plugin struct {
	host     plugin.Host
	settings Settings

	mu       sync.Mutex
	current  *session // the program's connection; nil without one
	detail   string
	stopping bool
	lastID   uint64
	sessions sync.WaitGroup

	audioMu sync.Mutex
	onAudio func(samples []float32)
}

var (
	_ audionode.AudioNode = (*Plugin)(nil)
	_ audionode.Callee    = (*Plugin)(nil)
	_ audionode.EchoFree  = (*Plugin)(nil)
)

// session is one connection of the program.
type session struct {
	conn    *websocket.Conn
	from    string
	once    sync.Once
	gone    chan struct{} // closed when the connection is over
	writeMu sync.Mutex
	outbox  chan message // the text messages to send, in order (see tell)

	// Guarded by Plugin.mu.
	line  chan struct{}          // closed when the line closes; nil while it is
	calls map[uint64]chan answer // the turns waiting for somebody
}

// answer is how a call came out.
type answer struct {
	line <-chan struct{}
	err  error
}

// message is a text message of the wire.
type message struct {
	Type    string `json:"type"`
	ID      uint64 `json:"id,omitempty"`
	HangUp  bool   `json:"hang_up,omitempty"`
	Open    bool   `json:"open,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

func (s *session) close() {
	s.once.Do(func() {
		close(s.gone)
		_ = s.conn.Close()
	})
}

// New checks the settings and prepares the plugin.
func New(cfg config.PluginConfig, host plugin.Host) (*Plugin, error) {
	var settings Settings
	if err := cfg.DecodeSettings(&settings); err != nil {
		return nil, err
	}
	if _, port, err := net.SplitHostPort(settings.Listen); err != nil || port == "" {
		return nil, fmt.Errorf("settings: listen must be an address and port the program can reach, not %q", settings.Listen)
	}
	if settings.Token == "" {
		return nil, errors.New("settings: token is required (the one the program shows)")
	}
	return &Plugin{host: host, settings: settings, detail: "starting"}, nil
}

// Run adds the node and takes the program's connections until ctx ends.
func (p *Plugin) Run(ctx context.Context) error {
	if p.host.AddNode == nil {
		return errors.New("no way to add the node")
	}
	remove, err := p.host.AddNode(p)
	if err != nil {
		return err
	}
	defer remove()
	for said := ""; ; {
		ln, err := net.Listen("tcp", p.settings.Listen)
		if err == nil {
			return p.serve(ctx, ln)
		}
		p.setDetail(err.Error())
		if err.Error() != said {
			said = err.Error()
			log.Printf("[Plugin %s] %v; trying again every %s\n", p.host.ID, err, listenRetry)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(listenRetry):
		}
	}
}

func (p *Plugin) serve(ctx context.Context, ln net.Listener) error {
	log.Printf("[Plugin %s] Waiting for the room's program on %s\n", p.host.ID, ln.Addr())
	p.setDetail("waiting for the program to connect")
	srv := &http.Server{Handler: http.HandlerFunc(p.handle), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()

	var err error
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	p.mu.Lock()
	p.stopping = true
	if p.current != nil {
		p.current.close()
	}
	p.mu.Unlock()
	_ = srv.Close()
	p.sessions.Wait()
	return err
}

// handle takes a connection of the program and returns when it is over.
func (p *Plugin) handle(w http.ResponseWriter, r *http.Request) {
	want := "Bearer " + p.settings.Token
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 {
		log.Printf("[Plugin %s] Refused %s: wrong token\n", p.host.ID, r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s := &session{conn: conn, from: r.RemoteAddr, gone: make(chan struct{}), outbox: make(chan message, outboxSize), calls: make(map[uint64]chan answer)}
	defer s.close()

	p.mu.Lock()
	if p.stopping {
		p.mu.Unlock()
		return
	}
	p.sessions.Add(1)
	defer p.sessions.Done()
	if p.current != nil {
		// The program restarted: its new connection is the one that counts.
		p.shut(p.current)
		p.current.close()
	}
	p.current, p.detail = s, "connected from "+s.from
	p.mu.Unlock()

	log.Printf("[Plugin %s] The room's program connected from %s\n", p.host.ID, s.from)
	go s.ping()
	go s.talk()
	err = p.listen(s)
	s.close()
	log.Printf("[Plugin %s] The room's program at %s is gone: %v\n", p.host.ID, s.from, err)
	p.mu.Lock()
	p.shut(s)
	if p.current == s {
		p.current, p.detail = nil, "waiting for the program to connect"
	}
	p.mu.Unlock()
}

// shut closes the line of a connection. The caller holds mu.
func (p *Plugin) shut(s *session) {
	if s.line != nil {
		close(s.line)
		s.line = nil
	}
}

// ping keeps a connection on which nothing else is said from being taken for
// dead, by either side.
func (s *session) ping() {
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.gone:
			return
		case <-ticker.C:
			if s.write(websocket.PingMessage, nil) != nil {
				return
			}
		}
	}
}

// listen takes what the program sends until the connection is over.
func (p *Plugin) listen(s *session) error {
	alive := func(string) error { return s.conn.SetReadDeadline(time.Now().Add(readTimeout)) }
	s.conn.SetReadLimit(maxMessage)
	s.conn.SetPongHandler(alive)
	for {
		_ = alive("")
		kind, data, err := s.conn.ReadMessage()
		if err != nil {
			return err
		}
		if kind == websocket.BinaryMessage {
			if len(data)%2 != 0 {
				return errors.New("it sent something that is not PCM16")
			}
			p.heard(s, data)
			continue
		}
		var m message
		if err := json.Unmarshal(data, &m); err != nil {
			return fmt.Errorf("it sent something that is not a message: %w", err)
		}
		p.told(s, m)
	}
}

// heard takes what the people on the line say to the node.
func (p *Plugin) heard(s *session, data []byte) {
	p.mu.Lock()
	open := p.current == s && s.line != nil
	p.mu.Unlock()
	if !open {
		return
	}
	samples := make([]float32, len(data)/2)
	for i := range samples {
		samples[i] = float32(int16(binary.LittleEndian.Uint16(data[2*i:]))) / 32768
	}
	p.audioMu.Lock()
	defer p.audioMu.Unlock()
	if p.onAudio != nil {
		p.onAudio(samples)
	}
}

// told carries out a message of the program.
func (p *Plugin) told(s *session, m message) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current != s {
		return
	}
	switch m.Type {
	case "line":
		if !m.Open {
			p.shut(s)
		} else if s.line == nil {
			s.line = make(chan struct{})
		}
	case "answered", "failed":
		waiting := s.calls[m.ID]
		if waiting == nil {
			return // that turn gave up, and the program was told
		}
		delete(s.calls, m.ID)
		switch {
		case m.Type == "answered" && s.line != nil:
			waiting <- answer{line: s.line}
		case m.Type == "answered" || m.Reason == "hung_up":
			waiting <- answer{err: audionode.ErrHungUp}
		case m.Reason == "unanswered":
			waiting <- answer{err: audionode.ErrUnanswered}
		case m.Message != "":
			waiting <- answer{err: errors.New(m.Message)}
		default:
			waiting <- answer{err: errors.New("the call failed")}
		}
	}
}

// EchoFree implements audionode.EchoFree.
func (p *Plugin) EchoFree() bool { return p.settings.EchoFree }

// Answered implements audionode.Callee.
func (p *Plugin) Answered() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current != nil && p.current.line != nil
}

// Call implements audionode.Callee: the program is asked to have somebody on
// the line. How long it rings is its own affair.
func (p *Plugin) Call(ctx context.Context) (audionode.Line, error) {
	p.mu.Lock()
	s := p.current
	if s == nil {
		p.mu.Unlock()
		return nil, errAway
	}
	p.lastID++
	id := p.lastID
	waiting := make(chan answer, 1)
	s.calls[id] = waiting
	p.mu.Unlock()

	giveUp := func(err error) (audionode.Line, error) {
		p.mu.Lock()
		delete(s.calls, id)
		p.mu.Unlock()
		return nil, err
	}
	if err := s.tell(message{Type: "call", ID: id}); err != nil {
		return giveUp(errAway)
	}
	select {
	case a := <-waiting:
		if a.err != nil {
			return nil, a.err
		}
		return &line{s: s, id: id, gone: a.line}, nil
	case <-s.gone:
		return giveUp(errAway)
	case <-ctx.Done():
		_, _ = giveUp(nil)
		_ = s.tell(message{Type: "release", ID: id})
		return nil, ctx.Err()
	}
}

// line is a turn's hold on the people in the room.
type line struct {
	s    *session
	id   uint64
	gone <-chan struct{}
	once sync.Once
}

func (l *line) Gone() <-chan struct{} { return l.gone }

func (l *line) Release(hangUp bool) {
	l.once.Do(func() { _ = l.s.tell(message{Type: "release", ID: l.id, HangUp: hangUp}) })
}

// Connect implements audionode.AudioNode. It is the program that connects.
func (p *Plugin) Connect(context.Context) error { return nil }

// Close implements audionode.AudioNode: it lets the program go.
func (p *Plugin) Close() error {
	p.mu.Lock()
	s := p.current
	p.mu.Unlock()
	if s != nil {
		s.close()
	}
	return nil
}

// OnAudio implements audionode.AudioNode.
func (p *Plugin) OnAudio(callback func(samples []float32)) {
	p.audioMu.Lock()
	p.onAudio = callback
	p.audioMu.Unlock()
}

// Play implements audionode.AudioNode.
func (p *Plugin) Play(ctx context.Context, pcm16 []int16, sampleRate int) error {
	return p.PlayStream(ctx, audionode.NewSliceSource(pcm16, sampleRate))
}

// PlayStream implements audionode.AudioNode: it sends the audio at the pace it
// plays and returns once the last of it is sent. With nobody on the line it
// fails with audionode.ErrHungUp.
func (p *Plugin) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	p.mu.Lock()
	s := p.current
	var gone chan struct{}
	if s != nil {
		gone = s.line
	}
	p.mu.Unlock()
	if gone == nil {
		return audionode.ErrHungUp
	}
	rate := src.SampleRate()
	if rate <= 0 {
		return errors.New("invalid sample rate")
	}
	var filter *audio.LowPass
	var resampler *audio.PCMResampler
	if rate != wireRate {
		resampler = audio.NewPCMResampler(rate, wireRate)
	}
	if rate > wireRate {
		filter = audio.NewLowPass(rate, wireRate)
	}

	var pending []int16
	next := time.Now()
	// send sends the whole frames that are waiting, no closer together than
	// they play.
	send := func() error {
		for ; len(pending) >= frameSamples; pending = pending[frameSamples:] {
			timer := time.NewTimer(time.Until(next))
			select {
			case <-timer.C:
			case <-gone:
				timer.Stop()
				return audionode.ErrHungUp
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
			if now := time.Now(); now.After(next.Add(5 * frameTime)) {
				next = now
			}
			next = next.Add(frameTime)
			if err := s.play(pending[:frameSamples]); err != nil {
				return audionode.ErrHungUp
			}
		}
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pcm, err := src.ReadPCM16(ctx, rate/50)
		if err != nil && err != io.EOF {
			return err
		}
		if filter != nil {
			pcm = filter.Push(pcm)
		}
		if resampler != nil {
			pcm = resampler.Push(pcm)
			if err == io.EOF {
				pcm = append(pcm, resampler.Flush()...)
			}
		}
		pending = append(pending, pcm...)
		if err == io.EOF {
			// The last frame is filled up with silence.
			if rest := len(pending) % frameSamples; rest != 0 {
				pending = append(pending, make([]int16, frameSamples-rest)...)
			}
			return send()
		}
		if err := send(); err != nil {
			return err
		}
	}
}

func (s *session) play(frame []int16) error {
	data := make([]byte, 2*len(frame))
	for i, v := range frame {
		binary.LittleEndian.PutUint16(data[2*i:], uint16(v))
	}
	return s.write(websocket.BinaryMessage, data)
}

// tell sends the message without waiting for it to be out: a turn is let go
// while the intercom's lock is held, and a program that has stopped reading must
// not hold up every call. It fails once the connection is over, and ends it when
// too many messages wait.
func (s *session) tell(m message) error {
	select {
	case <-s.gone:
		return errAway
	default:
	}
	select {
	case s.outbox <- m:
		return nil
	default:
		s.close()
		return errAway
	}
}

// talk sends what tell is given, until the connection is over.
func (s *session) talk() {
	for {
		select {
		case <-s.gone:
			return
		case m := <-s.outbox:
			data, err := json.Marshal(m)
			if err == nil {
				err = s.write(websocket.TextMessage, data)
			}
			if err != nil {
				s.close()
				return
			}
		}
	}
}

func (s *session) write(kind int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err := s.conn.WriteMessage(kind, data); err != nil {
		s.close()
		return err
	}
	return nil
}

// Command implements plugin.Plugin.
func (p *Plugin) Command(_ context.Context, cmd plugin.Command) error {
	return fmt.Errorf("unknown command '%s': a remote room has none", cmd.Name)
}

// Status implements plugin.Plugin.
func (p *Plugin) Status() plugin.Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	status := plugin.Status{Ready: p.current != nil, Detail: p.detail}
	if p.current != nil && p.current.line != nil {
		status.Detail += "; somebody is on the line"
	}
	return status
}

func (p *Plugin) setDetail(detail string) {
	p.mu.Lock()
	p.detail = detail
	p.mu.Unlock()
}

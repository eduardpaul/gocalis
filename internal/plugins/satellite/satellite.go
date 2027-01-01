// Package satellite is the "satellite" plugin: it makes a voice device on the
// network (a microphone and a speaker with an ESP32, firmware/satellite) a node
// of gocalis.
//
// The device connects to the plugin over a WebSocket and stays connected. It
// sends what its microphone hears all the time, and plays what it gets; the
// wake word, the recognizer and the voices are gocalis's, as for every node.
// The node, whose id is the plugin's, is there while the device is: it is added
// when the device connects and taken out when it is gone.
//
// The wire is binary messages of mono 16 kHz PCM16, little endian, in both
// directions, and to the device also text messages with the sign for its light
// (audionode.Sign): one word each. The device proves who it is with "Authorization: Bearer <token>".
package satellite

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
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
	plugin.Register("satellite", func(cfg config.PluginConfig, host plugin.Host) (plugin.Plugin, error) {
		return New(cfg, host)
	})
}

const (
	wireRate     = 16000
	frameTime    = 20 * time.Millisecond
	frameSamples = wireRate / 50

	// cushion is the silence each playback starts with: what the device has in
	// hand when the network holds a frame back.
	cushion = 100 * time.Millisecond
	// lead is how far ahead of the device's speaker the audio is sent. It is
	// also what is still heard after a playback is cut short.
	lead = 200 * time.Millisecond
	// tail is how long the device takes to play the last frame it got.
	tail = 100 * time.Millisecond

	// The device sends its microphone all the time, so silence on the wire
	// means it is gone.
	readTimeout  = 5 * time.Second
	writeTimeout = 5 * time.Second
	// sendBuffer is the kernel's share of what is on its way to the device.
	// Small, so that a network that stalls holds the playback back too: the
	// time the device finishes is counted from when the audio left.
	// It still holds about 300 ms of audio, for a slow network.
	sendBuffer = 8 << 10
	// The largest message taken from a device: a second of audio.
	maxMessage = wireRate * 2
)

// listenRetry is how long until another try when the address to listen on is
// not there (yet): after a power cut gocalis may start before the network is up.
var listenRetry = 5 * time.Second

// errGone ends a playback on a device that is not connected (any more).
var errGone = errors.New("the satellite is not connected")

// Settings is the plugin's part of the configuration.
type Settings struct {
	// Listen is the address the device connects to, "192.168.1.10:9095" say.
	// It has to be reachable from the device's network.
	Listen string `yaml:"listen"`
	// Token is the secret the device's firmware is built with.
	Token string `yaml:"token"`
	// OutputGainDb changes the volume of all that is played on the device.
	OutputGainDb float32 `yaml:"output_gain_db"`
	// EchoFree says that the device takes its own sound out of what its
	// microphone hears, so that it is listened to while it plays.
	EchoFree bool `yaml:"echo_free"`
}

// Plugin is one configured satellite.
type Plugin struct {
	host     plugin.Host
	settings Settings

	mu       sync.Mutex
	current  *session // the connection the node is on; nil without one
	detail   string
	stopping bool
	sessions sync.WaitGroup

	audioMu sync.Mutex
	onAudio func(samples []float32)
}

var (
	_ audionode.AudioNode = (*Plugin)(nil)
	_ audionode.Indicator = (*Plugin)(nil)
	_ audionode.EchoFree  = (*Plugin)(nil)
)

// session is one connection of the device.
type session struct {
	conn     *websocket.Conn
	from     string
	once     sync.Once
	gone     chan struct{} // closed when the connection is over
	finished chan struct{} // closed when its node is out too
	writeMu  sync.Mutex
	signs    chan audionode.Sign // on their way to the device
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
		return nil, fmt.Errorf("settings: listen must be an address and port the device can reach, not %q", settings.Listen)
	}
	if settings.Token == "" {
		return nil, errors.New("settings: token is required (the one in the device's firmware)")
	}
	if gain := float64(settings.OutputGainDb); math.IsNaN(gain) || gain < -60 || gain > 20 {
		return nil, errors.New("settings: output_gain_db must be in [-60,20]")
	}
	return &Plugin{host: host, settings: settings, detail: "starting"}, nil
}

// Run waits for the device, and has its node in gocalis while it is connected,
// until ctx ends.
func (p *Plugin) Run(ctx context.Context) error {
	if p.host.AddNode == nil {
		return errors.New("no way to add the node")
	}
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
	log.Printf("[Plugin %s] Waiting for the satellite on %s\n", p.host.ID, ln.Addr())
	p.setDetail("waiting for the device to connect")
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

// handle takes a connection of the device and returns when it is over.
func (p *Plugin) handle(w http.ResponseWriter, r *http.Request) {
	want := "Bearer " + p.settings.Token
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 {
		log.Printf("[Plugin %s] Refused %s: wrong token\n", p.host.ID, r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	upgrader := websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	if tcp, ok := conn.NetConn().(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(sendBuffer)
	}
	s := &session{conn: conn, from: r.RemoteAddr, gone: make(chan struct{}), finished: make(chan struct{}), signs: make(chan audionode.Sign, 16)}
	defer close(s.finished)
	defer s.close()
	go s.sendSigns()

	p.mu.Lock()
	if p.stopping {
		p.mu.Unlock()
		return
	}
	p.sessions.Add(1)
	defer p.sessions.Done()
	old := p.current
	p.current = s
	p.mu.Unlock()
	if old != nil {
		// The device restarted, or lost the network without a goodbye: its new
		// connection is the one that counts.
		old.close()
		<-old.finished
	}
	p.run(s)
}

// run has the node in gocalis for as long as the connection lasts.
func (p *Plugin) run(s *session) {
	select {
	case <-s.gone:
		return // replaced while it waited for its turn
	default:
	}
	remove, err := p.host.AddNode(p)
	if err != nil {
		log.Printf("[Plugin %s] The satellite at %s connected, but its node could not be added: %v\n", p.host.ID, s.from, err)
		p.over(s, "the node could not be added: "+err.Error())
		return
	}
	log.Printf("[Plugin %s] The satellite connected from %s\n", p.host.ID, s.from)
	p.setDetail("connected from " + s.from)
	err = p.listen(s)
	// Playbacks end first, then the node goes.
	s.close()
	remove()
	log.Printf("[Plugin %s] The satellite at %s is gone: %v\n", p.host.ID, s.from, err)
	p.over(s, "waiting for the device to connect")
}

// over takes a connection that ended out, unless a newer one replaced it.
func (p *Plugin) over(s *session, detail string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == s {
		p.current, p.detail = nil, detail
	}
}

// listen takes what the device's microphone hears to the node, until the
// connection is over.
func (p *Plugin) listen(s *session) error {
	s.conn.SetReadLimit(maxMessage)
	rate := rateCheck{}
	for {
		_ = s.conn.SetReadDeadline(time.Now().Add(readTimeout))
		kind, data, err := s.conn.ReadMessage()
		if err != nil {
			return err
		}
		if kind != websocket.BinaryMessage || len(data)%2 != 0 {
			return errors.New("it sent something that is not PCM16")
		}
		samples := make([]float32, len(data)/2)
		for i := range samples {
			samples[i] = float32(int16(binary.LittleEndian.Uint16(data[2*i:]))) / 32768
		}
		if hz, wrong := rate.add(len(samples), time.Now()); wrong {
			log.Printf("[Plugin %s] The satellite sends %d samples a second instead of %d: nothing it hears will be understood. %s\n", p.host.ID, hz, wireRate, wrongRateCause(hz))
		}
		p.audioMu.Lock()
		if p.onAudio != nil {
			p.onAudio(samples)
		}
		p.audioMu.Unlock()
	}
}

// wrongRateCause says what makes a device send at hz.
func wrongRateCause(hz int) string {
	if hz < wireRate {
		return "The network loses the rest: its firmware is not the cause"
	}
	return "Its XMOS chip has the firmware of another rate"
}

// rateCheck measures, once per connection, how fast the device sends.
type rateCheck struct {
	start   time.Time
	samples int
	done    bool
}

// The first seconds hold what waited while the node was being added.
const (
	rateSettle  = 3 * time.Second
	rateMeasure = 10 * time.Second
)

// add counts a chunk. Once the measure is complete it returns the rate, and
// whether it is off by more than a tenth.
func (r *rateCheck) add(n int, now time.Time) (hz int, wrong bool) {
	if r.done {
		return 0, false
	}
	if r.start.IsZero() {
		r.start = now.Add(rateSettle)
	}
	if now.Before(r.start) {
		return 0, false
	}
	r.samples += n
	took := now.Sub(r.start)
	if took < rateMeasure {
		return 0, false
	}
	r.done = true
	hz = int(float64(r.samples) / took.Seconds())
	return hz, hz < wireRate*9/10 || hz > wireRate*11/10
}

// EchoFree implements audionode.EchoFree.
func (p *Plugin) EchoFree() bool { return p.settings.EchoFree }

// Connect implements audionode.AudioNode. It is the device that connects.
func (p *Plugin) Connect(context.Context) error { return nil }

// Close implements audionode.AudioNode: it lets the device go.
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

// PlayStream implements audionode.AudioNode. It sends the audio a little ahead
// of the device's speaker and returns once the device has played it.
func (p *Plugin) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	p.mu.Lock()
	s := p.current
	p.mu.Unlock()
	if s == nil {
		return errGone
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

	// played is when the device has played all it was sent.
	var played time.Time
	send := func(frame []int16) error {
		if err := wait(ctx, s, time.Until(played.Add(-lead))); err != nil {
			return err
		}
		if err := s.send(frame); err != nil {
			return err
		}
		played = played.Add(frameTime)
		return nil
	}
	var pending []int16
	sendFrames := func() error {
		for ; len(pending) >= frameSamples; pending = pending[frameSamples:] {
			if now := time.Now(); now.After(played) {
				// The start, or the source did not keep up and the device ran
				// out: it gets a cushion (again).
				played = now
				for range int(cushion / frameTime) {
					if err := send(make([]int16, frameSamples)); err != nil {
						return err
					}
				}
			}
			if err := send(pending[:frameSamples]); err != nil {
				return err
			}
		}
		return nil
	}
	for {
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
		pending = append(pending, audio.ApplyGainPCM16(pcm, p.settings.OutputGainDb)...)
		if err == io.EOF {
			if rest := len(pending) % frameSamples; rest != 0 {
				pending = append(pending, make([]int16, frameSamples-rest)...)
			}
		}
		if err := sendFrames(); err != nil {
			return err
		}
		if err == io.EOF {
			if played.IsZero() {
				return nil // nothing to play
			}
			return wait(ctx, s, time.Until(played.Add(tail)))
		}
	}
}

// wait waits for d, less when ctx ends or the device goes.
func wait(ctx context.Context, s *session, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.gone:
		return errGone
	case <-timer.C:
		return nil
	}
}

func (s *session) send(frame []int16) error {
	data := make([]byte, 2*len(frame))
	for i, v := range frame {
		binary.LittleEndian.PutUint16(data[2*i:], uint16(v))
	}
	return s.write(websocket.BinaryMessage, data)
}

func (s *session) write(kind int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err := s.conn.WriteMessage(kind, data); err != nil {
		s.close()
		return fmt.Errorf("%w: %v", errGone, err)
	}
	return nil
}

// Indicate implements audionode.Indicator.
func (p *Plugin) Indicate(sign audionode.Sign) {
	p.mu.Lock()
	s := p.current
	p.mu.Unlock()
	if s == nil {
		return
	}
	select {
	case s.signs <- sign:
	default: // the network is stuck: the connection is about to end
	}
}

// sendSigns takes the signs to the device, until the connection is over.
func (s *session) sendSigns() {
	for {
		select {
		case <-s.gone:
			return
		case sign := <-s.signs:
			if s.write(websocket.TextMessage, []byte(sign)) != nil {
				return
			}
		}
	}
}

// Command implements plugin.Plugin.
func (p *Plugin) Command(_ context.Context, cmd plugin.Command) error {
	return fmt.Errorf("unknown command '%s': a satellite has none", cmd.Name)
}

// Status implements plugin.Plugin.
func (p *Plugin) Status() plugin.Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return plugin.Status{Ready: p.current != nil, Detail: p.detail}
}

func (p *Plugin) setDetail(detail string) {
	p.mu.Lock()
	p.detail = detail
	p.mu.Unlock()
}

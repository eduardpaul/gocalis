// Package intercomrtc is the WebRTC transport of intercom remotes: an app joins
// a call with one PeerConnection carrying its microphone and the call's mix as
// Opus, and, optionally, a data channel for the call's events and its actions.
//
// It does media only. Signaling (the HTTP offer/answer), authentication and the
// remote's place in the call belong to the web server, which opens a Peer for
// each remote with Transport.Open.
package intercomrtc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	opus "gopkg.in/hraban/opus.v2"

	"gocalis/internal/config"
	"gocalis/internal/intercom"
)

const (
	// frameMs is the Opus frame sent to the remote, and frameSamples that frame
	// at the call's rate (Opus encodes and decodes at 16 kHz directly, so the
	// call's audio needs no resampling).
	frameMs      = 20
	frameSamples = intercom.RemoteSampleRate * frameMs / 1000

	// gatherTimeout bounds how long an answer waits for ICE gathering.
	gatherTimeout = 5 * time.Second
)

// opusCodec is the one codec offered: Opus, as WebRTC writes it in SDP.
var opusCodec = webrtc.RTPCodecCapability{
	MimeType:    webrtc.MimeTypeOpus,
	ClockRate:   48000,
	Channels:    2,
	SDPFmtpLine: "minptime=10;useinbandfec=1",
}

// Hooks are how a Peer tells what happens to it. They must not block. (The
// web server's RTCHooks have the same fields, so one converts to the other.)
type Hooks struct {
	Connected   func()           // media flows, at first or again
	Lost        func()           // the network is gone; it may come back
	Closed      func()           // the connection is over for good
	ChannelOpen func()           // the remote's data channel opened: Send works
	Message     func(msg []byte) // a message from the remote on its data channel
}

// Transport opens the WebRTC connections of remotes.
type Transport struct {
	api    *webrtc.API
	config webrtc.Configuration
	tcpMux io.Closer // the ICE-TCP mux; nil without ICE-TCP
}

// Options configure the transport.
type Options struct {
	// ICEServers nil means a public STUN server; an empty list, none (host
	// candidates only).
	ICEServers []config.ICEServer
	// TCPPort, when not 0, also takes media over TCP on that port (ICE-TCP,
	// passive candidates), shared by every call.
	TCPPort int
	// IPs, when not empty, are the only addresses offered as candidates.
	IPs []string
}

// ErrTCPListen is the error of New when the ICE-TCP port cannot be listened on.
var ErrTCPListen = errors.New("cannot listen on the ICE-TCP port")

// New creates the transport. It fails with ErrTCPListen when the ICE-TCP port
// cannot be listened on.
func New(opts Options) (*Transport, error) {
	warnMissingIPs(opts.IPs)
	var ln net.Listener
	var se *webrtc.SettingEngine
	if opts.TCPPort != 0 {
		// pion gathers UDP candidates only unless TCP is asked for: without
		// this the port listens but no answer offers it.
		se = &webrtc.SettingEngine{}
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6, webrtc.NetworkTypeTCP4, webrtc.NetworkTypeTCP6})
		// With a single address to offer, the port is open on that address
		// only, not on every interface of the host.
		addr := &net.TCPAddr{Port: opts.TCPPort}
		if len(opts.IPs) == 1 {
			addr.IP = net.ParseIP(opts.IPs[0])
		}
		l, err := net.ListenTCP("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("%w %d: %v", ErrTCPListen, opts.TCPPort, err)
		}
		ln = l
	}
	t, err := newTransport(opts.ICEServers, se, ln, opts.IPs)
	if err != nil && ln != nil {
		_ = ln.Close()
	}
	return t, err
}

// warnMissingIPs logs the configured candidate addresses that no interface of
// the host has: a call cannot connect on those.
func warnMissingIPs(ips []string) {
	if len(ips) == 0 {
		return
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return
	}
	for _, s := range ips {
		ip := net.ParseIP(s)
		if !slices.ContainsFunc(addrs, func(a net.Addr) bool {
			n, ok := a.(*net.IPNet)
			return ok && n.IP.Equal(ip)
		}) {
			log.Printf("[IntercomRTC] intercom.ice_ips: no interface has %s; calls will not offer it\n", s)
		}
	}
}

// newTransport builds the transport on se (nil: pion's defaults). ln, when not
// nil, takes the media of every call over TCP; ips, when not empty, are the
// only candidate addresses.
func newTransport(iceServers []config.ICEServer, se *webrtc.SettingEngine, ln net.Listener, ips []string) (*Transport, error) {
	t := &Transport{}
	if se == nil {
		se = &webrtc.SettingEngine{}
	}
	if ln != nil {
		mux := webrtc.NewICETCPMux(nil, ln, 8)
		se.SetICETCPMux(mux)
		t.tcpMux = mux
	}
	if len(ips) > 0 {
		allowed := make([]net.IP, 0, len(ips))
		for _, s := range ips {
			ip := net.ParseIP(s)
			if ip == nil {
				return nil, fmt.Errorf("%q is not an IP address", s)
			}
			allowed = append(allowed, ip)
		}
		se.SetIPFilter(func(ip net.IP) bool { return slices.ContainsFunc(allowed, ip.Equal) })
	}
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opusCodec, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	registry := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, registry); err != nil {
		return nil, err
	}
	opts := []func(*webrtc.API){webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(registry), webrtc.WithSettingEngine(*se)}
	servers := []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}}}
	if iceServers != nil {
		servers = make([]webrtc.ICEServer, len(iceServers))
		for i, s := range iceServers {
			servers[i] = webrtc.ICEServer{URLs: s.URLs, Username: s.Username, Credential: s.Credential}
		}
	}
	t.api = webrtc.NewAPI(opts...)
	t.config = webrtc.Configuration{ICEServers: servers, BundlePolicy: webrtc.BundlePolicyMaxBundle}
	return t, nil
}

// Close stops taking media over TCP. Connections opened with the transport
// should be closed first.
func (t *Transport) Close() error {
	if t.tcpMux != nil {
		return t.tcpMux.Close()
	}
	return nil
}

// Peer is the WebRTC connection of one remote.
type Peer struct {
	pc     *webrtc.PeerConnection
	track  *webrtc.TrackLocalStaticSample
	remote *intercom.Remote
	hooks  Hooks

	ctx     context.Context
	cancel  context.CancelFunc
	drained chan struct{}

	negotiateMu sync.Mutex

	dcMu sync.Mutex
	dc   *webrtc.DataChannel

	receiving sync.Once
	closeOnce sync.Once
}

// Open answers the remote's offer. From then on the remote's microphone goes
// to remote.Push and what remote.Read returns goes back to it, until the remote
// is out of its call (Drained) or the peer is closed.
func (t *Transport) Open(offer string, remote *intercom.Remote, hooks Hooks) (*Peer, string, error) {
	if !strings.Contains(strings.ToLower(offer), "opus/48000") {
		return nil, "", errors.New("the offer has no Opus audio")
	}
	pc, err := t.api.NewPeerConnection(t.config)
	if err != nil {
		return nil, "", err
	}
	track, err := webrtc.NewTrackLocalStaticSample(opusCodec, "audio", "gocalis")
	if err != nil {
		_ = pc.Close()
		return nil, "", err
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		_ = pc.Close()
		return nil, "", err
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Peer{pc: pc, track: track, remote: remote, hooks: hooks, ctx: ctx, cancel: cancel, drained: make(chan struct{})}

	// The RTCP the remote sends about our track has to be read for the
	// interceptors to work.
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}()
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if tr.Kind() != webrtc.RTPCodecTypeAudio {
			return
		}
		// One microphone per remote.
		p.receiving.Do(func() { go p.receive(tr) })
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		dc.OnOpen(func() {
			p.dcMu.Lock()
			p.dc = dc
			p.dcMu.Unlock()
			if hooks.ChannelOpen != nil {
				hooks.ChannelOpen()
			}
		})
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			if hooks.Message != nil {
				hooks.Message(msg.Data)
			}
		})
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		var hook func()
		switch s {
		case webrtc.PeerConnectionStateConnected:
			hook = hooks.Connected
		case webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateFailed:
			// An ICE restart may still bring it back.
			hook = hooks.Lost
		case webrtc.PeerConnectionStateClosed:
			hook = hooks.Closed
		}
		if hook != nil {
			hook()
		}
	})

	answer, err := p.negotiate(offer)
	if err != nil {
		p.Close()
		return nil, "", err
	}
	go p.send()
	return p, answer, nil
}

// Renegotiate answers a new offer on the same connection (an ICE restart).
func (p *Peer) Renegotiate(offer string) (string, error) {
	return p.negotiate(offer)
}

// negotiate sets the remote's offer and returns the answer with its ICE
// candidates.
func (p *Peer) negotiate(offer string) (string, error) {
	p.negotiateMu.Lock()
	defer p.negotiateMu.Unlock()
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", fmt.Errorf("offer: %w", err)
	}
	answer, err := p.pc.CreateAnswer(nil)
	if err != nil {
		return "", fmt.Errorf("answer: %w", err)
	}
	if err := p.pc.SetLocalDescription(answer); err != nil {
		return "", fmt.Errorf("answer: %w", err)
	}
	select {
	case <-webrtc.GatheringCompletePromise(p.pc):
	case <-time.After(gatherTimeout):
		log.Printf("[IntercomRTC] %s: ICE gathering not complete after %v; answering with what there is\n", p.remote.ID, gatherTimeout)
	}
	return p.pc.LocalDescription().SDP, nil
}

// receive decodes the remote's microphone into the call.
func (p *Peer) receive(tr *webrtc.TrackRemote) {
	dec, err := opus.NewDecoder(intercom.RemoteSampleRate, 1)
	if err != nil {
		log.Printf("[IntercomRTC] %s: no Opus decoder: %v\n", p.remote.ID, err)
		return
	}
	// The longest Opus frame is 120 ms.
	pcm := make([]int16, intercom.RemoteSampleRate*120/1000)
	for {
		pkt, _, err := tr.ReadRTP()
		if err != nil {
			return
		}
		if len(pkt.Payload) == 0 {
			continue
		}
		n, err := dec.Decode(pkt.Payload, pcm)
		if err != nil || n == 0 {
			continue
		}
		p.remote.Push(pcm[:n])
	}
}

// send encodes the call's mix for the remote until the remote is out of the
// call and everything for it was sent (Drained), or the peer closes.
func (p *Peer) send() {
	defer close(p.drained)
	enc, err := opus.NewEncoder(intercom.RemoteSampleRate, 1, opus.AppVoIP)
	if err != nil {
		log.Printf("[IntercomRTC] %s: no Opus encoder: %v\n", p.remote.ID, err)
		return
	}
	var pending []int16
	packet := make([]byte, 1500)
	write := func(frame []int16) {
		n, err := enc.Encode(frame, packet)
		if err != nil {
			return
		}
		// Before the connection is up, or while it is lost, this goes nowhere.
		_ = p.track.WriteSample(media.Sample{Data: append([]byte(nil), packet[:n]...), Duration: frameMs * time.Millisecond})
	}
	for {
		pcm, err := p.remote.Read(p.ctx)
		pending = append(pending, pcm...)
		for len(pending) >= frameSamples {
			write(pending[:frameSamples])
			pending = pending[frameSamples:]
		}
		if err != nil {
			if p.ctx.Err() == nil && len(pending) > 0 {
				// The tail, padded with silence to a whole frame.
				write(append(pending, make([]int16, frameSamples-len(pending))...))
			}
			return
		}
	}
}

// Send sends a message on the data channel the remote opened, once it is open.
func (p *Peer) Send(msg []byte) {
	p.dcMu.Lock()
	dc := p.dc
	p.dcMu.Unlock()
	if dc != nil {
		_ = dc.SendText(string(msg))
	}
}

// Drained is closed once everything for the remote was sent after it left the
// call, or the peer closed.
func (p *Peer) Drained() <-chan struct{} { return p.drained }

// Close ends the connection, once what was sent on the data channel has been
// delivered (at most flushTimeout).
func (p *Peer) Close() {
	p.closeOnce.Do(func() {
		p.cancel()
		p.flush()
		_ = p.pc.Close()
	})
}

// flushTimeout bounds how long Close waits for the data channel to deliver
// what was sent on it.
const flushTimeout = time.Second

// flush waits until the remote has acknowledged everything sent on the data
// channel (the last event of a call is sent just before the connection
// closes, and closing drops what is still queued), or flushTimeout passes.
func (p *Peer) flush() {
	p.dcMu.Lock()
	dc := p.dc
	p.dcMu.Unlock()
	if dc == nil {
		return
	}
	deadline := time.Now().Add(flushTimeout)
	for dc.ReadyState() == webrtc.DataChannelStateOpen && dc.BufferedAmount() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
}

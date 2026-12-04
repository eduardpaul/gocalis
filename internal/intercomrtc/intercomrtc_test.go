package intercomrtc

import (
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	opus "gopkg.in/hraban/opus.v2"

	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/intercom"
	"gocalis/internal/node"
)

func loopback() *webrtc.SettingEngine {
	se := &webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetInterfaceFilter(func(name string) bool { return name == "lo" })
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	return se
}

// app is the phone: a PeerConnection with a microphone track and a data
// channel, as the Flutter app would open it.
type app struct {
	pc    *webrtc.PeerConnection
	mic   *webrtc.TrackLocalStaticSample
	dc    *webrtc.DataChannel
	mu    sync.Mutex
	heard []int16
	got   []string
}

func newApp(t *testing.T) *app { return newAppOn(t, loopback()) }

// newAppOn is newApp with its own network settings.
func newAppOn(t *testing.T, se *webrtc.SettingEngine) *app {
	t.Helper()
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		t.Fatal(err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(*se))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	a := &app{pc: pc}
	a.mic, err = webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc.AddTrack(a.mic); err != nil {
		t.Fatal(err)
	}
	a.dc, err = pc.CreateDataChannel("gocalis", nil)
	if err != nil {
		t.Fatal(err)
	}
	a.dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		a.mu.Lock()
		a.got = append(a.got, string(msg.Data))
		a.mu.Unlock()
	})
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		dec, err := opus.NewDecoder(16000, 1)
		if err != nil {
			return
		}
		pcm := make([]int16, 1920)
		for {
			pkt, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			if n, err := dec.Decode(pkt.Payload, pcm); err == nil {
				a.mu.Lock()
				a.heard = append(a.heard, pcm[:n]...)
				a.mu.Unlock()
			}
		}
	})
	return a
}

// offer returns the app's offer with its candidates.
func (a *app) offer(t *testing.T, restart bool) string {
	t.Helper()
	o, err := a.pc.CreateOffer(&webrtc.OfferOptions{ICERestart: restart})
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(a.pc)
	if err := a.pc.SetLocalDescription(o); err != nil {
		t.Fatal(err)
	}
	<-gathered
	return a.pc.LocalDescription().SDP
}

func (a *app) answer(t *testing.T, sdp string) {
	t.Helper()
	if err := a.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
		t.Fatal(err)
	}
}

// sine is 20 ms of a 500 Hz tone at 16 kHz (Opus filters out a constant).
func sine(amplitude float64) []float64 {
	out := make([]float64, 320)
	for i := range out {
		out[i] = amplitude * math.Sin(2*math.Pi*500*float64(i)/16000)
	}
	return out
}

// speak sends 20 ms frames of a tone for d.
func (a *app) speak(t *testing.T, amplitude float64, d time.Duration) {
	t.Helper()
	enc, err := opus.NewEncoder(16000, 1, opus.AppVoIP)
	if err != nil {
		t.Fatal(err)
	}
	frame := make([]int16, 320)
	for i, v := range sine(amplitude) {
		frame[i] = int16(v)
	}
	buf := make([]byte, 1500)
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		n, err := enc.Encode(frame, buf)
		if err != nil {
			t.Fatal(err)
		}
		_ = a.mic.WriteSample(media.Sample{Data: append([]byte(nil), buf[:n]...), Duration: 20 * time.Millisecond})
	}
}

// loud tells whether the PCM has 100 ms whose level is well above silence.
func loud(pcm []int16) bool {
	const window = 1600
	for start := 0; start+window <= len(pcm); start += window / 4 {
		var sum float64
		for _, v := range pcm[start : start+window] {
			sum += float64(v) * float64(v)
		}
		if math.Sqrt(sum/window) > 1000 {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestAppJoinsACallOverWebRTC verifies the app's microphone reaches the node,
// the node reaches the app, the data channel carries messages both ways, an
// ICE restart is answered on the same connection, and the peer drains once the
// app is out of the call.
func TestAppJoinsACallOverWebRTC(t *testing.T) {
	b := brain.New(nil)
	stub := &audionode.Stub{}
	door := node.NewPhysicalNode("door", "local")
	t.Cleanup(door.Close)
	b.RegisterNode("door", &brain.NodeHandle{Node: door, Audio: stub, Config: config.NodeConfig{NodeID: "door", Type: "local"}})
	engine := intercom.NewEngine(b, config.IntercomConfig{DefaultTimeoutSeconds: 30}, func(intercom.Event) {}, nil)
	t.Cleanup(engine.Shutdown)

	transport, err := newTransport([]config.ICEServer{}, loopback(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	remote := engine.NewNamedRemote("app", nil)
	if err := engine.ConnectRemote(remote, "door", false, 0); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var connected, channel int
	var messages []string
	a := newApp(t)
	peer, answer, err := transport.Open(a.offer(t, false), remote, Hooks{
		Connected:   func() { mu.Lock(); connected++; mu.Unlock() },
		Lost:        func() {},
		Closed:      func() {},
		ChannelOpen: func() { mu.Lock(); channel++; mu.Unlock() },
		Message:     func(msg []byte) { mu.Lock(); messages = append(messages, string(msg)); mu.Unlock() },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	a.answer(t, answer)
	waitFor(t, "the connection", func() bool { mu.Lock(); defer mu.Unlock(); return connected > 0 && channel > 0 })

	// The app speaks; the door's playback is checked once the call is over
	// (the stub records a stream when it ends).
	a.speak(t, 8000, 600*time.Millisecond)

	// The door's microphone reaches the app.
	waitFor(t, "the app to hear the door", func() bool {
		samples := make([]float32, 320)
		for i, v := range sine(0.4) {
			samples[i] = float32(v)
		}
		b.ForwardRawAudio("door", samples)
		a.mu.Lock()
		defer a.mu.Unlock()
		return loud(a.heard)
	})

	// The data channel, both ways.
	peer.Send([]byte(`{"event":"hello"}`))
	if err := a.dc.SendText(`{"action":"extend"}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the data channel", func() bool {
		mu.Lock()
		defer mu.Unlock()
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(messages) == 1 && messages[0] == `{"action":"extend"}` && len(a.got) == 1 && a.got[0] == `{"event":"hello"}`
	})

	// An ICE restart, as after the phone changed networks.
	answer, err = peer.Renegotiate(a.offer(t, true))
	if err != nil {
		t.Fatalf("ICE restart: %v", err)
	}
	a.answer(t, answer)
	a.mu.Lock()
	before := len(a.heard)
	a.mu.Unlock()
	waitFor(t, "audio after the ICE restart", func() bool {
		b.ForwardRawAudio("door", make([]float32, 320))
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.heard) > before+1600
	})

	// Out of the call: everything for the app is sent, then Drained.
	engine.LeaveRemote(remote)
	select {
	case <-peer.Drained():
	case <-time.After(5 * time.Second):
		t.Fatal("the peer did not drain after the app left")
	}
	waitFor(t, "the door to be free", func() bool { return door.GetState() == node.StateIdle })
	var played []int16
	for _, p := range stub.Played {
		played = append(played, p...)
	}
	if !loud(played) {
		t.Fatal("the door did not play the app's voice")
	}
}

func TestOpenRefusesAnOfferWithoutOpus(t *testing.T) {
	transport, err := newTransport([]config.ICEServer{}, loopback(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := transport.Open("v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\n", nil, Hooks{}); err == nil {
		t.Fatal("an offer without Opus was accepted")
	}
}

// tcpOnly is loopback() limited to TCP: no UDP candidate at all, as for an app
// whose tunnel carries TCP only.
func tcpOnly() *webrtc.SettingEngine {
	se := loopback()
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4})
	return se
}

// TestCallOverICETCPOnly verifies an app that can only use TCP gets the call's
// audio through the transport's ICE-TCP port.
func TestCallOverICETCPOnly(t *testing.T) {
	b := brain.New(nil)
	door := node.NewPhysicalNode("door", "local")
	t.Cleanup(door.Close)
	b.RegisterNode("door", &brain.NodeHandle{Node: door, Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: "door", Type: "local"}})
	engine := intercom.NewEngine(b, config.IntercomConfig{DefaultTimeoutSeconds: 30}, func(intercom.Event) {}, nil)
	t.Cleanup(engine.Shutdown)

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	transport, err := newTransport([]config.ICEServer{}, tcpOnly(), ln, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transport.Close() })
	remote := engine.NewNamedRemote("app", nil)
	if err := engine.ConnectRemote(remote, "door", false, 0); err != nil {
		t.Fatal(err)
	}

	connected := make(chan struct{}, 1)
	a := newAppOn(t, tcpOnly())
	peer, answer, err := transport.Open(a.offer(t, false), remote, Hooks{
		Connected: func() {
			select {
			case connected <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	port := ln.Addr().(*net.TCPAddr).Port
	if !strings.Contains(answer, " tcp ") || !strings.Contains(answer, "tcptype passive") || !strings.Contains(answer, " "+strconv.Itoa(port)+" typ host") {
		t.Fatalf("the answer has no passive TCP candidate on port %d:\n%s", port, answer)
	}
	a.answer(t, answer)
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("no connection over TCP")
	}
	pair, err := a.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Remote.Protocol != webrtc.ICEProtocolTCP || pair.Remote.Port != uint16(port) {
		t.Fatalf("selected pair = %v, %v", pair, err)
	}
	waitFor(t, "the app to hear the door over TCP", func() bool {
		samples := make([]float32, 320)
		for i, v := range sine(0.4) {
			samples[i] = float32(v)
		}
		b.ForwardRawAudio("door", samples)
		a.mu.Lock()
		defer a.mu.Unlock()
		return loud(a.heard)
	})
}

// TestICEIPsLimitTheCandidates verifies only the configured addresses are
// offered, over UDP and TCP, and that the others of the host are left out.
func TestICEIPsLimitTheCandidates(t *testing.T) {
	var others []string
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
				others = append(others, n.IP.String())
			}
		}
	}
	if len(others) == 0 {
		t.Skip("no address but loopback: nothing to leave out")
	}
	se := &webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
	ln, err := net.Listen("tcp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	transport, err := newTransport([]config.ICEServer{}, se, ln, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transport.Close() })
	b := brain.New(nil)
	engine := intercom.NewEngine(b, config.IntercomConfig{}, func(intercom.Event) {}, nil)
	t.Cleanup(engine.Shutdown)
	peer, answer, err := transport.Open(newApp(t).offer(t, false), engine.NewRemote(nil), Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	protocols := map[string]bool{}
	for _, line := range strings.Split(answer, "\n") {
		if !strings.HasPrefix(line, "a=candidate:") {
			continue
		}
		fields := strings.Fields(line)
		protocols[strings.ToLower(fields[2])] = true
		if fields[4] != "127.0.0.1" {
			t.Fatalf("a candidate outside ice_ips (others: %v): %s", others, line)
		}
	}
	if !protocols["udp"] || !protocols["tcp"] {
		t.Fatalf("want UDP and TCP candidates on 127.0.0.1:\n%s", answer)
	}
	if _, err := newTransport(nil, nil, nil, []string{"not-an-ip"}); err == nil {
		t.Fatal("a bad IP was accepted")
	}
}

// TestNewOffersICETCP verifies the transport New builds (as gocalis runs it,
// without network settings of its own) offers its ICE-TCP port: pion gathers
// UDP candidates only unless TCP is asked for.
func TestNewOffersICETCP(t *testing.T) {
	var ip string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			ip = n.IP.String()
			break
		}
	}
	if ip == "" {
		t.Skip("no IPv4 address but loopback")
	}
	l, err := net.Listen("tcp4", ip+":0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	transport, err := New(Options{ICEServers: []config.ICEServer{}, TCPPort: port, IPs: []string{ip}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transport.Close() })
	engine := intercom.NewEngine(brain.New(nil), config.IntercomConfig{}, func(intercom.Event) {}, nil)
	t.Cleanup(engine.Shutdown)
	se := &webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4})
	peer, answer, err := transport.Open(newAppOn(t, se).offer(t, false), engine.NewRemote(nil), Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	if !strings.Contains(answer, " tcp ") || !strings.Contains(answer, "tcptype passive") || !strings.Contains(answer, " "+ip+" "+strconv.Itoa(port)+" typ host") {
		t.Fatalf("the answer has no passive TCP candidate on %s:%d:\n%s", ip, port, answer)
	}
}

// TestCloseDeliversWhatWasSent verifies a message sent on the data channel
// right before the peer closes reaches the app: the last event of a call
// (intercom_ended) is sent just before its connection closes.
func TestCloseDeliversWhatWasSent(t *testing.T) {
	transport, err := newTransport([]config.ICEServer{}, loopback(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine := intercom.NewEngine(brain.New(nil), config.IntercomConfig{}, func(intercom.Event) {}, nil)
	t.Cleanup(engine.Shutdown)
	opened := make(chan struct{})
	a := newApp(t)
	peer, answer, err := transport.Open(a.offer(t, false), engine.NewRemote(nil), Hooks{ChannelOpen: func() { close(opened) }})
	if err != nil {
		t.Fatal(err)
	}
	a.answer(t, answer)
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("the data channel did not open")
	}
	last := `{"event":"intercom_ended","reason":"stopped"}`
	peer.Send([]byte(last))
	peer.Close()
	waitFor(t, "the last message", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return slices.Contains(a.got, last)
	})
}

package webrtc

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	opus "gopkg.in/hraban/opus.v2"

	"gocalis/internal/config"
)

// fakeGo2rtc is an in-process stand-in for the parts of go2rtc a doorbell node
// uses, on loopback only:
//
//   - GET /api/ws?src=<stream>: WebSocket signaling. Every offer gets a fresh
//     PeerConnection (a consumer of the stream) that streams Opus silence, like
//     go2rtc relaying the doorbell's microphone.
//   - POST /api/webrtc?dst=<in>: the WHIP talkback producer.
//   - POST /api/streams?dst=<dst>&src=<bridge>: the AAC-ELD route. Like
//     go2rtc's Stream.Play, every POST restarts the bridge: the doorbell's
//     backchannel is attached to it attachDelay later. Like the ffmpeg the
//     bridge runs, it needs packets on talkback_in when it starts: posted
//     while the WHIP producer sends nothing, the POST stalls for probeStall
//     and leaves a dead bridge that never attaches. An empty src clears it.
//   - GET /api/streams?src=<dst>: the listing routeActive reads.
type fakeGo2rtc struct {
	t   *testing.T
	srv *httptest.Server
	api *webrtc.API

	attachDelay  time.Duration // POST -> backchannel attached to the new bridge
	probeStall   time.Duration // a POST with no talkback RTP flowing hangs this long
	whipDelay    time.Duration // slows the WHIP answer (a slow talkback set-up)
	refuseOffers bool          // answer offers with go2rtc's "stream not found"
	onClear      func()        // runs inside a clearing POST (before it answers)

	mu          sync.Mutex
	routePosts  int // POSTs with a bridge source
	clears      int // POSTs with an empty source
	attached    bool
	routeEpoch  int
	wsOpen      int // signaling sockets open now
	wsTotal     int // signaling sockets ever opened
	consumers   int // receive PeerConnections open now
	whipTotal   int // WHIP producers ever posted
	peers       []*webrtc.PeerConnection
	sockets     map[*websocket.Conn]bool
	handlers    sync.WaitGroup
	rtpReceived int       // talkback RTP packets received
	lastRTP     time.Time // when the last one arrived
	deadBridges int       // route POSTs made while no talkback RTP was flowing
}

func loopbackSettingEngine() *webrtc.SettingEngine {
	se := &webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetInterfaceFilter(func(name string) bool { return name == "lo" })
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	return se
}

func newFakeGo2rtc(t *testing.T) *fakeGo2rtc {
	t.Helper()
	se := loopbackSettingEngine()
	prev := testSettingEngine
	testSettingEngine = se
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		t.Fatal(err)
	}
	f := &fakeGo2rtc{t: t, api: webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(*se)), attachDelay: 300 * time.Millisecond, probeStall: 500 * time.Millisecond}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/ws", f.signaling)
	mux.HandleFunc("/api/webrtc", f.whip)
	mux.HandleFunc("/api/streams", f.streams)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.srv.CloseClientConnections()
		f.srv.Close()
		f.mu.Lock()
		peers := f.peers
		f.mu.Unlock()
		for _, pc := range peers {
			_ = pc.Close()
		}
		f.handlers.Wait()
		testSettingEngine = prev
	})
	return f
}

// config returns a client config for a doorbell node on this fake.
func (f *fakeGo2rtc) config() Config {
	return Config{
		SignalingURL:   "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/api/ws?src=doorbell",
		SendCodec:      "opus",
		ICEServers:     []config.ICEServer{}, // no STUN: nothing leaves the host
		APIBaseURL:     f.srv.URL,
		TalkbackStream: "doorbell_raw_homekit",
		TalkbackIn:     "talkback_in",
	}
}

type fakeCounts struct {
	routePosts, clears, wsOpen, wsTotal, consumers, whipTotal, rtpReceived, deadBridges int
	attached                                                                            bool
}

func (f *fakeGo2rtc) counts() fakeCounts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeCounts{f.routePosts, f.clears, f.wsOpen, f.wsTotal, f.consumers, f.whipTotal, f.rtpReceived, f.deadBridges, f.attached}
}

// detach drops the doorbell's backchannel from the bridge, as a HomeKit
// session that reconnected does: the bridge stays listed but feeds nobody.
func (f *fakeGo2rtc) detach() {
	f.mu.Lock()
	f.attached = false
	f.routeEpoch++
	f.mu.Unlock()
}

// kick drops every signaling socket and its consumer, as a go2rtc restart does.
func (f *fakeGo2rtc) kick() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for ws := range f.sockets {
		_ = ws.Close()
	}
}

func (f *fakeGo2rtc) addPeer(pc *webrtc.PeerConnection) {
	f.mu.Lock()
	f.peers = append(f.peers, pc)
	f.mu.Unlock()
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func (f *fakeGo2rtc) signaling(w http.ResponseWriter, r *http.Request) {
	f.handlers.Add(1)
	defer f.handlers.Done()
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	f.mu.Lock()
	f.wsOpen++
	f.wsTotal++
	if f.sockets == nil {
		f.sockets = map[*websocket.Conn]bool{}
	}
	f.sockets[ws] = true
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.wsOpen--
		delete(f.sockets, ws)
		f.mu.Unlock()
	}()

	var (
		pc      *webrtc.PeerConnection
		pumping sync.WaitGroup
		stop    = make(chan struct{})
	)
	defer func() {
		close(stop)
		if pc != nil {
			_ = pc.Close()
			f.mu.Lock()
			f.consumers--
			f.mu.Unlock()
		}
		pumping.Wait()
	}()
	for {
		var msg WSMessage
		if err := ws.ReadJSON(&msg); err != nil {
			return // the client went away: so does this consumer
		}
		value, _ := msg.Value.(string)
		switch msg.Type {
		case "webrtc/offer":
			if f.refuseOffers || pc != nil {
				_ = ws.WriteJSON(WSMessage{Type: "error", Value: "webrtc/offer: stream not found"})
				continue
			}
			track, answer, newPC, err := f.answer(value)
			if err != nil {
				f.t.Errorf("fake go2rtc: %v", err)
				return
			}
			pc = newPC
			f.mu.Lock()
			f.consumers++
			f.mu.Unlock()
			if err := ws.WriteJSON(WSMessage{Type: "webrtc/answer", Value: answer}); err != nil {
				return
			}
			pumping.Add(1)
			go func() { defer pumping.Done(); pumpSilence(track, stop) }()
		case "webrtc/candidate":
			if pc != nil {
				_ = pc.AddICECandidate(webrtc.ICECandidateInit{Candidate: value})
			}
		}
	}
}

// answer builds the consumer PeerConnection for an offer.
func (f *fakeGo2rtc) answer(offer string) (*webrtc.TrackLocalStaticSample, string, *webrtc.PeerConnection, error) {
	pc, err := f.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, "", nil, err
	}
	f.addPeer(pc)
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "doorbell")
	if err != nil {
		return nil, "", nil, err
	}
	if _, err := pc.AddTrack(track); err != nil {
		return nil, "", nil, err
	}
	sdp, err := f.complete(pc, offer)
	return track, sdp, pc, err
}

// complete answers offer on pc with every candidate included.
func (f *fakeGo2rtc) complete(pc *webrtc.PeerConnection, offer string) (string, error) {
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return "", err
	}
	<-gathered
	return pc.LocalDescription().SDP, nil
}

// pumpSilence streams 20 ms Opus silence frames until stop.
func pumpSilence(track *webrtc.TrackLocalStaticSample, stop <-chan struct{}) {
	enc, err := opus.NewEncoder(48000, 1, opus.AppVoIP)
	if err != nil {
		return
	}
	buf := make([]byte, 1000)
	n, err := enc.Encode(make([]int16, 960), buf)
	if err != nil {
		return
	}
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			_ = track.WriteSample(media.Sample{Data: buf[:n], Duration: 20 * time.Millisecond})
		}
	}
}

func (f *fakeGo2rtc) whip(w http.ResponseWriter, r *http.Request) {
	f.handlers.Add(1)
	defer f.handlers.Done()
	if r.Method != http.MethodPost || r.URL.Query().Get("dst") != "talkback_in" {
		http.Error(w, "bad WHIP request", http.StatusBadRequest)
		return
	}
	offer, _ := io.ReadAll(r.Body)
	pc, err := f.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	f.addPeer(pc)
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			if _, _, err := track.ReadRTP(); err != nil {
				return
			}
			f.mu.Lock()
			f.rtpReceived++
			f.lastRTP = time.Now()
			f.mu.Unlock()
		}
	})
	answer, err := f.complete(pc, string(offer))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	time.Sleep(f.whipDelay)
	f.mu.Lock()
	f.whipTotal++
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/sdp")
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, answer)
}

func (f *fakeGo2rtc) streams(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch r.Method {
	case http.MethodPost:
		if q.Get("dst") != "doorbell_raw_homekit" {
			http.Error(w, "unexpected dst", http.StatusBadRequest)
			return
		}
		if q.Get("src") == "" {
			if f.onClear != nil {
				f.onClear()
			}
			f.mu.Lock()
			f.clears++
			f.attached = false
			f.routeEpoch++
			f.mu.Unlock()
			return
		}
		if q.Get("src") != "ffmpeg:talkback_in#audio=eld" {
			http.Error(w, "unexpected src", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.routePosts++
		f.attached = false // the bridge restarts
		f.routeEpoch++
		epoch := f.routeEpoch
		flowing := !f.lastRTP.IsZero() && time.Since(f.lastRTP) < 100*time.Millisecond
		if !flowing {
			f.deadBridges++
		}
		f.mu.Unlock()
		if !flowing {
			// ffmpeg cannot probe a stream without packets: the POST hangs
			// and the bridge it leaves never feeds the backchannel.
			time.Sleep(f.probeStall)
			_, _ = io.WriteString(w, `{}`)
			return
		}
		time.AfterFunc(f.attachDelay, func() {
			f.mu.Lock()
			if f.routeEpoch == epoch {
				f.attached = true
			}
			f.mu.Unlock()
		})
		_, _ = io.WriteString(w, `{}`)
	case http.MethodGet:
		f.mu.Lock()
		attached := f.attached
		f.mu.Unlock()
		homekit := map[string]any{"url": "homekit://doorbell", "receivers": []any{map[string]any{"id": 1}}}
		if attached {
			homekit["senders"] = []any{map[string]any{"id": 2, "parent": 6944}}
		}
		bridge := map[string]any{"url": "rtsp://127.0.0.1:8554/talkback_in?audio&source=ffmpeg:talkback_in%23audio%3Deld", "receivers": []any{map[string]any{"id": 6944}}}
		_ = json.NewEncoder(w).Encode(map[string]any{"producers": []any{homekit, bridge}})
	default:
		http.Error(w, fmt.Sprintf("method %s", r.Method), http.StatusMethodNotAllowed)
	}
}

// waitFor polls ok until it holds or the timeout passes.
func waitFor(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

package webserver

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/httpsec"
	"gocalis/internal/intercom"
	"gocalis/internal/node"
	"gocalis/internal/protocol"
)

// withClients gives the server a phone limited to intercom calls on "door", and
// one that may do everything.
func withClients(s *Server) {
	s.SetAuth(httpsec.NewAuth("secret", []httpsec.Client{
		{Name: "maria", Token: "maria-token-0123456789", Scopes: []string{httpsec.ScopeIntercom}, Nodes: []string{"door"}},
		{Name: "admin", Token: "admin-token-0123456789"},
	}))
}

// brainWithNodes registers stub nodes.
func brainWithNodes(t *testing.T, ids ...string) *brain.Brain {
	t.Helper()
	b := brain.New(nil)
	for _, id := range ids {
		p := node.NewPhysicalNode(id, "local")
		t.Cleanup(p.Close)
		b.RegisterNode(id, &brain.NodeHandle{Node: p, Audio: &audionode.Stub{}, Config: config.NodeConfig{NodeID: id, Type: "local"}})
	}
	return b
}

// waitFree waits until the node is out of every call.
func waitFree(t *testing.T, b *brain.Brain, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := b.PlaySamples(t.Context(), id, []int16{1}, 16000, 0, brain.CallReject)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("node %s still in a call: %v", id, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestIntercomWSResumesADroppedConnection verifies a socket lost without
// hanging up keeps its place in the call, that a socket with its resume token
// takes it back, and that it leaves once the resume window passes.
func TestIntercomWSResumesADroppedConnection(t *testing.T) {
	srv, _, b := newIntercomTestServer(t, quickPings, func(s *Server) { s.intercomResume = time.Second })
	c, _, err := dialIntercom(t, srv, "node_id=door&token=secret&name=Maria's%20phone")
	if err != nil {
		t.Fatal(err)
	}
	m := readIntercom(t, c, nil)
	if m.Event != "intercom_started" || m.RemoteID != "Mariasphone" || m.ResumeToken == "" || m.CallID == "" {
		t.Fatalf("first message = %+v", m)
	}
	token := m.ResumeToken

	// The connection drops: no close frame.
	_ = c.UnderlyingConn().Close()
	time.Sleep(500 * time.Millisecond)
	if err := b.PlaySamples(t.Context(), "door", []int16{1}, 16000, 0, brain.CallReject); err == nil {
		t.Fatal("the dropped remote did not keep the call")
	}

	c2, _, err := dialIntercom(t, srv, "resume="+token+"&token=secret")
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	m = readIntercom(t, c2, nil)
	if m.Event != "intercom_resumed" || m.RemoteID != "Mariasphone" || !slices.Equal(m.NodeIDs, []string{"door"}) || m.CallID == "" {
		t.Fatalf("resumed = %+v", m)
	}
	// Still there after the resume window.
	time.Sleep(1200 * time.Millisecond)
	if err := b.PlaySamples(t.Context(), "door", []int16{1}, 16000, 0, brain.CallReject); err == nil {
		t.Fatal("the resumed remote lost the call")
	}

	// A wrong token resumes nothing.
	if _, res, err := dialIntercom(t, srv, "resume=nope&token=secret"); err == nil || res.StatusCode != http.StatusGone {
		t.Fatalf("resume with a bad token: %v", err)
	}

	// Dropped again, and not back in time: out of the call.
	_ = c2.UnderlyingConn().Close()
	waitFree(t, b, "door")
}

// TestIntercomWSActions verifies a remote invites a node into its call,
// extends it and stops it from its socket.
func TestIntercomWSActions(t *testing.T) {
	srv, _, b := newIntercomTestServer(t)
	c, _, err := dialIntercom(t, srv, "node_id=door&token=secret&name=app")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	readIntercom(t, c, nil)

	if err := c.WriteJSON(map[string]any{"action": "invite", "node_ids": []string{"hall"}}); err != nil {
		t.Fatal(err)
	}
	if m := readIntercom(t, c, nil); m.Event != "intercom_joined" || m.ParticipantID != "hall" || !slices.Equal(m.NodeIDs, []string{"door", "hall"}) {
		t.Fatalf("after invite = %+v", m)
	}
	if err := c.WriteJSON(map[string]any{"action": "extend", "duration_seconds": 900}); err != nil {
		t.Fatal(err)
	}
	if m := readIntercom(t, c, nil); m.Event != "intercom_extended" || m.RemainingSeconds < 800 {
		t.Fatalf("after extend = %+v", m)
	}
	if err := c.WriteJSON(map[string]any{"action": "dance"}); err != nil {
		t.Fatal(err)
	}
	if m := readIntercom(t, c, nil); m.Event != "error" {
		t.Fatalf("after an unknown action = %+v", m)
	}

	// The calls endpoint lists it.
	res, err := http.Get(srv.URL + "/api/intercom/calls?token=secret")
	if err != nil {
		t.Fatal(err)
	}
	var listed struct{ Calls []intercom.CallInfo }
	_ = json.NewDecoder(res.Body).Decode(&listed)
	res.Body.Close()
	if len(listed.Calls) != 1 || !slices.Equal(listed.Calls[0].RemoteIDs, []string{"app"}) {
		t.Fatalf("calls = %+v", listed)
	}

	if err := c.WriteJSON(map[string]any{"action": "stop"}); err != nil {
		t.Fatal(err)
	}
	for {
		if m := readIntercom(t, c, nil); m.Event == "intercom_ended" {
			if m.Reason != "stopped" {
				t.Fatalf("ended = %+v", m)
			}
			break
		}
	}
	waitFree(t, b, "door")
	waitFree(t, b, "hall")
}

// TestIntercomClientScopes verifies a client limited to intercom calls on a
// node is named by its token, may not use other nodes, and may not run other
// commands.
func TestIntercomClientScopes(t *testing.T) {
	srv, _, _ := newIntercomTestServer(t, withClients)

	for _, tc := range []struct {
		query string
		code  int
	}{
		{"node_id=hall&token=maria-token-0123456789", http.StatusForbidden},
		{"node_id=door&token=wrong-token-0123456789", http.StatusUnauthorized},
		// Nobody else may take a client's name, or a page's.
		{"node_id=door&token=secret&name=maria", http.StatusConflict},
		{"node_id=door&token=secret&name=web-7", http.StatusConflict},
	} {
		if _, res, err := dialIntercom(t, srv, tc.query); err == nil || res.StatusCode != tc.code {
			t.Fatalf("%s: err=%v, want %d", tc.query, err, tc.code)
		}
	}

	c, _, err := dialIntercom(t, srv, "node_id=door&token=maria-token-0123456789&name=someone-else")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if m := readIntercom(t, c, nil); m.RemoteID != "maria" {
		t.Fatalf("the client is not named by its token: %+v", m)
	}
	if err := c.WriteJSON(map[string]any{"action": "invite", "node_ids": []string{"hall"}}); err != nil {
		t.Fatal(err)
	}
	if m := readIntercom(t, c, nil); m.Event != "error" || !strings.Contains(m.Message, "hall") {
		t.Fatalf("inviting a node that is not allowed = %+v", m)
	}

	// Somebody who may brings hall in: maria is told, and lists, only door.
	other, _, err := dialIntercom(t, srv, "node_id=door&token=secret&name=bob")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	readIntercom(t, other, nil)
	if err := other.WriteJSON(map[string]any{"action": "invite", "node_ids": []string{"hall"}}); err != nil {
		t.Fatal(err)
	}
	for {
		m := readIntercom(t, c, nil)
		if !slices.Equal(m.NodeIDs, []string{"door"}) || m.ParticipantID == "hall" {
			t.Fatalf("maria was told about hall: %+v", m)
		}
		if m.Event == "intercom_joined" && m.ParticipantID == "" {
			break // hall joined, unnamed for her
		}
	}
	r, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/intercom/calls", nil)
	r.Header.Set("Authorization", "Bearer maria-token-0123456789")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	var listed struct{ Calls []intercom.CallInfo }
	_ = json.NewDecoder(res.Body).Decode(&listed)
	res.Body.Close()
	if len(listed.Calls) != 1 || !slices.Equal(listed.Calls[0].NodeIDs, []string{"door"}) {
		t.Fatalf("maria lists %+v", listed)
	}

	// /api/execute: intercom actions on its nodes only.
	executor := protocol.NewExecutor(t.Context(), brainWithNodes(t, "door", "hall"), nil, nil, protocol.NewMultiPublisher(), config.SpeakerIDConfig{}, config.IntercomConfig{})
	t.Cleanup(executor.Tasks.Close)
	t.Cleanup(executor.IntercomEngine.Shutdown)
	s := NewServer("", executor.Brain, executor, nil, "", nil)
	t.Cleanup(s.hub.Close)
	withClients(s)
	handler := s.auth.Require(httpsec.ScopeIntercom, s.handleExecute)
	// bob is in a call with hall, which maria may not use.
	if err := executor.IntercomEngine.ConnectRemote(executor.IntercomEngine.NewNamedRemote("bob", nil), "hall", false, 0); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token, body string
		code        int
	}{
		{"maria-token-0123456789", `{"action":"tts","node_id":"door","text":"hola"}`, http.StatusForbidden},
		{"maria-token-0123456789", `{"action":"stop","node_id":"door"}`, http.StatusForbidden},
		{"admin-token-0123456789", `{"action":"stop","node_id":"door"}`, http.StatusAccepted},
		{"maria-token-0123456789", `{"action":"intercom","node_ids":["door","hall"]}`, http.StatusForbidden},
		{"maria-token-0123456789", `{"action":"intercom_stop","node_id":"maria"}`, http.StatusAccepted},
		{"maria-token-0123456789", `{"action":"intercom_stop","node_id":"bob"}`, http.StatusForbidden},
		{"maria-token-0123456789", `{"action":"intercom_leave","node_id":"bob"}`, http.StatusForbidden},
		{"maria-token-0123456789", `{"action":"intercom","node_ids":["bob","door"]}`, http.StatusForbidden},
		{"admin-token-0123456789", `{"action":"intercom","node_ids":["door","hall"]}`, http.StatusAccepted},
		{"", `{"action":"intercom_stop","node_id":"door"}`, http.StatusUnauthorized},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/execute", strings.NewReader(tc.body))
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		handler(w, r)
		if w.Code != tc.code {
			t.Fatalf("%s %s: code %d (%s), want %d", tc.token, tc.body, w.Code, w.Body, tc.code)
		}
	}
}

// fakePeer stands in for a WebRTC connection.
type fakePeer struct {
	mu       sync.Mutex
	sent     []intercomMessage
	closed   bool
	drained  chan struct{}
	offers   []string
	remote   *intercom.Remote
	hooks    RTCHooks
	sentMore chan struct{}
}

func (p *fakePeer) Renegotiate(offer string) (string, error) {
	p.mu.Lock()
	p.offers = append(p.offers, offer)
	p.mu.Unlock()
	return "v=0 answer-2", nil
}

func (p *fakePeer) Send(msg []byte) {
	var m intercomMessage
	_ = json.Unmarshal(msg, &m)
	p.mu.Lock()
	p.sent = append(p.sent, m)
	p.mu.Unlock()
	select {
	case p.sentMore <- struct{}{}:
	default:
	}
}

func (p *fakePeer) Drained() <-chan struct{} { return p.drained }

func (p *fakePeer) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}

// waitSent waits for a message with that event sent to the peer.
func (p *fakePeer) waitSent(t *testing.T, event string) intercomMessage {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		p.mu.Lock()
		for _, m := range p.sent {
			if m.Event == event {
				p.mu.Unlock()
				return m
			}
		}
		p.mu.Unlock()
		select {
		case <-p.sentMore:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("no %q sent to the peer", event)
		}
	}
}

// TestIntercomRTCSignaling verifies an app joins a call over WebRTC: its offer
// is answered, it gets the call's events on its data channel once it opens, its
// actions run, an ICE restart is answered, and DELETE hangs up.
func TestIntercomRTCSignaling(t *testing.T) {
	peers := make(chan *fakePeer, 1)
	srv, _, b := newIntercomTestServer(t, func(s *Server) {
		s.SetIntercomRTC(func(offer string, remote *intercom.Remote, hooks RTCHooks) (RTCPeer, string, error) {
			p := &fakePeer{drained: make(chan struct{}), remote: remote, hooks: hooks, sentMore: make(chan struct{}, 1)}
			close(p.drained)
			peers <- p
			return p, "v=0 answer", nil
		})
	})
	post := func(method, path, body string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer secret")
		r.Header.Set("Content-Type", "application/sdp")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if res := post(http.MethodPost, "/api/intercom/rtc?node_id=door", "not sdp"); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("a body that is no offer: %d", res.StatusCode)
	}
	res := post(http.MethodPost, "/api/intercom/rtc?node_id=door&name=app", "v=0 offer")
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	location := res.Header.Get("Location")
	if res.StatusCode != http.StatusCreated || string(body) != "v=0 answer" || res.Header.Get("Gocalis-Remote-Id") != "app" || !strings.HasPrefix(location, "/api/intercom/rtc/") {
		t.Fatalf("POST: %d %q %v", res.StatusCode, body, res.Header)
	}
	p := <-peers
	p.hooks.Connected()

	// The channel opens after the call started: the app is told where it
	// stands.
	p.hooks.ChannelOpen()
	if m := p.waitSent(t, "intercom_state"); m.RemoteID != "app" || !slices.Equal(m.NodeIDs, []string{"door"}) {
		t.Fatalf("state = %+v", m)
	}
	p.hooks.Message([]byte(`{"action":"invite","node_ids":["hall"]}`))
	if m := p.waitSent(t, "intercom_joined"); m.ParticipantID != "hall" {
		t.Fatalf("joined = %+v", m)
	}

	// The network changes: lost, then an ICE restart brings it back.
	p.hooks.Lost()
	res = post(http.MethodPatch, location, "v=0 offer-2")
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || string(body) != "v=0 answer-2" {
		t.Fatalf("PATCH: %d %q", res.StatusCode, body)
	}
	p.hooks.Connected()

	if res := post(http.MethodDelete, location, ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE: %d", res.StatusCode)
	}
	p.waitSent(t, "intercom_left")
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the peer was not closed after it left")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if res := post(http.MethodDelete, location, ""); res.StatusCode != http.StatusNotFound {
		t.Fatalf("DELETE of a session that is over: %d", res.StatusCode)
	}
	// The call goes on between the two nodes.
	if err := b.PlaySamples(t.Context(), "hall", []int16{1}, 16000, 0, brain.CallReject); err == nil {
		t.Fatal("hall is not in the call any more")
	}
}

// TestIntercomRTCBadOfferLeavesTheNodeAlone verifies an offer that cannot be
// answered is refused before the node is taken over.
func TestIntercomRTCBadOfferLeavesTheNodeAlone(t *testing.T) {
	var engine *intercom.Engine
	srv, _, b := newIntercomTestServer(t, func(s *Server) {
		engine = s.executor.IntercomEngine
		s.SetIntercomRTC(func(string, *intercom.Remote, RTCHooks) (RTCPeer, string, error) {
			return nil, "", errors.New("the offer has no Opus audio")
		})
	})
	r, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/intercom/rtc?node_id=door&token=secret", strings.NewReader("v=0 offer"))
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST: %d", res.StatusCode)
	}
	if calls := engine.Calls(); len(calls) != 0 {
		t.Fatalf("a call was started: %+v", calls)
	}
	if err := b.PlaySamples(t.Context(), "door", []int16{1}, 16000, 0, brain.CallReject); err != nil {
		t.Fatalf("the node was taken: %v", err)
	}
}

// TestIntercomRTCConnectTimeout verifies an app that never connects leaves the
// call.
func TestIntercomRTCConnectTimeout(t *testing.T) {
	srv, _, b := newIntercomTestServer(t, func(s *Server) {
		s.rtcConnectTimeout = 300 * time.Millisecond
		s.SetIntercomRTC(func(string, *intercom.Remote, RTCHooks) (RTCPeer, string, error) {
			p := &fakePeer{drained: make(chan struct{}), sentMore: make(chan struct{}, 1)}
			close(p.drained)
			return p, "v=0 answer", nil
		})
	})
	r, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/intercom/rtc?node_id=door&token=secret", strings.NewReader("v=0 offer"))
	res, err := http.DefaultClient.Do(r)
	if err != nil || res.StatusCode != http.StatusCreated {
		t.Fatalf("POST: %v %v", err, res)
	}
	res.Body.Close()
	waitFree(t, b, "door")
}

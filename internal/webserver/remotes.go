package webserver

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"gocalis/internal/httpsec"
	"gocalis/internal/intercom"
)

// remoteSession is a remote's place in an intercom call (an app, an intercom
// page) as its transports hold it. It is not its connection: a connection that
// drops without hanging up leaves the session in the call for the resume window,
// and a new connection with the session's token takes it back.
type remoteSession struct {
	s         *Server
	remote    *intercom.Remote
	principal *httpsec.Principal
	nodeID    string // the node it joined the call of
	token     string // secret: resumes a WebSocket session, names a WebRTC one

	// events queues the events of the call for whichever connection has the
	// session. Each one carries the whole list of participants, so one dropped
	// when it is full is made up for by the next.
	events chan intercom.Event

	// isRTC tells a session that joined over WebRTC; rtc is its connection.
	isRTC bool
	rtc   RTCPeer

	mu    sync.Mutex
	gen   int         // the connection that has the session (counts up)
	kick  func()      // ends that connection, when another one takes over
	grace *time.Timer // runs while the session has no connection
}

// remoteParams are what a remote asks for when it joins.
type remoteParams struct {
	nodeID    string
	name      string
	playsNode bool
	duration  time.Duration
	rtc       bool // it joins over WebRTC
}

// parseRemoteParams reads node_id, duration_seconds, plays_node and name. It
// answers the request itself and returns false when they are not acceptable.
func (s *Server) parseRemoteParams(w http.ResponseWriter, q url.Values, p *httpsec.Principal) (remoteParams, bool) {
	var rp remoteParams
	rp.nodeID = q.Get("node_id")
	if rp.nodeID == "" || s.brain == nil || s.brain.GetNodeHandle(rp.nodeID) == nil {
		http.Error(w, "unknown node_id", http.StatusNotFound)
		return rp, false
	}
	if !p.CanUseNode(rp.nodeID) {
		http.Error(w, "forbidden node_id", http.StatusForbidden)
		return rp, false
	}
	seconds := float64(intercomPageCallSeconds)
	if v := q.Get("duration_seconds"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 || f > intercomMaxCallSeconds {
			http.Error(w, "duration_seconds must be in (0, 1800]", http.StatusBadRequest)
			return rp, false
		}
		seconds = f
	}
	rp.duration = time.Duration(seconds * float64(time.Second))
	// By default a page that embeds the node's go2rtc viewer plays the node from
	// there; an app says what it does.
	_, rp.playsNode = s.intercomViewers[rp.nodeID]
	if v := q.Get("plays_node"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			http.Error(w, "plays_node must be true or false", http.StatusBadRequest)
			return rp, false
		}
		rp.playsNode = b
	}
	// A client with a token of its own is who its token says; anybody else may
	// say who they are, but not take a client's name, nor one of the ids pages
	// without a name get.
	rp.name = p.Name
	if rp.name == "" {
		rp.name = remoteName(q.Get("name"))
		if s.auth.ClientName(rp.name) || rp.name == "all" || strings.HasPrefix(rp.name, "web-") {
			http.Error(w, "name is reserved", http.StatusConflict)
			return rp, false
		}
	}
	return rp, true
}

// remoteName keeps what may go in a participant id of a name: letters, digits,
// '-' and '_', at most 32.
func remoteName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if b.Len() >= 32 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// openRemote puts a new remote in the call of the node (or starts one with it)
// and keeps its session until the remote is out of the call.
func (s *Server) openRemote(p *httpsec.Principal, rp remoteParams) (*remoteSession, error) {
	rs, err := s.newRemote(p, rp)
	if err != nil {
		return nil, err
	}
	return rs, s.joinRemote(rs, rp)
}

// newRemote makes the session of a remote that is about to join a call.
func (s *Server) newRemote(p *httpsec.Principal, rp remoteParams) (*remoteSession, error) {
	engine := s.executor.IntercomEngine
	var secret [16]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, err
	}
	rs := &remoteSession{
		s:         s,
		principal: p,
		nodeID:    rp.nodeID,
		token:     hex.EncodeToString(secret[:]),
		events:    make(chan intercom.Event, 32),
		isRTC:     rp.rtc,
	}
	rs.remote = engine.NewNamedRemote(rp.name, func(ev intercom.Event) {
		select {
		case rs.events <- ev:
		default:
		}
	})
	return rs, nil
}

// joinRemote puts the session's remote in the call of the node and keeps the
// session until the remote is out of the call.
func (s *Server) joinRemote(rs *remoteSession, rp remoteParams) error {
	engine := s.executor.IntercomEngine
	if err := engine.ConnectRemote(rs.remote, rp.nodeID, rp.playsNode, rp.duration); err != nil {
		return err
	}
	s.remotesMu.Lock()
	s.remotes[rs.token] = rs
	s.remotesMu.Unlock()
	go func() {
		<-rs.remote.Left()
		s.remotesMu.Lock()
		delete(s.remotes, rs.token)
		s.remotesMu.Unlock()
		rs.mu.Lock()
		if rs.grace != nil {
			rs.grace.Stop()
		}
		rs.mu.Unlock()
	}()
	return nil
}

// findRemote returns the session with the token, when the principal is the
// one it belongs to.
func (s *Server) findRemote(token string, p *httpsec.Principal) *remoteSession {
	s.remotesMu.Lock()
	rs := s.remotes[token]
	s.remotesMu.Unlock()
	if rs == nil || rs.principal.Name != p.Name {
		return nil
	}
	return rs
}

// peer returns the WebRTC connection of the session, once it has one.
func (rs *remoteSession) peer() RTCPeer {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.rtc
}

func (rs *remoteSession) setPeer(p RTCPeer) {
	rs.mu.Lock()
	rs.rtc = p
	rs.mu.Unlock()
}

// attach gives the session to a new connection, which kick ends when yet
// another one takes over. It returns the connection's generation, which the
// connection passes back when it goes.
func (rs *remoteSession) attach(kick func()) int {
	rs.mu.Lock()
	if rs.grace != nil {
		rs.grace.Stop()
		rs.grace = nil
	}
	old := rs.kick
	rs.gen++
	rs.kick = kick
	gen := rs.gen
	rs.mu.Unlock()
	if old != nil {
		old()
	}
	return gen
}

// suspend tells that connection gen was lost without hanging up: the session
// stays in the call for d, for a connection to take it back, then leaves.
func (rs *remoteSession) suspend(gen int, d time.Duration) {
	if d <= 0 {
		rs.leave(gen)
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if gen != rs.gen {
		return // another connection has the session
	}
	rs.kick = nil
	if rs.grace != nil {
		rs.grace.Stop()
	}
	rs.grace = time.AfterFunc(d, func() {
		rs.mu.Lock()
		current := gen == rs.gen
		rs.mu.Unlock()
		if current && rs.s.executor.IntercomEngine.LeaveRemote(rs.remote) {
			log.Printf("[Intercom] %s did not come back within %v: out of the call\n", rs.remote.ID, d)
		}
	})
}

// resumed tells that connection gen is back (a WebRTC connection whose network
// came back): the session no longer leaves.
func (rs *remoteSession) resumed(gen int) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if gen == rs.gen && rs.grace != nil {
		rs.grace.Stop()
		rs.grace = nil
	}
}

// leave tells that connection gen hung up: the session leaves the call, unless
// another connection has it.
func (rs *remoteSession) leave(gen int) {
	rs.mu.Lock()
	current := gen == rs.gen
	if current {
		rs.kick = nil
	}
	rs.mu.Unlock()
	if current {
		rs.s.executor.IntercomEngine.LeaveRemote(rs.remote)
	}
}

// act runs an action a remote sent on its connection. It reports whether the
// remote hangs up, and the error to tell it, if any.
//
//	{"action":"leave"}                                       hang up
//	{"action":"stop"}                                        end the call for everybody
//	{"action":"invite","node_ids":["living_room"]}           bring nodes into the call
//	{"action":"extend","duration_seconds":300}               make the call last that long from now
func (rs *remoteSession) act(m intercomMessage) (leave bool, err error) {
	engine := rs.s.executor.IntercomEngine
	id := rs.remote.ID
	duration := func() (time.Duration, error) {
		if m.DurationSeconds < 0 || m.DurationSeconds > intercomMaxCallSeconds {
			return 0, fmt.Errorf("duration_seconds must be in [0, %d]", intercomMaxCallSeconds)
		}
		return time.Duration(m.DurationSeconds * float64(time.Second)), nil
	}
	switch m.Action {
	case "leave":
		return true, nil
	case "stop":
		engine.Stop(id)
	case "invite":
		if len(m.NodeIDs) == 0 {
			return false, fmt.Errorf("invite requires node_ids")
		}
		for _, n := range m.NodeIDs {
			if !rs.principal.CanUseNode(n) {
				return false, fmt.Errorf("node '%s' is not allowed", n)
			}
		}
		d, err := duration()
		if err != nil {
			return false, err
		}
		return false, engine.Connect(append([]string{id}, m.NodeIDs...), intercom.CallOptions{Duration: d})
	case "extend":
		d, err := duration()
		if err != nil {
			return false, err
		}
		if !engine.Extend(id, d) {
			return false, fmt.Errorf("not in a call")
		}
	default:
		return false, fmt.Errorf("unknown action %q", m.Action)
	}
	return false, nil
}

// visibleNodes keeps the nodes the principal may use.
func visibleNodes(p *httpsec.Principal, ids []string) []string {
	if p.AllNodes() {
		return ids
	}
	out := []string{}
	for _, id := range ids {
		if p.CanUseNode(id) {
			out = append(out, id)
		}
	}
	return out
}

// message is what the remote is told of an event of its call: the nodes in it
// it may use, and everybody else.
func (rs *remoteSession) message(ev intercom.Event) intercomMessage {
	participant := ev.ParticipantID
	if participant != "" && rs.s.brain != nil && rs.s.brain.GetNodeHandle(participant) != nil && !rs.principal.CanUseNode(participant) {
		participant = ""
	}
	return intercomMessage{
		Event:            ev.Event,
		CallID:           ev.CallID,
		RemoteID:         rs.remote.ID,
		ParticipantID:    participant,
		NodeIDs:          visibleNodes(rs.principal, ev.NodeIDs),
		RemoteIDs:        ev.RemoteIDs,
		RingingIDs:       visibleNodes(rs.principal, ev.RingingIDs),
		WaitRemaining:    ev.WaitRemaining,
		Status:           ev.Status,
		Reason:           ev.Reason,
		Message:          ev.Message,
		DurationSeconds:  ev.DurationSeconds,
		RemainingSeconds: ev.RemainingSeconds,
	}
}

// resumedMessage tells a connection that took a session back where its call
// stands ("intercom_resumed"; "intercom_state" on a data channel that opened).
func (rs *remoteSession) resumedMessage() intercomMessage {
	m := intercomMessage{Event: "intercom_resumed", RemoteID: rs.remote.ID, Status: "success"}
	if c := rs.s.executor.IntercomEngine.CallOf(rs.remote.ID); c != nil {
		m.CallID, m.NodeIDs, m.RemoteIDs, m.RemainingSeconds = c.CallID, visibleNodes(rs.principal, c.NodeIDs), c.RemoteIDs, c.RemainingSeconds
		m.RingingIDs, m.WaitRemaining = visibleNodes(rs.principal, c.RingingIDs), c.WaitRemaining
	}
	return m
}

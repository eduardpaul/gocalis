package webserver

import (
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"gocalis/internal/httpsec"
	"gocalis/internal/intercom"
)

// The intercom page: a standalone page (no dashboard build needed) that joins
// the call of a node. It embeds the go2rtc viewer of that node, streams the
// browser microphone to gocalis and plays the rest of the call gocalis sends.
//
//go:embed intercom.html
var intercomPage []byte

const (
	// intercomPageCallSeconds is the call length used when the page does not
	// ask for one; intercomMaxCallSeconds caps what it may ask for.
	intercomPageCallSeconds = 300
	intercomMaxCallSeconds  = 1800

	// A page is known to be there by answering pings, which a browser does on
	// its own whether or not the page sends its microphone: intercomPingInterval
	// is how often it is pinged, and intercomIdleTimeout how long it may stay
	// silent (no pong, no message) before it is taken out of the call. That is
	// a browser that went away without closing the socket (network lost, device
	// asleep).
	intercomPingInterval = 2 * time.Second
	intercomIdleTimeout  = 6 * time.Second

	// intercomMaxFrameBytes bounds one microphone message (1 s of 16 kHz PCM16).
	intercomMaxFrameBytes = 2 * intercom.RemoteSampleRate
)

// SetIntercomViewers sets the go2rtc viewer page the intercom page embeds for
// each node (config intercom.viewers).
func (s *Server) SetIntercomViewers(viewers map[string]string) {
	s.intercomViewers = viewers
}

// handleIntercomPage serves the intercom page. It holds no secrets: the page
// asks for the API token like the dashboard does.
func (s *Server) handleIntercomPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(intercomPage)
}

// handleIntercomConfig tells the page or app which nodes it can call and which
// go2rtc viewer to embed for each.
func (s *Server) handleIntercomConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := s.principal(r)
	nodes := []string{}
	if s.brain != nil {
		for _, n := range s.brain.ListNodes() {
			if p.CanUseNode(n.NodeID) {
				nodes = append(nodes, n.NodeID)
			}
		}
	}
	viewers := map[string]string{}
	for id, v := range s.intercomViewers {
		if p.CanUseNode(id) {
			viewers[id] = v
		}
	}
	s.writeJSON(w, map[string]any{
		"nodes":                    nodes,
		"viewers":                  viewers,
		"sample_rate":              intercom.RemoteSampleRate,
		"default_duration_seconds": intercomPageCallSeconds,
		"max_duration_seconds":     intercomMaxCallSeconds,
		"resume_seconds":           s.intercomResume.Seconds(),
		"rtc":                      s.rtc != nil,
		"name":                     p.Name,
	})
}

// handleIntercomCalls lists the calls in progress (those with a node the
// caller may use).
func (s *Server) handleIntercomCalls(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.executor == nil || s.executor.IntercomEngine == nil {
		http.Error(w, "intercom unavailable", http.StatusServiceUnavailable)
		return
	}
	p := s.principal(r)
	calls := []intercom.CallInfo{}
	for _, c := range s.executor.IntercomEngine.Calls() {
		// A call shows the nodes in it the caller may use, and is listed when
		// there is one.
		if c.NodeIDs = visibleNodes(p, c.NodeIDs); len(c.NodeIDs) > 0 {
			c.RingingIDs = visibleNodes(p, c.RingingIDs)
			calls = append(calls, c)
		}
	}
	s.writeJSON(w, map[string]any{"calls": calls})
}

// intercomMessage is a JSON message on the intercom socket or data channel.
type intercomMessage struct {
	// Remote: "leave" | "stop" | "invite" (NodeIDs) | "extend" (DurationSeconds).
	Action string `json:"action,omitempty"`

	// Server: "intercom_ringing" | "intercom_started" | "intercom_joined" |
	// "intercom_left" | "intercom_extended" | "intercom_ended" (the events of
	// the call the remote is in) | "intercom_resumed" (where the call stands,
	// to a connection that took the session back) | "error".
	Event            string   `json:"event,omitempty"`
	CallID           string   `json:"call_id,omitempty"`
	RemoteID         string   `json:"remote_id,omitempty"`              // the remote's own id in the call
	ResumeToken      string   `json:"resume_token,omitempty"`           // WebSocket: takes the session back after a drop
	ParticipantID    string   `json:"participant_id,omitempty"`         // who joined or left
	NodeIDs          []string `json:"node_ids,omitempty"`               // nodes in the call; nodes to invite
	RemoteIDs        []string `json:"remote_ids,omitempty"`             // remotes in the call
	RingingIDs       []string `json:"ringing_ids,omitempty"`            // nodes in the call still being rung
	WaitRemaining    float64  `json:"wait_remaining_seconds,omitempty"` // while the call waits with a deadline: seconds left until it gives up
	Status           string   `json:"status,omitempty"`
	Reason           string   `json:"reason,omitempty"`
	Message          string   `json:"message,omitempty"`
	DurationSeconds  float64  `json:"duration_seconds,omitempty"`
	RemainingSeconds float64  `json:"remaining_seconds,omitempty"`
}

// handleIntercomWS puts a page or app in the call of a node:
//
//	GET /api/intercom/ws?node_id=front_door[&duration_seconds=300][&plays_node=false][&name=maria][&token=...]
//	GET /api/intercom/ws?resume=<resume_token>[&token=...]
//
// The remote joins the call the node is in, or starts one with it, when the
// socket opens. Sending a microphone is up to it: it may join to listen and
// open its microphone later, or never. When it does, it sends 16 kHz mono
// PCM16 little-endian as binary messages; gocalis mixes it into the call, which
// reaches the node through its normal output (for the doorbell, the one WHIP
// talkback track and AAC-ELD bridge that TTS uses). The remote gets binary
// messages in the same format with the rest of the call (the other remotes and
// nodes, the chimes), minus the node it joined when it plays that one itself
// (plays_node, by default whether the node has a go2rtc viewer). It also gets
// the events of the call as JSON, each with its resume_token, and may send the
// actions remoteSession.act runs.
//
// It leaves the call when it sends {"action":"leave"} or closes the socket. A
// socket that drops without either (no close frame, or no answer to pings)
// keeps its place in the call for the resume window: a socket opened with
// resume=<resume_token> in that time takes it back ("intercom_resumed").
func (s *Server) handleIntercomWS(w http.ResponseWriter, r *http.Request) {
	p, ok := s.auth.Check(w, r, httpsec.ScopeIntercom)
	if !ok {
		return
	}
	if s.executor == nil || s.executor.IntercomEngine == nil {
		http.Error(w, "intercom unavailable", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	var rs *remoteSession
	var rp remoteParams
	if token := q.Get("resume"); token != "" {
		if rs = s.findRemote(token, p); rs == nil || rs.isRTC {
			http.Error(w, "no call to resume", http.StatusGone)
			return
		}
	} else if rp, ok = s.parseRemoteParams(w, q, p); !ok {
		return
	}

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[Intercom] remote WebSocket upgrade failed: %v\n", err)
		return
	}
	defer conn.Close()

	var writeMu sync.Mutex
	write := func(kind int, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return conn.WriteMessage(kind, data)
	}
	send := func(m intercomMessage) {
		if rs != nil {
			m.ResumeToken = rs.token
		}
		if data, err := json.Marshal(m); err == nil {
			_ = write(websocket.TextMessage, data)
		}
	}

	resumed := rs != nil
	if !resumed {
		if rs, err = s.openRemote(p, rp); err != nil {
			send(intercomMessage{Event: "error", Status: "error", Message: err.Error()})
			return
		}
		log.Printf("[Intercom] %s (%s) joins the call of '%s'\n", rs.remote.ID, r.RemoteAddr, rp.nodeID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gen := rs.attach(func() {
		cancel()
		_ = conn.Close()
	})
	if resumed {
		log.Printf("[Intercom] %s (%s) is back in its call\n", rs.remote.ID, r.RemoteAddr)
		// What was queued while the remote was away is older than where the
		// call stands now, which is all it needs.
		for drained := false; !drained; {
			select {
			case <-rs.events:
			default:
				drained = true
			}
		}
		send(rs.resumedMessage())
	}

	// Send the remote the call's mix until it is out of the call, or this
	// socket no longer has the session.
	mixed := make(chan struct{})
	go func() {
		defer close(mixed)
		for {
			pcm, err := rs.remote.Read(ctx)
			if len(pcm) > 0 {
				data := make([]byte, 2*len(pcm))
				for i, v := range pcm {
					binary.LittleEndian.PutUint16(data[2*i:], uint16(v))
				}
				if write(websocket.BinaryMessage, data) != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// Send the remote the events of its call. Once it is out of the call (it
	// left or the call ended) and it has been told, close the socket, which also
	// unblocks the read loop below. A socket that lost the session leaves the
	// events to the next one.
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for out := false; !out; {
			select {
			case ev := <-rs.events:
				send(rs.message(ev))
			case <-rs.remote.Left():
				out = true
			case <-ctx.Done():
				return
			}
		}
		<-mixed
		for more := true; more; {
			select {
			case ev := <-rs.events:
				send(rs.message(ev))
			default:
				more = false
			}
		}
		writeMu.Lock()
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		writeMu.Unlock()
		_ = conn.Close()
	}()

	// Ping the remote for as long as the socket has the session. Its pongs, like
	// anything else it sends, push the read deadline back.
	go func() {
		ticker := time.NewTicker(s.intercomPing)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
			}
		}
	}()
	alive := func() { _ = conn.SetReadDeadline(time.Now().Add(s.intercomIdle)) }
	conn.SetPongHandler(func(string) error {
		alive()
		return nil
	})

	conn.SetReadLimit(intercomMaxFrameBytes)
	hungUp := false
	for !hungUp {
		alive()
		kind, data, err := conn.ReadMessage()
		if err != nil {
			// A close frame is the remote hanging up; anything else is the
			// connection lost (which gorilla reports as an abnormal closure).
			var closeErr *websocket.CloseError
			hungUp = errors.As(err, &closeErr) && closeErr.Code != websocket.CloseAbnormalClosure
			break
		}
		if kind == websocket.BinaryMessage {
			pcm := make([]int16, len(data)/2)
			for i := range pcm {
				pcm[i] = int16(binary.LittleEndian.Uint16(data[2*i:]))
			}
			rs.remote.Push(pcm)
			continue
		}
		var m intercomMessage
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		leave, err := rs.act(m)
		if err != nil {
			send(intercomMessage{Event: "error", Status: "error", RemoteID: rs.remote.ID, Message: err.Error()})
		}
		hungUp = leave
	}
	if hungUp {
		// The remote is told it left, then the socket closes.
		rs.leave(gen)
		<-closed
		cancel()
		return
	}
	rs.suspend(gen, s.intercomResume)
	cancel()
	<-closed
}

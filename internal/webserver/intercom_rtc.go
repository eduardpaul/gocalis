package webserver

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"gocalis/internal/intercom"
)

// RTCPeer is the WebRTC connection of a remote (see RTCOpener).
type RTCPeer interface {
	// Renegotiate answers a new offer from the remote on the same connection:
	// an ICE restart once its network changed.
	Renegotiate(offer string) (answer string, err error)
	// Send sends a message to the remote on the data channel it opened, if any.
	Send(msg []byte)
	// Drained is closed once everything the call had for the remote was sent,
	// after it left the call.
	Drained() <-chan struct{}
	// Close ends the connection.
	Close()
}

// RTCHooks are how a WebRTC connection tells what happens to it. They must not
// block.
type RTCHooks struct {
	Connected   func()           // media flows, at first or again
	Lost        func()           // the network is gone; it may come back
	Closed      func()           // the connection is over for good
	ChannelOpen func()           // the remote's data channel opened: Send works
	Message     func(msg []byte) // a message from the remote on its data channel
}

// RTCOpener opens the WebRTC connection of a remote from its SDP offer: it
// carries what the remote's microphone sends into remote.Push and what
// remote.Read returns to the remote, and returns the SDP answer.
type RTCOpener func(offer string, remote *intercom.Remote, hooks RTCHooks) (RTCPeer, string, error)

// maxSDPBytes bounds an SDP offer.
const maxSDPBytes = 64 << 10

// rtcDrainGrace bounds how long a remote that left gets to receive the tail of
// its call (the leave chime) before its connection closes.
const rtcDrainGrace = 3 * time.Second

// handleIntercomRTC puts an app in the call of a node over WebRTC:
//
//	POST /api/intercom/rtc?node_id=front_door[&duration_seconds=300][&plays_node=false][&name=maria]
//	Content-Type: application/sdp
//	<the app's offer>
//
// The offer has one audio track (Opus), sendrecv, and may have a data channel.
// It is answered with 201, the SDP answer, the remote's id in Gocalis-Remote-Id
// and the session's URL in Location, which PATCH (a new offer, for an ICE
// restart) and DELETE (hang up) take. ICE is not trickled: the offer should
// carry its candidates (gathering complete), and so does the answer.
//
// The app's microphone goes into the call and the call's mix minus the app
// comes back on the track. On the data channel the app gets the events of its
// call as JSON, starting with "intercom_state" (where the call stands) when the
// channel opens, and may send the actions of the intercom socket (leave, stop,
// invite, extend). The app is in the call from the answer on: if it does not
// connect in time, or its connection is lost for longer than the resume window
// (without an ICE restart bringing it back), it leaves.
func (s *Server) handleIntercomRTC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.rtc == nil {
		http.Error(w, "WebRTC transport unavailable", http.StatusNotFound)
		return
	}
	if s.executor == nil || s.executor.IntercomEngine == nil {
		http.Error(w, "intercom unavailable", http.StatusServiceUnavailable)
		return
	}
	p := s.principal(r)
	rp, ok := s.parseRemoteParams(w, r.URL.Query(), p)
	if !ok {
		return
	}
	rp.rtc = true
	offer, ok := readSDP(w, r)
	if !ok {
		return
	}

	// The offer is answered before the remote joins, so one that cannot be
	// answered does not take the node over.
	rs, err := s.newRemote(p, rp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	gen := rs.attach(nil)

	send := func(m intercomMessage) {
		if peer := rs.peer(); peer != nil {
			if data, err := json.Marshal(m); err == nil {
				peer.Send(data)
			}
		}
	}
	peer, answer, err := s.rtc(offer, rs.remote, RTCHooks{
		Connected: func() { rs.resumed(gen) },
		Lost:      func() { rs.suspend(gen, s.intercomResume) },
		Closed:    func() { rs.leave(gen) },
		// Events before the channel opened were lost: say where the call stands.
		ChannelOpen: func() {
			m := rs.resumedMessage()
			m.Event = "intercom_state"
			send(m)
		},
		Message: func(data []byte) {
			var m intercomMessage
			if json.Unmarshal(data, &m) != nil {
				return
			}
			leave, err := rs.act(m)
			if err != nil {
				send(intercomMessage{Event: "error", Status: "error", RemoteID: rs.remote.ID, Message: err.Error()})
			}
			if leave {
				rs.leave(gen)
			}
		},
	})
	if err != nil {
		http.Error(w, "WebRTC: "+err.Error(), http.StatusBadRequest)
		return
	}
	rs.setPeer(peer)
	if err := s.joinRemote(rs, rp); err != nil {
		peer.Close()
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	// The app has this long to connect.
	rs.suspend(gen, s.rtcConnectTimeout)
	log.Printf("[Intercom] %s (%s, WebRTC) joins the call of '%s'\n", rs.remote.ID, r.RemoteAddr, rp.nodeID)

	// Tell the app the events of its call; once it is out of the call and its
	// audio has been sent, close the connection.
	go func() {
		for out := false; !out; {
			select {
			case ev := <-rs.events:
				send(rs.message(ev))
			case <-rs.remote.Left():
				out = true
			}
		}
		select {
		case <-peer.Drained():
		case <-time.After(rtcDrainGrace):
		}
		for more := true; more; {
			select {
			case ev := <-rs.events:
				send(rs.message(ev))
			default:
				more = false
			}
		}
		peer.Close()
	}()

	w.Header().Set("Location", "/api/intercom/rtc/"+rs.token)
	w.Header().Set("Gocalis-Remote-Id", rs.remote.ID)
	w.Header().Set("Content-Type", "application/sdp")
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, answer)
}

// handleIntercomRTCSession works on the WebRTC session of a remote:
//
//	PATCH  /api/intercom/rtc/<session>  a new offer (ICE restart); answered with 200 and the answer
//	DELETE /api/intercom/rtc/<session>  the remote hangs up
func (s *Server) handleIntercomRTCSession(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/api/intercom/rtc/")
	rs := s.findRemote(token, s.principal(r))
	if rs == nil || !rs.isRTC {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodPatch:
		peer := rs.peer()
		if peer == nil {
			http.Error(w, "no such session", http.StatusNotFound)
			return
		}
		offer, ok := readSDP(w, r)
		if !ok {
			return
		}
		answer, err := peer.Renegotiate(offer)
		if err != nil {
			http.Error(w, "WebRTC: "+err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/sdp")
		_, _ = io.WriteString(w, answer)
	case http.MethodDelete:
		s.executor.IntercomEngine.LeaveRemote(rs.remote)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// readSDP reads an SDP offer from the request body. It answers the request
// itself and returns false when there is none.
func readSDP(w http.ResponseWriter, r *http.Request) (string, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSDPBytes))
	if err != nil {
		code := http.StatusBadRequest
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			code = http.StatusRequestEntityTooLarge
		}
		http.Error(w, "invalid SDP offer", code)
		return "", false
	}
	offer := string(body)
	if !strings.HasPrefix(strings.TrimSpace(offer), "v=0") {
		http.Error(w, "the body must be an SDP offer (application/sdp)", http.StatusBadRequest)
		return "", false
	}
	return offer, true
}

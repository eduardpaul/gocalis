// Package webserver serves the React dashboard and exposes REST/WebSocket APIs
// for monitoring and controlling the Gocalis speech agent.
package webserver

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audio"
	"gocalis/internal/brain"
	"gocalis/internal/httpsec"
	"gocalis/internal/playback"
	"gocalis/internal/plugin"
	"gocalis/internal/protocol"
	"gocalis/internal/taskgroup"
	"gocalis/internal/wshub"

	"github.com/gorilla/websocket"
)

//go:embed all:dist
var distFS embed.FS

// Server hosts the dashboard static files and API endpoints.
type Server struct {
	addr          string
	brain         *brain.Brain
	executor      *protocol.Executor
	speakerEngine ai.SpeakerIdentifier
	startTime     time.Time
	auth          *httpsec.Auth

	// intercomViewers maps a node id to the go2rtc viewer the intercom page
	// embeds (config intercom.viewers).
	intercomViewers map[string]string

	// intercomPing and intercomIdle are how often an intercom page is pinged
	// and how long it may go without answering before it is dropped.
	intercomPing, intercomIdle time.Duration

	// intercomResume is how long a remote whose connection dropped keeps its
	// place in the call; rtcConnectTimeout how long a WebRTC remote has to
	// connect at first.
	intercomResume, rtcConnectTimeout time.Duration

	// rtc opens the WebRTC connections of remotes; nil without that transport.
	rtc RTCOpener

	// remotes are the sessions of the remotes in calls, by token.
	remotesMu sync.Mutex
	remotes   map[string]*remoteSession

	hub      *wshub.Hub
	upgrader websocket.Upgrader

	httpMutex sync.Mutex
	httpSrv   *http.Server
}

// NewServer creates a dashboard web server. authToken, when non-empty, is
// required on controls and the events socket; allowedOrigins restricts which browser Origins
// may open the events WebSocket (empty => localhost/same-origin only).
func NewServer(addr string, b *brain.Brain, executor *protocol.Executor, speakerEngine ai.SpeakerIdentifier, authToken string, allowedOrigins []string) *Server {
	return &Server{
		addr:              addr,
		brain:             b,
		executor:          executor,
		speakerEngine:     speakerEngine,
		startTime:         time.Now(),
		auth:              httpsec.NewAuth(authToken, nil),
		intercomPing:      intercomPingInterval,
		intercomIdle:      intercomIdleTimeout,
		intercomResume:    15 * time.Second,
		rtcConnectTimeout: 15 * time.Second,
		remotes:           map[string]*remoteSession{},
		hub:               wshub.New(),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin:     httpsec.OriginChecker(allowedOrigins),
		},
	}
}

// SetAuth replaces the authenticator built from the shared token (to add the
// clients of the configuration).
func (s *Server) SetAuth(a *httpsec.Auth) { s.auth = a }

// SetIntercomResume sets how long a remote whose connection dropped keeps its
// place in its call (config intercom.resume_seconds).
func (s *Server) SetIntercomResume(d time.Duration) { s.intercomResume = d }

// SetIntercomRTC enables the WebRTC transport of remotes.
func (s *Server) SetIntercomRTC(open RTCOpener) { s.rtc = open }

// principal is who the request comes from: the one Require found, or else as
// the request authenticates.
func (s *Server) principal(r *http.Request) *httpsec.Principal {
	if p := httpsec.PrincipalOf(r); p != nil {
		return p
	}
	return s.auth.Authenticate(r)
}

// Start launches the HTTP server. It blocks until the server exits.
func (s *Server) Start() error {
	mux := http.NewServeMux()

	// API routes. Read-only status endpoints stay open so the dashboard works
	// without embedding credentials; control endpoints require the auth token.
	mux.HandleFunc("/api/status", s.withCORS(s.handleStatus))
	mux.HandleFunc("/api/nodes", s.withCORS(s.handleNodes))
	mux.HandleFunc("/api/playbacks", s.withCORS(s.auth.Require(httpsec.ScopeAll, s.handlePlaybacks)))
	mux.HandleFunc("/api/plugins", s.withCORS(s.auth.Require(httpsec.ScopeAll, s.handlePlugins)))
	// Clients with the intercom scope may run its actions; handleExecute checks.
	mux.HandleFunc("/api/execute", s.withCORS(s.auth.Require(httpsec.ScopeIntercom, s.handleExecute)))
	mux.HandleFunc("/api/synthesize", s.control(s.handleSynthesize))
	mux.HandleFunc("/api/ask", s.control(s.handleAsk))
	mux.HandleFunc("/ask", s.control(s.handleAsk))
	mux.HandleFunc("/api/reload-speakers", s.control(s.handleReloadSpeakers))
	mux.HandleFunc("/api/events", s.handleEvents)

	// Intercom page: the browser joins the call of a node. It plays the node
	// from go2rtc and exchanges the rest of the call's audio with gocalis.
	mux.HandleFunc("/intercom", s.handleIntercomPage)
	mux.HandleFunc("/api/intercom/config", s.withCORS(s.auth.Require(httpsec.ScopeIntercom, s.handleIntercomConfig)))
	mux.HandleFunc("/api/intercom/calls", s.withCORS(s.auth.Require(httpsec.ScopeIntercom, s.handleIntercomCalls)))
	mux.HandleFunc("/api/intercom/ws", s.handleIntercomWS)
	// Apps join calls over WebRTC too: an SDP offer in, the answer out.
	mux.HandleFunc("/api/intercom/rtc", s.withCORS(s.auth.Require(httpsec.ScopeIntercom, s.handleIntercomRTC)))
	mux.HandleFunc("/api/intercom/rtc/", s.withCORS(s.auth.Require(httpsec.ScopeIntercom, s.handleIntercomRTCSession)))

	// Static files from embedded React build
	staticFS, err := fs.Sub(distFS, "dist")
	if err != nil {
		log.Printf("[WebServer] Failed to open embedded dist: %v\n", err)
	} else {
		fileServer := http.FileServer(http.FS(staticFS))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			// If the file exists, serve it; otherwise fall back to index.html for SPA routing.
			path := strings.TrimPrefix(r.URL.Path, "/")
			if path == "" {
				path = "index.html"
			}
			if _, err := fs.Stat(staticFS, path); err == nil {
				fileServer.ServeHTTP(w, r)
				return
			}
			index, err := distFS.ReadFile("dist/index.html")
			if err != nil {
				http.Error(w, "index.html not found", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(index)
		})
	}

	log.Printf("[WebServer] Dashboard listening on http://localhost%s\n", s.addr)
	srv := &http.Server{
		Addr:              s.addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	s.httpMutex.Lock()
	s.httpSrv = srv
	s.httpMutex.Unlock()

	return srv.ListenAndServe()
}

// Shutdown gracefully stops the HTTP server, waiting for in-flight requests to
// drain until ctx is cancelled.
func (s *Server) Shutdown(ctx context.Context) error {
	s.hub.Close()
	s.httpMutex.Lock()
	srv := s.httpSrv
	s.httpMutex.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

// Publish implements protocol.EventPublisher by broadcasting events to all dashboard clients.
func (s *Server) Publish(event protocol.Response) { s.hub.Publish(event) }

func (s *Server) withCORS(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Auth-Token")
		w.Header().Set("Access-Control-Expose-Headers", "Location, Gocalis-Remote-Id")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	resp := map[string]any{
		"status":     "running",
		"uptime":     time.Since(s.startTime).Seconds(),
		"node_count": s.brain.NodeCount(),
		"nodes":      s.brain.ListNodes(),
	}
	s.writeJSON(w, resp)
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.writeJSON(w, s.brain.ListNodes())
}

// handlePlaybacks lists what plays or waits to.
func (s *Server) handlePlaybacks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	list := []playback.Info{}
	if s.executor != nil && s.executor.Playbacks != nil {
		list = s.executor.Playbacks.List()
	}
	s.writeJSON(w, list)
}

// handlePlugins lists the configured plugins and whether each can take
// commands right now.
func (s *Server) handlePlugins(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	plugins := []plugin.Info{}
	if s.executor != nil && s.executor.Plugins != nil {
		plugins = s.executor.Plugins.List()
	}
	s.writeJSON(w, plugins)
}

// allowed tells whether the principal may run the command: everything with
// ScopeAll, the intercom actions with ScopeIntercom, and only on its nodes and
// on the remotes in calls with only its nodes.
func (s *Server) allowed(p *httpsec.Principal, req protocol.Request) error {
	if p == nil {
		return errors.New("unauthorized")
	}
	switch req.Action {
	case "intercom", "intercom_leave", "intercom_extend", "intercom_stop":
		if !p.Can(httpsec.ScopeIntercom) {
			return errors.New("forbidden action")
		}
	default:
		if !p.Can(httpsec.ScopeAll) {
			return fmt.Errorf("forbidden action %q", req.Action)
		}
	}
	nodes := append([]string{req.NodeID}, req.NodeIDs...)
	if s.executor != nil {
		nodes = s.executor.NodesOf(req)
	}
	for _, id := range nodes {
		switch {
		case id == "":
		case id == "all":
			if !p.AllNodes() {
				return errors.New("forbidden node 'all'")
			}
		case s.brain != nil && s.brain.GetNodeHandle(id) != nil:
			if !p.CanUseNode(id) {
				return fmt.Errorf("forbidden node '%s'", id)
			}
		case p.AllNodes():
		default:
			// Any other id is a remote in a call (or nothing, which the command
			// reports): a client limited to some nodes may only act on the
			// calls of those.
			if s.executor == nil || s.executor.IntercomEngine == nil {
				break
			}
			if c := s.executor.IntercomEngine.CallOf(id); c != nil {
				for _, n := range c.NodeIDs {
					if !p.CanUseNode(n) {
						return fmt.Errorf("forbidden: '%s' is in a call with node '%s'", id, n)
					}
				}
			}
		}
	}
	return nil
}

func (s *Server) handleExecute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req protocol.Request
	if !httpsec.DecodeJSON(w, r, &req) {
		return
	}
	if err := s.allowed(s.principal(r), req); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	if err := s.executor.Submit(req); err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, taskgroup.ErrBusy) || errors.Is(err, taskgroup.ErrClosed) {
			code = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)

	s.writeJSON(w, protocol.Response{
		Event:  req.Action + "_accepted",
		NodeID: req.NodeID,
		Status: "accepted",

		RequestID: req.RequestID,
	})
}

// ttsOutputDir is where the /api/synthesize endpoint writes generated WAV files.
// It lives under the working directory so the files are also reachable by the
// ASR endpoint (which confines audio_file paths to the working directory).
const ttsOutputDir = "models/tts_cache"

// safeFilename keeps only characters that are safe in a filename, so a
// user-supplied name can never escape ttsOutputDir via "/" or "..".
var safeFilename = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// SynthesizeRequest asks the TTS engine to render text to a WAV file on disk
// without playing it on any node.
type SynthesizeRequest struct {
	Text     string `json:"text"`
	Filename string `json:"filename"`
	Priority int    `json:"priority"`
}

// SynthesizeResponse reports where the rendered WAV file was written.
type SynthesizeResponse struct {
	Status          string  `json:"status"`
	File            string  `json:"file"`
	Filename        string  `json:"filename"`
	SampleRate      int     `json:"sample_rate"`
	Samples         int     `json:"samples"`
	DurationSeconds float64 `json:"duration_seconds"`
	AudioWavBase64  string  `json:"audio_wav_base64"`
	ErrorMessage    string  `json:"error_message,omitempty"`
}

func (s *Server) handleSynthesize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req SynthesizeRequest
	if !httpsec.DecodeJSON(w, r, &req) {
		return
	}

	if strings.TrimSpace(req.Text) == "" || len(req.Text) > ai.MaxTextBytes || len(req.Filename) > 200 {
		http.Error(w, "text must contain 1-4000 bytes and filename at most 200 bytes", http.StatusBadRequest)
		return
	}

	samples, sampleRate, err := s.brain.Synthesize(r.Context(), req.Text, req.Priority)
	if err != nil {
		s.writeJSON(w, SynthesizeResponse{Status: "error", ErrorMessage: err.Error()})
		return
	}

	// Build a safe filename confined to ttsOutputDir.
	name := safeFilename.ReplaceAllString(filepath.Base(strings.TrimSpace(req.Filename)), "_")
	name = strings.Trim(name, "._-")
	if name == "" {
		name = fmt.Sprintf("tts_%d", time.Now().UnixNano())
	}
	if !strings.HasSuffix(strings.ToLower(name), ".wav") {
		name += ".wav"
	}

	if err := os.MkdirAll(ttsOutputDir, 0o755); err != nil {
		s.writeJSON(w, SynthesizeResponse{Status: "error", ErrorMessage: "failed to create output dir: " + err.Error()})
		return
	}

	outPath := filepath.Join(ttsOutputDir, name)
	if err := audio.WriteWAVPCM16(outPath, samples, sampleRate); err != nil {
		s.writeJSON(w, SynthesizeResponse{Status: "error", ErrorMessage: "failed to write WAV: " + err.Error()})
		return
	}

	absPath, err := filepath.Abs(outPath)
	if err != nil {
		absPath = outPath
	}

	duration := 0.0
	if sampleRate > 0 {
		duration = float64(len(samples)) / float64(sampleRate)
	}

	log.Printf("[WebServer] Synthesized %d samples to %s\n", len(samples), absPath)
	s.writeJSON(w, SynthesizeResponse{
		Status:          "success",
		File:            absPath,
		Filename:        name,
		SampleRate:      sampleRate,
		Samples:         len(samples),
		DurationSeconds: duration,
		AudioWavBase64:  base64.StdEncoding.EncodeToString(audio.EncodeWAVPCM16(samples, sampleRate)),
	})
}

// AskResponse is the result returned to the Node-RED gocalis-ask node.
type AskResponse struct {
	RequestID      string `json:"request_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"` // for the answer to what was said
	ContextID      string `json:"context_id"`
	NodeID         string `json:"node_id"`
	Status         string `json:"status"`
	Transcription  string `json:"transcription"`
	Speaker        string `json:"speaker"`
	AudioWavBase64 string `json:"audio_wav_base64"`
	ErrorMessage   string `json:"error_message"`
	InCall         bool   `json:"in_call,omitempty"` // the ask ran inside the node's intercom call
}

func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req protocol.Request
	if !httpsec.DecodeJSON(w, r, &req) {
		return
	}

	req.Action = "ask"
	if err := req.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// An ask outlasts the server's write timeout as soon as its node has to be
	// answered first (it rings for up to minutes): the request's own context
	// bounds it instead.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	result := s.executor.AskEngine.Run(r.Context(), s.executor.AskConfig(req))
	var audioBase64 string
	if (req.OutputFormat == "audio" || req.OutputFormat == "both") && len(result.Audio) > 0 {
		audioBase64 = base64.StdEncoding.EncodeToString(audio.EncodeWAVFloat32(result.Audio, result.SampleRate))
	}

	s.writeJSON(w, AskResponse{
		RequestID:      req.RequestID,
		ConversationID: result.ConversationID,
		ContextID:      req.ContextID,
		NodeID:         req.NodeID,
		Status:         result.Status,
		Transcription:  result.Transcription,
		Speaker:        result.Speaker,
		AudioWavBase64: audioBase64,
		ErrorMessage:   result.ErrorMessage,
		InCall:         result.InCall,
	})
}

func (s *Server) handleReloadSpeakers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := s.speakerEngine.ReloadSpeakers(); err != nil {
		s.writeJSON(w, protocol.Response{
			Event:   "reload_speakers_failed",
			Status:  "error",
			Message: err.Error(),
		})
		return
	}

	s.writeJSON(w, protocol.Response{
		Event:  "reload_speakers_completed",
		Status: "success",
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.auth.Check(w, r, httpsec.ScopeAll); !ok {
		return
	}
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[WebServer] WebSocket upgrade failed: %v\n", err)
		return
	}

	client := s.hub.Add(conn)
	if client == nil {
		return
	}
	defer client.Close()
	client.Send(protocol.Response{Event: "status", Status: "running"})

	// Keep connection open and read until client disconnects.
	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			break
		}
	}
}

func (s *Server) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("[WebServer] Failed to encode JSON response: %v\n", err)
	}
}

// control tracks synchronous API work alongside detached commands.
func (s *Server) control(next http.HandlerFunc) http.HandlerFunc {
	return s.withCORS(s.auth.Require(httpsec.ScopeAll, func(w http.ResponseWriter, r *http.Request) {
		ctx, finish, err := s.executor.Tasks.Start(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer finish()
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		next(w, r.WithContext(ctx))
	}))
}

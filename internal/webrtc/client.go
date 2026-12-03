package webrtc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	opus "gopkg.in/hraban/opus.v2"

	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/config"
	"gocalis/internal/taskgroup"
)

// Client satisfies the audionode.AudioNode port.
var _ audionode.AudioNode = (*Client)(nil)

const (
	// frameMs is the RTP packetization interval for every codec below. 10ms
	// divides evenly into the doorbell's 30ms AAC-ELD frame (3 packets in,
	// 1 frame out), avoiding the 20ms/40ms alternating gap that a 20ms
	// packetizer produces against a 30ms target.
	frameMs = 10

	// Opus is negotiated at 48kHz (the WebRTC standard clock) and carries true
	// wideband speech end-to-end (T18): the source TTS/mic PCM is resampled to
	// 48kHz, encoded mono, and go2rtc transcodes it to the doorbell's AAC-ELD.
	opusRate      = 48000
	opusChannels  = 1
	opusFrameSize = opusRate / 1000 * frameMs // 480 samples/frame (mono, 10ms)
	opusBitrate   = 16000                     // lowered from 32kbps to 16kbps for Wi-Fi reliability

	// PCMU (legacy narrowband) path — kept for the diagnostic `-send-codec pcmu`.
	pcmuFrameBytes = 80 // 10ms @ 8kHz

	// recvModelRate is the rate the downstream wake/ASR/speaker models want.
	recvModelRate = 16000
)

// WSMessage represents the JSON signaling messages exchanged with go2rtc.
type WSMessage struct {
	Type  string      `json:"type"`
	Value interface{} `json:"value,omitempty"`
}

// Client represents the WebRTC client connection to go2rtc.
type Client struct {
	stats        transportCounters
	captureEpoch atomic.Uint64
	ctx          context.Context
	cancel       context.CancelFunc
	tasks        *taskgroup.Group
	closeOnce    sync.Once
	closeErr     error
	callbackMu   sync.Mutex
	signalMu     sync.Mutex
	signalConn   *websocket.Conn
	signalingURL string
	sendCodec    string // "pcmu" | "opus" | "opus-sendonly"
	localTrack   *webrtc.TrackLocalStaticSample

	// The receive PeerConnection is rebuilt from scratch on every reconnect:
	// go2rtc answers each signaling session with a brand-new peer (new DTLS
	// keys), which an existing PeerConnection cannot re-key to (an ICE restart
	// reports "connected" but no media ever decrypts). gen identifies the
	// current one so callbacks from replaced connections are ignored. pcMu
	// guards pc, gen and genStart; signalConn stays under signalMu.
	api          *webrtc.API
	pcConfig     webrtc.Configuration
	direction    webrtc.RTPTransceiverDirection
	pcMu         sync.Mutex
	pc           *webrtc.PeerConnection
	gen          uint64
	genStart     time.Time    // when the current generation started signaling
	lastRTP      atomic.Int64 // unix nanos of the last RTP packet on the current generation
	rtpGen       atomic.Uint64
	watchdog     sync.Once
	opusEnc      *opus.Encoder // nil for pcmu
	connected    chan struct{}
	onceConnect  sync.Once
	warmupOnce   sync.Once
	wsWriteMutex sync.Mutex
	onAudioRx    func(samples []float32)
	audioRxMutex sync.RWMutex

	// Talkback (HomeKit doorbell backchannel) routing. When talkbackStream and
	// apiBaseURL are set, outbound TTS is delivered via a dedicated WHIP producer
	// + go2rtc AAC-ELD route (see talkback.go) instead of the receive PeerConnection
	// track, which HomeKit doorbells silently drop.
	apiBaseURL     string
	talkbackStream string
	talkbackIn     string
	tbMu           sync.Mutex
	tb             *talkbackSender
	tbCancel       context.CancelFunc
	tbBackoff      routeBackoff // talkbackWatchdog only

	// Test knobs; zero means the production value.
	routeGrace         time.Duration // see routeSettleGrace
	talkbackCheckEvery time.Duration // talkbackWatchdog's tick (3 s)

	reconnectMu  sync.Mutex
	reconnecting bool
	closing      bool
	iceServers   []config.ICEServer
}

// Config configures a WebRTC Client. SignalingURL and SendCodec drive the receive
// PeerConnection (WebSocket signaling to go2rtc); the remaining fields enable the
// HomeKit doorbell talkback backchannel.
type Config struct {
	ICEServers []config.ICEServer
	// SignalingURL is the go2rtc WebSocket signaling URL (ws://.../api/ws?src=...).
	SignalingURL string
	// SendCodec is "opus" (default), "opus-sendonly", or "pcmu".
	SendCodec string
	// APIBaseURL is the go2rtc HTTP base URL (e.g. http://host:1984) used for the
	// talkback control plane. Empty disables talkback (legacy WebRTC-track path).
	APIBaseURL string
	// TalkbackStream is the HomeKit backchannel stream (e.g. doorbell_raw_homekit).
	// Empty disables talkback.
	TalkbackStream string
	// TalkbackIn is the go2rtc stream fed by the WHIP producer. Defaults to
	// "talkback_in" when empty.
	TalkbackIn string
}

// NewClient creates the production WebRTC client, which uses Opus wideband
// (T18) so 16kHz speech is preserved end-to-end instead of the old PCMU 8kHz
// narrowband that degraded talkback quality and wake/ASR accuracy.
func NewClient(signalingURL string) (*Client, error) {
	return NewClientWithConfig(Config{SignalingURL: signalingURL, SendCodec: "opus"})
}

// NewClientWithSendCodec builds a client for a specific send codec:
//   - "opus":          Opus wideband, bidirectional (production + diagnostics).
//   - "opus-sendonly": Opus wideband, send only (no return audio negotiated).
//   - "pcmu":          legacy G.711 8kHz narrowband (diagnostic/compat).
func NewClientWithSendCodec(signalingURL, sendCodec string) (*Client, error) {
	return NewClientWithConfig(Config{SignalingURL: signalingURL, SendCodec: sendCodec})
}

// NewClientWithConfig builds a Client from cfg. When cfg enables talkback, the
// receive PeerConnection still handles inbound doorbell mic audio (wake/ASR) while
// outbound TTS is routed through the go2rtc AAC-ELD backchannel (see talkback.go).
func NewClientWithConfig(cfg Config) (*Client, error) {
	sendCodec := cfg.SendCodec
	if sendCodec == "" {
		sendCodec = "opus"
	}
	switch sendCodec {
	case "pcmu", "opus", "opus-sendonly":
	default:
		return nil, fmt.Errorf("unsupported send codec %q (want pcmu, opus, or opus-sendonly)", sendCodec)
	}

	// Register ONLY the chosen codec so go2rtc negotiates exactly that.
	m := &webrtc.MediaEngine{}
	var (
		capability webrtc.RTPCodecCapability
		payloadPT  webrtc.PayloadType
	)
	if sendCodec == "pcmu" {
		capability = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: 8000, Channels: 1}
		payloadPT = 0
	} else {
		// opus/48000/2 is the de-facto WebRTC SDP form; we encode mono and
		// libopus decodes it transparently on the go2rtc side.
		capability = webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		}
		payloadPT = 111
	}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: capability,
		PayloadType:        payloadPT,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}

	api := newAPI(m)

	config := webrtc.Configuration{BundlePolicy: webrtc.BundlePolicyMaxBundle, ICEServers: iceServers(cfg.ICEServers)}

	localTrack, err := webrtc.NewTrackLocalStaticSample(capability, "audio", "pion")
	if err != nil {
		return nil, err
	}

	direction := webrtc.RTPTransceiverDirectionSendrecv
	if sendCodec == "opus-sendonly" {
		direction = webrtc.RTPTransceiverDirectionSendonly
	}

	ctx, cancel := context.WithCancel(context.Background())
	client := &Client{
		ctx: ctx, cancel: cancel, tasks: taskgroup.New(ctx, 32),
		signalingURL:   cfg.SignalingURL,
		iceServers:     cfg.ICEServers,
		sendCodec:      sendCodec,
		localTrack:     localTrack,
		api:            api,
		pcConfig:       config,
		direction:      direction,
		connected:      make(chan struct{}),
		apiBaseURL:     cfg.APIBaseURL,
		talkbackStream: cfg.TalkbackStream,
		talkbackIn:     cfg.TalkbackIn,
	}

	if sendCodec != "pcmu" {
		enc, err := opus.NewEncoder(opusRate, opusChannels, opus.AppVoIP)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("create opus encoder: %w", err)
		}
		if err := enc.SetBitrate(opusBitrate); err != nil {
			cancel()
			return nil, fmt.Errorf("set opus bitrate: %w", err)
		}
		client.opusEnc = enc
	}

	if _, _, err := client.newPeerConnection(); err != nil {
		cancel()
		return nil, err
	}
	return client, nil
}

// testSettingEngine, when set by a test, configures every PeerConnection the
// package builds (e.g. loopback-only ICE against an in-process go2rtc fake).
// Always nil in production.
var testSettingEngine *webrtc.SettingEngine

func newAPI(m *webrtc.MediaEngine) *webrtc.API {
	if testSettingEngine != nil {
		return webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(*testSettingEngine))
	}
	return webrtc.NewAPI(webrtc.WithMediaEngine(m))
}

// rxStallTimeout: go2rtc streams the doorbell microphone continuously (silence
// included), so this long without a single RTP packet means the session is
// dead even if ICE/DTLS still report "connected".
const rxStallTimeout = 10 * time.Second

// newPeerConnection builds a fresh receive PeerConnection, makes it current and
// closes the previous one. Its callbacks only act while it is still current.
func (c *Client) newPeerConnection() (*webrtc.PeerConnection, uint64, error) {
	pc, err := c.api.NewPeerConnection(c.pcConfig)
	if err != nil {
		return nil, 0, err
	}
	if _, err = pc.AddTransceiverFromTrack(c.localTrack, webrtc.RTPTransceiverInit{
		Direction: c.direction,
	}); err != nil {
		pc.Close()
		return nil, 0, err
	}

	c.pcMu.Lock()
	c.gen++
	gen := c.gen
	old := c.pc
	c.pc = pc
	c.genStart = time.Now()
	c.pcMu.Unlock()

	if old != nil {
		go old.Close() // its state/track callbacks are now stale and ignored
	}

	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		log.Printf("[WebRTC] PeerConnection State: %s\n", s.String())
		if !c.isCurrent(gen) {
			return
		}
		if s == webrtc.PeerConnectionStateConnected {
			c.onceConnect.Do(func() {
				close(c.connected)
			})
			return
		}
		if s == webrtc.PeerConnectionStateDisconnected || s == webrtc.PeerConnectionStateFailed {
			c.scheduleReconnect(gen, "peer connection state "+s.String())
		}
	})

	pc.OnICEConnectionStateChange(func(s webrtc.ICEConnectionState) {
		log.Printf("[WebRTC] ICE Connection State: %s\n", s.String())
	})

	// Register remote track reader
	pc.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		log.Printf("[WebRTC] Received remote track: MimeType=%s, PayloadType=%d\n", track.Codec().MimeType, track.PayloadType())
		_ = c.tasks.Go(func(context.Context) { c.readRemoteTrack(track, gen) })
	})

	return pc, gen, nil
}

func (c *Client) current() (*webrtc.PeerConnection, uint64) {
	c.pcMu.Lock()
	defer c.pcMu.Unlock()
	return c.pc, c.gen
}

func (c *Client) isCurrent(gen uint64) bool {
	c.pcMu.Lock()
	defer c.pcMu.Unlock()
	return c.gen == gen
}

// OnAudio registers a callback to process incoming audio samples (converted to float32).
func (c *Client) OnAudio(callback func(samples []float32)) {
	c.audioRxMutex.Lock()
	defer c.audioRxMutex.Unlock()
	c.onAudioRx = callback
}

// Connect establishes the WebSocket signaling connection and completes the SDP
// handshake. After that the client keeps itself connected: any loss of the
// signaling socket, the PeerConnection or the audio itself triggers a rebuild.
func (c *Client) Connect(ctx context.Context) error {
	ctx, finish, err := c.tasks.Start(ctx)
	if err != nil {
		return err
	}
	defer finish()
	pc, gen := c.current()
	if err := c.connect(ctx, pc, gen); err != nil {
		if ctx.Err() != nil {
			return err
		}
		// Not fatal: at boot the host network or go2rtc may not be up yet. Hand
		// over to the reconnect loop, which never gives up while the client is
		// open, instead of leaving the node without audio for good.
		log.Printf("[WebRTC] Initial connect failed: %v; retrying in the background", err)
		c.scheduleReconnect(gen, "initial connect failed")
		c.startWatchdogs()
		return nil // the reconnect loop warms the talkback once audio flows
	}
	c.startWatchdogs()
	c.warmTalkback(ctx)
	return nil
}

func (c *Client) startWatchdogs() {
	c.watchdog.Do(func() {
		_ = c.tasks.Go(c.rxWatchdog)
		if c.talkbackEnabled() {
			_ = c.tasks.Go(c.talkbackWatchdog)
		}
	})
}

// warmTalkback brings the talkback backchannel up ahead of time (WHIP producer +
// AAC-ELD route + continuous silence feed) so the first spoken utterance is not
// clipped by ffmpeg/route spin-up latency. Best-effort: failures are retried on Play.
func (c *Client) warmTalkback(ctx context.Context) {
	if c.talkbackEnabled() {
		if _, err := c.ensureTalkback(ctx); err != nil {
			log.Printf("[Talkback] warm-up deferred: %v", err)
		}
	}
}

// connect runs the signaling handshake for one PeerConnection generation.
func (c *Client) connect(ctx context.Context, pc *webrtc.PeerConnection, gen uint64) error {
	u, err := url.Parse(c.signalingURL)
	if err != nil {
		return err
	}

	log.Printf("[Signaling] Connecting to WebSocket: %s\n", u.String())
	wsConn, _, err := websocket.DefaultDialer.DialContext(ctx, u.String(), nil)
	if err != nil {
		return err
	}

	if !c.isCurrent(gen) {
		_ = wsConn.Close()
		return errors.New("signaling: peer connection was replaced")
	}
	c.pcMu.Lock()
	c.genStart = time.Now()
	c.pcMu.Unlock()
	c.signalMu.Lock()
	if c.signalConn != nil {
		_ = c.signalConn.Close()
	}
	c.signalConn = wsConn
	c.signalMu.Unlock()
	writeWS := func(msgType int, data []byte) error {
		c.wsWriteMutex.Lock()
		defer c.wsWriteMutex.Unlock()
		_ = wsConn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return wsConn.WriteMessage(msgType, data)
	}

	// Handle ICE Candidate trickling
	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate == nil {
			return
		}
		candJSON := candidate.ToJSON()
		msg := WSMessage{
			Type:  "webrtc/candidate",
			Value: candJSON.Candidate,
		}
		data, err := json.Marshal(msg)
		if err == nil {
			_ = writeWS(websocket.TextMessage, data)
		}
	})

	// Every generation is a fresh PeerConnection, so this is always a first offer.
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		wsConn.Close()
		return err
	}

	if err := pc.SetLocalDescription(offer); err != nil {
		wsConn.Close()
		return err
	}

	// Send Offer via WebSocket
	offerMsg := WSMessage{
		Type:  "webrtc/offer",
		Value: offer.SDP,
	}
	offerData, err := json.Marshal(offerMsg)
	if err != nil {
		wsConn.Close()
		return err
	}

	if err := writeWS(websocket.TextMessage, offerData); err != nil {
		wsConn.Close()
		return err
	}

	// Read SDP Answer and start candidate loop. Its lifetime belongs to the client.
	if err := c.tasks.Go(func(lifetime context.Context) {
		stop := context.AfterFunc(lifetime, func() { _ = wsConn.Close() })
		defer stop()
		defer wsConn.Close()
		for {
			_, message, err := wsConn.ReadMessage()
			if err != nil {
				if c.isCurrent(gen) {
					log.Printf("[Signaling] WebSocket read loop exited: %v\n", err)
					c.scheduleReconnect(gen, "signaling read loop exited")
				}
				return
			}

			var wsMsg WSMessage
			if err := json.Unmarshal(message, &wsMsg); err != nil {
				continue
			}

			switch wsMsg.Type {
			case "webrtc/answer":
				sdpStr, ok := wsMsg.Value.(string)
				if !ok {
					continue
				}
				log.Println("[Signaling] Setting remote WebRTC Answer description...")
				err = pc.SetRemoteDescription(webrtc.SessionDescription{
					Type: webrtc.SDPTypeAnswer,
					SDP:  sdpStr,
				})
				if err != nil {
					log.Printf("[Signaling] Failed to set remote description: %v\n", err)
					return
				}
			case "webrtc/candidate":
				candStr, ok := wsMsg.Value.(string)
				if !ok {
					continue
				}
				err = pc.AddICECandidate(webrtc.ICECandidateInit{
					Candidate: candStr,
				})
				if err != nil {
					log.Printf("[Signaling] Failed to add remote candidate: %v\n", err)
				}
			case "error":
				// e.g. "webrtc/offer: stream not found"; the rx watchdog retries
				log.Printf("[Signaling] go2rtc error: %v", wsMsg.Value)
			default:
				log.Printf("[Signaling] UNHANDLED type=%q value=%v", wsMsg.Type, wsMsg.Value)
			}
		}
	}); err != nil {
		_ = wsConn.Close()
		return err
	}

	return nil
}

// Play plays out PCM16 samples over the WebRTC backchannel, executing a warmup silence pre-roll.
func (c *Client) Play(ctx context.Context, pcm16 []int16, sourceSampleRate int) error {
	return c.PlayStream(ctx, audionode.NewSliceSource(pcm16, sourceSampleRate))
}

// PlayStream plays PCM16 audio pulled incrementally from src, encoding and pacing
// each 20ms frame as audio becomes available. This lets playback begin before the
// whole utterance has been synthesized.
func (c *Client) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	if c.talkbackEnabled() {
		tb, err := c.ensureTalkback(ctx)
		if err != nil {
			return err
		}
		tb.playMu.Lock()
		defer tb.playMu.Unlock()
		defer tb.clearPending()
		tb.mu.Lock()
		tb.playing = true
		tb.firstAudioSent = false
		tb.playbackStarted = time.Now()
		tb.mu.Unlock()
		// go2rtc drops the idle AAC-ELD ffmpeg bridge over time, so make sure it
		// is live before speaking, bounded by the playback lifetime. It is only
		// re-posted when missing: a POST restarts a live bridge.
		routeCtx, routeCancel := context.WithTimeout(ctx, 5*time.Second)
		if rerr := tb.ensureRoute(routeCtx); rerr != nil {
			routeCancel()
			return fmt.Errorf("talkback route: %w", rerr)
		}
		routeCancel()
		log.Println("[WebRTC] Streaming real audio (chunked, talkback AAC-ELD)...")
		rate := src.SampleRate()
		for {
			pcm, readErr := src.ReadPCM16(ctx, 2048)
			if len(pcm) > 0 {
				if err := tb.pushPCM(ctx, pcm, rate); err != nil {
					return err
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return readErr
			}
		}
		if err := tb.flushPCM(ctx); err != nil {
			return err
		}
		err = tb.waitDrained(ctx)
		if err == nil {
			log.Println("[WebRTC] Finished audio transmission.")
		}
		return err
	}

	ticker := time.NewTicker(frameMs * time.Millisecond)
	defer ticker.Stop()

	if err := c.waitConnectedAndPreroll(ctx, ticker); err != nil {
		return err
	}

	log.Printf("[WebRTC] Streaming real audio (chunked, %s)...", c.sendCodec)
	sourceSampleRate := src.SampleRate()
	s := c.newPlaySession(ticker)

	for {
		pcm, readErr := src.ReadPCM16(ctx, 2048)
		if len(pcm) > 0 {
			if err := s.push(ctx, pcm, sourceSampleRate); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}

	if err := s.flush(ctx); err != nil {
		return err
	}
	log.Println("[WebRTC] Finished audio transmission.")
	return nil
}

// playSession accumulates encoded frames across source reads so that partial
// frames are only padded once, at the very end (padding every chunk tail would
// inject silence gaps mid-utterance).
type playSession struct {
	c       *Client
	ticker  *time.Ticker
	opusIn  []int16 // leftover resampled-to-48k samples not yet framed (opus)
	pcmuBuf []byte  // leftover mu-law bytes not yet framed (pcmu)
	pkt     []byte  // reusable opus encode scratch buffer
}

func (c *Client) newPlaySession(ticker *time.Ticker) *playSession {
	return &playSession{c: c, ticker: ticker, pkt: make([]byte, 4000)}
}

// push encodes and paces every complete frame contained in pcm16 (sampled at srcRate).
func (s *playSession) push(ctx context.Context, pcm16 []int16, srcRate int) error {
	if s.c.sendCodec == "pcmu" {
		s.pcmuBuf = append(s.pcmuBuf, audio.EncodePCM16ToMuLaw(pcm16, srcRate)...)
		for len(s.pcmuBuf) >= pcmuFrameBytes {
			if err := s.send(ctx, s.pcmuBuf[:pcmuFrameBytes]); err != nil {
				return err
			}
			s.pcmuBuf = s.pcmuBuf[pcmuFrameBytes:]
		}
		return nil
	}

	s.opusIn = append(s.opusIn, audio.ResampleInt16(pcm16, srcRate, opusRate)...)
	for len(s.opusIn) >= opusFrameSize {
		payload, err := s.encodeOpus(s.opusIn[:opusFrameSize])
		if err != nil {
			return err
		}
		if err := s.send(ctx, payload); err != nil {
			return err
		}
		s.opusIn = s.opusIn[opusFrameSize:]
	}
	return nil
}

// flush pads and sends the final partial frame (silence-padded).
func (s *playSession) flush(ctx context.Context) error {
	if s.c.sendCodec == "pcmu" {
		if len(s.pcmuBuf) == 0 {
			return nil
		}
		frame := make([]byte, pcmuFrameBytes)
		copy(frame, s.pcmuBuf)
		for j := len(s.pcmuBuf); j < pcmuFrameBytes; j++ {
			frame[j] = 0xFF // PCMU digital silence
		}
		s.pcmuBuf = nil
		return s.send(ctx, frame)
	}

	if len(s.opusIn) == 0 {
		return nil
	}
	frame := make([]int16, opusFrameSize) // zero-padded (PCM silence)
	copy(frame, s.opusIn)
	s.opusIn = nil
	payload, err := s.encodeOpus(frame)
	if err != nil {
		return err
	}
	return s.send(ctx, payload)
}

// encodeOpus encodes exactly one opusFrameSize mono frame and returns an owned copy
// of the packet (the scratch buffer is reused across calls).
func (s *playSession) encodeOpus(frame []int16) ([]byte, error) {
	n, err := s.c.opusEnc.Encode(frame, s.pkt)
	if err != nil {
		return nil, fmt.Errorf("opus encode: %w", err)
	}
	return append([]byte(nil), s.pkt[:n]...), nil
}

// send paces a single 20ms frame onto the local track.
func (s *playSession) send(ctx context.Context, payload []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ticker.C:
		return s.c.localTrack.WriteSample(media.Sample{
			Data:     payload,
			Duration: frameMs * time.Millisecond,
		})
	}
}

// waitConnectedAndPreroll blocks until the peer connection is established, then
// sends the one-time silence pre-roll used to wake the speaker/transcoder.
func (c *Client) waitConnectedAndPreroll(ctx context.Context, ticker *time.Ticker) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.connected:
		log.Println("[WebRTC] Connected! Preparing audio pipeline...")
	}

	// Warmup pre-roll: send 1.5s of codec silence to wake speaker & transcoder.
	// This is only needed once per connection to prime the audio path; doing it
	// on every utterance would add ~1.5s latency to every spoken turn.
	c.warmupOnce.Do(func() {
		silence := c.silenceFrame()
		if silence == nil {
			return
		}
		log.Println("[WebRTC] Sending 1.5s silence pre-roll to wake speaker (once per connection)...")
		for i := 0; i < 75; i++ {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = c.localTrack.WriteSample(media.Sample{
					Data:     silence,
					Duration: frameMs * time.Millisecond,
				})
			}
		}
	})

	return ctx.Err()
}

// silenceFrame returns one 20ms frame of digital silence for the negotiated codec.
func (c *Client) silenceFrame() []byte {
	if c.sendCodec == "pcmu" {
		f := make([]byte, pcmuFrameBytes)
		for i := range f {
			f[i] = 0xFF
		}
		return f
	}
	pkt := make([]byte, 4000)
	n, err := c.opusEnc.Encode(make([]int16, opusFrameSize), pkt)
	if err != nil {
		log.Printf("[WebRTC] opus silence encode failed: %v", err)
		return nil
	}
	return pkt[:n]
}

// Close closes the PeerConnection.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.reconnectMu.Lock()
		c.closing = true
		c.reconnectMu.Unlock()
		c.cancel()
		c.audioRxMutex.Lock()
		c.onAudioRx = nil
		c.audioRxMutex.Unlock()
		c.signalMu.Lock()
		if c.signalConn != nil {
			_ = c.signalConn.Close()
		}
		c.signalMu.Unlock()
		if pc, _ := c.current(); pc != nil {
			c.closeErr = pc.Close()
		}
		c.tasks.Close()
		c.tbMu.Lock()
		if c.tbCancel != nil {
			c.tbCancel()
		}
		tb := c.tb
		c.tb = nil
		c.tbMu.Unlock()
		if tb != nil {
			tb.close()
		}
	})
	return c.closeErr
}

// scheduleReconnect replaces the receive PeerConnection until audio flows again.
// Only the current generation can trigger it, and only one loop runs at a time,
// so the several symptoms of one outage (state change, RTP EOF, socket close)
// produce a single reconnect. It never gives up while the client is open.
func (c *Client) scheduleReconnect(gen uint64, reason string) {
	c.reconnectMu.Lock()
	if c.closing || c.reconnecting || !c.isCurrent(gen) {
		c.reconnectMu.Unlock()
		return
	}
	c.reconnecting = true
	c.reconnectMu.Unlock()

	if err := c.tasks.Go(func(lifetime context.Context) {
		defer func() {
			c.reconnectMu.Lock()
			c.reconnecting = false
			c.reconnectMu.Unlock()
		}()

		for attempt := 1; ; attempt++ {
			if lifetime.Err() != nil || c.isClosing() {
				return
			}
			log.Printf("[WebRTC] Reconnect attempt %d (%s)", attempt, reason)
			err := c.reconnectOnce(lifetime)
			if err == nil {
				log.Printf("[WebRTC] Reconnected on attempt %d: audio is flowing again", attempt)
				c.warmTalkback(lifetime)
				return
			}
			backoff := time.Duration(min(attempt, 15)) * time.Second
			log.Printf("[WebRTC] Reconnect attempt %d failed: %v (retrying in %v)", attempt, err, backoff)
			timer := time.NewTimer(backoff)
			select {
			case <-lifetime.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}); err != nil {
		c.reconnectMu.Lock()
		c.reconnecting = false
		c.reconnectMu.Unlock()
	}
}

// reconnectOnce builds a new PeerConnection, signals it, and succeeds only once
// RTP actually arrives on it (an answered offer alone proves nothing).
func (c *Client) reconnectOnce(lifetime context.Context) error {
	pc, gen, err := c.newPeerConnection()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(lifetime, 15*time.Second)
	defer cancel()
	if err := c.connect(ctx, pc, gen); err != nil {
		return err
	}
	deadline := time.NewTimer(rxStallTimeout)
	defer deadline.Stop()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for c.rtpGen.Load() != gen {
		select {
		case <-lifetime.Done():
			return lifetime.Err()
		case <-deadline.C:
			return fmt.Errorf("no audio within %v (peer state %s)", rxStallTimeout, pc.ConnectionState())
		case <-poll.C:
		}
	}
	return nil
}

func (c *Client) isClosing() bool {
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()
	return c.closing
}

// rxWatchdog reconnects when the current connection delivers no audio for
// rxStallTimeout, whatever the cause (zombie session, go2rtc restart that left
// ICE "connected", stream missing at startup, ...).
func (c *Client) rxWatchdog(lifetime context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-lifetime.Done():
			return
		case <-t.C:
		}
		c.pcMu.Lock()
		gen, since := c.gen, c.genStart
		c.pcMu.Unlock()
		if c.rtpGen.Load() == gen {
			since = time.Unix(0, c.lastRTP.Load())
		}
		if idle := time.Since(since); idle > rxStallTimeout {
			c.scheduleReconnect(gen, fmt.Sprintf("no audio for %v", idle.Round(time.Second)))
		}
	}
}

// talkbackWatchdog keeps the talkback backchannel warm: when the cached sender
// has failed (e.g. go2rtc restarted, which kills the WHIP producer and the
// AAC-ELD route) or was never established, it is re-created right away so the
// next spoken reply does not pay the producer + route setup latency.
//
// Every route POST makes go2rtc open the doorbell's HomeKit backchannel, so the
// watchdog leaves the route alone while the doorbell sends no audio (its HomeKit
// session is down; a POST could not work and only loads the device), while a
// route it posted is still coming up (routeSettleGrace), and backs off after
// failures instead of re-posting every few seconds.
//
// A tick that comes while ensureTalkback is setting a sender up waits for it on
// tbMu (talkbackHealthy), and then runs right after the set-up posted the route:
// that is the check the grace period keeps from re-posting a route go2rtc is
// still bringing up.
func (c *Client) talkbackWatchdog(lifetime context.Context) {
	every := c.talkbackCheckEvery
	if every <= 0 {
		every = 3 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-lifetime.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		if !c.receiving(now) || !c.tbBackoff.ready(now) {
			continue
		}
		if c.talkbackHealthy() {
			c.tbBackoff.done(c.ensureTalkbackRoute(lifetime), now)
			continue
		}
		ctx, cancel := context.WithTimeout(lifetime, 20*time.Second)
		_, err := c.ensureTalkback(ctx)
		cancel()
		if wait := c.tbBackoff.done(err, now); err != nil {
			log.Printf("[Talkback] re-warm failed: %v (next try in %v)", err, wait)
		} else {
			log.Printf("[Talkback] backchannel re-established")
		}
	}
}

// receiving reports whether the doorbell's audio is arriving on the current
// receive connection, i.e. its HomeKit session in go2rtc is up.
func (c *Client) receiving(now time.Time) bool {
	c.pcMu.Lock()
	gen := c.gen
	c.pcMu.Unlock()
	return c.rtpGen.Load() == gen && now.Sub(time.Unix(0, c.lastRTP.Load())) < rxStallTimeout
}

// routeBackoff spaces out talkback route attempts after failures: 3 s, 6 s,
// 12 s, ... up to a minute; a success resets it.
type routeBackoff struct {
	failures int
	next     time.Time
}

const (
	routeBackoffMin = 3 * time.Second
	routeBackoffMax = time.Minute
)

func (b *routeBackoff) ready(now time.Time) bool { return !now.Before(b.next) }

// done records an attempt's result and returns the wait before the next one.
func (b *routeBackoff) done(err error, now time.Time) time.Duration {
	if err == nil {
		*b = routeBackoff{}
		return 0
	}
	wait := routeBackoffMin << min(b.failures, 5)
	wait = min(wait, routeBackoffMax)
	b.failures++
	b.next = now.Add(wait)
	return wait
}

// ensureTalkbackRoute re-asserts the AAC-ELD bridge when go2rtc no longer lists
// it attached to the doorbell's backchannel (it dies silently if posted while
// the HomeKit session is still starting, and is left behind feeding nobody when
// that session reconnects; see routeActive). A route posted less than
// routeSettleGrace ago is not checked: go2rtc is still bringing it up.
// It returns an error only when a re-assert was attempted and failed.
func (c *Client) ensureTalkbackRoute(lifetime context.Context) error {
	c.tbMu.Lock()
	tb := c.tb
	c.tbMu.Unlock()
	if tb == nil || tb.routeSettling() {
		return nil
	}
	ctx, cancel := context.WithTimeout(lifetime, 5*time.Second)
	defer cancel()
	active, err := tb.routeActive(ctx)
	if err != nil || active {
		return nil
	}
	if err := tb.assertRoute(ctx); err != nil {
		log.Printf("[Talkback] AAC-ELD route missing; re-assert failed: %v", err)
		return err
	}
	log.Printf("[Talkback] AAC-ELD route was missing; re-asserted")
	return nil
}

// talkbackHealthy reports whether a cached talkback sender exists and is usable.
func (c *Client) talkbackHealthy() bool {
	c.tbMu.Lock()
	defer c.tbMu.Unlock()
	if c.tb == nil {
		return false
	}
	c.tb.mu.Lock()
	closed := c.tb.closed
	c.tb.mu.Unlock()
	switch c.tb.pc.ConnectionState() {
	case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateDisconnected, webrtc.PeerConnectionStateClosed:
		return false
	}
	return !closed
}

// talkbackEnabled reports whether outbound TTS should use the go2rtc AAC-ELD
// backchannel instead of the receive PeerConnection track.
func (c *Client) talkbackEnabled() bool {
	return c.apiBaseURL != "" && c.talkbackStream != ""
}

// ensureTalkback lazily establishes (and caches) the talkback sender. It retries
// on each call until the WHIP producer + AAC-ELD route are up, so a transient
// go2rtc hiccup at startup does not permanently disable the backchannel.
func (c *Client) ensureTalkback(parent context.Context) (*talkbackSender, error) {
	c.tbMu.Lock()
	defer c.tbMu.Unlock()
	if c.tb != nil {
		state := c.tb.pc.ConnectionState()
		c.tb.mu.Lock()
		if c.tb.closed {
			state = webrtc.PeerConnectionStateClosed
		}
		c.tb.mu.Unlock()
		switch state {
		case webrtc.PeerConnectionStateFailed,
			webrtc.PeerConnectionStateDisconnected,
			webrtc.PeerConnectionStateClosed:
			log.Printf("[Talkback] cached sender is %s; recreating", state)
			if c.tbCancel != nil {
				c.tbCancel()
				c.tbCancel = nil
			}
			c.tb.close()
			c.tb = nil
		default:
			return c.tb, nil
		}
	}

	in := c.talkbackIn
	if in == "" {
		in = "talkback_in"
	}

	ctx, cancel := context.WithCancel(c.ctx)
	setupCtx, cancelSetup := context.WithTimeout(parent, 20*time.Second)
	stop := context.AfterFunc(ctx, cancelSetup)
	defer stop()
	tb, err := newTalkbackSender(setupCtx, c.apiBaseURL, in, c.talkbackStream, c.iceServers, c.routeGrace)
	cancelSetup()
	if err != nil {
		cancel()
		return nil, err
	}
	go tb.run(ctx)
	c.tb = tb
	c.tbCancel = cancel
	return tb, nil
}

// readRemoteTrack reads incoming RTP packets, decodes them to float32 mono at the
// model rate (16000Hz), and publishes them. It adapts to whichever codec go2rtc
// negotiated on the return path (Opus wideband or legacy PCMU).
func (c *Client) readRemoteTrack(track *webrtc.TrackRemote, gen uint64) {
	mime := track.Codec().MimeType
	log.Printf("[WebRTC] readRemoteTrack started for track ID: %s, Mime: %s\n", track.ID(), mime)

	isOpus := strings.EqualFold(mime, webrtc.MimeTypeOpus)
	var dec *opus.Decoder
	if isOpus {
		var err error
		// Decode straight to mono 16kHz: libopus downmixes/resamples internally,
		// so downstream models get exactly what they want with no extra resample.
		dec, err = opus.NewDecoder(recvModelRate, 1)
		if err != nil {
			log.Printf("[WebRTC] failed to create opus decoder: %v\n", err)
			return
		}
	}
	// Max Opus frame is 120ms; at 16kHz mono that is 1920 samples. Pad for safety.
	pcmBuf := make([]int16, recvModelRate/1000*120)

	// Packet ingestion never waits on model inference. Overflow drops the oldest
	// queued packet, bounding latency rather than accumulating stale microphone PCM.
	type receivedPacket struct {
		packet *rtp.Packet
		epoch  uint64
	}
	packets := make(chan receivedPacket, 32)
	done := make(chan struct{})
	defer close(done)
	if err := c.tasks.Go(func(ctx context.Context) {
		var window packetWindow
		epoch := c.captureEpoch.Load()
		var timestamp uint32
		previousSamples := 0
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		process := func(batch []*rtp.Packet) {
			for _, p := range batch {
				started := time.Now()
				if previousSamples > 0 {
					clockRate := uint32(track.Codec().ClockRate)
					expected := timestamp + uint32(previousSamples)*clockRate/recvModelRate
					gap := int32(p.Timestamp - expected)
					// Conceal at most 120ms per gap. Large discontinuities recover at the
					// current packet rather than synthesizing minutes of stale audio.
					missing := int64(gap) * recvModelRate / int64(clockRate)
					if missing > 0 && missing <= recvModelRate*120/1000 {
						if isOpus {
							// PLC requires multiples of 2.5ms. Never claim FEC without source data.
							n := int(missing) / 40 * 40
							if n > 0 && dec.DecodePLC(pcmBuf[:n]) == nil {
								c.deliverEpoch(audio.PCM16ToFloat(pcmBuf[:n]), epoch)
								c.stats.concealed.Add(uint64(n))
							}
						} else {
							c.deliverEpoch(make([]float32, int(missing)), epoch)
							c.stats.concealed.Add(uint64(missing))
						}
					}
				}
				if isOpus {
					n, err := dec.Decode(p.Payload, pcmBuf)
					if err != nil {
						c.stats.decodeErrors.Add(1)
						continue
					}
					c.deliverEpoch(audio.PCM16ToFloat(pcmBuf[:n]), epoch)
					previousSamples = n
				} else {
					samples := audio.ResampleFloat32(audio.DecodeMuLawToFloat(p.Payload), 8000, recvModelRate)
					c.deliverEpoch(samples, epoch)
					previousSamples = len(samples)
				}
				timestamp = p.Timestamp
				maxCounter(&c.stats.maxProcessing, time.Since(started).Nanoseconds())
			}
		}
		update := func() {
			c.stats.lost.Add(window.lost)
			window.lost = 0
			c.stats.reordered.Add(window.reordered)
			window.reordered = 0
			c.stats.rejected.Add(window.rejected)
			window.rejected = 0
		}
		for {
			if current := c.captureEpoch.Load(); current != epoch {
				epoch = current
				window = packetWindow{}
				previousSamples = 0
			}
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case received := <-packets:
				if received.epoch != c.captureEpoch.Load() {
					window = packetWindow{}
					previousSamples = 0
					continue
				}
				if epoch != received.epoch {
					epoch = received.epoch
					window = packetWindow{}
					previousSamples = 0
				}
				process(window.push(received.packet, time.Now()))
				update()
			case now := <-ticker.C:
				if current := c.captureEpoch.Load(); current != epoch {
					epoch = current
					window = packetWindow{}
					previousSamples = 0
				}
				process(window.drain(now, false))
				update()
			}
		}
	}); err != nil {
		return
	}
	var lastArrival time.Time
	for {
		packet, _, err := track.ReadRTP()
		if err != nil {
			if c.isCurrent(gen) {
				log.Printf("[WebRTC] readRemoteTrack error reading RTP: %v\n", err)
				c.scheduleReconnect(gen, "remote RTP read failed")
			}
			return
		}
		if !c.isCurrent(gen) {
			return // replaced connection; the new one has its own reader
		}
		now := time.Now()
		c.lastRTP.Store(now.UnixNano())
		c.rtpGen.Store(gen)
		if !lastArrival.IsZero() {
			maxCounter(&c.stats.maxArrivalGap, now.Sub(lastArrival).Nanoseconds())
		}
		lastArrival = now
		c.stats.packets.Add(1)
		select {
		case packets <- receivedPacket{packet, c.captureEpoch.Load()}:
		default:
			select {
			case <-packets:
				c.stats.overflow.Add(1)
			default:
			}
			select {
			case packets <- receivedPacket{packet, c.captureEpoch.Load()}:
			case <-c.ctx.Done():
				return
			}
		}
	}

}

func (c *Client) deliver(samples []float32) { c.deliverEpoch(samples, c.captureEpoch.Load()) }

func (c *Client) deliverEpoch(samples []float32, epoch uint64) {
	c.callbackMu.Lock()
	defer c.callbackMu.Unlock()
	c.audioRxMutex.RLock()
	defer c.audioRxMutex.RUnlock()
	if c.onAudioRx != nil && c.ctx.Err() == nil && epoch == c.captureEpoch.Load() {
		c.onAudioRx(samples)
	}
}

func iceServers(servers []config.ICEServer) []webrtc.ICEServer {
	if servers == nil {
		return []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}}}
	}
	result := make([]webrtc.ICEServer, len(servers))
	for i, server := range servers {
		result[i] = webrtc.ICEServer{URLs: server.URLs, Username: server.Username, Credential: server.Credential}
	}
	return result
}

// ResetCapture discards queued pre-turn PCM while joining any active callback.
func (c *Client) ResetCapture() {
	c.callbackMu.Lock()
	c.captureEpoch.Add(1)
	c.callbackMu.Unlock()
}

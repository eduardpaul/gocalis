package ai

import (
	"errors"
	"log"
	"sync"
	"time"

	"gocalis/internal/config"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

// WakeDetector defines the interface for Wake Word / Keyword Spotting (KWS).
type WakeDetector interface {
	// DetectInFile checks if the wake word is present in a WAV file.
	DetectInFile(filePath string) (bool, string, error)

	// CreateStream initializes a live, chunk-based wake word detection stream.
	CreateStream(onDetected func(keyword string)) (WakeStream, error)

	// Close releases resources associated with the WakeDetector.
	Close()
}

// WakeStream defines the interface for streaming wake word detection.
type WakeStream interface {
	// AcceptAudio accepts raw float32 audio samples.
	AcceptAudio(samples []float32)

	// Reset clears the accumulated audio buffer.
	Reset()

	// Close releases resources associated with the stream.
	Close()
}

// NewWakeDetector loads the wake word detector cfg asks for (kws.engine), or
// one that never fires when the wake word is not enabled. numThreads is for
// sherpa's spotter; LiveKit's network runs on one unless kws.num_threads is set.
func NewWakeDetector(cfg config.KWSConfig, numThreads int) (WakeDetector, error) {
	switch {
	case !cfg.Enabled:
		return &noopWakeDetector{}, nil
	case cfg.Engine == config.WakeEngineLivekit:
		return newLivekitWakeDetector(cfg)
	default:
		return newSherpaONNXWakeDetector(cfg, numThreads)
	}
}

// --- No-op Wake Word Detector (used when KWS is disabled) ---

type noopWakeDetector struct{}

func (n *noopWakeDetector) DetectInFile(filePath string) (bool, string, error) {
	return false, "", nil
}

func (n *noopWakeDetector) CreateStream(onDetected func(keyword string)) (WakeStream, error) {
	return &noopWakeStream{}, nil
}

func (n *noopWakeDetector) Close() {}

type noopWakeStream struct{}

func (n *noopWakeStream) AcceptAudio(samples []float32) {}
func (n *noopWakeStream) Reset()                        {}
func (n *noopWakeStream) Close()                        {}

// --- Sherpa-ONNX Keyword Spotter Wake Word Detector ---

type sherpaONNXWakeDetector struct {
	spotter *sherpa.KeywordSpotter
	config  config.KWSConfig
}

func newSherpaONNXWakeDetector(cfg config.KWSConfig, numThreads int) (WakeDetector, error) {
	spotterConfig := sherpa.KeywordSpotterConfig{
		FeatConfig: sherpa.FeatureConfig{
			SampleRate: 16000,
			FeatureDim: 80,
		},
		ModelConfig: sherpa.OnlineModelConfig{
			Transducer: sherpa.OnlineTransducerModelConfig{
				Encoder: cfg.Encoder,
				Decoder: cfg.Decoder,
				Joiner:  cfg.Joiner,
			},
			Tokens:     cfg.Tokens,
			NumThreads: numThreads,
			Provider:   "cpu",
			Debug:      0,
		},
		KeywordsFile:      cfg.KeywordsFile,
		KeywordsThreshold: cfg.Threshold,
	}

	spotter := sherpa.NewKeywordSpotter(&spotterConfig)
	if spotter == nil {
		return nil, errors.New("failed to initialize Sherpa-ONNX keyword spotter")
	}

	return &sherpaONNXWakeDetector{
		spotter: spotter,
		config:  cfg,
	}, nil
}

func (w *sherpaONNXWakeDetector) DetectInFile(filePath string) (bool, string, error) {
	wave := sherpa.ReadWave(filePath)
	if wave == nil {
		return false, "", errors.New("failed to read WAV file")
	}

	stream := sherpa.NewKeywordStream(w.spotter)
	defer sherpa.DeleteOnlineStream(stream)

	stream.AcceptWaveform(wave.SampleRate, wave.Samples)
	stream.InputFinished()

	// Check the result after EACH decode step, mirroring the live streaming path
	// (AcceptAudio). A single GetResult after the full decode loop only sees the
	// keyword still "active" at the very end of the stream, so a keyword spotted
	// mid-file (followed by more audio/silence) is missed — a false negative on
	// long recordings. Return as soon as any keyword is spotted.
	for w.spotter.IsReady(stream) {
		w.spotter.Decode(stream)
		if result := w.spotter.GetResult(stream); result != nil && result.Keyword != "" {
			return true, result.Keyword, nil
		}
	}

	return false, "", nil
}

func (w *sherpaONNXWakeDetector) CreateStream(onDetected func(keyword string)) (WakeStream, error) {
	stream := sherpa.NewKeywordStream(w.spotter)
	if stream == nil {
		return nil, errors.New("failed to create Sherpa-ONNX keyword stream")
	}

	return &sherpaONNXWakeStream{
		spotter:    w.spotter,
		stream:     stream,
		onDetected: onDetected,
		lastReset:  time.Now(),
	}, nil
}

func (w *sherpaONNXWakeDetector) Close() {
	if w.spotter != nil {
		sherpa.DeleteKeywordSpotter(w.spotter)
		w.spotter = nil
	}
}

// --- Sherpa-ONNX KWS Wake Stream ---

type sherpaONNXWakeStream struct {
	spotter    *sherpa.KeywordSpotter
	stream     *sherpa.OnlineStream
	onDetected func(keyword string)
	mutex      sync.Mutex
	lastReset  time.Time
}

func (ws *sherpaONNXWakeStream) AcceptAudio(samples []float32) {
	ws.mutex.Lock()
	keyword := ""
	defer func() {
		ws.mutex.Unlock()
		if keyword != "" {
			ws.onDetected(keyword)
		}
	}()

	if ws.stream == nil || ws.spotter == nil {
		return
	}

	// Periodically recreate the stream to prevent memory fragmentation or slow heap leaks
	// inside the underlying C++ sherpa-onnx / ONNX Runtime libraries when running
	// continuously for long periods (e.g., overnight). Recreating the stream context
	// is lightweight (it does not reload the model weights) and ensures any accumulated
	// C++ buffers are cleanly released back to the OS.
	if time.Since(ws.lastReset) > 1*time.Hour {
		sherpa.DeleteOnlineStream(ws.stream)
		ws.stream = sherpa.NewKeywordStream(ws.spotter)
		ws.lastReset = time.Now()
		if ws.stream == nil {
			log.Println("[KWS] Warning: failed to recreate keyword stream during periodic reset")
			return
		}
	}

	ws.stream.AcceptWaveform(16000, samples)

	for ws.spotter.IsReady(ws.stream) {
		ws.spotter.Decode(ws.stream)
	}

	result := ws.spotter.GetResult(ws.stream)
	if result != nil && result.Keyword != "" {
		keyword = result.Keyword
		ws.spotter.Reset(ws.stream)
	}
}

func (ws *sherpaONNXWakeStream) Reset() {
	ws.mutex.Lock()
	defer ws.mutex.Unlock()

	if ws.stream != nil && ws.spotter != nil {
		// Fully delete and recreate the stream context instead of just resetting it.
		// This guarantees that any internally accumulated C++ memory or buffers are
		// released, preventing memory leak / fragmentation buildup over time.
		sherpa.DeleteOnlineStream(ws.stream)
		ws.stream = sherpa.NewKeywordStream(ws.spotter)
		ws.lastReset = time.Now()
		if ws.stream == nil {
			log.Println("[KWS] Warning: failed to recreate keyword stream in Reset")
		}
	}
}

func (ws *sherpaONNXWakeStream) Close() {
	ws.mutex.Lock()
	defer ws.mutex.Unlock()

	if ws.stream != nil {
		sherpa.DeleteOnlineStream(ws.stream)
		ws.stream = nil
	}
}

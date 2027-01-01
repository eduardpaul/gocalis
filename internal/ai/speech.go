package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"

	"gocalis/internal/audio"
	"gocalis/internal/audionode"
	"gocalis/internal/config"
	"gocalis/internal/workqueue"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

// Transcriber defines the interface for Automatic Speech Recognition (ASR).
type Transcriber interface {
	// TranscribeSamples transcribes mono float32 samples (range [-1,1]). Samples
	// not already at 16000Hz are resampled. This is the primary, in-memory path.
	TranscribeSamples(ctx context.Context, samples []float32, sampleRate int, opts JobOptions) (string, error)

	// TranscribeFile transcribes an audio file on disk (must be WAV/PCM). It is a
	// thin convenience wrapper over TranscribeSamples.
	TranscribeFile(ctx context.Context, filePath string, opts JobOptions) (string, error)

	// CreateStream initializes a live, chunk-based audio transcription stream.
	CreateStream() (TranscriptionStream, error)

	// Close releases resources associated with the Transcriber.
	Close()
}

// TranscriptionStream defines the interface for live, chunk-based audio transcription.
type TranscriptionStream interface {
	// AcceptAudio accepts raw float32 audio samples (16000Hz, single-channel).
	AcceptAudio(samples []float32)

	// Result returns the current transcribed text from the accumulated audio.
	Result(ctx context.Context, opts JobOptions) (string, error)

	// Reset clears the accumulated audio buffer.
	Reset()

	// Close releases resources associated with the stream.
	Close()
}

// Synthesizer defines the interface for Text-to-Speech (TTS).
type Synthesizer interface {
	// SynthesizeToFile converts text to speech and saves it as a WAV file on disk.
	SynthesizeToFile(ctx context.Context, text string, outputPath string, opts JobOptions) error

	// SynthesizeToStream converts text to speech and returns a stream reader.
	SynthesizeToStream(ctx context.Context, text string, opts JobOptions) (AudioStream, error)

	// Close releases resources associated with the Synthesizer.
	Close()
}

// AudioStream is the shared cancellation-aware PCM source used by audio nodes.
type AudioStream = audionode.PCM16Source

const maxQueuedJobs = 32
const MaxTextBytes = 4000
const MaxAudioSeconds = 120

// --- Whisper/Moonshine/NeMo transducer ASR Implementation with Priority Queue ---

type asrJob struct {
	queued     time.Time
	timing     func(time.Duration, time.Duration)
	ctx        context.Context
	samples    []float32
	resultChan chan asrResult
}

type asrResult struct {
	text string
	err  error
}

type whisperTranscriber struct {
	recognizer *sherpa.OfflineRecognizer
	pq         *workqueue.Queue[*asrJob]
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	closeOnce  sync.Once
}

// NewTranscriber initializes a new Transcriber using configuration.
func NewTranscriber(cfg config.ASRConfig, numThreads int) (Transcriber, error) {
	switch cfg.Engine {
	case "whisper", "moonshine", "nemo_transducer":
	default:
		return nil, fmt.Errorf("unsupported ASR engine %q", cfg.Engine)
	}
	config := sherpa.OfflineRecognizerConfig{}
	config.FeatConfig.SampleRate = 16000
	config.FeatConfig.FeatureDim = 80
	config.ModelConfig.Tokens = cfg.Tokens

	config.ModelConfig.NumThreads = numThreads
	config.ModelConfig.Debug = 0
	config.ModelConfig.Provider = "cpu"
	config.DecodingMethod = "greedy_search"

	switch cfg.Engine {
	case "moonshine":
		config.ModelConfig.Moonshine.Encoder = cfg.Encoder
		config.ModelConfig.Moonshine.MergedDecoder = cfg.Decoder
	case "nemo_transducer":
		// NeMo FastConformer transducer (e.g. the Spanish
		// sherpa-onnx-nemo-fast-conformer-transducer-es-1424-int8): one
		// language per model, so no language setting; it writes punctuation
		// and capitals, which wakematch ignores.
		config.ModelConfig.Transducer.Encoder = cfg.Encoder
		config.ModelConfig.Transducer.Decoder = cfg.Decoder
		config.ModelConfig.Transducer.Joiner = cfg.Joiner
		config.ModelConfig.ModelType = "nemo_transducer"
	default:
		config.ModelConfig.Whisper.Encoder = cfg.Encoder
		config.ModelConfig.Whisper.Decoder = cfg.Decoder
		config.ModelConfig.Whisper.Language = cfg.Language
		config.ModelConfig.Whisper.Task = "transcribe"
	}

	recognizer := sherpa.NewOfflineRecognizer(&config)
	if recognizer == nil {
		return nil, errors.New("failed to initialize offline recognizer")
	}

	ctx, cancel := context.WithCancel(context.Background())
	syn := &whisperTranscriber{
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
		recognizer: recognizer,
		pq:         workqueue.New[*asrJob](maxQueuedJobs),
	}

	// Start background worker loop to serialize CPU-heavy ASR operations
	go syn.workerLoop()

	return syn, nil
}

func (t *whisperTranscriber) workerLoop() {
	defer close(t.done)
	for {
		job, ok := t.pq.Pop()
		if !ok {
			return
		}
		if err := job.ctx.Err(); err != nil {
			job.resultChan <- asrResult{err: err}
			continue
		}
		if t.ctx.Err() != nil {
			return
		}
		started := time.Now()
		text, err := t.decodeSync(job.samples)
		if job.timing != nil {
			job.timing(started.Sub(job.queued), time.Since(started))
		}
		job.resultChan <- asrResult{text: text, err: err}
	}
}

func (t *whisperTranscriber) decodeSync(samples []float32) (string, error) {
	recognizer := t.recognizer

	if recognizer == nil {
		return "", errors.New("ASR recognizer unavailable")
	}

	stream := sherpa.NewOfflineStream(recognizer)
	if stream == nil {
		return "", errors.New("failed to create ASR stream")
	}
	defer sherpa.DeleteOfflineStream(stream)

	// Whisper expects 16000Hz.
	stream.AcceptWaveform(16000, samples)
	recognizer.Decode(stream)
	// sherpa returns a nil result when the recognizer emitted no tokens (the
	// clip held no intelligible speech). That is an empty transcription, not an
	// engine failure: report "" so callers treat it as "heard nothing".
	res := stream.GetResult()
	if res == nil {
		return "", nil
	}
	return res.Text, nil
}

func (t *whisperTranscriber) TranscribeSamples(ctx context.Context, samples []float32, sampleRate int, opts JobOptions) (string, error) {
	if sampleRate <= 0 || sampleRate > 192000 {
		return "", errors.New("invalid sample rate")
	}
	if len(samples) > sampleRate*MaxAudioSeconds {
		return "", errors.New("audio exceeds maximum duration")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if sampleRate != 16000 {
		samples = audio.ResampleFloat32(samples, sampleRate, 16000)
	}
	result := make(chan asrResult, 1)
	if err := t.pq.Push(ctx, &asrJob{queued: time.Now(), timing: opts.OnTiming, ctx: ctx, samples: append([]float32(nil), samples...), resultChan: result}, opts.Priority); err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-t.ctx.Done():
		return "", workqueue.ErrClosed
	case res := <-result:
		return res.text, res.err
	}
}

func (t *whisperTranscriber) TranscribeFile(ctx context.Context, filePath string, opts JobOptions) (string, error) {
	if err := validateAudioFile(ctx, filePath); err != nil {
		return "", err
	}
	wave := sherpa.ReadWave(filePath)
	if wave == nil {
		return "", errors.New("failed to read WAV file")
	}
	return t.TranscribeSamples(ctx, wave.Samples, wave.SampleRate, opts)
}

func (t *whisperTranscriber) CreateStream() (TranscriptionStream, error) {
	return &whisperStream{
		transcriber: t,
		samples:     make([]float32, 0, 16000*10), // preallocate 10s of audio
	}, nil
}

func (t *whisperTranscriber) Close() {
	t.closeOnce.Do(func() {
		t.cancel()
		t.pq.Close()
		<-t.done
		if t.recognizer != nil {
			sherpa.DeleteOfflineRecognizer(t.recognizer)
		}
		t.recognizer = nil
	})
}

// --- Live Transcription Stream Implementation ---

type whisperStream struct {
	transcriber *whisperTranscriber
	samples     []float32
	mutex       sync.Mutex
}

func (s *whisperStream) AcceptAudio(samples []float32) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	remaining := 16000*MaxAudioSeconds - len(s.samples)
	if len(samples) > remaining {
		samples = samples[:remaining]
	}
	s.samples = append(s.samples, samples...)
}

func (s *whisperStream) Result(ctx context.Context, opts JobOptions) (string, error) {
	s.mutex.Lock()
	if len(s.samples) == 0 {
		s.mutex.Unlock()
		return "", nil
	}
	// Copy samples buffer to avoid modification during queued execution
	samplesCopy := make([]float32, len(s.samples))
	copy(samplesCopy, s.samples)
	s.mutex.Unlock()

	return s.transcriber.TranscribeSamples(ctx, samplesCopy, 16000, opts)
}

func (s *whisperStream) Reset() {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.samples = s.samples[:0]
}

func (s *whisperStream) Close() {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.samples = nil
}

// --- VITS/Supertonic TTS Implementation with Priority Queue ---

// voice is a loaded TTS model. Only the worker generates with it, one text at a
// time; tests put a stand-in in its place.
type voice interface {
	SampleRate() int
	// Generate turns text into samples and returns all of them, nil when it
	// fails. It also hands them to emit as they are ready. When emit returns
	// false they are not wanted any more; VITS stops there, Supertonic only at
	// the end of text.
	Generate(text string, emit func(samples []float32) bool) []float32
	Close()
}

// ttsJob is one turn of the worker: a whole text to a file (outputPath), or
// one sentence of a stream.
type ttsJob struct {
	ctx        context.Context
	text       string
	outputPath string
	stream     *streamingAudioStream
	resultChan chan ttsResult // not for the sentences after a stream's first
}

type ttsResult struct {
	audioStream AudioStream
	err         error
}

type vitsSynthesizer struct {
	voice      voice
	configCopy config.TTSConfig
	pq         *workqueue.Queue[*ttsJob]
	pace       pace
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	closeOnce  sync.Once
}

func (s *vitsSynthesizer) cacheFilename(text string) string {
	voiceConfig := s.configCopy
	voiceConfig.CacheConfig = config.CacheConfig{}
	voice, _ := json.Marshal(voiceConfig)
	hash := sha256.Sum256(append(voice, []byte(text)...))
	return hex.EncodeToString(hash[:]) + ".wav"
}

// NewSynthesizer initializes a new Synthesizer using configuration.
func NewSynthesizer(cfg config.TTSConfig, numThreads int) (Synthesizer, error) {
	if cfg.Engine != "vits" && cfg.Engine != "supertonic" {
		return nil, fmt.Errorf("unsupported TTS engine %q", cfg.Engine)
	}
	config := sherpa.OfflineTtsConfig{}

	// Raspberry Pi 5 optimization settings:
	config.Model.NumThreads = numThreads
	config.Model.Debug = 0
	config.Model.Provider = "cpu"
	config.MaxNumSentences = 1

	if cfg.Engine == "supertonic" {
		config.Model.Supertonic.DurationPredictor = cfg.ModelDir + "/duration_predictor.int8.onnx"
		config.Model.Supertonic.TextEncoder = cfg.ModelDir + "/text_encoder.int8.onnx"
		config.Model.Supertonic.VectorEstimator = cfg.ModelDir + "/vector_estimator.int8.onnx"
		config.Model.Supertonic.Vocoder = cfg.ModelDir + "/vocoder.int8.onnx"
		config.Model.Supertonic.TtsJson = cfg.ModelDir + "/tts.json"
		config.Model.Supertonic.UnicodeIndexer = cfg.ModelDir + "/unicode_indexer.bin"
		config.Model.Supertonic.VoiceStyle = cfg.ModelDir + "/voice.bin"
	} else {
		// Default VITS/Piper configuration
		config.Model.Vits.Model = cfg.Model
		config.Model.Vits.Tokens = cfg.Tokens
		config.Model.Vits.DataDir = cfg.DataDir
		config.Model.Vits.NoiseScale = 0.667
		config.Model.Vits.NoiseScaleW = 0.8
		config.Model.Vits.LengthScale = 1.0
	}

	tts := sherpa.NewOfflineTts(&config)
	if tts == nil {
		return nil, errors.New("failed to initialize offline TTS engine")
	}

	return newSynthesizer(cfg, &sherpaVoice{tts: tts, rate: tts.SampleRate(), config: genConfig(cfg)}), nil
}

// newSynthesizer starts the worker that speaks with v.
func newSynthesizer(cfg config.TTSConfig, v voice) *vitsSynthesizer {
	ctx, cancel := context.WithCancel(context.Background())
	syn := &vitsSynthesizer{
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
		voice:      v,
		configCopy: cfg,
		pq:         workqueue.New[*ttsJob](maxQueuedJobs),
	}

	// Pre-generate cached phrases if cache is enabled
	if cfg.CacheConfig.Enabled {
		if err := os.MkdirAll(cfg.CacheConfig.Dir, 0755); err != nil {
			log.Printf("[TTS Cache] Warning: failed to create cache directory: %v\n", err)
		} else {
			log.Printf("[TTS Cache] Pre-generating %d cached phrases...\n", len(cfg.CacheConfig.PreGenerate))
			for _, phrase := range cfg.CacheConfig.PreGenerate {
				cacheFile := filepath.Join(cfg.CacheConfig.Dir, syn.cacheFilename(phrase))
				if _, err := os.Stat(cacheFile); os.IsNotExist(err) {
					log.Printf("[TTS Cache] Pre-synthesizing: \"%s\" -> %s\n", phrase, cacheFile)
					err := syn.synthesizeToFileSync(ctx, phrase, cacheFile)
					if err != nil {
						log.Printf("[TTS Cache] Warning: failed to pre-synthesize phrase \"%s\": %v\n", phrase, err)
					}
				}
			}
			log.Println("[TTS Cache] Pre-generation completed successfully!")
		}
	}

	// Start background worker loop to serialize CPU-heavy TTS operations
	go syn.workerLoop()

	return syn
}

func (s *vitsSynthesizer) workerLoop() {
	defer close(s.done)
	for {
		job, ok := s.pq.Pop()
		if !ok {
			return
		}
		if err := job.ctx.Err(); err != nil {
			if job.resultChan != nil {
				job.resultChan <- ttsResult{err: err}
			}
			continue
		}
		if s.ctx.Err() != nil {
			return
		}
		if job.stream != nil {
			if job.resultChan != nil {
				job.resultChan <- ttsResult{audioStream: job.stream}
			}
			s.speak(job.stream, job.text)
			continue
		}
		ctx, cancel := context.WithCancel(job.ctx)
		stop := context.AfterFunc(s.ctx, cancel)
		err := ctx.Err()
		if err == nil {
			err = s.synthesizeToFileSync(ctx, job.text, job.outputPath)
		}
		job.resultChan <- ttsResult{err: err}
		stop()
		cancel()
	}
}

var errNoSpeech = errors.New("failed to generate speech audio")

// speak synthesizes one sentence of a stream, on the worker, and has the next
// one queued. It never waits for the stream's reader.
func (s *vitsSynthesizer) speak(stream *streamingAudioStream, text string) {
	pause := s.pauseSamples()
	stream.begin()
	began := time.Now()
	samples := s.voice.Generate(text, stream.push)
	if len(samples) > 0 {
		s.pace.add(text, time.Since(began), float64(len(samples))/float64(s.voice.SampleRate()))
	} else {
		if pronounceable([]rune(text)) {
			stream.finish(errNoSpeech)
			return
		}
		// Nothing to say in this piece: the rest of the text still is.
		pause = 0
	}
	stream.spoken(pause)
	stream.more()
}

// pauseSamples is the silence between two sentences: for Supertonic the 0.3 s
// sherpa puts between its own blocks, in the whole audio but not in what it
// emits. None is added for VITS.
func (s *vitsSynthesizer) pauseSamples() int {
	if s.configCopy.Engine != "supertonic" {
		return 0
	}
	return s.voice.SampleRate() * 3 / 10
}

// sentenceLimit is the longest piece of text one job speaks: one of
// Supertonic's blocks, which are shorter in Korean and Japanese.
func (s *vitsSynthesizer) sentenceLimit() int {
	if s.configCopy.Engine == "supertonic" && (s.configCopy.Lang == "ko" || s.configCopy.Lang == "ja") {
		return 120
	}
	return maxSentence
}

// sherpaVoice is a sherpa-onnx TTS model as a voice.
type sherpaVoice struct {
	tts    *sherpa.OfflineTts
	rate   int
	config sherpa.GenerationConfig
}

func (v *sherpaVoice) SampleRate() int { return v.rate }

func (v *sherpaVoice) Generate(text string, emit func(samples []float32) bool) []float32 {
	result := v.tts.GenerateWithConfig(text, &v.config, func(samples []float32, _ float32) bool { return emit(samples) })
	if result == nil {
		return nil
	}
	return result.Samples
}

func (v *sherpaVoice) Close() { sherpa.DeleteOfflineTts(v.tts) }

// genConfig builds the sherpa generation config from the TTS configuration so
// the same voice/speed/steps/language settings apply to every synthesized
// utterance (both the file/cache path and the streaming path).
func genConfig(cfg config.TTSConfig) sherpa.GenerationConfig {
	speed := cfg.Speed
	if speed <= 0 {
		speed = 1.0
	}
	gc := sherpa.GenerationConfig{
		SilenceScale: 0.2,
		Speed:        speed,
		Sid:          cfg.Sid,
		NumSteps:     cfg.NumSteps,
	}
	if cfg.Lang != "" {
		if extra, err := json.Marshal(map[string]string{"lang": cfg.Lang}); err == nil {
			gc.Extra = extra
		}
	}
	return gc
}

func (s *vitsSynthesizer) synthesizeToFileSync(ctx context.Context, text string, outputPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	total := 0
	rate := s.voice.SampleRate()
	limit := rate * MaxAudioSeconds
	samples := s.voice.Generate(text, func(samples []float32) bool {
		total += len(samples)
		return ctx.Err() == nil && total <= limit
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	if total > limit || len(samples) > limit {
		return errors.New("generated audio exceeds maximum duration")
	}
	if samples == nil {
		return errNoSpeech
	}
	audio := sherpa.GeneratedAudio{Samples: samples, SampleRate: rate}
	if ok := audio.Save(outputPath); !ok {
		return errors.New("failed to save WAV file")
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, in)
	return err
}

func readWavToStream(ctx context.Context, filePath string) (AudioStream, error) {
	if err := validateAudioFile(ctx, filePath); err != nil {
		return nil, err
	}
	wave := sherpa.ReadWave(filePath)
	if wave == nil {
		return nil, fmt.Errorf("failed to read cached WAV file: %s", filePath)
	}
	return &vitsAudioStream{
		sampleRate: wave.SampleRate,
		samples:    wave.Samples,
		offset:     0,
	}, nil
}

func (s *vitsSynthesizer) SynthesizeToFile(ctx context.Context, text string, outputPath string, opts JobOptions) error {
	if err := validateText(ctx, text); err != nil {
		return err
	}
	if s.ctx.Err() != nil {
		return workqueue.ErrClosed
	}
	enabled := s.configCopy.CacheConfig.Enabled
	cacheDir := s.configCopy.CacheConfig.Dir
	queue := s.pq

	if enabled && cacheDir != "" {
		cacheFile := filepath.Join(cacheDir, s.cacheFilename(text))
		if _, err := os.Stat(cacheFile); err == nil {
			log.Printf("[TTS Cache] Hit! Copying pre-generated file for text: \"%s\"\n", text)
			return copyFile(cacheFile, outputPath)
		}
	}

	resultChan := make(chan ttsResult, 1)
	if err := queue.Push(ctx, &ttsJob{
		ctx:        ctx,
		text:       text,
		outputPath: outputPath,
		resultChan: resultChan,
	}, opts.Priority); err != nil {
		return err
	}
	var res ttsResult
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return workqueue.ErrClosed
	case res = <-resultChan:
	}
	return res.err
}

func (s *vitsSynthesizer) SynthesizeToStream(ctx context.Context, text string, opts JobOptions) (AudioStream, error) {
	if err := validateText(ctx, text); err != nil {
		return nil, err
	}
	if s.ctx.Err() != nil {
		return nil, workqueue.ErrClosed
	}
	enabled := s.configCopy.CacheConfig.Enabled
	cacheDir := s.configCopy.CacheConfig.Dir
	queue := s.pq

	if enabled && cacheDir != "" {
		cacheFile := filepath.Join(cacheDir, s.cacheFilename(text))
		if _, err := os.Stat(cacheFile); err == nil {
			log.Printf("[TTS Cache] Hit! Streaming pre-generated file for text: \"%s\"\n", text)
			return readWavToStream(ctx, cacheFile)
		}
	}

	sentences := splitSentences(text, s.sentenceLimit())
	if len(sentences) == 0 {
		sentences = []string{text} // for the voice to refuse
	}
	stream := newStreamingAudioStream(s.voice.SampleRate())
	stream.pace = &s.pace
	stream.current, stream.pending = sentences[0], sentences[1:]
	stream.submit = func(sentence string) error {
		return queue.PushMore(ctx, &ttsJob{ctx: ctx, text: sentence, stream: stream}, opts.Priority)
	}
	stream.endWith(ctx, s.ctx)

	resultChan := make(chan ttsResult, 1)
	if err := queue.Push(ctx, &ttsJob{
		ctx:        ctx,
		text:       sentences[0],
		stream:     stream,
		resultChan: resultChan,
	}, opts.Priority); err != nil {
		stream.finish(err)
		return nil, err
	}
	var res ttsResult
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, workqueue.ErrClosed
	case res = <-resultChan:
	}
	return res.audioStream, res.err
}

func (s *vitsSynthesizer) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.pq.Close()
		<-s.done
		s.voice.Close()
	})
}

func validateAudioFile(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 24<<20 {
		return errors.New("audio file must be regular and at most 24 MiB")
	}
	return nil
}

func validateText(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(text) > MaxTextBytes {
		return errors.New("text exceeds maximum length")
	}
	return nil
}

// --- Audio Stream Reader Implementation ---

type vitsAudioStream struct {
	sampleRate int
	samples    []float32
	offset     int
}

func (as *vitsAudioStream) SampleRate() int {
	return as.sampleRate
}

func (as *vitsAudioStream) ReadPCM16(ctx context.Context, chunkSize int) ([]int16, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if chunkSize <= 0 {
		return nil, errors.New("chunk size must be positive")
	}
	if as.offset >= len(as.samples) {
		return nil, io.EOF
	}

	end := as.offset + chunkSize
	if end > len(as.samples) {
		end = len(as.samples)
	}

	chunk := as.samples[as.offset:end]
	as.offset = end

	return audio.FloatToPCM16(chunk), nil
}

// --- Streaming Audio Stream Implementation ---

// pace is how fast the voice has been lately, by the letter: what it took to
// make the audio, and how long the audio lasts.
type pace struct {
	mu                 sync.Mutex
	runes, took, lasts float64 // sums, in which older sentences count for less
}

func (p *pace) add(text string, took time.Duration, lasts float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	const keep = 0.7
	p.runes = p.runes*keep + float64(utf8.RuneCountInString(text))
	p.took = p.took*keep + took.Seconds()
	p.lasts = p.lasts*keep + lasts
}

// of is how many seconds text will take to make, with a quarter to spare, and
// how many it will last. Before the first sentence nothing is known.
func (p *pace) of(text string) (took, lasts float64, known bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runes == 0 {
		return 0, 0, false
	}
	n := float64(utf8.RuneCountInString(text))
	return 1.25 * n * p.took / p.runes, n * p.lasts / p.runes, true
}

// aheadSeconds is how much audio a stream has ready before its next sentence is
// left for later, unless the voice is so slow that it needs more (behind).
const aheadSeconds = 8

// heldTick is how often a reader that is held back looks again.
const heldTick = 100 * time.Millisecond

// streamingAudioStream is an AudioStream made one sentence at a time: the
// worker appends each as it is generated, and the reader (playback) takes the
// audio at its own pace. Neither waits for the other. A sentence is queued for
// the worker once the one before it is done and the reader has little left, so
// between two of them the worker takes whatever is more urgent, and a reply
// nobody reads costs little.
//
// Where the voice makes audio slower than it plays, the first audio is held back
// until the rest can be made while it plays: a later start, and no silence in the
// middle of the reply.
type streamingAudioStream struct {
	sampleRate int
	submit     func(sentence string) error // queues a sentence for the worker
	pace       *pace

	mu      sync.Mutex
	cond    *sync.Cond
	buf     []int16
	pending []string  // the sentences not queued yet
	working bool      // one is queued or being generated
	current string    // that one
	begun   time.Time // when the voice began with it, zero while it is queued
	heard   bool      // some of its audio is here
	playing bool      // the reader was given audio
	done    bool
	err     error
	total   int
	unhook  []func() bool // what endWith set up
}

func newStreamingAudioStream(sampleRate int) *streamingAudioStream {
	s := &streamingAudioStream{sampleRate: sampleRate, working: true, pace: &pace{}}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// endWith ends the stream, dropping what it holds, when the request's context
// or the synthesizer's does: a sentence still queued then is never generated.
func (as *streamingAudioStream) endWith(request, owner context.Context) {
	as.mu.Lock()
	defer as.mu.Unlock()
	drop := func(err error) {
		as.finish(err)
		as.mu.Lock()
		as.buf = nil
		as.mu.Unlock()
	}
	as.unhook = []func() bool{
		context.AfterFunc(request, func() { drop(request.Err()) }),
		context.AfterFunc(owner, func() { drop(workqueue.ErrClosed) }),
	}
}

// push appends generated samples, converted to PCM the stream owns. It returns
// false when they are not wanted any more: the stream was cancelled, or has
// grown longer than MaxAudioSeconds.
func (as *streamingAudioStream) push(samples []float32) bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.done {
		return false
	}
	if as.total+len(samples) > as.sampleRate*MaxAudioSeconds {
		as.finishLocked(errors.New("generated audio exceeds maximum duration"))
		return false
	}
	as.total += len(samples)
	as.heard = as.heard || len(samples) > 0
	as.buf = append(as.buf, audio.FloatToPCM16(samples)...)
	as.cond.Broadcast()
	return true
}

// begin tells that the voice begins with the sentence that was queued.
func (as *streamingAudioStream) begin() {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.begun = time.Now()
}

// behind is how many seconds of audio have to be ready now for every sentence
// still to be made to be there when the ones before it have played. It is
// infinite while the voice's pace is not known, unless no other sentence is to
// come. mu is held.
func (as *streamingAudioStream) behind() float64 {
	need, made, plays := 0.0, 0.0, 0.0
	if as.working {
		took, lasts, known := as.pace.of(as.current)
		if !known {
			if len(as.pending) == 0 {
				return 0
			}
			return math.Inf(1)
		}
		if !as.begun.IsZero() {
			// One that takes longer than thought takes a while more.
			since := time.Since(as.begun).Seconds()
			took = max(took-since, since/4)
		}
		if as.heard {
			lasts = 0 // what there is of it counts as ready
		}
		need, made, plays = took, took, lasts
	}
	for _, sentence := range as.pending {
		took, lasts, known := as.pace.of(sentence)
		if !known {
			return math.Inf(1)
		}
		made += took
		need = max(need, made-plays)
		plays += lasts
	}
	return need
}

// ready is how many seconds of audio wait to be read. mu is held.
func (as *streamingAudioStream) ready() float64 {
	return float64(len(as.buf)) / float64(as.sampleRate)
}

// spoken tells that the sentence under way is complete: pause samples of
// silence follow it, or the end of the stream when it was the last. A stream
// that ends without any audio has failed.
func (as *streamingAudioStream) spoken(pause int) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.working = false
	switch {
	case as.done:
	case len(as.pending) == 0 && as.total == 0:
		as.finishLocked(errNoSpeech)
	case len(as.pending) == 0:
		as.finishLocked(nil)
	default:
		as.total += pause
		as.buf = append(as.buf, make([]int16, pause)...)
		as.cond.Broadcast()
	}
}

// more queues the next sentence when it is its time.
func (as *streamingAudioStream) more() {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.done || as.working || len(as.pending) == 0 || as.ready() >= max(aheadSeconds, as.behind()) {
		return
	}
	sentence := as.pending[0]
	as.pending = as.pending[1:]
	as.working, as.current, as.begun, as.heard = true, sentence, time.Time{}, false
	if err := as.submit(sentence); err != nil {
		as.finishLocked(err)
	}
}

func (as *streamingAudioStream) finish(err error) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.finishLocked(err)
}

func (as *streamingAudioStream) finishLocked(err error) {
	if as.done {
		return
	}
	as.done = true
	as.err = err
	as.pending = nil
	for _, stop := range as.unhook {
		stop()
	}
	as.unhook = nil
	as.cond.Broadcast()
}

func (as *streamingAudioStream) SampleRate() int { return as.sampleRate }

func (as *streamingAudioStream) ReadPCM16(ctx context.Context, chunkSize int) ([]int16, error) {
	if chunkSize <= 0 {
		return nil, errors.New("chunk size must be positive")
	}
	defer as.more() // after mu is released
	as.mu.Lock()
	defer as.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { as.mu.Lock(); as.cond.Broadcast(); as.mu.Unlock() })
	defer stop()
	for !as.done && ctx.Err() == nil && (len(as.buf) == 0 || !as.playing && as.ready() < as.behind()) {
		// What the sentence under way still needs runs down with the time.
		tick := time.AfterFunc(heldTick, func() { as.mu.Lock(); as.cond.Broadcast(); as.mu.Unlock() })
		as.cond.Wait()
		tick.Stop()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(as.buf) == 0 {
		if as.err != nil {
			return nil, as.err
		}
		return nil, io.EOF
	}
	n := min(chunkSize, len(as.buf))
	out := append([]int16(nil), as.buf[:n]...)
	as.buf = as.buf[n:]
	as.playing = true
	as.cond.Broadcast()
	return out, nil
}

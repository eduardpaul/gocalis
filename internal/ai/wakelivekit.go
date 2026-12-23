package ai

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"

	"gocalis/internal/config"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
	ort "github.com/yalue/onnxruntime_go"
)

// LiveKit WakeWord 2 (docs/wake-word-engine.md): one network trained for one
// wake word. Every 80 ms it takes that much audio and the state it left the
// last time, and gives the chance that the wake word has just ended.
const (
	livekitStep = 1280 // samples at 16 kHz
	// livekitWarmup is the silence every stream starts from, as in training:
	// from zeros it hears the first second badly.
	livekitWarmup = 25 // steps, 2 s
	// livekitSettle is how long after the network hears the wake word it is
	// reported. The network is sure as the word ends, the spotter 0.16 s later,
	// and kws.verify and kws.one_breath count from the report: reported at once,
	// the recognizer wrote nothing for 11 of 48 wake words, and for 3 with this.
	livekitSettle = 2 // steps, 0.16 s
	// livekitTail follows a recording, for a wake word it ends with.
	livekitTail = 8000
)

// startONNX opens ONNX Runtime once in the process. By this name the loader
// gives the copy sherpa-onnx has already loaded, whose version the Go binding
// has to match: both are pinned in go.mod.
var startONNX = sync.OnceValue(func() error {
	ort.SetSharedLibraryPath("libonnxruntime.so")
	return ort.InitializeEnvironment()
})

// livekitModel is a loaded network. It holds no state, so all the nodes that
// use the same file share one.
type livekitModel struct {
	key     livekitKey
	users   int // guarded by livekitModels
	session *ort.DynamicAdvancedSession
	state   []ort.InputOutputInfo
	warm    []ort.Value // the state after livekitWarmup
}

type livekitKey struct {
	path    string
	threads int
}

var livekitModels = struct {
	sync.Mutex
	loaded map[livekitKey]*livekitModel
}{loaded: map[livekitKey]*livekitModel{}}

// acquireLivekit returns the model of path, loading it for its first user.
func acquireLivekit(path string, threads int) (*livekitModel, error) {
	livekitModels.Lock()
	defer livekitModels.Unlock()
	key := livekitKey{path, threads}
	m := livekitModels.loaded[key]
	if m == nil {
		var err error
		if m, err = loadLivekit(path, threads); err != nil {
			return nil, fmt.Errorf("wake word model %s: %w", path, err)
		}
		m.key = key
		livekitModels.loaded[key] = m
	}
	m.users++
	return m, nil
}

// release gives the model back; its last user frees it.
func (m *livekitModel) release() {
	livekitModels.Lock()
	defer livekitModels.Unlock()
	if m.users--; m.users == 0 {
		delete(livekitModels.loaded, m.key)
		m.destroy()
	}
}

func (m *livekitModel) destroy() {
	destroyAll(m.warm)
	_ = m.session.Destroy()
}

func loadLivekit(path string, threads int) (*livekitModel, error) {
	if err := startONNX(); err != nil {
		return nil, fmt.Errorf("start ONNX Runtime: %w", err)
	}
	inputs, outputs, err := ort.GetInputOutputInfo(path)
	if err != nil {
		return nil, err
	}
	// The audio and the score come first, then each state tensor, by its name
	// going in and by <name>_out coming out.
	if len(inputs) < 2 || inputs[0].Name != "chunk" || !slices.Equal(inputs[0].Dimensions, ort.NewShape(1, livekitStep)) ||
		len(outputs) != len(inputs) || outputs[0].Name != "score" {
		return nil, errors.New("not a standard LiveKit WakeWord 2 model")
	}
	in, out := []string{inputs[0].Name}, []string{outputs[0].Name}
	for i, state := range inputs[1:] {
		if outputs[i+1].Name != state.Name+"_out" {
			return nil, fmt.Errorf("state %q comes out as %q", state.Name, outputs[i+1].Name)
		}
		in, out = append(in, state.Name), append(out, outputs[i+1].Name)
	}

	options, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	defer options.Destroy()
	if err := errors.Join(
		options.SetIntraOpNumThreads(threads),
		options.SetInterOpNumThreads(1),
		// ONNX Runtime 1.27.0 gets this network wrong on arm64 with KleidiAI.
		options.AddSessionConfigEntry("mlas.disable_kleidiai", "1"),
	); err != nil {
		return nil, err
	}
	session, err := ort.NewDynamicAdvancedSession(path, in, out, options)
	if err != nil {
		return nil, err
	}
	m := &livekitModel{session: session, state: inputs[1:]}
	run, err := m.newRun()
	if err != nil {
		m.destroy()
		return nil, err
	}
	defer run.destroy()
	for range livekitWarmup {
		if _, err := run.step(); err != nil {
			m.destroy()
			return nil, err
		}
	}
	if m.warm, err = m.newState(); err == nil {
		err = copyState(m.warm, run.state)
	}
	if err != nil {
		m.destroy()
		return nil, err
	}
	return m, nil
}

func (m *livekitModel) newState() ([]ort.Value, error) {
	var state []ort.Value
	for _, info := range m.state {
		var t ort.Value
		var err error
		switch info.DataType {
		case ort.TensorElementDataTypeFloat:
			t, err = ort.NewEmptyTensor[float32](info.Dimensions)
		case ort.TensorElementDataTypeInt64:
			t, err = ort.NewEmptyTensor[int64](info.Dimensions)
		default:
			err = fmt.Errorf("state %q is of type %s", info.Name, info.DataType)
		}
		if err != nil {
			destroyAll(state)
			return nil, err
		}
		state = append(state, t)
	}
	return state, nil
}

func copyState(dst, src []ort.Value) error {
	for i := range src {
		switch s := src[i].(type) {
		case *ort.Tensor[float32]:
			copy(dst[i].(*ort.Tensor[float32]).GetData(), s.GetData())
		case *ort.Tensor[int64]:
			copy(dst[i].(*ort.Tensor[int64]).GetData(), s.GetData())
		default:
			return fmt.Errorf("state %d is a %T", i, s)
		}
	}
	return nil
}

func destroyAll(values []ort.Value) {
	for _, v := range values {
		_ = v.Destroy()
	}
}

// livekitRun is one run of the network over a stream of audio.
type livekitRun struct {
	model       *livekitModel
	chunk       *ort.Tensor[float32] // the 80 ms to hear next
	score       *ort.Tensor[float32]
	state, next []ort.Value // they change places after each step
}

func (m *livekitModel) newRun() (*livekitRun, error) {
	r := &livekitRun{model: m}
	var err error
	if r.chunk, err = ort.NewEmptyTensor[float32](ort.NewShape(1, livekitStep)); err != nil {
		return nil, err
	}
	if r.score, err = ort.NewEmptyTensor[float32](ort.NewShape(1)); err == nil {
		if r.state, err = m.newState(); err == nil {
			r.next, err = m.newState()
		}
	}
	if err != nil {
		r.destroy()
		return nil, err
	}
	return r, nil
}

// step hears r.chunk and returns the score.
func (r *livekitRun) step() (float32, error) {
	err := r.model.session.Run(append([]ort.Value{r.chunk}, r.state...), append([]ort.Value{r.score}, r.next...))
	if err != nil {
		return 0, err
	}
	r.state, r.next = r.next, r.state
	return r.score.GetData()[0], nil
}

// restart forgets everything heard, as after two seconds of silence.
func (r *livekitRun) restart() { _ = copyState(r.state, r.model.warm) }

func (r *livekitRun) destroy() {
	_ = r.chunk.Destroy()
	if r.score != nil {
		_ = r.score.Destroy()
	}
	destroyAll(r.state)
	destroyAll(r.next)
}

type livekitWakeDetector struct {
	model     *livekitModel
	keyword   string
	threshold float32
}

func newLivekitWakeDetector(cfg config.KWSConfig) (WakeDetector, error) {
	// One thread unless the node asks for more: a step is 3 ms of work, and
	// threads that wait for the next one cost more than they save.
	model, err := acquireLivekit(cfg.Model, max(cfg.NumThreads, 1))
	if err != nil {
		return nil, err
	}
	return &livekitWakeDetector{model: model, keyword: cfg.Keyword, threshold: cfg.Threshold}, nil
}

func (w *livekitWakeDetector) DetectInFile(filePath string) (bool, string, error) {
	wave := sherpa.ReadWave(filePath)
	if wave == nil {
		return false, "", errors.New("failed to read WAV file")
	}
	if wave.SampleRate != 16000 {
		return false, "", fmt.Errorf("the recording is at %d Hz, not 16000", wave.SampleRate)
	}
	detected := false
	stream, err := w.CreateStream(func(string) { detected = true })
	if err != nil {
		return false, "", err
	}
	defer stream.Close()
	for chunk := range slices.Chunk(append(wave.Samples, make([]float32, livekitTail)...), livekitStep) {
		if stream.AcceptAudio(chunk); detected {
			return true, w.keyword, nil
		}
	}
	return false, "", nil
}

func (w *livekitWakeDetector) CreateStream(onDetected func(keyword string)) (WakeStream, error) {
	run, err := w.model.newRun()
	if err != nil {
		return nil, fmt.Errorf("create the wake word stream: %w", err)
	}
	run.restart()
	return &livekitWakeStream{run: run, keyword: w.keyword, threshold: w.threshold, onDetected: onDetected}, nil
}

// Close gives the model back. The streams have to be closed before it.
func (w *livekitWakeDetector) Close() {
	if w.model != nil {
		w.model.release()
		w.model = nil
	}
}

type livekitWakeStream struct {
	mu         sync.Mutex
	run        *livekitRun // nil once closed
	filled     int         // samples of the next step already in run.chunk
	settling   int         // steps until the wake word heard is reported
	keyword    string
	threshold  float32
	onDetected func(keyword string)
	failing    bool // the last step failed; it was logged
}

func (s *livekitWakeStream) AcceptAudio(samples []float32) {
	if s.hear(samples) {
		s.onDetected(s.keyword)
	}
}

// hear reports whether a wake word is to be reported within samples.
func (s *livekitWakeStream) hear(samples []float32) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	detected := false
	for s.run != nil && len(samples) > 0 {
		n := copy(s.run.chunk.GetData()[s.filled:], samples)
		samples, s.filled = samples[n:], s.filled+n
		if s.filled < livekitStep {
			break
		}
		s.filled = 0
		if s.settling > 0 {
			if s.settling--; s.settling == 0 {
				detected = true
			}
			continue
		}
		score, err := s.run.step()
		if err != nil {
			if !s.failing {
				log.Printf("[KWS] The wake word model failed: %v\n", err)
			}
			s.failing = true
			s.run.restart()
			continue
		}
		s.failing = false
		if score >= s.threshold {
			// The score stays high for some steps: start over, or one wake
			// word would be several.
			s.settling = livekitSettle
			s.run.restart()
		}
	}
	return detected
}

func (s *livekitWakeStream) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		s.filled, s.settling = 0, 0
		s.run.restart()
	}
}

func (s *livekitWakeStream) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		s.run.destroy()
		s.run = nil
	}
}

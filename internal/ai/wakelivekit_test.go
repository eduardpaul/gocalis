package ai

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"gocalis/internal/config"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

// testdata/livekit_tiny.onnx scores the level of the audio: full scale gives
// 1, 1.5, 1.75... on each 80 ms, so a threshold of 1.6 is passed on the third
// and reported livekitSettle later.
const tinyReport = (3 + livekitSettle) * livekitStep

func tinyDetector(t *testing.T) *livekitWakeDetector {
	t.Helper()
	d, err := NewWakeDetector(config.KWSConfig{Enabled: true, Engine: config.WakeEngineLivekit,
		Model: "testdata/livekit_tiny.onnx", Keyword: "AMBROSIO", Threshold: 1.6}, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d.(*livekitWakeDetector)
}

func loud(n int) []float32 {
	x := make([]float32, n)
	for i := range x {
		x[i] = 1
	}
	return x
}

// detections feeds x in chunks of n and returns after how many samples each
// detection came.
func detections(t *testing.T, d WakeDetector, x []float32, n int) []int {
	t.Helper()
	fed := 0
	var at []int
	s, err := d.CreateStream(func(keyword string) {
		if keyword != "AMBROSIO" {
			t.Errorf("keyword %q", keyword)
		}
		at = append(at, fed)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for chunk := range slices.Chunk(x, n) {
		fed += len(chunk)
		s.AcceptAudio(chunk)
	}
	return at
}

func TestLivekitStartsOverAfterADetection(t *testing.T) {
	d := tinyDetector(t)
	// Without starting over, every step from the third would be a detection.
	want := []int{tinyReport, 2 * tinyReport, 3 * tinyReport}
	if got := detections(t, d, loud(3*tinyReport+livekitStep), 320); !slices.Equal(got, want) {
		t.Fatalf("detections at %v, want %v", got, want)
	}
}

// Transports deliver chunks of any length, longer than a step too.
func TestLivekitTakesChunksOfAnyLength(t *testing.T) {
	d := tinyDetector(t)
	for _, n := range []int{1, 160, 441, 1280, 3 * livekitStep} {
		at := detections(t, d, loud(tinyReport), n)
		if len(at) != 1 || at[0] < tinyReport {
			t.Errorf("chunks of %d: detections at %v", n, at)
		}
	}
	if at := detections(t, d, loud(tinyReport-1), 320); at != nil {
		t.Errorf("reported before its last step was complete: %v", at)
	}
}

func TestLivekitResetForgetsWhatWasHeard(t *testing.T) {
	d := tinyDetector(t)
	fired := 0
	s, err := d.CreateStream(func(string) { fired++ })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for range 5 {
		s.AcceptAudio(loud(2*livekitStep + 700))
		s.Reset() // the two steps, and the part of a third
	}
	if fired != 0 {
		t.Fatalf("%d detections across resets", fired)
	}
	// A wake word heard but not yet reported is forgotten too.
	s.AcceptAudio(loud(tinyReport - livekitStep))
	s.Reset()
	s.AcceptAudio(loud(2 * livekitStep))
	s.Reset()
	if fired != 0 {
		t.Fatalf("%d detections of a wake word heard before the reset", fired)
	}
	// It is ready at once: the state it goes back to is that of a silent room.
	s.AcceptAudio(loud(tinyReport))
	if fired != 1 {
		t.Fatalf("%d detections after a reset, want 1", fired)
	}
}

func TestLivekitStreamAfterClose(t *testing.T) {
	d := tinyDetector(t)
	s, err := d.CreateStream(func(string) { t.Error("a closed stream detected") })
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s.Close()
	s.Reset()
	s.AcceptAudio(loud(2 * tinyReport))
}

func TestLivekitNodesShareTheModel(t *testing.T) {
	a, b := tinyDetector(t), tinyDetector(t)
	if a.model != b.model {
		t.Fatal("two nodes loaded the same file twice")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got := detections(t, b, loud(10*tinyReport), 320); len(got) != 10 {
				t.Errorf("%d detections beside other streams, want 10", len(got))
			}
		})
	}
	wg.Wait()
	a.Close()
	a.Close() // once is enough: b still uses it
	if got := detections(t, b, loud(tinyReport), 320); len(got) != 1 {
		t.Fatalf("detections after another node closed: %v", got)
	}
	key := b.model.key
	b.Close()
	livekitModels.Lock()
	defer livekitModels.Unlock()
	if livekitModels.loaded[key] != nil {
		t.Fatal("the model outlived its last user")
	}
}

func TestLivekitRefusesAnotherModel(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other.onnx")
	if err := os.WriteFile(other, []byte("not a model"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other, "testdata/missing.onnx"} {
		_, err := NewWakeDetector(config.KWSConfig{Enabled: true, Engine: config.WakeEngineLivekit, Model: path, Keyword: "K", Threshold: 0.5}, 1)
		if err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("%s: error %v", path, err)
		}
	}
}

// The scores of a real model have to be Python's: tools/wakeword/reference.py
// writes them, and a recording, beside the model. Run it after changing the
// version of sherpa-onnx or of the ONNX Runtime binding.
//
//	GOCALIS_WAKE_LIVEKIT=<model.onnx>
func TestLivekitScoresArePythons(t *testing.T) {
	path := os.Getenv("GOCALIS_WAKE_LIVEKIT")
	if path == "" {
		t.Skip("set GOCALIS_WAKE_LIVEKIT to check a trained model")
	}
	base := strings.TrimSuffix(path, ".onnx")
	data, err := os.ReadFile(base + ".scores.json")
	if err != nil {
		t.Fatal(err)
	}
	var want []float64
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	wave := sherpa.ReadWave(base + ".wav")
	if wave == nil || len(want) == 0 || len(wave.Samples)/livekitStep != len(want) {
		t.Fatalf("%s.wav does not go with %d scores", base, len(want))
	}
	m, err := acquireLivekit(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer m.release()
	run, err := m.newRun()
	if err != nil {
		t.Fatal(err)
	}
	defer run.destroy()
	run.restart()
	for i, w := range want {
		copy(run.chunk.GetData(), wave.Samples[i*livekitStep:])
		got, err := run.step()
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(float64(got)-w) > 1e-4 {
			t.Fatalf("step %d: score %.6f, Python's is %.6f", i, got, w)
		}
	}
	d, err := NewWakeDetector(config.KWSConfig{Enabled: true, Engine: config.WakeEngineLivekit, Model: path, Keyword: "K", Threshold: 0.5}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if found, keyword, err := d.DetectInFile(base + ".wav"); err != nil || found != (slices.Max(want) >= 0.5) || (found && keyword != "K") {
		t.Fatalf("DetectInFile = %v %q %v, the highest score is %.3f", found, keyword, err, slices.Max(want))
	}
}

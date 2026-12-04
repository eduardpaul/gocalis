package ai

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gocalis/internal/audio"
	"gocalis/internal/config"
	"gocalis/internal/wakematch"

	sherpa "github.com/k2-fsa/sherpa-onnx-go-linux"
)

// TestNemoTransducerTranscribes runs the NeMo FastConformer transducer on the
// model's own Spanish test clip. It needs the model directory:
//
//	GOCALIS_NEMO_ASR_MODEL=<.../sherpa-onnx-nemo-fast-conformer-transducer-es-1424-int8>
func TestNemoTransducerTranscribes(t *testing.T) {
	dir := os.Getenv("GOCALIS_NEMO_ASR_MODEL")
	if dir == "" {
		t.Skip("set GOCALIS_NEMO_ASR_MODEL to the NeMo transducer model directory to run the ASR model test")
	}
	asr, err := NewTranscriber(config.ASRConfig{Engine: "nemo_transducer", Language: "es",
		Encoder: filepath.Join(dir, "encoder.int8.onnx"),
		Decoder: filepath.Join(dir, "decoder.int8.onnx"),
		Joiner:  filepath.Join(dir, "joiner.int8.onnx"),
		Tokens:  filepath.Join(dir, "tokens.txt")}, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer asr.Close()

	clip := filepath.Join(dir, "test_wavs", "es-spanish.wav")
	wave := sherpa.ReadWave(clip)
	if wave == nil || wave.SampleRate != 16000 {
		t.Fatalf("test clip %s: want 16 kHz WAV", clip)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// The clip says the proverb "Más vale pájaro en mano que cien volando"
	// (the model writes "vale, pájaro en mano que cien volando."). Check the
	// words, not the exact text, so other punctuation or casing still passes.
	const want = "pajaro en mano que cien volando"
	check := func(name, text string) {
		t.Helper()
		t.Logf("%s: %q", name, text)
		if !strings.Contains(" "+strings.Join(wakematch.Words(text), " ")+" ", " "+want+" ") {
			t.Fatalf("%s: %q does not say %q", name, text, want)
		}
	}

	started := time.Now()
	text, err := asr.TranscribeFile(ctx, clip, JobOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("16 kHz file decoded in %v", time.Since(started).Round(time.Millisecond))
	check("16 kHz file", text)

	// Callers also pass other rates (48 kHz decoded Ogg Opus): the
	// transcriber resamples to 16 kHz itself.
	up := audio.ResampleFloat32(wave.Samples, 16000, 48000)
	text, err = asr.TranscribeSamples(ctx, up, 48000, JobOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("48 kHz samples", text)

	// Silence is "heard nothing", not an error.
	text, err = asr.TranscribeSamples(ctx, make([]float32, 16000), 16000, JobOptions{})
	if err != nil || strings.TrimSpace(text) != "" {
		t.Fatalf("silence = %q, %v", text, err)
	}
}

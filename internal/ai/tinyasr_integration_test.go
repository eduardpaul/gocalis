//go:build tinyasr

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

func TestTinyASRRefusesABadModel(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.tzf")
	if err := os.WriteFile(bad, []byte("not a model"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{bad, bad + ".missing"} {
		if _, err := NewTranscriber(config.ASRConfig{Engine: "tinyasr", Language: "es", Model: model, VADModel: bad}, 1); err == nil {
			t.Fatalf("%s accepted", model)
		}
	}
}

// TestTinyASRTranscribes needs the model directory of
// scripts/download_tinyasr_model.sh and a 16 kHz WAV that says the proverb
// "Más vale pájaro en mano que cien volando", such as the NeMo Spanish
// model's own test_wavs/es-spanish.wav:
//
//	GOCALIS_TINYASR_MODEL=<models/tinyasr> GOCALIS_TINYASR_CLIP=<es-spanish.wav>
func TestTinyASRTranscribes(t *testing.T) {
	dir, clip := os.Getenv("GOCALIS_TINYASR_MODEL"), os.Getenv("GOCALIS_TINYASR_CLIP")
	if dir == "" || clip == "" {
		t.Skip("set GOCALIS_TINYASR_MODEL and GOCALIS_TINYASR_CLIP to run the ASR model test")
	}
	cfg := config.ASRConfig{Engine: "tinyasr", Language: "es", HotwordsScore: 7,
		Model: filepath.Join(dir, "en-es-it-pt.tzf"), VADModel: filepath.Join(dir, "silero_vad.onnx")}
	wave := sherpa.ReadWave(clip)
	if wave == nil || wave.SampleRate != 16000 {
		t.Fatalf("test clip %s: want 16 kHz WAV", clip)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	for name, hotwords := range map[string][]string{"plain": nil, "hotwords": {"hey Ambrosio", "Ambrosio"}} {
		t.Run(name, func(t *testing.T) {
			cfg := cfg
			cfg.Hotwords = hotwords
			asr, err := NewTranscriber(cfg, 2)
			if err != nil {
				t.Fatal(err)
			}
			defer asr.Close()
			for rate, samples := range map[int][]float32{16000: wave.Samples, 48000: audio.ResampleFloat32(wave.Samples, 16000, 48000)} {
				text, err := asr.TranscribeSamples(ctx, samples, rate, JobOptions{})
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("%d Hz: %q", rate, text)
				// It writes "siguen" for "cien" in the NeMo model's clip: the
				// test is that the engine works, not how good the model is.
				if !strings.Contains(strings.Join(wakematch.Words(text), " "), "mas vale pajaro en mano") {
					t.Fatalf("%d Hz: %q", rate, text)
				}
			}
			for name, samples := range map[string][]float32{"silence": make([]float32, 16000), "nothing": nil} {
				if text, err := asr.TranscribeSamples(ctx, samples, 16000, JobOptions{}); err != nil || text != "" {
					t.Fatalf("%s = %q, %v", name, text, err)
				}
			}
		})
	}

	cfg.Language = "de"
	if _, err := NewTranscriber(cfg, 1); err == nil {
		t.Fatal("a language the model does not have was accepted")
	}
}

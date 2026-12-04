package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"gocalis/internal/audio"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

// clip is one synthesized utterance of the corpus.
type clip struct {
	File  string `json:"file"`
	Kind  string `json:"kind"` // wake, wake_cmd, cmd, near_miss, speech
	Text  string `json:"text"`
	Voice int    `json:"voice"`
	// Command is what the person asked for, for wake_cmd and cmd clips.
	Command string `json:"command,omitempty"`

	samples []float32 // decoded at run time
}

// generate writes the corpus: near replaces the built-in near misses, and
// only, when not empty, keeps just those clip kinds.
func generate(ttsDir, out, wake string, voices int, near []string, only map[string]bool) error {
	cfg := sherpa.OfflineTtsConfig{}
	cfg.Model.Supertonic.DurationPredictor = ttsDir + "/duration_predictor.int8.onnx"
	cfg.Model.Supertonic.TextEncoder = ttsDir + "/text_encoder.int8.onnx"
	cfg.Model.Supertonic.VectorEstimator = ttsDir + "/vector_estimator.int8.onnx"
	cfg.Model.Supertonic.Vocoder = ttsDir + "/vocoder.int8.onnx"
	cfg.Model.Supertonic.TtsJson = ttsDir + "/tts.json"
	cfg.Model.Supertonic.UnicodeIndexer = ttsDir + "/unicode_indexer.bin"
	cfg.Model.Supertonic.VoiceStyle = ttsDir + "/voice.bin"
	cfg.Model.NumThreads = 4
	cfg.Model.Provider = "cpu"
	tts := sherpa.NewOfflineTts(&cfg)
	if tts == nil {
		return fmt.Errorf("cannot load the TTS model in %s", ttsDir)
	}
	defer sherpa.DeleteOfflineTts(tts)
	if n := tts.NumSpeakers(); n > 0 && voices > n {
		voices = n
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}

	var clips []clip
	add := func(kind, text, command string) {
		if len(only) > 0 && !only[kind] {
			return
		}
		for v := 0; v < voices; v++ {
			clips = append(clips, clip{Kind: kind, Text: text, Voice: v, Command: command})
		}
	}
	for _, end := range wakeAlone {
		add("wake", wake+end, "")
	}
	for _, c := range commands {
		add("wake_cmd", wake+", "+c+".", c)
		add("cmd", capitalize(c)+".", c)
	}
	for _, t := range near {
		add("near_miss", t, "")
	}
	for _, t := range speech {
		add("speech", t, "")
	}

	extra, _ := json.Marshal(map[string]string{"lang": "es"})
	manifest, err := os.Create(filepath.Join(out, "manifest.jsonl"))
	if err != nil {
		return err
	}
	defer manifest.Close()
	enc := json.NewEncoder(manifest)
	for i, c := range clips {
		gen := tts.GenerateWithConfig(c.Text, &sherpa.GenerationConfig{Sid: c.Voice, Speed: 1, SilenceScale: 0.2, Extra: extra}, nil)
		if gen == nil || len(gen.Samples) == 0 {
			return fmt.Errorf("no audio for %q (voice %d)", c.Text, c.Voice)
		}
		samples := resample(gen.Samples, gen.SampleRate, 16000)
		c.File = fmt.Sprintf("%04d.wav", i)
		if err := audio.WriteWAVFloat32(filepath.Join(out, c.File), samples, 16000); err != nil {
			return err
		}
		if err := enc.Encode(c); err != nil {
			return err
		}
		if i%50 == 0 {
			log.Printf("gen %d/%d", i, len(clips))
		}
	}
	log.Printf("gen: %d clips, %d voices, in %s", len(clips), voices, out)
	return nil
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

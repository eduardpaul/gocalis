package main

import (
	"context"
	"fmt"
	"sort"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/config"
)

// bench times the recognizer on windows of the corpus's speech of several
// lengths, to tell its fixed cost per call from its cost per second of audio.
func bench(corpus, asrDir string, threads int) error {
	clips, err := readManifest(corpus)
	if err != nil {
		return err
	}
	var speechAudio []float32
	for _, c := range clips {
		if c.Kind == "speech" {
			speechAudio = append(speechAudio, c.samples...)
		}
		if len(speechAudio) > 60*rate {
			break
		}
	}
	if len(speechAudio) < rate {
		return fmt.Errorf("%s has less than 1 s of speech clips to time the recognizer on", corpus)
	}
	asr, err := ai.NewTranscriber(config.ASRConfig{Engine: "moonshine", Language: "es",
		Encoder: asrDir + "/encoder_model.ort", Decoder: asrDir + "/decoder_model_merged.ort", Tokens: asrDir + "/tokens.txt"}, threads)
	if err != nil {
		return err
	}
	defer asr.Close()
	_, _ = asr.TranscribeSamples(context.Background(), speechAudio[:rate], rate, ai.JobOptions{}) // warm up
	for _, secs := range []float64{0.5, 1, 1.5, 2, 3, 5, 8} {
		n := int(secs * rate)
		var ms []float64
		for off := 0; off+n <= len(speechAudio) && len(ms) < 8; off += n {
			started := time.Now()
			_, _ = asr.TranscribeSamples(context.Background(), speechAudio[off:off+n], rate, ai.JobOptions{})
			ms = append(ms, float64(time.Since(started).Microseconds())/1000)
		}
		sort.Float64s(ms)
		fmt.Printf("%4.1f s of speech: median %4.0f ms (%d calls, %d threads)\n", secs, ms[len(ms)/2], len(ms), threads)
	}
	return nil
}

package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"gocalis/internal/ai"
	"gocalis/internal/config"
	"gocalis/internal/wakematch"
)

// asrCheck transcribes every wake word clip of the corpus as synthesized (no
// room) and reports how often the recognizer writes the wake phrase: as the
// recognizer check (kws.verify) judges it, and word for word (the last word
// of the first phrase, the name, in the text's letters, spaces aside).
func asrCheck(corpus, asrDir string, phrases []string, workers int) error {
	clips, err := readManifest(corpus)
	if err != nil {
		return err
	}
	var wake []clip
	for _, c := range clips {
		if c.Kind == "wake" || c.Kind == "wake_cmd" {
			wake = append(wake, c)
		}
	}
	v := config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"W": phrases}}
	if err := v.Normalize(); err != nil {
		return err
	}
	if workers < 1 {
		workers = 1
	}
	if len(phrases) == 0 {
		return fmt.Errorf("asr: -phrases is empty")
	}
	pw := wakematch.Words(phrases[0])
	if len(pw) == 0 {
		return fmt.Errorf("asr: the first phrase %q has no words", phrases[0])
	}
	name := pw[len(pw)-1]

	type res struct {
		kind, text string
		accepted   bool
		exact      bool
		span       string
	}
	out := make([]res, len(wake))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		asr, err := ai.NewTranscriber(config.ASRConfig{Engine: "moonshine", Language: "es",
			Encoder: asrDir + "/encoder_model.ort", Decoder: asrDir + "/decoder_model_merged.ort", Tokens: asrDir + "/tokens.txt"}, 1)
		if err != nil {
			return err
		}
		verifier := ai.NewWakeVerifier(asr, v, "es", 10)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer asr.Close()
			for j := range jobs {
				c := wake[j]
				// A quarter second of silence on each side, as the check's
				// window would have around the speech.
				x := append(append(make([]float32, rate/4), c.samples...), make([]float32, rate/4)...)
				text, _ := asr.TranscribeSamples(context.Background(), x, rate, ai.JobOptions{})
				r := res{kind: c.Kind, text: strings.TrimSpace(text)}
				words := wakematch.Words(text)
				// The check lets an empty text through (it fails open); here
				// it counts as not written.
				r.accepted = len(words) > 0 && verifier.Judge("W", text).Accepted
				r.exact = strings.Contains(strings.Join(words, ""), name)
				if m := wakematch.Best(text, phrases, "es"); m.Found() {
					r.span = strings.Join(words[m.Start:m.End], " ")
				}
				out[j] = r
			}
		}()
	}
	for j := range wake {
		jobs <- j
	}
	close(jobs)
	wg.Wait()

	fmt.Printf("## Recognizer on the wake word clips (%s; phrases %q; name %q)\n\n", corpus, phrases, name)
	fmt.Println("| clips | n | check accepts | name written exactly |\n|---|---|---|---|")
	for _, k := range []string{"wake", "wake_cmd", "all"} {
		var n, acc, ex int
		for _, r := range out {
			if k == "all" || r.kind == k {
				n++
				if r.accepted {
					acc++
				}
				if r.exact {
					ex++
				}
			}
		}
		fmt.Printf("| %s | %d | %s | %s |\n", k, n, pct(acc, n), pct(ex, n))
	}
	spans := map[string]int{}
	for _, r := range out {
		spans[r.span]++
	}
	var keys []string
	for k := range spans {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return spans[keys[i]] > spans[keys[j]] })
	fmt.Printf("\nWhat it wrote where the name should be:")
	for i, k := range keys {
		if i == 12 {
			break
		}
		fmt.Printf(" %q %d;", k, spans[k])
	}
	fmt.Println("\n\nRefused:")
	n := 0
	for _, r := range out {
		if !r.accepted && n < 12 {
			fmt.Printf("  %s: %q\n", r.kind, r.text)
			n++
		}
	}
	return nil
}

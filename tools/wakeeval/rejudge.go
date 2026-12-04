package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"gocalis/internal/ai"
)

// rejudge re-reads the results of a run and judges its transcripts again
// with other verifier settings: the recognizer's work is the slow part, and
// it does not change with them.
func rejudge(path string, cfg evalConfig) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	v := ai.NewWakeVerifier(&nopTranscriber{}, cfg.verify, "es", 0)
	var all []result
	thresholds := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		line := strings.ReplaceAll(sc.Text(), `"Err":{}`, `"Err":null`)
		var r result
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return err
		}
		if r.Forced != nil && r.Forced.Reason != ai.WakeFailOpen {
			v := v.Judge(cfg.keyword, r.Forced.Transcript)
			r.Forced = &v
		}
		for th, ds := range r.Detections {
			thresholds[th] = true
			for i := range ds {
				if ds[i].Verdict.Reason == ai.WakeFailOpen {
					continue
				}
				ds[i].Verdict = v.Judge(cfg.keyword, ds[i].Verdict.Transcript)
			}
		}
		all = append(all, r)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	// Report the thresholds asked for that the run measured; when it
	// measured none of them (the -thresholds default against a run made
	// with others), the run's own.
	var keep []float64
	for _, th := range cfg.thresholds {
		if thresholds[thName(th)] {
			keep = append(keep, th)
		}
	}
	if len(keep) == 0 {
		for th := range thresholds {
			keep = append(keep, parseTh(th))
		}
		sort.Float64s(keep)
	}
	cfg.thresholds = keep
	report(cfg, all)
	return nil
}

func parseTh(s string) float64 {
	var f float64
	_, _ = fmt.Sscanf(s, "%g", &f)
	return f
}

type nopTranscriber struct{}

func (nopTranscriber) TranscribeSamples(context.Context, []float32, int, ai.JobOptions) (string, error) {
	return "", nil
}
func (nopTranscriber) TranscribeFile(context.Context, string, ai.JobOptions) (string, error) {
	return "", nil
}
func (nopTranscriber) CreateStream() (ai.TranscriptionStream, error) { return nil, nil }
func (nopTranscriber) Close()                                        {}

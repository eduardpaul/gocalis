package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/config"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

// probe compares ways to make the spotter hear the wake word, on the spotter
// alone (no recognizer check, no turn): which keywords file spellings fire,
// at which thresholds, with or without an automatic gain in front of the
// spotter, and, with -asr-spotter, how a spotter built from the VAD and the
// household-language recognizer would do instead.
type probeConfig struct {
	corpus, kwsDir, vadPath, asrDir string
	lines                           []string // keywords file lines; the first is the baseline
	thresholds                      []float64
	agc                             bool
	asrSpotter                      bool
	phrases                         []string
	workers                         int
	limit                           int
}

// probeResult is what happened to one stream.
type probeResult struct {
	Cond, Kind, Text string
	Voice            int
	// Fired by threshold: which line (index) fired first, -1 for none, for
	// the baseline line alone and for every line together.
	Base, All map[string]int
	// The recognizer as the spotter: whether it heard the wake phrase, and
	// what it heard.
	ASRHit  bool
	ASRText string
}

// agc is a simple automatic gain in front of the spotter, as a device's
// own AGC would be: it follows the loudest 20 ms (instant attack, 3 s
// release) and raises it to -25 dBFS, by at most 30 dB.
type agc struct{ env float64 }

func (a *agc) apply(buf, x []float32) []float32 {
	var sum float64
	for _, v := range x {
		sum += float64(v) * float64(v)
	}
	rms := math.Sqrt(sum / float64(len(x)))
	a.env = math.Max(rms, a.env*math.Exp(-0.02/3))
	g := math.Min(dbfs(-25)/math.Max(a.env, 1e-9), dbfs(30))
	if g < 1 {
		g = 1
	}
	buf = buf[:0]
	for _, v := range x {
		buf = append(buf, float32(math.Max(-1, math.Min(1, float64(v)*g))))
	}
	return buf
}

type probeWorker struct {
	cfg      probeConfig
	base     map[string]ai.WakeDetector
	all      map[string]ai.WakeDetector
	vad      *sherpa.VoiceActivityDetector
	asr      ai.Transcriber
	verifier *ai.WakeVerifier
}

func writeKeywords(lines []string, name string) (string, error) {
	var b strings.Builder
	for i, l := range lines {
		if j := strings.LastIndex(l, "@"); j >= 0 {
			l = l[:j]
		}
		fmt.Fprintf(&b, "%s @L%d\n", strings.TrimSpace(l), i)
	}
	p := filepath.Join(os.TempDir(), name)
	return p, os.WriteFile(p, []byte(b.String()), 0o644)
}

// kwsFile is the dir's one <part>-*.onnx model file, its int8 one when it
// has both.
func kwsFile(dir, part string) (string, error) {
	for _, pat := range []string{part + "-*.int8.onnx", part + "-*.onnx"} {
		m, _ := filepath.Glob(filepath.Join(dir, pat))
		if len(m) == 1 {
			return m[0], nil
		}
		if len(m) > 1 {
			return "", fmt.Errorf("%s: more than one %s: %v", dir, pat, m)
		}
	}
	return "", fmt.Errorf("%s: no %s-*.onnx", dir, part)
}

func newProbeWorker(cfg probeConfig, baseFile, allFile string) (*probeWorker, error) {
	w := &probeWorker{cfg: cfg, base: map[string]ai.WakeDetector{}, all: map[string]ai.WakeDetector{}}
	model := map[string]string{}
	for _, part := range []string{"encoder", "decoder", "joiner"} {
		p, err := kwsFile(cfg.kwsDir, part)
		if err != nil {
			return nil, err
		}
		model[part] = p
	}
	spotter := func(file string, th float64) (ai.WakeDetector, error) {
		return ai.NewSherpaONNXWakeDetector(config.KWSConfig{
			Enabled:      true,
			Encoder:      model["encoder"],
			Decoder:      model["decoder"],
			Joiner:       model["joiner"],
			Tokens:       filepath.Join(cfg.kwsDir, "tokens.txt"),
			KeywordsFile: file,
			Threshold:    float32(th),
		}, 1)
	}
	for _, th := range cfg.thresholds {
		d, err := spotter(baseFile, th)
		if err != nil {
			return nil, err
		}
		w.base[thName(th)] = d
		if len(cfg.lines) > 1 {
			if d, err = spotter(allFile, th); err != nil {
				return nil, err
			}
			w.all[thName(th)] = d
		}
	}
	if cfg.asrSpotter {
		vc := sherpa.VadModelConfig{
			SileroVad: sherpa.SileroVadModelConfig{
				Model: cfg.vadPath, Threshold: 0.5, MinSilenceDuration: 0.032, MinSpeechDuration: 0.25,
				WindowSize: 512, MaxSpeechDuration: ai.MaxAudioSeconds,
			},
			SampleRate: rate, NumThreads: 1, Provider: "cpu",
		}
		w.vad = sherpa.NewVoiceActivityDetector(&vc, 10)
		asr, err := ai.NewTranscriber(config.ASRConfig{
			Engine: "moonshine", Language: "es",
			Encoder: cfg.asrDir + "/encoder_model.ort",
			Decoder: cfg.asrDir + "/decoder_model_merged.ort",
			Tokens:  cfg.asrDir + "/tokens.txt",
		}, 1)
		if err != nil {
			return nil, err
		}
		w.asr = asr
		v := config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"W": cfg.phrases}}
		if err := v.Normalize(); err != nil {
			return nil, err
		}
		w.verifier = ai.NewWakeVerifier(asr, v, "es", 10)
	}
	return w, nil
}

func (w *probeWorker) close() {
	for _, d := range w.base {
		d.Close()
	}
	for _, d := range w.all {
		d.Close()
	}
	if w.vad != nil {
		sherpa.DeleteVoiceActivityDetector(w.vad)
		w.asr.Close()
	}
}

// first is the line that fired first within [0, until) samples, or -1.
func (w *probeWorker) first(d ai.WakeDetector, x []float32, until int) int {
	hit := -1
	st, err := d.CreateStream(func(kw string) {
		if hit < 0 {
			fmt.Sscanf(strings.TrimPrefix(kw, "L"), "%d", &hit)
		}
	})
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()
	var g agc
	var buf []float32
	for pos := 0; pos+chunk <= len(x) && pos < until && hit < 0; pos += chunk {
		in := x[pos : pos+chunk]
		if w.cfg.agc {
			buf = g.apply(buf, in)
			in = buf
		}
		st.AcceptAudio(in)
	}
	return hit
}

// asrSpot is the recognizer as the spotter: every time the VAD starts
// calling speech, the recognizer hears from 0.25 s before it to 0.2 s after
// it ends or 2.5 s after it started, whichever is first, and the text is
// matched against the wake phrases.
func (w *probeWorker) asrSpot(x []float32, until int) (bool, string) {
	w.vad.Reset()
	start, last := -1, -1
	var texts []string
	judge := func(from, to int) bool {
		from, to = max(0, from), min(len(x), to)
		text, err := w.asr.TranscribeSamples(context.Background(), x[from:to], rate, ai.JobOptions{})
		if err != nil {
			log.Printf("asr: %v", err)
			return false
		}
		texts = append(texts, strings.TrimSpace(text))
		return w.verifier.Judge("W", text).Accepted && strings.TrimSpace(text) != ""
	}
	// idle: waiting for speech; open: an utterance is being heard; spent:
	// its window was judged, waiting for it to end.
	const idle, open, spent = 0, 1, 2
	state := idle
	for pos := 0; pos+chunk <= len(x) && pos < until; pos += chunk {
		w.vad.AcceptWaveform(x[pos : pos+chunk])
		speech := w.vad.IsSpeech()
		for !w.vad.IsEmpty() {
			w.vad.Pop()
		}
		end := pos + chunk
		if speech {
			if state == idle {
				// Silero calls speech once 0.25 s of it (plus its window) is heard.
				state, start = open, end-rate*35/100
			}
			last = end
		}
		pause := end-last > rate*3/10
		switch {
		case state == open && (pause || end-start >= rate*5/2):
			if judge(start-rate/4, min(last+rate/5, start+rate*5/2)) {
				return true, strings.Join(texts, " | ")
			}
			state = spent
			if pause {
				state = idle
			}
		case state == spent && pause:
			state = idle
		}
	}
	if state == open && judge(start-rate/4, min(last+rate/5, start+rate*5/2)) {
		return true, strings.Join(texts, " | ")
	}
	return false, strings.Join(texts, " | ")
}

func (w *probeWorker) run(s *stream) probeResult {
	r := probeResult{Cond: s.Cond.Name, Kind: s.Kind, Text: s.Text, Voice: s.Voice, Base: map[string]int{}, All: map[string]int{}}
	// A wake word counts only if heard before the command after the reply.
	until := len(s.Samples)
	if s.Kind == "wake" {
		until = s.CmdStart
	}
	for th, d := range w.base {
		r.Base[th] = w.first(d, s.Samples, until)
	}
	for th, d := range w.all {
		r.All[th] = w.first(d, s.Samples, until)
	}
	if w.asr != nil {
		r.ASRHit, r.ASRText = w.asrSpot(s.Samples, until)
	}
	return r
}

func probe(cfg probeConfig) error {
	clips, err := readManifest(cfg.corpus)
	if err != nil {
		return err
	}
	streams := buildStreams(evalConfig{}, clips)
	if cfg.limit > 0 && len(streams) > cfg.limit {
		step := len(streams) / cfg.limit
		var keep []stream
		for i := 0; i < len(streams); i += step {
			keep = append(keep, streams[i])
		}
		streams = keep
	}
	baseFile, err := writeKeywords(cfg.lines[:1], "wakeeval-probe-base.txt")
	if err != nil {
		return err
	}
	allFile, err := writeKeywords(cfg.lines, "wakeeval-probe-all.txt")
	if err != nil {
		return err
	}
	log.Printf("probe: %d streams, %d spellings, thresholds %v, agc %v, asr spotter %v", len(streams), len(cfg.lines), cfg.thresholds, cfg.agc, cfg.asrSpotter)

	jobs := make(chan *stream)
	results := make(chan probeResult)
	var wg sync.WaitGroup
	for i := 0; i < cfg.workers; i++ {
		wk, err := newProbeWorker(cfg, baseFile, allFile)
		if err != nil {
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer wk.close()
			for s := range jobs {
				results <- wk.run(s)
			}
		}()
	}
	go func() {
		for i := range streams {
			jobs <- &streams[i]
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	var all []probeResult
	started := time.Now()
	for r := range results {
		all = append(all, r)
		if len(all)%200 == 0 {
			log.Printf("probe: %d/%d (%s)", len(all), len(streams), time.Since(started).Round(time.Second))
		}
	}
	probeReport(cfg, all)
	return nil
}

func probeReport(cfg probeConfig, all []probeResult) {
	positive := func(k string) bool { return k == "wake" || k == "wake_cmd" }
	type tally struct{ pos, neg, nm, sp, posHit, nmHit, spHit int }
	fmt.Printf("## Spotter probe (agc %v)\n\nSpellings:\n", cfg.agc)
	for i, l := range cfg.lines {
		fmt.Printf("  L%d  %s\n", i, l)
	}
	for _, th := range cfg.thresholds {
		name := thName(th)
		for _, which := range []string{"baseline (L0 alone)", "all spellings"} {
			if which == "all spellings" && len(cfg.lines) < 2 {
				continue
			}
			fmt.Printf("\nThreshold %s, %s\n\n| condition | wake words caught | near misses fired | other speech fired |\n|---|---|---|---|\n", name, which)
			byCond := map[string]*tally{}
			var order []string
			for _, c := range conditions {
				byCond[c.Name] = &tally{}
				order = append(order, c.Name)
			}
			byCond["all"] = &tally{}
			order = append(order, "all")
			lineHits := map[int]int{}
			for _, r := range all {
				hit := r.Base[name]
				if which == "all spellings" {
					hit = r.All[name]
				}
				for _, t := range []*tally{byCond[r.Cond], byCond["all"]} {
					switch {
					case positive(r.Kind):
						t.pos++
						if hit >= 0 {
							t.posHit++
						}
					case r.Kind == "near_miss":
						t.nm++
						if hit >= 0 {
							t.nmHit++
						}
					default:
						t.sp++
						if hit >= 0 {
							t.spHit++
						}
					}
				}
				if hit >= 0 && positive(r.Kind) && which == "all spellings" {
					lineHits[hit]++
				}
			}
			for _, c := range order {
				t := byCond[c]
				fmt.Printf("| %s | %s | %s | %s |\n", c, pct(t.posHit, t.pos), pct(t.nmHit, t.nm), pct(t.spHit, t.sp))
			}
			if which == "all spellings" {
				var ks []int
				for k := range lineHits {
					ks = append(ks, k)
				}
				sort.Ints(ks)
				fmt.Printf("\nWhich spelling fired first on the wake words caught:")
				for _, k := range ks {
					fmt.Printf(" L%d %d", k, lineHits[k])
				}
				fmt.Println()
				var fired []string
				for _, r := range all {
					if h := r.All[name]; h >= 0 && !positive(r.Kind) {
						fired = append(fired, fmt.Sprintf("  L%d on %s/%s v%d: %q", h, r.Cond, r.Kind, r.Voice, r.Text))
					}
				}
				sort.Strings(fired)
				for i, f := range fired {
					if i == 12 {
						fmt.Printf("  … %d more\n", len(fired)-12)
						break
					}
					fmt.Println(f)
				}
			}
		}
	}
	if !cfg.asrSpotter {
		return
	}
	fmt.Printf("\n## The recognizer as the spotter (VAD -> Moonshine -> %q)\n\n| condition | wake words caught | near misses fired | other speech fired |\n|---|---|---|---|\n", cfg.phrases)
	byCond := map[string]*tally{"all": {}}
	for _, c := range conditions {
		byCond[c.Name] = &tally{}
	}
	var fired []string
	for _, r := range all {
		for _, t := range []*tally{byCond[r.Cond], byCond["all"]} {
			switch {
			case positive(r.Kind):
				t.pos++
				if r.ASRHit {
					t.posHit++
				}
			case r.Kind == "near_miss":
				t.nm++
				if r.ASRHit {
					t.nmHit++
				}
			default:
				t.sp++
				if r.ASRHit {
					t.spHit++
				}
			}
		}
		if r.ASRHit && !positive(r.Kind) {
			fired = append(fired, fmt.Sprintf("  %s/%s v%d: %q -> %q", r.Cond, r.Kind, r.Voice, r.Text, r.ASRText))
		}
	}
	for _, c := range append(conditionNames(), "all") {
		t := byCond[c]
		fmt.Printf("| %s | %s | %s | %s |\n", c, pct(t.posHit, t.pos), pct(t.nmHit, t.nm), pct(t.spHit, t.sp))
	}
	sort.Strings(fired)
	for i, f := range fired {
		if i == 15 {
			fmt.Printf("  … %d more\n", len(fired)-15)
			break
		}
		fmt.Println(f)
	}
}

func conditionNames() []string {
	var out []string
	for _, c := range conditions {
		out = append(out, c.Name)
	}
	return out
}

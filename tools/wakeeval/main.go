// Command wakeeval measures the wake word path end to end on synthesized
// Spanish speech: the keyword spotter alone against the spotter with the
// recognizer's second opinion (kws.verify), the command said in one breath
// with the wake word (kws.one_breath) against the old reply-then-listen flow,
// and the VAD with and without the wake word's gain (kws.vad_gain).
//
// It drives gocalis's own code (ai.WakeDetector, ai.WakeVerifier,
// session.Session, wakeflow) chunk by chunk, in audio time.
//
//	go run ./tools/wakeeval gen -tts <supertonic dir> -out <corpus dir>
//	go run ./tools/wakeeval run -corpus <corpus dir> -kws <kws dir> -asr <moonshine dir> -vad <silero_vad.onnx>
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"

	"gocalis/internal/config"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: wakeeval gen|run|probe|asr|bench [flags]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "gen":
		fs := flag.NewFlagSet("gen", flag.ExitOnError)
		tts := fs.String("tts", "./models/sherpa-onnx-supertonic-3-tts-int8-2026-05-11", "Supertonic model directory")
		out := fs.String("out", "./wakeeval-corpus", "corpus directory to write")
		voices := fs.Int("voices", 10, "how many of the TTS voices to use")
		wake := fs.String("wake", "Hey Alfred", "the wake word, as the TTS should say it")
		nearFile := fs.String("near-misses", "", "file of near misses for this wake word, one sentence a line (default: Alfred's)")
		kinds := fs.String("kinds", "", "only these clip kinds (wake,wake_cmd,cmd,near_miss,speech; default: all)")
		_ = fs.Parse(os.Args[2:])
		near := nearMisses
		if *nearFile != "" {
			data, err := os.ReadFile(*nearFile)
			if err != nil {
				log.Fatal(err)
			}
			near = nil
			for _, l := range strings.Split(string(data), "\n") {
				if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
					near = append(near, l)
				}
			}
		}
		only := map[string]bool{}
		for _, k := range split(*kinds) {
			only[k] = true
		}
		if err := generate(*tts, *out, *wake, *voices, near, only); err != nil {
			log.Fatal(err)
		}
	case "asr":
		fs := flag.NewFlagSet("asr", flag.ExitOnError)
		corpus := fs.String("corpus", "./wakeeval-corpus", "corpus directory")
		asr := fs.String("asr", "./models/sherpa-onnx-moonshine-base-es-quantized-2026-02-27", "Moonshine model directory")
		phrases := fs.String("phrases", "hey alfred,alfred", "accepted spellings of the wake word; the last word of the first is the name")
		workers := fs.Int("workers", runtime.NumCPU(), "parallel workers")
		_ = fs.Parse(os.Args[2:])
		if err := asrCheck(*corpus, *asr, split(*phrases), *workers); err != nil {
			log.Fatal(err)
		}
	case "bench":
		fs := flag.NewFlagSet("bench", flag.ExitOnError)
		corpus := fs.String("corpus", "./wakeeval-corpus", "corpus directory")
		asr := fs.String("asr", "./models/sherpa-onnx-moonshine-base-es-quantized-2026-02-27", "Moonshine model directory")
		threads := fs.Int("threads", 4, "recognizer threads")
		_ = fs.Parse(os.Args[2:])
		if err := bench(*corpus, *asr, *threads); err != nil {
			log.Fatal(err)
		}
	case "run":
		fs := flag.NewFlagSet("run", flag.ExitOnError)
		corpus := fs.String("corpus", "./wakeeval-corpus", "corpus directory")
		kws := fs.String("kws", "./models/sherpa-onnx-kws-zipformer-gigaspeech-3.3M-2024-01-01", "KWS model directory")
		asr := fs.String("asr", "./models/sherpa-onnx-moonshine-base-es-quantized-2026-02-27", "Moonshine model directory")
		vad := fs.String("vad", "./models/silero_vad.onnx", "Silero VAD model")
		livekit := fs.String("livekit", "", "listen with this LiveKit model instead of the spotter in -kws (its thresholds are around 0.5)")
		thresholds := fs.String("thresholds", "0.25,0.15", "spotter thresholds to compare; the first is the one in use")
		workers := fs.Int("workers", runtime.NumCPU(), "parallel workers (each loads every model)")
		asrThreads := fs.Int("asr-threads", 1, "recognizer threads per worker")
		limit := fs.Int("limit", 0, "evaluate a random subset of this many streams")
		out := fs.String("out", "", "write per-stream results here (JSON lines)")
		minSim := fs.Float64("min-similarity", 0, "kws.verify.min_similarity (0: default)")
		rejectEmpty := fs.Bool("reject-empty", false, "kws.verify.reject_empty")
		keyword := fs.String("keyword", "▁HE Y ▁A L F RE D @HEY_ALFRED", "the spotter's keywords file line")
		phrases := fs.String("phrases", "hey alfred,alfred", "accepted spellings of the wake word")
		confusables := fs.String("confusables", "", "kws.verify.confusables, comma separated")
		vadGain := fs.Bool("vad-gain", true, "kws.vad_gain for the new flow's turns")
		forced := fs.Bool("forced", true, "also run the check on every negative, as if the spotter had fired at its end")
		kinds := fs.String("kinds", "", "only these stream kinds (wake,wake_cmd,near_miss,speech)")
		from := fs.String("rejudge", "", "judge the transcripts of an earlier run's -out file again, with these verifier settings")
		preRoll := fs.Float64("pre-roll", 0, "kws.verify.pre_roll_seconds (0: default)")
		postRoll := fs.Float64("post-roll", 0, "kws.verify.post_roll_seconds (0: default)")
		_ = fs.Parse(os.Args[2:])

		v := config.WakeVerifyConfig{
			PreRollSeconds:  *preRoll,
			PostRollSeconds: *postRoll,
			Enabled:         true,
			Phrases:         map[string][]string{keywordLabel(*keyword): split(*phrases)},
			Confusables:     split(*confusables),
			MinSimilarity:   *minSim,
			RejectEmpty:     *rejectEmpty,
		}
		// Fill the verifier's defaults the way the configuration loader does.
		if err := v.Normalize(); err != nil {
			log.Fatal(err)
		}
		var ths []float64
		for _, s := range split(*thresholds) {
			th, err := strconv.ParseFloat(s, 64)
			if err != nil {
				log.Fatal(err)
			}
			ths = append(ths, th)
		}
		ecfg := evalConfig{corpus: *corpus, kwsDir: *kws, livekit: *livekit, asrDir: *asr, vadPath: *vad, thresholds: ths,
			workers: *workers, asrThreads: *asrThreads, limit: *limit, out: *out, verify: v, vadGain: *vadGain, forced: *forced,
			keywordLine: *keyword, keyword: keywordLabel(*keyword)}
		ecfg.kinds = map[string]bool{}
		for _, k := range split(*kinds) {
			ecfg.kinds[k] = true
		}
		if *from != "" {
			if err := rejudge(*from, ecfg); err != nil {
				log.Fatal(err)
			}
			return
		}
		if err := evaluate(ecfg); err != nil {
			log.Fatal(err)
		}
	case "probe":
		fs := flag.NewFlagSet("probe", flag.ExitOnError)
		corpus := fs.String("corpus", "./wakeeval-corpus", "corpus directory")
		kws := fs.String("kws", "./models/sherpa-onnx-kws-zipformer-gigaspeech-3.3M-2024-01-01", "KWS model directory")
		asr := fs.String("asr", "./models/sherpa-onnx-moonshine-base-es-quantized-2026-02-27", "Moonshine model directory")
		vad := fs.String("vad", "./models/silero_vad.onnx", "Silero VAD model")
		lines := fs.String("keywords", "", "keywords file to try, one spelling a line; the first is the baseline (default: the -keyword line alone)")
		keyword := fs.String("keyword", "▁HE Y ▁A L F RE D @HEY_ALFRED", "the baseline keywords file line, without -keywords")
		thresholds := fs.String("thresholds", "0.25", "spotter thresholds")
		agcOn := fs.Bool("agc", false, "put an automatic gain in front of the spotter")
		asrSpotter := fs.Bool("asr-spotter", false, "also try the recognizer as the spotter (slow: runs it on all speech)")
		phrases := fs.String("phrases", "hey alfred,alfred", "accepted spellings of the wake word, for -asr-spotter")
		workers := fs.Int("workers", runtime.NumCPU(), "parallel workers")
		limit := fs.Int("limit", 0, "evaluate an even subset of this many streams")
		_ = fs.Parse(os.Args[2:])
		pc := probeConfig{corpus: *corpus, kwsDir: *kws, asrDir: *asr, vadPath: *vad, agc: *agcOn,
			asrSpotter: *asrSpotter, phrases: split(*phrases), workers: *workers, limit: *limit}
		if *lines != "" {
			data, err := os.ReadFile(*lines)
			if err != nil {
				log.Fatal(err)
			}
			for _, l := range strings.Split(string(data), "\n") {
				if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
					pc.lines = append(pc.lines, l)
				}
			}
		} else {
			pc.lines = []string{*keyword}
		}
		for _, s := range split(*thresholds) {
			th, err := strconv.ParseFloat(s, 64)
			if err != nil {
				log.Fatal(err)
			}
			pc.thresholds = append(pc.thresholds, th)
		}
		if err := probe(pc); err != nil {
			log.Fatal(err)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: wakeeval gen|run|probe|asr|bench [flags]")
		os.Exit(2)
	}
}

func split(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// keywordLabel is what the spotter reports for a keywords file line: its
// @label, or its tokens.
func keywordLabel(line string) string {
	if i := strings.LastIndex(line, "@"); i >= 0 {
		return strings.TrimSpace(line[i+1:])
	}
	return strings.TrimSpace(line)
}

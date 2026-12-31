// Command asrbench compares the speech recognizers gocalis can run
// (models.asr.engine) on your own recordings and your own machine: how long
// they take, what CPU and memory they use, and, where the recordings have a
// reference text, how much of it they get wrong.
//
//	go run -tags tinyasr ./tools/asrbench -audio <directory> [-threads 1,2] [-phrases ambrosio]
//
// The directory holds WAV (PCM16) or Ogg Opus files of at most 120 s, such as
// the *-asr.wav ones of a node's diagnostics. NAME.txt next to NAME.wav is
// what is said in it; a wakeeval corpus (manifest.jsonl) works as it is.
//
// Each engine and thread count runs in a process of its own, one at a time, so
// that the memory is that engine's alone and the timings do not compete. Stop
// gocalis first: it would compete too.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audio"
	"gocalis/internal/config"
	"gocalis/internal/wakematch"
)

// job is what one process measures; it reaches it on stdin, as JSON.
type job struct {
	Engine  string
	ASR     config.ASRConfig
	Threads int
	Clips   []clip
}

type clip struct {
	Path string
	Text string // what is said in it; "" unknown
}

type result struct {
	LoadSeconds  float64
	PeakMiB      int // the whole process; 0 where /proc does not tell
	AudioSeconds float64
	CPUSeconds   float64
	Millis       []float64 // per clip
	Texts        []string  // per clip
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "worker" {
		if err := worker(); err != nil {
			log.Fatal(err)
		}
		return
	}
	audioDir := flag.String("audio", "", "directory with the recordings")
	engines := flag.String("engines", "tinyasr,nemo_transducer,moonshine", "engines to compare")
	threads := flag.String("threads", "1,2,4", "thread counts to time each one with")
	limit := flag.Int("limit", 40, "use at most this many recordings, spread over the directory (0: all)")
	language := flag.String("language", "es", "language spoken")
	phrases := flag.String("phrases", "", "wake phrases, comma separated: also count the recordings whose transcript holds one")
	hotwords := flag.String("hotwords", "", "models.asr.hotwords for tinyasr, comma separated")
	score := flag.Float64("hotwords-score", 7, "models.asr.hotwords_score")
	tiny := flag.String("tinyasr", "./models/tinyasr", "tinyasr model directory")
	nemo := flag.String("nemo", "./models/sherpa-onnx-nemo-fast-conformer-transducer-es-1424-int8", "NeMo transducer model directory")
	moonshine := flag.String("moonshine", "./models/sherpa-onnx-moonshine-base-es-quantized-2026-02-27", "Moonshine model directory")
	out := flag.String("out", "", "also write every transcript to this JSONL file")
	flag.Parse()
	if *audioDir == "" || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}

	models := map[string]config.ASRConfig{
		"tinyasr": {Model: *tiny + "/en-es-it-pt.tzf", VADModel: *tiny + "/silero_vad.onnx",
			Hotwords: split(*hotwords), HotwordsScore: *score},
		"nemo_transducer": {Encoder: *nemo + "/encoder.int8.onnx", Decoder: *nemo + "/decoder.int8.onnx",
			Joiner: *nemo + "/joiner.int8.onnx", Tokens: *nemo + "/tokens.txt"},
		"moonshine": {Encoder: *moonshine + "/encoder_model.ort", Decoder: *moonshine + "/decoder_model_merged.ort",
			Tokens: *moonshine + "/tokens.txt"},
	}
	clips, err := findClips(*audioDir, *limit)
	if err != nil {
		log.Fatal(err)
	}
	var counts []int
	for _, s := range split(*threads) {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			log.Fatalf("-threads: %q is not a thread count", s)
		}
		counts = append(counts, n)
	}
	var transcripts *json.Encoder
	if *out != "" {
		f, err := os.Create(*out)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		transcripts = json.NewEncoder(f)
		transcripts.SetEscapeHTML(false)
	}

	fmt.Printf("%d recordings from %s\n\n", len(clips), *audioDir)
	fmt.Println("| engine | threads | median | p95 | CPU s per s of audio | peak memory | load | WER | nothing heard | wake phrase |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|---|")
	for _, name := range split(*engines) {
		asr, ok := models[name]
		if !ok {
			log.Fatalf("unknown engine %q", name)
		}
		asr.Engine, asr.Language = name, *language
		for i, n := range counts {
			res, err := runWorker(job{Engine: name, ASR: asr, Threads: n, Clips: clips})
			if err != nil {
				log.Printf("%s skipped: %v", name, err)
				break
			}
			fmt.Println(row(name, n, clips, res, split(*phrases)))
			for k := 0; transcripts != nil && i == 0 && k < len(clips); k++ {
				_ = transcripts.Encode(map[string]any{"engine": name, "file": clips[k].Path, "said": clips[k].Text,
					"heard": res.Texts[k], "ms": res.Millis[k]})
			}
		}
	}
}

// findClips lists the recordings of dir, with their texts where it has them,
// and keeps limit of them, evenly spread.
func findClips(dir string, limit int) ([]clip, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	said := map[string]string{}
	if data, err := os.ReadFile(filepath.Join(dir, "manifest.jsonl")); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(data))
		for sc.Scan() {
			var c struct{ File, Text string }
			if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
				return nil, fmt.Errorf("manifest.jsonl: %w", err)
			}
			said[c.File] = c.Text
		}
	}
	var clips []clip
	for _, e := range entries {
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if e.IsDir() || !slices.Contains([]string{".wav", ".ogg", ".opus"}, ext) {
			continue
		}
		c := clip{Path: filepath.Join(dir, e.Name()), Text: said[e.Name()]}
		if data, err := os.ReadFile(strings.TrimSuffix(c.Path, filepath.Ext(c.Path)) + ".txt"); err == nil {
			c.Text = strings.TrimSpace(string(data))
		}
		clips = append(clips, c)
	}
	if len(clips) == 0 {
		return nil, fmt.Errorf("%s has no .wav, .ogg or .opus files", dir)
	}
	if limit > 0 && len(clips) > limit {
		kept := make([]clip, limit)
		for i := range kept {
			kept[i] = clips[i*len(clips)/limit]
		}
		clips = kept
	}
	return clips, nil
}

func runWorker(j job) (result, error) {
	var res result
	exe, err := os.Executable()
	if err != nil {
		return res, err
	}
	in, err := json.Marshal(j)
	if err != nil {
		return res, err
	}
	cmd := exec.Command(exe, "worker")
	cmd.Stdin, cmd.Stderr = bytes.NewReader(in), os.Stderr
	data, err := cmd.Output()
	if err != nil {
		return res, err
	}
	return res, json.Unmarshal(data, &res)
}

func worker() error {
	var j job
	if err := json.NewDecoder(os.Stdin).Decode(&j); err != nil {
		return err
	}
	// The native libraries abort on a missing file: say which one instead.
	for _, p := range []string{j.ASR.Model, j.ASR.VADModel, j.ASR.Encoder, j.ASR.Decoder, j.ASR.Joiner, j.ASR.Tokens} {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err != nil {
			return err
		}
	}
	started := time.Now()
	asr, err := ai.NewTranscriber(j.ASR, j.Threads)
	if err != nil {
		return err
	}
	defer asr.Close()
	res := result{LoadSeconds: time.Since(started).Seconds()}
	for i := -1; i < len(j.Clips); i++ {
		c := j.Clips[max(i, 0)] // the first one twice: the first call also warms up
		data, err := os.ReadFile(c.Path)
		if err != nil {
			return err
		}
		samples, rate, err := audio.DecodeAudio(data, ai.MaxAudioSeconds)
		if err != nil {
			return fmt.Errorf("%s: %w", c.Path, err)
		}
		cpu, started := cpuSeconds(), time.Now()
		text, err := asr.TranscribeSamples(context.Background(), samples, rate, ai.JobOptions{})
		if err != nil {
			return fmt.Errorf("%s: %w", c.Path, err)
		}
		if i < 0 {
			continue
		}
		res.Millis = append(res.Millis, time.Since(started).Seconds()*1000)
		res.CPUSeconds += cpuSeconds() - cpu
		res.AudioSeconds += float64(len(samples)) / float64(rate)
		res.Texts = append(res.Texts, strings.TrimSpace(text))
	}
	res.PeakMiB = peakMiB()
	return json.NewEncoder(os.Stdout).Encode(res)
}

func cpuSeconds() float64 {
	var r syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &r) != nil {
		return 0
	}
	return time.Duration(r.Utime.Nano() + r.Stime.Nano()).Seconds()
}

func peakMiB() int {
	data, _ := os.ReadFile("/proc/self/status")
	for line := range strings.Lines(string(data)) {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "VmHWM:" {
			kib, _ := strconv.Atoi(f[1])
			return kib / 1024
		}
	}
	return 0
}

func row(engine string, threads int, clips []clip, res result, phrases []string) string {
	ms := slices.Clone(res.Millis)
	sort.Float64s(ms)
	wer, heard := "-", "-"
	var wrong, total, empty, wakes int
	for i, text := range res.Texts {
		if len(wakematch.Words(text)) == 0 {
			empty++
		}
		if clips[i].Text != "" {
			said := words(clips[i].Text)
			wrong += wordErrors(said, words(text))
			total += len(said)
		}
		// 0.75 is the default kws.verify.min_similarity.
		if len(phrases) > 0 && wakematch.Best(text, phrases, "es").Similarity >= 0.75 {
			wakes++
		}
	}
	if total > 0 {
		wer = fmt.Sprintf("%.1f%%", 100*float64(wrong)/float64(total))
	}
	if len(phrases) > 0 {
		heard = fmt.Sprintf("%d/%d", wakes, len(clips))
	}
	return fmt.Sprintf("| %s | %d | %.0f ms | %.0f ms | %.3f | %d MiB | %.1f s | %s | %d/%d | %s |", engine, threads,
		ms[len(ms)/2], ms[len(ms)*95/100], res.CPUSeconds/res.AudioSeconds, res.PeakMiB, res.LoadSeconds, wer, empty, len(clips), heard)
}

// numbers are the ones short commands have. Some engines write "20", others
// "veinte": neither is an error.
var numbers = strings.Fields("cero uno dos tres cuatro cinco seis siete ocho nueve diez once doce trece catorce quince " +
	"dieciseis diecisiete dieciocho diecinueve veinte veintiuno veintidos veintitres veinticuatro veinticinco")

func words(text string) []string {
	w := wakematch.Words(text)
	for i := range w {
		if n, err := strconv.Atoi(w[i]); err == nil && n >= 0 && n < len(numbers) {
			w[i] = numbers[n]
		}
	}
	return w
}

// wordErrors is how many words have to be changed, added or left out to make
// heard of said.
func wordErrors(said, heard []string) int {
	row := make([]int, len(heard)+1)
	for j := range row {
		row[j] = j
	}
	for i, s := range said {
		diagonal := row[0]
		row[0] = i + 1
		for j, h := range heard {
			change := diagonal
			if s != h {
				change++
			}
			diagonal = row[j+1]
			row[j+1] = min(change, row[j]+1, diagonal+1)
		}
	}
	return row[len(heard)]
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

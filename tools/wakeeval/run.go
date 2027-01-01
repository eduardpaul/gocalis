package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gocalis/internal/ai"
	"gocalis/internal/audio"
	"gocalis/internal/config"
	"gocalis/internal/session"
	"gocalis/internal/wakeflow"
	"gocalis/internal/wakematch"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

const (
	rate  = 16000
	chunk = 320 // 20 ms, as the transports deliver it

	// The old AutoAsk flow opens capture after the listening chime and
	// auto_ask_capture_delay_seconds (1.5 s), with no wake reply configured.
	oldCaptureOpen = 1800 * time.Millisecond
	// Trailing silence that ends a turn (post_speech_silence_seconds).
	turnSilence = 1500 * time.Millisecond
	// How long an ask waits for speech to start (auto_ask_timeout_seconds).
	onsetTimeout = 10 * time.Second
)

// condition is how the speech reaches the microphone.
type condition struct {
	Name       string
	LevelDBFS  float64 // active speech level at the microphone
	SNRDB      float64 // pink noise below the speech; 0: just a floor
	FloorDBFS  float64
	RT60       float64 // reverberation; 0: none
	DRRDB      float64
	Desciption string
}

var conditions = []condition{
	{Name: "clean", LevelDBFS: -20, FloorDBFS: -70, Desciption: "close talk, quiet room"},
	{Name: "noisy", LevelDBFS: -26, SNRDB: 10, Desciption: "-26 dBFS, pink noise at 10 dB SNR"},
	{Name: "far", LevelDBFS: -38, SNRDB: 15, RT60: 0.5, DRRDB: 0, Desciption: "-38 dBFS, reverb RT60 0.5 s, 15 dB SNR"},
	{Name: "quiet", LevelDBFS: -46, FloorDBFS: -80, Desciption: "-46 dBFS, no AGC, quiet room"},
	{Name: "faint", LevelDBFS: -58, FloorDBFS: -90, Desciption: "-58 dBFS, no AGC, very quiet room"},
}

// stream is one test case: a clip (or two) in a room.
type stream struct {
	Cond    condition
	Kind    string // wake, wake_cmd, near_miss, speech
	Text    string
	Command string
	Voice   int
	Samples []float32
	// Spans in samples.
	WakeEnd    int // where the wake word ends (wake, wake_cmd)
	CmdStart   int // where the command starts (wake: the later clip)
	CmdEnd     int
	SpeechEnds int // where the last speech ends
}

type evalConfig struct {
	corpus, kwsDir, asrDir, vadPath string
	livekit                         string // a LiveKit model, instead of the spotter in kwsDir
	thresholds                      []float64
	workers, asrThreads             int
	vadGain, forced                 bool
	keywordLine, keyword            string
	kinds                           map[string]bool
	limit                           int
	out                             string
	verify                          config.WakeVerifyConfig
}

// detection is one firing of the spotter, judged.
type detection struct {
	At       int
	Verdict  ai.WakeVerdict
	Followed bool
}

// result is what happened to one stream.
type result struct {
	Cond, Kind, Text, Command string
	Voice                     int
	// Detections by spotter threshold.
	Detections map[string][]detection
	// For wake_cmd streams, the command each flow handed on.
	OldCommand, NewCommand, CutCommand string
	NewFollowed                        bool
	// For wake streams: the command after the reply, as the VAD heard it.
	PlainHeard, GainHeard       float64 // fraction of the command's frames called speech
	PlainCutShort, GainCutShort bool    // the turn ended before the command did
	PlainOnset, GainOnset       bool    // speech was heard at all during the command
	Gain                        float64
	VerifyMS                    []float64
	// Forced is the check's verdict on a negative had the spotter fired at
	// the end of its speech: what a more eager spotter would hand it.
	Forced *ai.WakeVerdict `json:",omitempty"`
}

func evaluate(cfg evalConfig) error {
	clips, err := readManifest(cfg.corpus)
	if err != nil {
		return err
	}
	streams := buildStreams(cfg, clips)
	if len(cfg.kinds) > 0 {
		var keep []stream
		for _, s := range streams {
			if cfg.kinds[s.Kind] {
				keep = append(keep, s)
			}
		}
		streams = keep
	}
	if cfg.limit > 0 && len(streams) > cfg.limit {
		rng := rand.New(rand.NewSource(7))
		rng.Shuffle(len(streams), func(i, j int) { streams[i], streams[j] = streams[j], streams[i] })
		streams = streams[:cfg.limit]
	}
	log.Printf("run: %d streams, %d workers, thresholds %v", len(streams), cfg.workers, cfg.thresholds)

	kwFile := filepath.Join(os.TempDir(), "wakeeval-keywords.txt")
	if err := os.WriteFile(kwFile, []byte(cfg.keywordLine+"\n"), 0o644); err != nil {
		return err
	}

	jobs := make(chan *stream)
	results := make(chan result)
	var wg sync.WaitGroup
	for w := 0; w < cfg.workers; w++ {
		wk, err := newWorker(cfg, kwFile)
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
	var all []result
	started := time.Now()
	for r := range results {
		all = append(all, r)
		if len(all)%100 == 0 {
			log.Printf("run: %d/%d (%s)", len(all), len(streams), time.Since(started).Round(time.Second))
		}
	}
	if cfg.out != "" {
		f, err := os.Create(cfg.out)
		if err != nil {
			return err
		}
		enc := json.NewEncoder(f)
		for _, r := range all {
			_ = enc.Encode(r)
		}
		f.Close()
	}
	report(cfg, all)
	return nil
}

func readManifest(dir string) ([]clip, error) {
	f, err := os.Open(filepath.Join(dir, "manifest.jsonl"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var clips []clip
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var c clip
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			return nil, err
		}
		data, err := os.ReadFile(filepath.Join(dir, c.File))
		if err != nil {
			return nil, err
		}
		pcm, _, err := audio.DecodeWAVPCM16(data)
		if err != nil {
			return nil, err
		}
		c.samples = trimSilence(audio.PCM16ToFloat(pcm))
		clips = append(clips, c)
	}
	return clips, sc.Err()
}

// trimSilence drops the TTS's leading and trailing near-silence, so spans
// mark speech.
func trimSilence(x []float32) []float32 {
	peak := 0.0
	for _, v := range x {
		peak = math.Max(peak, math.Abs(float64(v)))
	}
	th := float32(peak * 0.02)
	lo, hi := 0, len(x)
	for lo < hi && x[lo] < th && x[lo] > -th {
		lo++
	}
	for hi > lo && x[hi-1] < th && x[hi-1] > -th {
		hi--
	}
	return x[lo:hi]
}

func buildStreams(cfg evalConfig, clips []clip) []stream {
	byKind := map[string][]clip{}
	cmdByVoice := map[int][]clip{}
	for _, c := range clips {
		byKind[c.Kind] = append(byKind[c.Kind], c)
		if c.Kind == "cmd" {
			cmdByVoice[c.Voice] = append(cmdByVoice[c.Voice], c)
		}
	}
	var out []stream
	for ci, cond := range conditions {
		rng := rand.New(rand.NewSource(int64(1000 + ci)))
		var room []float32
		if cond.RT60 > 0 {
			room = roomImpulse(rng, cond.RT60, cond.DRRDB)
		}
		// place renders speech parts at the condition's level with gaps of
		// silence around them, then adds the noise.
		place := func(parts [][]float32, gaps []float64) ([]float32, []int) {
			var x []float32
			var marks []int
			for i, p := range parts {
				x = append(x, make([]float32, int(gaps[i]*rate))...)
				marks = append(marks, len(x))
				x = append(x, p...)
				marks = append(marks, len(x))
			}
			x = append(x, make([]float32, int(gaps[len(parts)]*rate))...)
			if room != nil {
				x = convolve(x, room)
			}
			var speech []float32
			for i := 0; i < len(marks); i += 2 {
				speech = append(speech, x[marks[i]:marks[i+1]]...)
			}
			g := dbfs(cond.LevelDBFS) / activeRMS(speech)
			x = gain(x, g)
			noiseDB := cond.FloorDBFS
			if cond.SNRDB > 0 {
				noiseDB = cond.LevelDBFS - cond.SNRDB
			}
			noise := pinkNoise(rng, len(x))
			for i := range x {
				x[i] += noise[i] * float32(dbfs(noiseDB))
			}
			return x, marks
		}
		for _, c := range byKind["wake"] {
			cmds := cmdByVoice[c.Voice]
			if len(cmds) == 0 {
				continue // a corpus generated without this voice's commands
			}
			cmd := cmds[rng.Intn(len(cmds))]
			// The command comes 2 s after the wake word: after the reply.
			x, m := place([][]float32{c.samples, cmd.samples}, []float64{1.0, 2.0, 2.5})
			out = append(out, stream{Cond: cond, Kind: "wake", Text: c.Text + " … " + cmd.Text, Command: cmd.Command, Voice: c.Voice,
				Samples: x, WakeEnd: m[1], CmdStart: m[2], CmdEnd: m[3], SpeechEnds: m[3]})
		}
		for _, c := range byKind["wake_cmd"] {
			x, m := place([][]float32{c.samples}, []float64{1.0, 2.5})
			out = append(out, stream{Cond: cond, Kind: "wake_cmd", Text: c.Text, Command: c.Command, Voice: c.Voice,
				Samples: x, CmdEnd: m[1], SpeechEnds: m[1]})
		}
		for _, kind := range []string{"near_miss", "speech"} {
			for _, c := range byKind[kind] {
				x, m := place([][]float32{c.samples}, []float64{1.0, 1.0})
				out = append(out, stream{Cond: cond, Kind: kind, Text: c.Text, Voice: c.Voice, Samples: x, SpeechEnds: m[1]})
			}
		}
	}
	return out
}

// worker holds one copy of every model, for one stream at a time.
type worker struct {
	cfg      evalConfig
	spotters map[string]ai.WakeDetector
	vad      *sherpa.VoiceActivityDetector
	asr      ai.Transcriber
	verifier *ai.WakeVerifier
}

func newWorker(cfg evalConfig, kwFile string) (*worker, error) {
	w := &worker{cfg: cfg, spotters: map[string]ai.WakeDetector{}}
	kws := config.KWSConfig{Enabled: true, Engine: config.WakeEngineLivekit, Model: cfg.livekit, Keyword: cfg.keyword}
	if cfg.livekit == "" {
		kws = config.KWSConfig{Enabled: true, Engine: config.WakeEngineSherpa, Tokens: filepath.Join(cfg.kwsDir, "tokens.txt"), KeywordsFile: kwFile}
		for part, path := range map[string]*string{"encoder": &kws.Encoder, "decoder": &kws.Decoder, "joiner": &kws.Joiner} {
			var err error
			if *path, err = kwsFile(cfg.kwsDir, part); err != nil {
				return nil, err
			}
		}
	}
	for _, th := range cfg.thresholds {
		kws.Threshold = float32(th)
		d, err := ai.NewWakeDetector(kws, 1)
		if err != nil {
			return nil, err
		}
		w.spotters[thName(th)] = d
	}
	// The runtime's VAD (runtime.vadModelConfig).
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
	}, max(cfg.asrThreads, 1))
	if err != nil {
		return nil, err
	}
	w.asr = asr
	w.verifier = ai.NewWakeVerifier(asr, cfg.verify, "es", 10)
	return w, nil
}

func (w *worker) close() {
	for _, d := range w.spotters {
		d.Close()
	}
	sherpa.DeleteVoiceActivityDetector(w.vad)
	w.asr.Close()
}

func thName(th float64) string { return fmt.Sprintf("%.2f", th) }

// spot runs one spotter over the stream as the runtime does: continuously,
// pausing it from each detection until its turn would be decided (the
// verifier's post-roll), then resetting it.
func (w *worker) spot(d ai.WakeDetector, x []float32) []int {
	var hits []int
	pos := 0
	fired := false
	st, err := d.CreateStream(func(string) { fired = true })
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()
	pause := wakeflow.SecondsToSamples(w.cfg.verify.PostRollSeconds) + wakeflow.Samples(wakeflow.FollowWindow)
	for pos+chunk <= len(x) {
		st.AcceptAudio(x[pos : pos+chunk])
		pos += chunk
		if fired {
			fired = false
			hits = append(hits, pos)
			pos += pause - pause%chunk
			st.Reset()
		}
	}
	return hits
}

// vadFlags is the runtime VAD's verdict on every chunk, with the audio it
// hears raised by gain from sample gainFrom on.
func (w *worker) vadFlags(x []float32, gainFrom int, g float64) []bool {
	w.vad.Reset()
	flags := make([]bool, 0, len(x)/chunk)
	var buf []float32
	for pos := 0; pos+chunk <= len(x); pos += chunk {
		heard := x[pos : pos+chunk]
		if g > 1 && pos >= gainFrom {
			buf = audio.Amplify(buf, heard, g)
			heard = buf
		}
		w.vad.AcceptWaveform(heard)
		flags = append(flags, w.vad.IsSpeech())
		for !w.vad.IsEmpty() {
			w.vad.Pop()
		}
	}
	return flags
}

// turnFlags is what the VAD tells a turn the wake word started at sample
// at: with kws.vad_gain, the audio from the detection on raised to the wake
// word's level.
func (w *worker) turnFlags(x []float32, at int, plain []bool) []bool {
	if !w.cfg.vadGain {
		return plain
	}
	pre := x[max(0, at-wakeflow.SecondsToSamples(w.cfg.verify.PreRollSeconds)):at]
	g := wakeflow.WakeGain(pre)
	if g <= 1 {
		return plain
	}
	return w.vadFlags(x, at, g)
}

// endpoint is where a turn listening from sample from (speech already under
// way when started) ends: turnSilence after the last speech, as the ask's
// waitForEndpoint does in wall time.
func endpoint(flags []bool, from int, started bool) (end int, heard bool) {
	last := -1
	if started {
		last = from
	}
	limit := from + int(onsetTimeout.Seconds()*rate)
	for i := from / chunk; i < len(flags); i++ {
		pos := (i + 1) * chunk
		if flags[i] {
			last = pos
			heard = true
		}
		if last < 0 && pos >= limit {
			return pos, heard
		}
		if last >= 0 && pos-last >= wakeflow.Samples(turnSilence) {
			return pos, heard
		}
	}
	return len(flags) * chunk, heard
}

func (w *worker) transcribe(x []float32) string {
	if len(x) == 0 {
		return ""
	}
	text, err := w.asr.TranscribeSamples(context.Background(), x, rate, ai.JobOptions{})
	if err != nil {
		log.Printf("asr: %v", err)
	}
	return text
}

func (w *worker) run(s *stream) result {
	r := result{Cond: s.Cond.Name, Kind: s.Kind, Text: s.Text, Command: s.Command, Voice: s.Voice, Detections: map[string][]detection{}}
	x := s.Samples
	preN := wakeflow.SecondsToSamples(w.cfg.verify.PreRollSeconds)
	postN := wakeflow.SecondsToSamples(w.cfg.verify.PostRollSeconds)
	plain := w.vadFlags(x, 0, 1)
	verdicts := map[int]ai.WakeVerdict{}
	follows := map[int]bool{}

	judge := func(at int) (ai.WakeVerdict, bool) {
		if v, ok := verdicts[at]; ok {
			return v, follows[at]
		}
		pre := x[max(0, at-preN):at]
		window := append(append([]float32(nil), pre...), x[at:min(len(x), at+postN)]...)
		started := time.Now()
		v := w.verifier.Verify(context.Background(), w.cfg.keyword, window)
		r.VerifyMS = append(r.VerifyMS, float64(time.Since(started).Microseconds())/1000)
		verdicts[at] = v

		// The follow capture: the runtime's session, fed what the VAD said,
		// hearing the turn at the wake word's level as kws.vad_gain makes it.
		flags := w.turnFlags(x, at, plain)
		follow := session.New("follow", "eval")
		follow.StartContinuation()
		for pos := at; pos+chunk <= len(x) && follow.Fed() < wakeflow.Samples(wakeflow.FollowWindow); pos += chunk {
			follow.FeedPCM(x[pos:pos+chunk], flags[pos/chunk])
		}
		after, found := ai.StripWake(w.cfg.verify, w.cfg.keyword, v.Transcript, "es")
		follows[at] = wakeflow.SpeechFollows(wakeflow.WakeAudio(pre), follow, found && len(wakematch.Words(after)) > 0)
		return v, follows[at]
	}

	for name, d := range w.spotters {
		for _, at := range w.spot(d, x) {
			v, f := judge(at)
			r.Detections[name] = append(r.Detections[name], detection{At: at, Verdict: v, Followed: f})
		}
	}

	if (s.Kind == "near_miss" || s.Kind == "speech") && w.cfg.forced {
		at := min(len(x), s.SpeechEnds+wakeflow.Samples(150*time.Millisecond))
		window := append([]float32(nil), x[max(0, at-preN):at]...)
		window = append(window, x[at:min(len(x), at+postN)]...)
		v := w.verifier.Verify(context.Background(), w.cfg.keyword, window)
		r.Forced = &v
	}

	// The turn that follows the first detection at the current threshold.
	hits := r.Detections[thName(w.cfg.thresholds[0])]
	if len(hits) == 0 || (s.Kind != "wake" && s.Kind != "wake_cmd") {
		return r
	}
	at := hits[0].At
	pre := x[max(0, at-preN):at]

	switch s.Kind {
	case "wake_cmd":
		r.NewFollowed = hits[0].Followed
		// New: listen on from the detection, transcribe with the pre-roll,
		// keep what follows the wake phrase.
		end, _ := endpoint(w.turnFlags(x, at, plain), at, true)
		full := w.transcribe(append(append([]float32(nil), pre...), x[at:end]...))
		r.NewCommand, _ = ai.StripWake(w.cfg.verify, w.cfg.keyword, full, "es")
		// Cut at the detection (no pre-roll).
		r.CutCommand = w.transcribe(x[at:end])
		// Old: capture opens after the chime and the capture delay.
		open := at + wakeflow.Samples(oldCaptureOpen)
		open -= open % chunk
		if open < len(x) {
			if end, heard := endpoint(plain, open, false); heard {
				r.OldCommand = w.transcribe(x[open:end])
			}
		}
	case "wake":
		// The command after the reply: does the turn's VAD hear it, and does
		// the turn last until it is over? Capture opens as in the old flow.
		open := at + wakeflow.Samples(oldCaptureOpen)
		open -= open % chunk
		r.Gain = wakeflow.WakeGain(pre)
		gained := w.vadFlags(x, at, r.Gain)
		for _, v := range []struct {
			flags      []bool
			heard      *float64
			cut, onset *bool
		}{{plain, &r.PlainHeard, &r.PlainCutShort, &r.PlainOnset}, {gained, &r.GainHeard, &r.GainCutShort, &r.GainOnset}} {
			n, k := 0, 0
			for i := s.CmdStart / chunk; i < s.CmdEnd/chunk && i < len(v.flags); i++ {
				n++
				if v.flags[i] {
					k++
				}
			}
			*v.heard = float64(k) / float64(max(n, 1))
			end, heard := endpoint(v.flags, open, false)
			*v.onset = heard
			*v.cut = !heard || end < s.CmdEnd
		}
	}
	return r
}

// commandScore compares a command handed on with what was asked.
func commandScore(got, want string) (exact, firstWord bool, wer float64) {
	g, w := wakematch.Words(got), wakematch.Words(want)
	if len(w) == 0 {
		return len(g) == 0, true, 0
	}
	exact = strings.Join(g, " ") == strings.Join(w, " ")
	firstWord = len(g) > 0 && wakematch.Similarity(wakematch.Key(g[0], "es"), wakematch.Key(w[0], "es")) >= 0.8
	return exact, firstWord, float64(editDistance(g, w)) / float64(len(w))
}

func editDistance(a, b []string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			c := 1
			if wakematch.Key(a[i-1], "es") == wakematch.Key(b[j-1], "es") {
				c = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
		}
		prev = cur
	}
	return prev[len(b)]
}

func pct(k, n int) string {
	if n == 0 {
		return "   -  "
	}
	return fmt.Sprintf("%5.1f%%", 100*float64(k)/float64(n))
}

func report(cfg evalConfig, all []result) {
	conds := []string{}
	for _, c := range conditions {
		conds = append(conds, c.Name)
	}
	conds = append(conds, "all")
	in := func(r result, c string) bool { return c == "all" || r.Cond == c }

	fmt.Println("\n## Wake word: spotter alone vs spotter + recognizer check")
	for _, th := range cfg.thresholds {
		name := thName(th)
		fmt.Printf("\nSpotter threshold %s\n\n", name)
		fmt.Println("| condition | wake words caught (spotter) | (+ check) | near misses fired (spotter) | (+ check) | other speech fired (spotter) | (+ check) |")
		fmt.Println("|---|---|---|---|---|---|---|")
		for _, c := range conds {
			var pos, posHit, posAcc, nm, nmHit, nmAcc, sp, spHit, spAcc int
			for _, r := range all {
				if !in(r, c) {
					continue
				}
				d := r.Detections[name]
				hit := len(d) > 0
				acc := false
				for _, x := range d {
					acc = acc || x.Verdict.Accepted
				}
				switch r.Kind {
				case "wake", "wake_cmd":
					pos++
					if hit {
						posHit++
						if d[0].Verdict.Accepted {
							posAcc++
						}
					}
				case "near_miss":
					nm++
					if hit {
						nmHit++
					}
					if acc {
						nmAcc++
					}
				case "speech":
					sp++
					if hit {
						spHit++
					}
					if acc {
						spAcc++
					}
				}
			}
			fmt.Printf("| %s | %s (%d/%d) | %s | %s (%d/%d) | %s (%d) | %s (%d/%d) | %s (%d) |\n", c,
				pct(posHit, pos), posHit, pos, pct(posAcc, pos), pct(nmHit, nm), nmHit, nm, pct(nmAcc, nm), nmAcc,
				pct(spHit, sp), spHit, sp, pct(spAcc, sp), spAcc)
		}
	}

	fmt.Println("\nWhy the check refused wake words, and what it heard (first threshold):")
	reasons := map[string]int{}
	var examples []string
	for _, r := range all {
		d := r.Detections[thName(cfg.thresholds[0])]
		if (r.Kind == "wake" || r.Kind == "wake_cmd") && len(d) > 0 && !d[0].Verdict.Accepted {
			reasons[d[0].Verdict.Reason]++
			if len(examples) < 12 {
				examples = append(examples, fmt.Sprintf("  %s/%s v%d: %q -> %s %q (%.2f)", r.Cond, r.Kind, r.Voice, r.Text, d[0].Verdict.Reason, d[0].Verdict.Transcript, d[0].Verdict.Similarity))
			}
		}
	}
	fmt.Println(" ", reasons)
	fmt.Println(strings.Join(examples, "\n"))
	fmt.Println("\nNear misses and speech the check let through (first threshold):")
	n := 0
	for _, r := range all {
		for _, d := range r.Detections[thName(cfg.thresholds[0])] {
			if (r.Kind == "near_miss" || r.Kind == "speech") && d.Verdict.Accepted && n < 12 {
				fmt.Printf("  %s v%d: %q -> heard %q (%q %.2f)\n", r.Cond, r.Voice, r.Text, d.Verdict.Transcript, d.Verdict.Phrase, d.Verdict.Similarity)
				n++
			}
		}
	}

	fmt.Println("\n## One breath: \"<wake word>, <command>\" with no pause")
	fmt.Println("\n| condition | n | taken as one breath | old flow: command exact | first word | WER | cut at detection: exact | first word | WER | new (pre-roll + strip): exact | first word | WER |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, c := range conds {
		var n, fol int
		type acc struct {
			exact, first int
			wer          float64
		}
		var old, cut, nw acc
		add := func(a *acc, got, want string) {
			e, f, w := commandScore(got, want)
			if e {
				a.exact++
			}
			if f {
				a.first++
			}
			a.wer += w
		}
		for _, r := range all {
			if !in(r, c) || r.Kind != "wake_cmd" || len(r.Detections[thName(cfg.thresholds[0])]) == 0 {
				continue
			}
			n++
			if r.NewFollowed {
				fol++
			}
			add(&old, r.OldCommand, r.Command)
			add(&cut, r.CutCommand, r.Command)
			add(&nw, r.NewCommand, r.Command)
		}
		if n == 0 {
			continue
		}
		f := float64(n)
		fmt.Printf("| %s | %d | %s | %s | %s | %.2f | %s | %s | %.2f | %s | %s | %.2f |\n", c, n, pct(fol, n),
			pct(old.exact, n), pct(old.first, n), old.wer/f, pct(cut.exact, n), pct(cut.first, n), cut.wer/f,
			pct(nw.exact, n), pct(nw.first, n), nw.wer/f)
	}
	var wrongFollow, wakeN int
	for _, r := range all {
		if r.Kind == "wake" {
			d := r.Detections[thName(cfg.thresholds[0])]
			if len(d) > 0 {
				wakeN++
				if d[0].Followed {
					wrongFollow++
				}
			}
		}
	}
	fmt.Printf("\nWake word said alone, then a pause: taken as one breath %s (%d/%d) — these would skip the reply wrongly.\n", pct(wrongFollow, wakeN), wrongFollow, wakeN)
	fmt.Println("\nSample commands (new flow):")
	k := 0
	for _, r := range all {
		if r.Kind == "wake_cmd" && r.Cond == "clean" && r.NewCommand != "" && k < 8 {
			fmt.Printf("  want %q | old %q | cut %q | new %q\n", r.Command, r.OldCommand, r.CutCommand, r.NewCommand)
			k++
		}
	}

	fmt.Println("\n## VAD gain: the command said after the reply")
	fmt.Println("\n| condition | n | median gain | command heard (no gain) | (gain) | speech frames found (no gain) | (gain) | turn ended before the command did (no gain) | (gain) |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|")
	for _, c := range conds {
		var n, po, go_, pc, gc int
		var ph, gh float64
		var gains []float64
		for _, r := range all {
			if !in(r, c) || r.Kind != "wake" || len(r.Detections[thName(cfg.thresholds[0])]) == 0 {
				continue
			}
			n++
			gains = append(gains, r.Gain)
			ph += r.PlainHeard
			gh += r.GainHeard
			if r.PlainOnset {
				po++
			}
			if r.GainOnset {
				go_++
			}
			if r.PlainCutShort {
				pc++
			}
			if r.GainCutShort {
				gc++
			}
		}
		if n == 0 {
			continue
		}
		sort.Float64s(gains)
		fmt.Printf("| %s | %d | x%.1f | %s | %s | %.0f%% | %.0f%% | %s | %s |\n", c, n, gains[len(gains)/2], pct(po, n), pct(go_, n),
			100*ph/float64(n), 100*gh/float64(n), pct(pc, n), pct(gc, n))
	}

	fmt.Println("\n## The check alone, on speech that is not the wake word")
	fmt.Println("\nThe check's verdict had the spotter fired at the end of each near miss or sentence: what it would let through from a more eager spotter.")
	fmt.Println("\nA check the recognizer did not finish in time accepts (fail open); those are counted apart, as this harness runs every worker on a shared CPU.")
	fmt.Println("\n| condition | near misses accepted | other speech accepted | failed open |")
	fmt.Println("|---|---|---|---|")
	for _, c := range conds {
		var nm, nmA, sp, spA, open int
		for _, r := range all {
			if !in(r, c) || r.Forced == nil {
				continue
			}
			if r.Forced.Reason == ai.WakeFailOpen {
				open++
				continue
			}
			if r.Kind == "near_miss" {
				nm++
				if r.Forced.Accepted {
					nmA++
				}
			} else {
				sp++
				if r.Forced.Accepted {
					spA++
				}
			}
		}
		if nm+sp > 0 {
			fmt.Printf("| %s | %s (%d/%d) | %s (%d/%d) | %d |\n", c, pct(nmA, nm), nmA, nm, pct(spA, sp), spA, sp, open)
		}
	}
	k = 0
	for _, r := range all {
		if r.Forced != nil && r.Forced.Accepted && r.Forced.Reason != ai.WakeFailOpen && k < 10 {
			fmt.Printf("  accepted %s v%d: %q -> heard %q (%q %.2f)\n", r.Cond, r.Voice, r.Text, r.Forced.Transcript, r.Forced.Phrase, r.Forced.Similarity)
			k++
		}
	}

	var ms []float64
	for _, r := range all {
		ms = append(ms, r.VerifyMS...)
	}
	if len(ms) > 0 {
		sort.Float64s(ms)
		fmt.Printf("\nRecognizer check time (1 thread, %d checks): median %.0f ms, p90 %.0f ms, max %.0f ms\n",
			len(ms), ms[len(ms)/2], ms[len(ms)*9/10], ms[len(ms)-1])
	}
}

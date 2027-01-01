package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"gocalis/internal/config"
	"gocalis/internal/workqueue"
)

const fakeRate = 100

// fakeVoice says a text as one second of audio per word, in one block, as
// Supertonic does: it does not care whether the audio is still wanted.
type fakeVoice struct {
	// starting, when set, gets each text before it is spoken, and holds the
	// worker until it is taken; speaking then holds it until the block may end.
	starting chan string
	speaking chan struct{}
	fail     string // the text that fails

	mu     sync.Mutex
	said   []string
	closed bool
}

func (v *fakeVoice) SampleRate() int { return fakeRate }

func (v *fakeVoice) Generate(text string, emit func([]float32) bool) []float32 {
	if v.starting != nil {
		v.starting <- text
	}
	if v.speaking != nil {
		<-v.speaking
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		panic("the voice was used after Close")
	}
	v.said = append(v.said, text)
	if v.fail != "" && text == v.fail {
		return nil
	}
	samples := make([]float32, fakeRate*len(strings.Fields(text)))
	for i := range samples {
		samples[i] = 0.5
	}
	emit(samples)
	return samples
}

func (v *fakeVoice) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
}

func (v *fakeVoice) texts() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.said)
}

func stream(t *testing.T, syn Synthesizer, ctx context.Context, text string, priority int) AudioStream {
	t.Helper()
	s, err := syn.SynthesizeToStream(ctx, text, JobOptions{Priority: priority})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// readAll reads a stream to its end: how much speech and how much silence it
// had, and its error.
func readAll(ctx context.Context, s AudioStream) (speech, silence int, err error) {
	for {
		chunk, err := s.ReadPCM16(ctx, 64)
		for _, v := range chunk {
			if v == 0 {
				silence++
			} else {
				speech++
			}
		}
		if err == io.EOF {
			return speech, silence, nil
		}
		if err != nil {
			return speech, silence, err
		}
	}
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// sentences returns n sentences of ten words, ten seconds of fakeVoice each.
func sentences(name string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("Frase %s %d%s.", name, i, strings.Repeat(" palabra", 7))
	}
	return out
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out waiting: " + what)
		}
	}
}

func TestFirstSentenceIsHeardBeforeTheSecondIsMade(t *testing.T) {
	voice := &fakeVoice{starting: make(chan string)}
	syn := newSynthesizer(config.TTSConfig{Engine: "vits"}, voice)
	defer syn.Close()
	ctx := testContext(t)
	first := make(chan string, 1)
	go func() { first <- <-voice.starting }()
	s := stream(t, syn, ctx, "La primera frase. La segunda frase.", 0)
	if got := <-first; got != "La primera frase." {
		t.Fatalf("the voice was given %q", got)
	}
	// Nobody takes the second text, so it is not being made.
	for read := 0; read < 3*fakeRate; {
		chunk, err := s.ReadPCM16(ctx, 64)
		if err != nil {
			t.Fatal(err)
		}
		read += len(chunk)
	}
	if got := <-voice.starting; got != "La segunda frase." {
		t.Fatalf("then %q", got)
	}
	if speech, _, err := readAll(ctx, s); err != nil || speech != 3*fakeRate {
		t.Fatalf("the rest: %d, %v", speech, err)
	}
}

func TestPauseBetweenSentences(t *testing.T) {
	for _, tc := range []struct {
		engine string
		pause  int
	}{{"supertonic", fakeRate * 3 / 10}, {"vits", 0}} {
		syn := newSynthesizer(config.TTSConfig{Engine: tc.engine}, &fakeVoice{})
		ctx := testContext(t)
		speech, silence, err := readAll(ctx, stream(t, syn, ctx, "La primera frase. La segunda frase. La tercera frase.", 0))
		if err != nil || speech != 9*fakeRate || silence != 2*tc.pause {
			t.Errorf("%s: speech %d, silence %d, %v; want %d and %d", tc.engine, speech, silence, err, 9*fakeRate, 2*tc.pause)
		}
		syn.Close()
	}
}

// A long reply nobody reads holds neither the worker nor much memory, and goes
// on once it is read.
func TestUnreadStreamHoldsNobody(t *testing.T) {
	voice := &fakeVoice{}
	syn := newSynthesizer(config.TTSConfig{Engine: "vits"}, voice)
	defer syn.Close()
	ctx := testContext(t)
	long := sentences("larga", 6)
	unread := stream(t, syn, ctx, strings.Join(long, " "), 0)
	if speech, _, err := readAll(ctx, stream(t, syn, ctx, "Otra cosa distinta.", 0)); err != nil || speech != 3*fakeRate {
		t.Fatalf("the other stream: %d, %v", speech, err)
	}
	if got := voice.texts(); !slices.Equal(got, []string{long[0], "Otra cosa distinta."}) {
		t.Fatalf("said %q", got)
	}
	if speech, _, err := readAll(ctx, unread); err != nil || speech != 60*fakeRate {
		t.Fatalf("the long one, read at last: %d, %v", speech, err)
	}
}

func TestUrgentWorkGoesBetweenSentences(t *testing.T) {
	voice := &fakeVoice{starting: make(chan string), speaking: make(chan struct{})}
	syn := newSynthesizer(config.TTSConfig{Engine: "vits"}, voice)
	defer syn.Close()
	ctx := testContext(t)
	read := make(chan error, 3)
	say := func(text string, priority int) {
		go func() {
			s, err := syn.SynthesizeToStream(ctx, text, JobOptions{Priority: priority})
			if err == nil {
				_, _, err = readAll(ctx, s)
			}
			read <- err
		}()
	}
	say("La primera frase. La segunda frase.", 0)
	<-voice.starting
	say("Una frase corriente.", 0)
	eventually(t, "one waiting", func() bool { return syn.pq.Len() == 1 })
	say("Una frase urgente.", 10)
	eventually(t, "two waiting", func() bool { return syn.pq.Len() == 2 })
	voice.speaking <- struct{}{}
	// The reply under way goes on before what has its own priority.
	for _, want := range []string{"Una frase urgente.", "La segunda frase.", "Una frase corriente."} {
		if got := <-voice.starting; got != want {
			t.Fatalf("the voice was given %q; want %q", got, want)
		}
		voice.speaking <- struct{}{}
	}
	for range 3 {
		if err := <-read; err != nil {
			t.Fatal(err)
		}
	}
}

func TestFullQueueDoesNotCutAReply(t *testing.T) {
	voice := &fakeVoice{speaking: make(chan struct{})}
	syn := newSynthesizer(config.TTSConfig{Engine: "vits"}, voice)
	defer syn.Close()
	ctx := testContext(t)
	s := stream(t, syn, ctx, "La primera frase. La segunda frase. La tercera frase.", 0)
	// The first sentence is under way, and others fill every place.
	for range maxQueuedJobs {
		go func() { _, _ = syn.SynthesizeToStream(ctx, "Otra cosa distinta.", JobOptions{}) }()
	}
	eventually(t, "a full queue", func() bool { return syn.pq.Len() == maxQueuedJobs })
	if _, err := syn.SynthesizeToStream(ctx, "Una más que no cabe.", JobOptions{}); !errors.Is(err, workqueue.ErrFull) {
		t.Fatalf("one more = %v", err)
	}
	close(voice.speaking)
	if speech, _, err := readAll(ctx, s); err != nil || speech != 9*fakeRate {
		t.Fatalf("the reply: %d, %v", speech, err)
	}
}

func TestCancelledStreamStopsAfterItsSentence(t *testing.T) {
	voice := &fakeVoice{starting: make(chan string), speaking: make(chan struct{})}
	syn := newSynthesizer(config.TTSConfig{Engine: "supertonic"}, voice)
	defer syn.Close()
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(testContext(t))
	got := make(chan AudioStream, 1)
	go func() {
		s, _ := syn.SynthesizeToStream(ctx, "La primera frase. La segunda frase.", JobOptions{})
		got <- s
	}()
	<-voice.starting
	s := <-got
	cancel()
	// Whoever reads it on a context of its own is told too.
	if _, _, err := readAll(testContext(t), s); !errors.Is(err, context.Canceled) {
		t.Fatalf("read = %v", err)
	}
	voice.speaking <- struct{}{}
	// The next text the voice gets is somebody else's.
	go func() { _, _ = syn.SynthesizeToStream(testContext(t), "Otra cosa distinta.", JobOptions{}) }()
	if next := <-voice.starting; next != "Otra cosa distinta." {
		t.Fatalf("the voice went on with %q", next)
	}
	voice.speaking <- struct{}{}
	eventually(t, "the goroutines to be gone", func() bool { return runtime.NumGoroutine() <= before })
}

func TestCloseInTheMiddleOfASentence(t *testing.T) {
	voice := &fakeVoice{starting: make(chan string), speaking: make(chan struct{})}
	syn := newSynthesizer(config.TTSConfig{Engine: "supertonic"}, voice)
	ctx := testContext(t)
	got := make(chan AudioStream, 1)
	go func() {
		s, _ := syn.SynthesizeToStream(ctx, "La primera frase. La segunda frase.", JobOptions{})
		got <- s
	}()
	<-voice.starting
	s := <-got
	closed := make(chan struct{})
	go func() { syn.Close(); close(closed) }()
	if _, _, err := readAll(ctx, s); !errors.Is(err, workqueue.ErrClosed) {
		t.Fatalf("read = %v", err)
	}
	select {
	case <-closed:
		t.Fatal("closed while the voice was in use")
	case <-time.After(20 * time.Millisecond):
	}
	voice.speaking <- struct{}{}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	if got := voice.texts(); len(got) != 1 {
		t.Fatalf("said %q", got)
	}
}

func TestErrorInALaterSentence(t *testing.T) {
	syn := newSynthesizer(config.TTSConfig{Engine: "vits"}, &fakeVoice{fail: "La segunda frase."})
	defer syn.Close()
	ctx := testContext(t)
	speech, _, err := readAll(ctx, stream(t, syn, ctx, "La primera frase. La segunda frase. La tercera frase.", 0))
	if err == nil || speech != 3*fakeRate {
		t.Fatalf("speech %d, %v; want the first sentence, then the error", speech, err)
	}
	// The worker is free for the next one.
	if speech, _, err := readAll(ctx, stream(t, syn, ctx, "Otra cosa distinta.", 0)); err != nil || speech != 3*fakeRate {
		t.Fatalf("the next: %d, %v", speech, err)
	}
}

// A whole text still goes to a file in one piece, and a cached one is played
// from it.
func TestFileAndCacheKeepTheWholeText(t *testing.T) {
	const phrase = "La primera frase. La segunda frase."
	voice := &fakeVoice{}
	cfg := config.TTSConfig{Engine: "supertonic", CacheConfig: config.CacheConfig{Enabled: true, Dir: t.TempDir(), PreGenerate: []string{phrase}}}
	syn := newSynthesizer(cfg, voice)
	defer syn.Close()
	ctx := testContext(t)
	if speech, _, err := readAll(ctx, stream(t, syn, ctx, phrase, 0)); err != nil || speech != 6*fakeRate {
		t.Fatalf("cached: %d, %v", speech, err)
	}
	if err := syn.SynthesizeToFile(ctx, phrase+" Y otra.", t.TempDir()+"/out.wav", JobOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := voice.texts(); !slices.Equal(got, []string{phrase, phrase + " Y otra."}) {
		t.Fatalf("said %q", got)
	}
}

// silentVoice makes no audio of a text without a letter in it, as VITS does.
type silentVoice struct{ fakeVoice }

func (v *silentVoice) Generate(text string, emit func([]float32) bool) []float32 {
	if !strings.ContainsFunc(text, unicode.IsLetter) {
		return []float32{}
	}
	return v.fakeVoice.Generate(text, emit)
}

func TestAPieceWithNothingToPronounceDoesNotEndTheReply(t *testing.T) {
	syn := newSynthesizer(config.TTSConfig{Engine: "vits"}, &silentVoice{})
	defer syn.Close()
	ctx := testContext(t)
	long := strings.TrimSpace(strings.Repeat("palabra ", 37)) + "."
	for text, want := range map[string]int{
		long + "\n\n---": 37, // too long to go with what follows it
		strings.Repeat("=", 2*maxSentence) + "\nHola a todo el mundo.": 5,
	} {
		if speech, _, err := readAll(ctx, stream(t, syn, ctx, text, 0)); err != nil || speech != want*fakeRate {
			t.Errorf("%.20q: speech %d, %v; want %d", text, speech, err, want*fakeRate)
		}
	}
	for _, text := range []string{"😊", strings.Repeat("=", 2*maxSentence)} {
		if _, _, err := readAll(ctx, stream(t, syn, ctx, text, 0)); err == nil {
			t.Errorf("%.20q: nothing was said, and no error", text)
		}
	}
}

// slowVoice takes longer to make its audio than the audio lasts: a word lasts
// 10 ms and takes perWord.
type slowVoice struct {
	mu      sync.Mutex
	said    int
	perWord time.Duration
}

func (v *slowVoice) SampleRate() int { return 16000 }
func (v *slowVoice) Close()          {}
func (v *slowVoice) Generate(text string, emit func([]float32) bool) []float32 {
	words := len(strings.Fields(text))
	time.Sleep(time.Duration(words) * v.perWord)
	v.mu.Lock()
	v.said++
	v.mu.Unlock()
	samples := make([]float32, words*160)
	emit(samples)
	return samples
}

// A voice slower than its own audio starts later, and is not silent between
// two sentences.
func TestASlowVoiceLeavesNoGaps(t *testing.T) {
	const words = 20 // 200 ms a sentence
	text := strings.TrimSpace(strings.Repeat("Otra"+strings.Repeat(" palabra", words-1)+". ", 4))
	for _, c := range []struct {
		name    string
		perWord time.Duration
	}{{"slower than it plays", 15 * time.Millisecond}, {"faster", 2 * time.Millisecond}} {
		t.Run(c.name, func(t *testing.T) {
			voice := &slowVoice{perWord: c.perWord}
			syn := newSynthesizer(config.TTSConfig{Engine: "vits"}, voice)
			defer syn.Close()
			ctx := testContext(t)
			whole := 4 * words * c.perWord
			began := time.Now()
			s := stream(t, syn, ctx, text, 0)
			var played time.Time // when what was read so far is over
			for {
				chunk, err := s.ReadPCM16(ctx, 320)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				if played.IsZero() {
					played = now
					if d := now.Sub(began); d > whole*9/10 {
						t.Errorf("the first audio came after %s, and all of it takes %s", d, whole)
					}
					voice.mu.Lock()
					if c.perWord < 10*time.Millisecond && voice.said > 2 {
						t.Errorf("a fast voice was held back for %d sentences", voice.said)
					}
					voice.mu.Unlock()
				}
				if gap := now.Sub(played); gap > 20*time.Millisecond {
					t.Errorf("silent for %s", gap)
				}
				played = played.Add(time.Duration(len(chunk)) * time.Second / 16000)
				time.Sleep(time.Until(played) - 5*time.Millisecond)
			}
		})
	}
}

// What a slow voice needs ahead may be more than a fast one ever has: the reply
// must start all the same, and one that nobody reads must end.
func TestASlowVoiceGoesPastWhatAFastOneHasAhead(t *testing.T) {
	as := newStreamingAudioStream(fakeRate)
	as.pace.add("0123456789", 20*time.Second, 10) // two seconds for each of audio
	as.current, as.pending = "0123456789", []string{"0123456789", "0123456789"}
	asked := 0
	as.submit = func(string) error { asked++; return nil }
	// 10 s are ready, then 20 s, and a sentence takes 25 s, the spare included.
	for i := 1; i <= 2; i++ {
		as.begin()
		as.push(make([]float32, 10*fakeRate))
		as.spoken(0)
		as.more()
		as.mu.Lock()
		if as.ready() >= as.behind() || asked != i {
			t.Errorf("after sentence %d: %.0f s ready of %.0f, %d more asked for", i, as.ready(), as.behind(), asked)
		}
		as.mu.Unlock()
	}
	as.push(make([]float32, 10*fakeRate))
	as.spoken(0)
	if speech, silence, err := readAll(testContext(t), as); err != nil || speech+silence != 30*fakeRate {
		t.Errorf("read %d, %v", speech+silence, err)
	}
}

package ai

import (
	"context"
	"errors"
	"testing"
	"time"

	"gocalis/internal/config"
)

type fakeTranscriber struct {
	text  string
	err   error
	delay time.Duration
}

func (f *fakeTranscriber) TranscribeSamples(ctx context.Context, _ []float32, _ int, _ JobOptions) (string, error) {
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return f.text, f.err
}
func (f *fakeTranscriber) TranscribeFile(context.Context, string, JobOptions) (string, error) {
	return "", nil
}
func (f *fakeTranscriber) CreateStream() (TranscriptionStream, error) { return nil, nil }
func (f *fakeTranscriber) Close()                                     {}

func verifyConfig() config.WakeVerifyConfig {
	margin := 0.1
	return config.WakeVerifyConfig{
		Enabled:          true,
		Phrases:          map[string][]string{"ALFRED": {"alfred", "alfredo"}},
		Confusables:      []string{"alfombra", "al frente"},
		RejectEmpty:      true,
		MinSimilarity:    0.75,
		ConfusableMargin: &margin,
		TimeoutSeconds:   0.2,
	}
}

func TestWakeVerifierJudgesTheTranscript(t *testing.T) {
	v := NewWakeVerifier(&fakeTranscriber{}, verifyConfig(), "es", 10)
	cases := []struct {
		text     string
		accepted bool
		reason   string
	}{
		{"Alfred.", true, WakeMatch},
		{"Alfredo, ¿qué hora es?", true, WakeMatch},
		{"Alfre, enciende la luz", true, WakeMatch},
		{"Pon la alfombra en el salón.", false, WakeConfusable},
		{"Mira al frente", false, WakeConfusable},
		{"¿Qué tiempo hace mañana?", false, WakeNoMatch},
		{"", false, WakeEmpty},
		{" ... ", false, WakeEmpty},
	}
	for _, c := range cases {
		got := v.Judge("ALFRED", c.text)
		if got.Accepted != c.accepted || got.Reason != c.reason {
			t.Errorf("Judge(%q) = accepted %v (%s, sim %.2f, rival %q %.2f); want %v (%s)",
				c.text, got.Accepted, got.Reason, got.Similarity, got.Rival, got.RivalSimilarity, c.accepted, c.reason)
		}
	}
}

func TestWakeVerifierFailsOpen(t *testing.T) {
	cfg := verifyConfig()
	broken := NewWakeVerifier(&fakeTranscriber{err: errors.New("queue full")}, cfg, "es", 10)
	if got := broken.Verify(context.Background(), "ALFRED", nil); !got.Accepted || got.Reason != WakeFailOpen {
		t.Errorf("a failing recognizer gave %+v; want accepted (fail open)", got)
	}
	slow := NewWakeVerifier(&fakeTranscriber{text: "nada", delay: time.Second}, cfg, "es", 10)
	if got := slow.Verify(context.Background(), "ALFRED", nil); !got.Accepted || got.Reason != WakeFailOpen {
		t.Errorf("a recognizer past the timeout gave %+v; want accepted (fail open)", got)
	}
	var none *WakeVerifier
	if got := none.Verify(context.Background(), "ALFRED", nil); !got.Accepted {
		t.Errorf("a disabled verifier refused: %+v", got)
	}
	cfg.RejectEmpty = false
	if got := NewWakeVerifier(&fakeTranscriber{}, cfg, "es", 10).Judge("ALFRED", ""); !got.Accepted {
		t.Errorf("without reject_empty an empty transcript was refused: %+v", got)
	}
}

func TestWakeVerifierDefaultsToTheKeywordItself(t *testing.T) {
	cfg := verifyConfig()
	cfg.Phrases = nil
	v := NewWakeVerifier(&fakeTranscriber{}, cfg, "es", 10)
	for _, keyword := range []string{"ALFRED", "▁A L F RE D", "alfred"} {
		if got := v.Judge(keyword, "Alfred, ¿estás ahí?"); !got.Accepted {
			t.Errorf("keyword %q not matched by its own text: %+v", keyword, got)
		}
	}
	if got := DefaultWakePhrase("▁HE Y ▁A L F RE D"); got != "hey alfred" {
		t.Errorf("DefaultWakePhrase = %q", got)
	}
	if got := DefaultWakePhrase("OK_ALFRED"); got != "ok alfred" {
		t.Errorf("DefaultWakePhrase = %q", got)
	}
}

func TestStripWakeReturnsTheCommand(t *testing.T) {
	got, ok := StripWake(verifyConfig(), "ALFRED", "Alfredo, enciende la luz de la cocina.", "es")
	if !ok || got != "enciende la luz de la cocina." {
		t.Errorf("StripWake = %q, %v", got, ok)
	}
	// With the check disabled the configured phrases still say where the
	// wake word ends.
	off := verifyConfig()
	off.Enabled = false
	off.Phrases = map[string][]string{"HEY_ALFRED": {"hey alfred", "alfred"}}
	if got, ok := StripWake(off, "HEY_ALFRED", "Alfredo, enciende la luz.", "es"); !ok || got != "enciende la luz." {
		t.Errorf("StripWake with the check off = %q, %v", got, ok)
	}
	if got, ok := StripWake(config.WakeVerifyConfig{}, "ALFRED", "Alfred apaga todo", "es"); !ok || got != "apaga todo" {
		t.Errorf("StripWake with no settings = %q, %v", got, ok)
	}
}

// The NeMo transducer writes capitals and punctuation ("Hey Ambrosio apaga la
// televisión."); the check and the command it passes on work as they do for
// Moonshine's punctuated text.
func TestWakeVerifierReadsCapitalizedPunctuatedTranscripts(t *testing.T) {
	cfg := config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"AMBROSIO": {"hey ambrosio", "ambrosio"}}, Confusables: []string{"ambrosía"}}
	v := NewWakeVerifier(&fakeTranscriber{}, cfg, "es", 10)
	if got := v.Judge("AMBROSIO", "Hey Ambrosio."); !got.Accepted || got.Reason != WakeMatch {
		t.Errorf("Judge(Hey Ambrosio.) = %+v", got)
	}
	if got := v.Judge("AMBROSIO", "¿Me pasas la Ambrosía?"); got.Accepted {
		t.Errorf("Judge(¿Me pasas la Ambrosía?) = %+v", got)
	}
	for text, want := range map[string]string{
		"Hey Ambrosio apaga la televisión.":   "apaga la televisión.",
		"Hey, Ambrosio. ¿Qué hora es?":        "¿Qué hora es?",
		"AMBROSIO, enciende la luz del baño.": "enciende la luz del baño.",
	} {
		if got, ok := StripWake(cfg, "AMBROSIO", text, "es"); !ok || got != want {
			t.Errorf("StripWake(%q) = %q, %v; want %q", text, got, ok, want)
		}
	}
}

func TestNilWakeVerifierAccepts(t *testing.T) {
	var none *WakeVerifier
	if v := none.Judge("ALFRED", "pon la alfombra"); !v.Accepted || v.Reason != WakeFailOpen {
		t.Errorf("nil Judge = %+v", v)
	}
	if v := none.Verify(context.Background(), "ALFRED", nil); !v.Accepted {
		t.Errorf("nil Verify = %+v", v)
	}
	_ = none.Config()
}

func TestConfusableMarginZeroIsKept(t *testing.T) {
	cfg := verifyConfig()
	zero := 0.0
	cfg.ConfusableMargin = &zero
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Margin() != 0 {
		t.Errorf("confusable_margin 0 became %v", cfg.Margin())
	}
	unset := verifyConfig()
	unset.ConfusableMargin = nil
	if err := unset.Normalize(); err != nil || unset.Margin() != 0.1 {
		t.Errorf("unset confusable_margin = %v (%v)", unset.Margin(), err)
	}
}

func TestWakeVerifierFindsPhrasesHoweverTheKeywordIsNamed(t *testing.T) {
	cfg := verifyConfig()
	cfg.Phrases = map[string][]string{"HEY_ALFRED": {"hey alfred", "alfred"}}
	v := NewWakeVerifier(&fakeTranscriber{}, cfg, "es", 10)
	for _, keyword := range []string{"HEY_ALFRED", "HEY ALFRED", "hey alfred", "▁HE Y ▁A L F RE D"} {
		if got := v.Phrases(keyword); len(got) != 2 {
			t.Errorf("Phrases(%q) = %v", keyword, got)
		}
	}
	for _, text := range []string{"Hey Alfred.", "Ey, Alfred, enciende la luz", "Alfred, ¿qué hora es?", "hei alfredo"} {
		if got := v.Judge("HEY_ALFRED", text); !got.Accepted {
			t.Errorf("Judge(%q) refused: %+v", text, got)
		}
	}
	if got, ok := StripWake(cfg, "HEY_ALFRED", "Ey, Alfred, enciende la luz.", "es"); !ok || got != "enciende la luz." {
		t.Errorf("StripWake = %q, %v", got, ok)
	}
}

func TestAConfusableIsNotGocalisSayingTheWakeWord(t *testing.T) {
	cfg := config.WakeVerifyConfig{Enabled: true, Phrases: map[string][]string{"AMBROSIO": {"ambrosio"}}, Confusables: []string{"ambrosía"}}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]bool{
		"La ambrosía es un postre de huevo y leche.": false,
		"Soy Ambrosio.": true,
		"Soy Ambrosio, y la ambrosía es un postre.": true,
		"Enciendo la luz.":                          false,
		"...":                                       false,
		"":                                          false,
	} {
		if got := SaysWake(cfg, "AMBROSIO", text, "es"); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
	// Nothing would refuse it there.
	cfg.Enabled = false
	if !SaysWake(cfg, "AMBROSIO", "La ambrosía es un postre.", "es") {
		t.Error("without the check a confusable has to count")
	}
}

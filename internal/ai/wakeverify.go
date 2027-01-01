package ai

import (
	"context"
	"strings"
	"time"

	"gocalis/internal/config"
	"gocalis/internal/wakematch"
)

// Reasons a WakeVerdict gives.
const (
	// WakeMatch: the recognizer wrote the wake phrase.
	WakeMatch = "match"
	// WakeNoMatch: it wrote something else.
	WakeNoMatch = "no_match"
	// WakeConfusable: it wrote a configured confusable, clearly better than
	// the wake phrase.
	WakeConfusable = "confusable"
	// WakeEmpty: it wrote nothing (noise, music, a cough).
	WakeEmpty = "empty"
	// WakeFailOpen: the check failed or ran out of time, and the detection
	// stands as the spotter reported it.
	WakeFailOpen = "fail_open"
)

// WakeVerdict is the second opinion on one wake word detection.
type WakeVerdict struct {
	Accepted bool
	Reason   string
	// Transcript is what the recognizer wrote for the audio around the
	// detection.
	Transcript string
	// Phrase is the wake phrase it matched best, and Similarity how well.
	Phrase     string
	Similarity float64
	// Rival is the confusable it matched best (when there are any), and
	// RivalSimilarity how well.
	Rival           string
	RivalSimilarity float64
	Elapsed         time.Duration
	Err             error `json:"-"`
}

// WakeVerifier is the wake word's second opinion. The keyword spotter is a
// small model tuned to fire cheaply; this runs the speech recognizer the
// node already has, in the node's own language, over the audio around a
// detection, and keeps the detection only if the text holds the wake phrase.
//
// Every failure accepts the detection (fail open): a recognizer that is
// busy, slow or broken must not leave a device that no longer answers its
// name. Only a recognizer that ran and wrote something else refuses.
type WakeVerifier struct {
	asr      Transcriber
	cfg      config.WakeVerifyConfig
	lang     string
	priority int
}

// NewWakeVerifier returns the verifier for cfg, or nil when it is disabled or
// there is no recognizer. A nil *WakeVerifier accepts everything.
func NewWakeVerifier(asr Transcriber, cfg config.WakeVerifyConfig, lang string, priority int) *WakeVerifier {
	if !cfg.Enabled || asr == nil {
		return nil
	}
	return &WakeVerifier{asr: asr, cfg: cfg, lang: lang, priority: priority}
}

// Config returns the verifier's settings (the zero value for a nil one).
func (v *WakeVerifier) Config() config.WakeVerifyConfig {
	if v == nil {
		return config.WakeVerifyConfig{}
	}
	return v.cfg
}

// Phrases are the ways the recognizer may write keyword.
func (v *WakeVerifier) Phrases(keyword string) []string {
	if v == nil {
		return WakePhrases(config.WakeVerifyConfig{}, keyword)
	}
	return WakePhrases(v.cfg, keyword)
}

// WakePhrases are the ways cfg says the recognizer may write keyword: its
// phrases entry, or the keyword's own words.
func WakePhrases(cfg config.WakeVerifyConfig, keyword string) []string {
	if p, ok := cfg.Phrases[keyword]; ok {
		return p
	}
	// "HEY_ALFRED", "hey alfred" and "▁HE Y ▁A L F RE D" are one keyword.
	want := DefaultWakePhrase(keyword)
	for k, p := range cfg.Phrases {
		if DefaultWakePhrase(k) == want {
			return p
		}
	}
	return []string{DefaultWakePhrase(keyword)}
}

// DefaultWakePhrase is the keyword the spotter reports, as words: "ALFRED"
// and "▁A L F RE D" are both "alfred", "OK_ALFRED" is "ok alfred".
func DefaultWakePhrase(keyword string) string {
	k := keyword
	if strings.Contains(k, "▁") {
		k = strings.ReplaceAll(strings.ReplaceAll(k, " ", ""), "▁", " ")
	}
	k = strings.ReplaceAll(k, "_", " ")
	return strings.ToLower(strings.TrimSpace(k))
}

// Verify transcribes samples (16 kHz mono: the pre-roll before the detection
// and a little after it) and judges whether they hold keyword.
func (v *WakeVerifier) Verify(ctx context.Context, keyword string, samples []float32) WakeVerdict {
	if v == nil {
		return WakeVerdict{Accepted: true, Reason: WakeFailOpen}
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(v.cfg.TimeoutSeconds*float64(time.Second)))
	defer cancel()
	text, err := v.asr.TranscribeSamples(ctx, samples, 16000, JobOptions{Priority: v.priority})
	if err != nil {
		return WakeVerdict{Accepted: true, Reason: WakeFailOpen, Err: err, Elapsed: time.Since(started)}
	}
	verdict := v.Judge(keyword, text)
	verdict.Elapsed = time.Since(started)
	return verdict
}

// Judge decides from the recognizer's text alone. A nil verifier accepts.
func (v *WakeVerifier) Judge(keyword, transcript string) WakeVerdict {
	verdict := WakeVerdict{Transcript: strings.TrimSpace(transcript)}
	if v == nil {
		verdict.Accepted, verdict.Reason = true, WakeFailOpen
		return verdict
	}
	if len(wakematch.Words(transcript)) == 0 {
		verdict.Reason = WakeEmpty
		verdict.Accepted = !v.cfg.RejectEmpty
		return verdict
	}
	wake := wakematch.Best(transcript, v.Phrases(keyword), v.lang)
	verdict.Phrase, verdict.Similarity = wake.Phrase, wake.Similarity
	rival, beaten := confusable(v.cfg, transcript, wake, v.lang)
	verdict.Rival, verdict.RivalSimilarity = rival.Phrase, rival.Similarity
	if beaten {
		verdict.Reason = WakeConfusable
		return verdict
	}
	if wake.Similarity < v.cfg.MinSimilarity {
		verdict.Reason = WakeNoMatch
		return verdict
	}
	verdict.Accepted, verdict.Reason = true, WakeMatch
	return verdict
}

// confusable is the best match of cfg's confusables in text, and whether it
// beats wake, the best one of the wake phrases.
func confusable(cfg config.WakeVerifyConfig, text string, wake wakematch.Match, lang string) (rival wakematch.Match, beaten bool) {
	if len(cfg.Confusables) == 0 {
		return wakematch.Match{}, false
	}
	rival = wakematch.Best(text, cfg.Confusables, lang)
	return rival, rival.Similarity > wake.Similarity+cfg.Margin()
}

// SaysWake tells whether text, something gocalis says, holds keyword's wake
// phrase: as StripWake finds it, and not as one of cfg's confusables ("la
// ambrosía"), which the check refuses when a microphone hears it. Where there is
// no check, a confusable counts.
func SaysWake(cfg config.WakeVerifyConfig, keyword, text, lang string) bool {
	if _, found := StripWake(cfg, keyword, text, lang); !found {
		return false
	}
	_, beaten := confusable(cfg, text, wakematch.Best(text, WakePhrases(cfg, keyword), lang), lang)
	return !cfg.Enabled || !beaten
}

// StripWake returns what transcript says after keyword's wake phrase (the
// command said in one breath with it), and whether the phrase was found, by
// cfg's phrases and min_similarity (0.75 when unset), whether or not the
// check itself is enabled.
func StripWake(cfg config.WakeVerifyConfig, keyword, transcript, lang string) (string, bool) {
	min := cfg.MinSimilarity
	if min <= 0 {
		min = 0.75
	}
	return wakematch.Strip(transcript, WakePhrases(cfg, keyword), lang, min)
}

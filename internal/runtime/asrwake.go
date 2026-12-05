package runtime

import (
	"sort"

	"gocalis/internal/ai"
	"gocalis/internal/audio"
	"gocalis/internal/config"
	"gocalis/internal/wakeflow"
)

// kws.asr_fallback: the recognizer as a second spotter. The keyword spotter
// is an English model on 16 kHz audio; on a narrowband microphone (a Tapo
// camera's 8 kHz G.711) it misses most wake words, while the recognizer, in
// the household's language, still writes them (2026-12-05, the back yard
// camera: the spotter fired on 3 of some 10 "Ambrosio"s, the recognizer wrote
// it in 7 of the 8 utterances). So every
// utterance the node hears while idle with its wake word on, that the spotter
// did not fire on, is transcribed and judged like the second opinion judges a
// detection.

// Utterance cutting: how much audio before the VAD's onset an utterance keeps
// (the VAD reports speech about 0.25 s in, MinSpeechDuration, and the wake
// word's first syllable must not be lost), and the least speech worth a
// recognizer run (a door, a cough).
const (
	asrWakePrePadSeconds    = 0.6
	asrWakeMinSpeechSeconds = 0.3
)

// utteranceCutter cuts the node's idle audio into utterances by the VAD's
// verdict on each chunk. It runs on the audio path only.
type utteranceCutter struct {
	pre        *audio.Ring // the audio before an onset
	prePad     int
	endSilence int // silence that ends an utterance
	maxLen     int // an utterance is cut here, speech or not
	minSpeech  int

	in     bool
	buf    []float32
	silent int // samples since the last speech, inside an utterance
	speech int // samples the VAD called speech, inside an utterance
}

func newUtteranceCutter(endSilenceSeconds, maxSeconds float64) *utteranceCutter {
	prePad := wakeflow.SecondsToSamples(asrWakePrePadSeconds)
	return &utteranceCutter{
		pre:        audio.NewRing(prePad + wakeflow.SecondsToSamples(0.1)),
		prePad:     prePad,
		endSilence: wakeflow.SecondsToSamples(endSilenceSeconds),
		maxLen:     wakeflow.SecondsToSamples(maxSeconds),
		minSpeech:  wakeflow.SecondsToSamples(asrWakeMinSpeechSeconds),
	}
}

// feed takes one chunk and whether the VAD hears speech in it. It returns an
// utterance when one ends (enough silence after it, or maxLen reached), or nil.
func (c *utteranceCutter) feed(samples []float32, speech bool) []float32 {
	if !c.in {
		c.pre.Write(samples)
		if !speech {
			return nil
		}
		// The onset: the pre-pad and this chunk (already in the ring).
		c.in = true
		c.buf = c.pre.Last(c.prePad + len(samples))
		c.silent, c.speech = 0, len(samples)
		return nil
	}
	c.buf = append(c.buf, samples...)
	if speech {
		c.silent = 0
		c.speech += len(samples)
	} else {
		c.silent += len(samples)
	}
	if c.silent < c.endSilence && len(c.buf) < c.maxLen {
		return nil
	}
	out, enough := c.buf, c.speech >= c.minSpeech
	c.reset()
	if !enough {
		return nil
	}
	if len(out) > c.maxLen {
		out = out[:c.maxLen]
	}
	return out
}

// reset drops the utterance under way and the audio before it: the node left
// idle, the spotter fired, or the wake word was switched off.
func (c *utteranceCutter) reset() {
	c.in, c.buf, c.silent, c.speech = false, nil, 0, 0
	c.pre.Reset()
}

// asrWakeMatch looks for a wake phrase in what the recognizer wrote for an
// utterance: every keyword in verify.phrases, judged as the second opinion
// judges (confusables, min_similarity), and only a real match counts: an
// empty text, which the second opinion lets a spotter's detection keep, is
// nothing here. It returns the keyword, what was said after its phrase (a
// command in the same breath, or ""), and the verdict, the best one when
// nothing matched.
func asrWakeMatch(v *ai.WakeVerifier, cfg config.WakeVerifyConfig, transcript, lang string) (string, string, ai.WakeVerdict, bool) {
	keywords := make([]string, 0, len(cfg.Phrases))
	for k := range cfg.Phrases {
		keywords = append(keywords, k)
	}
	sort.Strings(keywords)
	var best ai.WakeVerdict
	for _, k := range keywords {
		verdict := v.Judge(k, transcript)
		if verdict.Reason == ai.WakeMatch {
			command, _ := ai.StripWake(cfg, k, transcript, lang)
			return k, command, verdict, true
		}
		if best.Reason == "" || verdict.Similarity > best.Similarity {
			best = verdict
		}
	}
	return "", "", best, false
}

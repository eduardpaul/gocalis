// Package wakematch decides, from what a speech recognizer wrote, whether a
// stretch of audio held a wake phrase, and where in the text it ends.
//
// It is the text half of the wake word's second opinion (see
// ai.WakeVerifier). The keyword spotter fires on sound; the recognizer writes
// words, and an invented or foreign wake word ("Alfred" said to a Spanish
// recognizer) is written several ways: "Alfred", "Alfredo", "alfre". So words
// are compared by how they sound, not how they are spelled: a phonetic key
// per language, then an edit distance between the phrase and the best run of
// words in the text.
//
// The phrase may be split or merged by the recognizer ("voca lis",
// "alfredenciende" is not handled), so a run of up to one word more than the
// phrase is tried, joined without spaces.
package wakematch

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Match is where one phrase was found in a text.
type Match struct {
	// Phrase is the configured phrase that matched best.
	Phrase string
	// Similarity is 1 for a perfect match and 0 for nothing in common.
	Similarity float64
	// Start and End are word indices into Words(text): the match is
	// Words(text)[Start:End].
	Start, End int
}

// Found reports whether there was any text to match at all.
func (m Match) Found() bool { return m.End > m.Start }

// Words splits text into the words the matcher works on: lower case, without
// accents or punctuation.
func Words(text string) []string {
	return strings.Fields(clean(text))
}

// Best returns the phrase of phrases that the text holds best, and where. An
// empty text or no phrases match nothing (Similarity 0).
func Best(text string, phrases []string, lang string) Match {
	return search(text, phrases, lang, 0)
}

// First returns the earliest place in the text that holds one of phrases at
// least minSimilarity well (the best match starting there), or, when none
// does, the best match anywhere. A wake word is said first: a closer match
// later in the text ("Alfre, llama a Alfredo") is part of the command.
func First(text string, phrases []string, lang string, minSimilarity float64) Match {
	return search(text, phrases, lang, minSimilarity)
}

// search is Best when minSimilarity is 0, and First otherwise.
func search(text string, phrases []string, lang string, minSimilarity float64) Match {
	words := Words(text)
	keys := make([]string, len(words))
	for i, w := range words {
		keys[i] = Key(w, lang)
	}
	type target struct {
		phrase, key string
		maxRun      int
	}
	var targets []target
	for _, phrase := range phrases {
		pw := Words(phrase)
		key := ""
		for _, w := range pw {
			key += Key(w, lang)
		}
		if key != "" {
			targets = append(targets, target{phrase, key, len(pw) + 1})
		}
	}
	var best Match
	for i := range keys {
		var here Match // the best match starting at word i
		for _, t := range targets {
			span := ""
			for k := 1; k <= t.maxRun && i+k <= len(keys); k++ {
				span += keys[i+k-1]
				// Prefer the higher similarity; on a tie the earlier phrase and
				// the shorter run.
				if sim := Similarity(span, t.key); sim > here.Similarity {
					here = Match{Phrase: t.phrase, Similarity: sim, Start: i, End: i + k}
				}
			}
		}
		if minSimilarity > 0 && here.Similarity >= minSimilarity {
			return here
		}
		if here.Similarity > best.Similarity {
			best = here
		}
	}
	return best
}

// Strip returns the words of text after the wake phrase found in it, and
// whether the phrase was found at least minSimilarity well. Words before the
// phrase are dropped too: they were said before the wake word, to someone
// else. Without a match the text is returned unchanged.
func Strip(text string, phrases []string, lang string, minSimilarity float64) (string, bool) {
	m := First(text, phrases, lang, minSimilarity)
	if !m.Found() || m.Similarity < minSimilarity {
		return strings.TrimSpace(text), false
	}
	// Keep the recognizer's own spelling and punctuation for the command by
	// cutting the original text after the End-th word, and drop what separated
	// it from the wake phrase (",", "…", "—"), but not an opening "¿" or "¡".
	return strings.TrimLeftFunc(afterWords(text, m.End), func(r rune) bool {
		return !isWordRune(r) && r != '¿' && r != '¡'
	}), true
}

// afterWords returns the part of text after its first n words, as Words
// counts them (cut where the n-th word ends).
func afterWords(text string, n int) string {
	if n <= 0 {
		return strings.TrimSpace(text)
	}
	count := 0
	inWord := false
	for i, r := range text {
		word := isWordRune(r)
		if !word && inWord && count == n {
			return strings.TrimSpace(text[i:])
		}
		if word && !inWord {
			count++
		}
		inWord = word
	}
	return ""
}

// clean lower-cases text, removes accents and turns everything but letters
// and digits into spaces.
func clean(text string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(strings.ToLower(text)) {
		switch {
		case unicode.Is(unicode.Mn, r):
			// combining accent: drop
		case isWordRune(r):
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// Key is how a word sounds, roughly, in lang: spellings of one sound are
// folded together so that a recognizer's choice between them costs nothing.
// For languages without rules the cleaned word is its own key.
func Key(word string, lang string) string {
	w := strings.Join(Words(word), "")
	switch strings.ToLower(lang) {
	case "es", "spa", "spanish":
		return spanishKey(w)
	default:
		return collapse(w)
	}
}

// spanishKey folds Spanish spellings of one sound: b/v, c/k/q/z/s, ll/y,
// silent h, g/j before e and i, doubled letters.
func spanishKey(w string) string {
	r := []rune(w)
	var out []rune
	for i := 0; i < len(r); i++ {
		c := r[i]
		next := rune(0)
		if i+1 < len(r) {
			next = r[i+1]
		}
		switch c {
		case 'v', 'w':
			out = append(out, 'b')
		case 'z':
			out = append(out, 's')
		case 'x':
			out = append(out, 'k', 's')
		case 'q':
			out = append(out, 'k')
			if next == 'u' {
				i++
			}
		case 'c':
			switch next {
			case 'h':
				out = append(out, 'C') // "ch" is its own sound
				i++
			case 'e', 'i':
				out = append(out, 's')
			default:
				out = append(out, 'k')
			}
		case 'g':
			switch next {
			case 'e', 'i':
				out = append(out, 'j')
			case 'u':
				// "gue"/"gui": the u is silent.
				if i+2 < len(r) && (r[i+2] == 'e' || r[i+2] == 'i') {
					out = append(out, 'g')
					i++
				} else {
					out = append(out, 'g')
				}
			default:
				out = append(out, 'g')
			}
		case 'h':
			// silent (the "ch" case is handled above)
		case 'l':
			if next == 'l' {
				out = append(out, 'y')
				i++
			} else {
				out = append(out, 'l')
			}
		case 'y':
			if next == 0 {
				out = append(out, 'i') // final y is a vowel: "rey"
			} else {
				out = append(out, 'y')
			}
		case 'k':
			out = append(out, 'k')
		default:
			out = append(out, c)
		}
	}
	return collapse(string(out))
}

// collapse removes doubled letters ("rr" -> "r", "ff" -> "f").
func collapse(w string) string {
	var out []rune
	for _, c := range w {
		if n := len(out); n > 0 && out[n-1] == c {
			continue
		}
		out = append(out, c)
	}
	return string(out)
}

// Similarity is 1 minus the edit distance between a and b over the longer
// length: 1 when equal, 0 when nothing lines up.
func Similarity(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	longest := max(len(ra), len(rb))
	if longest == 0 {
		return 0
	}
	return 1 - float64(levenshtein(ra, rb))/float64(longest)
}

func levenshtein(a, b []rune) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

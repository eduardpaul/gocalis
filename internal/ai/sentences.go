package ai

import (
	"slices"
	"strings"
	"unicode"
)

const (
	// minSentence is how many characters a sentence needs to be spoken on its
	// own: a shorter one ("Vale.") goes with the one after it.
	minSentence = 12
	// maxSentence is the longest text given to the voice at once. Supertonic
	// cuts anything longer into blocks itself, and does not stop between them.
	maxSentence = 300
	// shortToken is the longest word before a "." that may be an abbreviation.
	shortToken = 3
)

// splitSentences cuts text into the pieces it is synthesized in: its sentences,
// the tiny ones joined to their neighbour, and none longer than limit
// characters. Nothing is lost or moved; only the white space between two pieces
// goes.
//
// It looks at the form of the text alone, whatever the language. Where it
// cannot tell whether a sentence ends ("Sr. García", "art. 5") it does not cut:
// that costs a longer piece, while a wrong cut is heard as a pause.
func splitSentences(text string, limit int) []string {
	runes := []rune(text)
	var pieces []string
	add := func(piece []rune) {
		s := strings.TrimSpace(string(piece))
		if s != "" {
			pieces = append(pieces, s)
		}
	}
	// cut takes runes[start:end], in parts when it is too long.
	cut := func(start, end int) {
		for start < end && unicode.IsSpace(runes[start]) {
			start++
		}
		for end > start && unicode.IsSpace(runes[end-1]) {
			end--
		}
		for end-start > limit {
			at := start + cutPoint(runes[start:end], limit)
			add(runes[start:at])
			for start = at; start < end && unicode.IsSpace(runes[start]); {
				start++
			}
		}
		add(runes[start:end])
	}

	// A sentence is held until it is known what follows it: a last one too
	// small to stand alone goes with it.
	start, held := 0, -1 // held: where that sentence starts, -1 without one
	for i := 0; i < len(runes); {
		end, ok := sentenceEnd(runes, i)
		if !ok {
			i++
			continue
		}
		i = end
		if tiny(runes[start:end]) {
			continue
		}
		if held >= 0 {
			cut(held, start)
		}
		held, start = start, end
	}
	rest := runes[start:]
	switch {
	case held < 0:
		cut(start, len(runes))
	case tiny(rest) && len(runes)-held <= limit:
		cut(held, len(runes)) // rest may be nothing at all
	default:
		cut(held, start)
		cut(start, len(runes))
	}
	return pieces
}

// tiny tells whether a piece is too little to be spoken on its own. One with
// nothing to pronounce is, whatever its length.
func tiny(piece []rune) bool {
	n := 0
	for _, r := range piece {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n < minSentence || !pronounceable(piece)
}

// pronounceable tells whether a piece has a letter or a digit: a voice may make
// no sound at all of one that has none ("😊", "---").
func pronounceable(piece []rune) bool {
	return slices.ContainsFunc(piece, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// sentenceEnd tells whether a sentence ends at runes[i], with a line break or
// with punctuation, and where what belongs to it is over (closing quotes and
// brackets included).
func sentenceEnd(runes []rune, i int) (end int, ok bool) {
	if runes[i] == '\n' {
		return i + 1, !goesOn(runes[i+1:], false)
	}
	if !endsSentence(runes[i]) {
		return 0, false
	}
	end = i + 1
	for end < len(runes) && endsSentence(runes[end]) {
		end++
	}
	dot := runes[i] == '.' && end == i+1
	for end < len(runes) && closes(runes[end]) {
		end++
	}
	if end == len(runes) {
		return end, true
	}
	// "3.5", "192.168.1.1", "gocalis.local/say?text=hi"
	if !unicode.IsSpace(runes[end]) {
		return 0, false
	}
	// "Sr. García", "EE. UU.": too short a word before the dot to tell.
	if dot {
		token := 0
		for j := i - 1; j >= 0 && (unicode.IsLetter(runes[j]) || unicode.IsDigit(runes[j])); j-- {
			token++
		}
		if token > 0 && token <= shortToken {
			return 0, false
		}
	}
	return end, !goesOn(runes[end:], dot)
}

// goesOn tells whether what follows may still be the same sentence: it starts
// with a lower case letter or, after a dot, with a digit ("aprox. 5").
func goesOn(rest []rune, dot bool) bool {
	for _, r := range rest {
		switch {
		case unicode.IsSpace(r) || unicode.In(r, unicode.Ps, unicode.Pi) || r == '"' || r == '\'' || r == '¿' || r == '¡':
		case dot && unicode.IsDigit(r):
			return true
		default:
			return unicode.IsLower(r)
		}
	}
	return false
}

func endsSentence(r rune) bool { return r == '…' || unicode.Is(unicode.Sentence_Terminal, r) }

func closes(r rune) bool {
	return r == '"' || r == '\'' || unicode.In(r, unicode.Pe, unicode.Pf, unicode.Pi)
}

// cutPoint is where to cut a piece longer than limit: after the last
// punctuation that fits, or at the last space, or else at the limit. The first
// third is left alone, not to leave a crumb.
func cutPoint(piece []rune, limit int) int {
	space, tight := 0, 0
	for i := limit; i > limit/3; i-- {
		pause := unicode.Is(unicode.Terminal_Punctuation, piece[i-1])
		if unicode.IsSpace(piece[i]) {
			if pause {
				return i
			}
			if space == 0 {
				space = i
			}
		} else if pause && tight == 0 && piece[i-1] > unicode.MaxASCII {
			tight = i // a language written without spaces
		}
	}
	if tight > 0 {
		return tight
	}
	if space > 0 {
		return space
	}
	at := limit
	for at > 1 && unicode.IsMark(piece[at]) {
		at-- // an accent stays with its letter
	}
	return at
}

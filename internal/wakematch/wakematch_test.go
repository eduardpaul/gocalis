package wakematch

import "testing"

func TestSpanishKeyFoldsSpellingsOfOneSound(t *testing.T) {
	same := [][2]string{
		{"vocalis", "bocalis"},
		{"vocalis", "bokalis"},
		{"cielo", "sielo"},
		{"queso", "keso"},
		{"llave", "yabe"},
		{"hola", "ola"},
		{"gente", "jente"},
		{"jirafa", "girafa"},
		{"Alfred", "alfred"},
	}
	for _, p := range same {
		if a, b := Key(p[0], "es"), Key(p[1], "es"); a != b {
			t.Errorf("Key(%q)=%q, Key(%q)=%q: want equal", p[0], a, p[1], b)
		}
	}
	if Key("casa", "es") == Key("gasa", "es") {
		t.Error("casa and gasa must stay apart")
	}
}

func TestBestFindsThePhraseAnywhereAndAcrossSplits(t *testing.T) {
	cases := []struct {
		text      string
		phrases   []string
		minSim    float64
		wantStart int
		wantEnd   int
	}{
		{"Alfred, enciende la luz.", []string{"alfred"}, 1, 0, 1},
		{"Alfredo enciende la luz", []string{"alfred"}, 0.8, 0, 1},
		{"oye, Alfred", []string{"alfred"}, 1, 1, 2},
		{"voca lis apaga todo", []string{"vocalis"}, 1, 0, 2},
		{"hola bocalis", []string{"hola vocalis"}, 1, 0, 2},
	}
	for _, c := range cases {
		m := Best(c.text, c.phrases, "es")
		if m.Similarity < c.minSim || m.Start != c.wantStart || m.End != c.wantEnd {
			t.Errorf("Best(%q) = %+v; want sim>=%.2f span [%d,%d)", c.text, m, c.minSim, c.wantStart, c.wantEnd)
		}
	}
}

func TestBestScoresUnrelatedSpeechLow(t *testing.T) {
	for _, text := range []string{"", "pon la mesa por favor", "qué tiempo hace mañana", "al frente"} {
		if m := Best(text, []string{"alfred"}, "es"); m.Similarity >= 0.75 {
			t.Errorf("Best(%q) = %+v: unrelated speech scored as the wake word", text, m)
		}
	}
}

func TestStripKeepsTheCommandAfterThePhrase(t *testing.T) {
	cases := []struct{ text, want string }{
		{"Alfred, enciende la luz del salón.", "enciende la luz del salón."},
		{"Alfredo ¿qué hora es?", "¿qué hora es?"},
		{"eh, Alfred apaga la tele", "apaga la tele"},
		{"Alfred.", ""},
		{"Alfred… enciende la luz", "enciende la luz"},
		{"Alfred — ¡apaga la tele!", "¡apaga la tele!"},
		// The wake word is said first: a closer match later is the command's.
		{"Alfre, llama a Alfredo.", "llama a Alfredo."},
		{"Alfre, dile a Alfred que baje", "dile a Alfred que baje"},
	}
	for _, c := range cases {
		got, ok := Strip(c.text, []string{"alfred"}, "es", 0.7)
		if !ok || got != c.want {
			t.Errorf("Strip(%q) = %q, %v; want %q", c.text, got, ok, c.want)
		}
	}
	if got, ok := Strip("enciende la luz", []string{"alfred"}, "es", 0.7); ok || got != "enciende la luz" {
		t.Errorf("Strip without the phrase = %q, %v; want the text unchanged", got, ok)
	}
}

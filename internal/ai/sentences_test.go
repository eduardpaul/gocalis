package ai

import (
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestSplitSentences(t *testing.T) {
	long := strings.Repeat("palabra ", 60) // 480 characters without punctuation
	for name, tc := range map[string]struct {
		text string
		want []string
	}{
		"sentences": {
			"La puerta está abierta. ¿Quieres que la cierre ahora? ¡Dímelo cuando puedas! Estaré escuchando…",
			[]string{"La puerta está abierta.", "¿Quieres que la cierre ahora?", "¡Dímelo cuando puedas!", "Estaré escuchando…"},
		},
		"closing quotes and brackets": {
			"Dijo «la puerta está abierta.» Luego se marchó (o eso parecía.) Nadie más lo ha visto.",
			[]string{"Dijo «la puerta está abierta.»", "Luego se marchó (o eso parecía.)", "Nadie más lo ha visto."},
		},
		"lines": {
			"Lista de la compra para hoy\nPan integral, leche y huevos\n\nNada más por el momento",
			[]string{"Lista de la compra para hoy", "Pan integral, leche y huevos", "Nada más por el momento"},
		},
		"a wrapped line": {
			"La temperatura del salón es\nde veinte grados ahora mismo.",
			[]string{"La temperatura del salón es\nde veinte grados ahora mismo."},
		},
		"numbers, times and addresses": {
			"Son las 10:30 y hace 3.5 grados en 192.168.1.1 o en https://gocalis.local/say?text=Hola.Adios!x y nada más",
			[]string{"Son las 10:30 y hace 3.5 grados en 192.168.1.1 o en https://gocalis.local/say?text=Hola.Adios!x y nada más"},
		},
		"short words before a dot": {
			"Ha llamado el Sr. García desde EE. UU. Dice que volverá a llamar.",
			[]string{"Ha llamado el Sr. García desde EE. UU. Dice que volverá a llamar."},
		},
		"a small letter or a number after it": {
			"Según el artículo aprox. cinco veces, en la página. 5 de ellas... pero no todas.",
			[]string{"Según el artículo aprox. cinco veces, en la página. 5 de ellas... pero no todas."},
		},
		"tiny ones": {
			"Vale. La luz del patio queda encendida. Adiós.",
			[]string{"Vale. La luz del patio queda encendida. Adiós."},
		},
		"nothing to pronounce": {
			"Primera parte del mensaje.\n------------------------------\nSegunda parte del mensaje.",
			[]string{"Primera parte del mensaje.", "------------------------------\nSegunda parte del mensaje."},
		},
		"no punctuation": {"enciende la luz", []string{"enciende la luz"}},
		"nothing":        {" \n ", nil},
		"too long, at a space": {
			long, []string{strings.TrimSpace(long[:296]), strings.TrimSpace(long[296:])},
		},
		"too long, at a comma": {
			strings.Repeat("a", 150) + ", " + long[:200],
			[]string{strings.Repeat("a", 150) + ",", strings.TrimSpace(long[:200])},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := splitSentences(tc.text, maxSentence); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %q\nwant %q", got, tc.want)
			}
		})
	}
}

func dropSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

// Whatever the text, its pieces are the text, and none is too long.
func FuzzSplitSentences(f *testing.F) {
	for _, s := range []string{
		"Hola. ¿Qué tal? 3.5 y 10:30.\n\nAdiós", strings.Repeat("x", 1000), strings.Repeat("é", 700),
		strings.Repeat("Una frase larga, con comas, ", 40), "。" + strings.Repeat("日本語、", 120), "...\n...", "\"", ".",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if !utf8.ValidString(text) {
			return
		}
		pieces := splitSentences(text, maxSentence)
		if got, want := dropSpace(strings.Join(pieces, "")), dropSpace(text); got != want {
			t.Fatalf("%q became %q", text, pieces)
		}
		for _, p := range pieces {
			if n := utf8.RuneCountInString(p); n == 0 || n > maxSentence {
				t.Fatalf("a piece of %d characters", n)
			}
		}
	})
}

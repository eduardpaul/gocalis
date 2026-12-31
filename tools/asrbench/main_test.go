package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWordErrors(t *testing.T) {
	for _, c := range []struct {
		said, heard string
		want        int
	}{
		{"Baja la temperatura a veinte grados.", "baja la temperatura a 20 grados", 0},
		{"Qué hora es", "", 3},
		{"apaga la luz", "apaga luz", 1},
		{"apaga la luz", "apaga la luz ya", 1},
		{"apaga la luz", "paga la cruz", 2},
	} {
		if got := wordErrors(words(c.said), words(c.heard)); got != c.want {
			t.Errorf("%q heard as %q: %d errors, want %d", c.said, c.heard, got, c.want)
		}
	}
}

func TestFindClips(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{"a.wav": "", "a.txt": "hola\n", "b.ogg": "", "c.wav": "", "d.wav": "", "notes.md": "",
		"manifest.jsonl": `{"file":"c.wav","text":"apaga la luz"}` + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	clips, err := findClips(dir, 0)
	if err != nil || len(clips) != 4 || clips[0].Text != "hola" || clips[1].Text != "" || clips[2].Text != "apaga la luz" {
		t.Fatalf("clips = %+v, %v", clips, err)
	}
	if clips, _ = findClips(dir, 2); len(clips) != 2 || filepath.Base(clips[1].Path) != "c.wav" {
		t.Fatalf("limited = %+v", clips)
	}
	if _, err := findClips(t.TempDir(), 0); err == nil {
		t.Fatal("empty directory accepted")
	}
}

package audio

import (
	"errors"
	"math"
	"os"
	"testing"
)

// The fixtures are 440 Hz tones made with ffmpeg (libopus), like a Telegram
// voice note: tone-mono.ogg 1 s mono, tone-stereo.ogg 0.5 s stereo; amplitude 1/8.
func TestDecodeAudioOggOpus(t *testing.T) {
	for _, tc := range []struct {
		file    string
		seconds float64
	}{{"testdata/tone-mono.ogg", 1}, {"testdata/tone-stereo.ogg", 0.5}} {
		data, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		samples, rate, err := DecodeAudio(data, 120)
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		if rate != 48000 {
			t.Fatalf("%s: rate %d", tc.file, rate)
		}
		if got := float64(len(samples)) / float64(rate); math.Abs(got-tc.seconds) > 0.05 {
			t.Fatalf("%s: %.3f s, want %.1f", tc.file, got, tc.seconds)
		}
		var peak float32
		for _, s := range samples {
			peak = max(peak, float32(math.Abs(float64(s))))
		}
		if peak < 0.05 || peak > 0.2 {
			t.Fatalf("%s: peak %.3f, the tone did not come through", tc.file, peak)
		}
	}
}

func TestDecodeAudioWAV(t *testing.T) {
	pcm := make([]int16, 1600)
	for i := range pcm {
		pcm[i] = int16(10000 * math.Sin(float64(i)/10))
	}
	samples, rate, err := DecodeAudio(EncodeWAVPCM16(pcm, 16000), 120)
	if err != nil || rate != 16000 || len(samples) != len(pcm) {
		t.Fatalf("got %d samples at %d Hz, err %v", len(samples), rate, err)
	}
}

func TestDecodeAudioLimits(t *testing.T) {
	data, err := os.ReadFile("testdata/tone-mono.ogg")
	if err != nil {
		t.Fatal(err)
	}
	// a 1 s note is not refused at 1 s, a 2 s WAV is
	if _, _, err := DecodeAudio(data, 1); err != nil {
		t.Fatalf("1 s at a 1 s limit: %v", err)
	}
	if _, _, err := DecodeAudio(EncodeWAVPCM16(make([]int16, 32000), 16000), 1); !errors.Is(err, ErrTooLong) {
		t.Fatalf("2 s WAV at a 1 s limit: %v", err)
	}
	if _, _, err := DecodeAudio([]byte("ID3\x03 an mp3"), 120); err == nil {
		t.Fatal("an unknown format was accepted")
	}
	if _, _, err := DecodeAudio([]byte("OggS but nothing else"), 120); err == nil {
		t.Fatal("a broken Ogg was accepted")
	}
}

func TestSplitAtPauses(t *testing.T) {
	const rate = 1000 // 20 samples a frame
	tone := func(n int) []float32 {
		s := make([]float32, n)
		for i := range s {
			s[i] = 0.5
		}
		return s
	}
	// 3 s of sound, a 100 ms pause at 3.0–3.1 s, then 7 s more: 10.1 s in all
	rec := append(append(tone(3000), make([]float32, 100)...), tone(7000)...)
	pieces := SplitAtPauses(rec, rate, 4)
	if len(pieces) < 3 {
		t.Fatalf("%d pieces", len(pieces))
	}
	if n := len(pieces[0]); n < 3000 || n > 3100 {
		t.Fatalf("first cut at %d, not in the pause (3000–3100)", n)
	}
	total := 0
	for i, p := range pieces {
		if len(p) > 4*rate {
			t.Fatalf("piece %d: %d samples, longer than 4 s", i, len(p))
		}
		total += len(p)
	}
	if total != len(rec) {
		t.Fatalf("pieces hold %d samples, the recording %d", total, len(rec))
	}
	if got := SplitAtPauses(rec[:4000], rate, 4); len(got) != 1 || len(got[0]) != 4000 {
		t.Fatal("4 s at a 4 s limit was cut")
	}
}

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

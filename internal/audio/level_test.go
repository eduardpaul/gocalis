package audio

import (
	"math"
	"testing"
)

func sine(n int, amp float64) []float32 {
	out := make([]float32, n)
	for i := range out {
		out[i] = float32(amp * math.Sin(2*math.Pi*440*float64(i)/16000))
	}
	return out
}

func TestVADGainRaisesQuietWakeWordsOnly(t *testing.T) {
	target := math.Pow(10, VADLevelDBFS/20)
	// A sine's RMS is amp/sqrt2: pick one 20 dB under the target.
	quiet := sine(16000, target/10*math.Sqrt2)
	if g := VADGain(quiet); math.Abs(g-10) > 0.2 {
		t.Errorf("gain for a wake word 20 dB under target = %.2f, want ~10", g)
	}
	if g := VADGain(sine(16000, 0.5)); g != 1 {
		t.Errorf("gain for a loud wake word = %.2f, want 1 (never lowers)", g)
	}
	if g := VADGain(sine(16000, 1e-5)); g != MaxVADGain {
		t.Errorf("gain for near silence = %.2f, want the cap %v", g, MaxVADGain)
	}
	if g := VADGain(make([]float32, 100)); g != 1 {
		t.Errorf("gain for less than a frame = %.2f, want 1", g)
	}
}

func TestAmplifyClips(t *testing.T) {
	got := Amplify(nil, []float32{0.1, -0.5, 0.9}, 2)
	want := []float32{0.2, -1, 1}
	for i := range want {
		if math.Abs(float64(got[i]-want[i])) > 1e-6 {
			t.Fatalf("Amplify = %v, want %v", got, want)
		}
	}
}

func TestRingKeepsTheMostRecentSamples(t *testing.T) {
	r := NewRing(5)
	if got := r.Last(3); len(got) != 0 {
		t.Fatalf("empty ring Last = %v", got)
	}
	r.Write([]float32{1, 2, 3})
	if got := r.Last(10); !equal(got, []float32{1, 2, 3}) {
		t.Fatalf("Last = %v", got)
	}
	r.Write([]float32{4, 5, 6, 7})
	if got := r.Last(5); !equal(got, []float32{3, 4, 5, 6, 7}) {
		t.Fatalf("wrapped Last = %v", got)
	}
	if got := r.Last(2); !equal(got, []float32{6, 7}) {
		t.Fatalf("Last(2) = %v", got)
	}
	r.Write([]float32{8, 9, 10, 11, 12, 13})
	if got := r.Last(5); !equal(got, []float32{9, 10, 11, 12, 13}) {
		t.Fatalf("overfull Last = %v", got)
	}
	r.Write([]float32{14, 15}) // next lands exactly on the end of the buffer
	r.Write([]float32{16, 17, 18})
	if got := r.Last(5); !equal(got, []float32{14, 15, 16, 17, 18}) {
		t.Fatalf("Last after exact wrap = %v", got)
	}
	r.Reset()
	if got := r.Last(5); len(got) != 0 {
		t.Fatalf("Last after Reset = %v", got)
	}
}

func equal(a, b []float32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

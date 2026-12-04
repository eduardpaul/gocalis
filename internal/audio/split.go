package audio

// SplitAtPauses cuts a long recording into pieces of at most maxSeconds, each
// cut at the quietest 20 ms within the last half of its piece (between
// maxSeconds/2 and maxSeconds), so a cut falls between words when there is a
// pause. Audio no longer than maxSeconds comes back whole. The pieces share
// the samples' backing array.
func SplitAtPauses(samples []float32, rate int, maxSeconds float64) [][]float32 {
	max := int(maxSeconds * float64(rate))
	frame := rate / 50
	if max <= 0 || frame <= 0 || len(samples) <= max {
		return [][]float32{samples}
	}
	var out [][]float32
	for len(samples) > max {
		cut, quietest := max, float32(-1)
		for start := max / 2; start+frame <= max; start += frame {
			var energy float32
			for _, s := range samples[start : start+frame] {
				energy += s * s
			}
			if quietest < 0 || energy <= quietest { // a tie: the later, for longer pieces
				cut, quietest = start+frame/2, energy
			}
		}
		out = append(out, samples[:cut])
		samples = samples[cut:]
	}
	return append(out, samples)
}

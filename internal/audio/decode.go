package audio

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	opus "gopkg.in/hraban/opus.v2"
)

// ErrTooLong is returned by DecodeAudio when the recording is longer than the
// limit it was given. Decoding stops there: a long upload costs no more memory
// than the limit.
var ErrTooLong = errors.New("audio is too long")

// opusRate is the rate libopusfile always decodes at.
const opusRate = 48000

// DecodeAudio decodes an audio file held in memory, as found from its first
// bytes: an uncompressed PCM16 WAV ("RIFF") or Ogg Opus ("OggS", e.g. a
// Telegram voice note). It returns mono float32 samples in [-1, 1] and their
// sample rate; more channels are averaged. A recording longer than maxSeconds
// (when > 0) fails with ErrTooLong.
func DecodeAudio(data []byte, maxSeconds int) ([]float32, int, error) {
	switch {
	case bytes.HasPrefix(data, []byte("RIFF")):
		pcm, rate, err := DecodeWAVPCM16(data)
		if err != nil {
			return nil, 0, err
		}
		if maxSeconds > 0 && len(pcm) > rate*maxSeconds {
			return nil, 0, fmt.Errorf("%w: %.0f s, at most %d s", ErrTooLong, float64(len(pcm))/float64(rate), maxSeconds)
		}
		return PCM16ToFloat(pcm), rate, nil
	case bytes.HasPrefix(data, []byte("OggS")):
		return decodeOggOpus(data, maxSeconds)
	}
	return nil, 0, errors.New("unknown audio format (WAV or Ogg Opus)")
}

func decodeOggOpus(data []byte, maxSeconds int) ([]float32, int, error) {
	channels := opusChannels(data)
	if channels < 1 {
		return nil, 0, errors.New("not an Ogg Opus stream (no OpusHead)")
	}
	s, err := opus.NewStream(bytes.NewReader(data))
	if err != nil {
		return nil, 0, fmt.Errorf("ogg opus: %w", err)
	}
	defer s.Close()

	limit := -1
	if maxSeconds > 0 {
		limit = opusRate * maxSeconds
	}
	var out []float32
	buf := make([]float32, 5760*channels) // 120 ms, opusfile's largest frame
	for {
		n, err := s.ReadFloat32(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 0, fmt.Errorf("ogg opus: %w", err)
		}
		// n is samples per channel, interleaved in buf
		for i := 0; i < n; i++ {
			var sum float32
			for c := 0; c < channels; c++ {
				sum += buf[i*channels+c]
			}
			out = append(out, sum/float32(channels))
		}
		if limit >= 0 && len(out) > limit {
			return nil, 0, fmt.Errorf("%w: more than %d s", ErrTooLong, maxSeconds)
		}
	}
	if len(out) == 0 {
		return nil, 0, errors.New("ogg opus: no audio")
	}
	return out, opusRate, nil
}

// opusChannels reads the channel count from the OpusHead packet, which opens
// the first Ogg page ("OpusHead", version, channel count). 0 when absent.
func opusChannels(data []byte) int {
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	i := bytes.Index(head, []byte("OpusHead"))
	if i < 0 || i+9 >= len(head) {
		return 0
	}
	return int(head[i+9])
}

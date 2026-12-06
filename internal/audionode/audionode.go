// Package audionode defines the AudioNode port: the minimal contract the brain
// needs to drive a physical audio endpoint (speaker + microphone). It decouples
// orchestration from any concrete transport, so WebRTC/go2rtc, a local
// soundcard, or a test stub can all be plugged in behind the same interface.
package audionode

import (
	"context"
	"fmt"
	"io"
)

// PCM16Source yields PCM16 audio in chunks until io.EOF. It is the pull-based
// contract a node uses to play audio incrementally (e.g. streamed straight from
// the TTS engine as it is synthesized). The ai.AudioStream satisfies it.
type PCM16Source interface {
	// SampleRate returns the sample rate of the produced PCM16 samples.
	SampleRate() int

	// ReadPCM16 returns the next chunk of up to chunkSize samples, or io.EOF
	// once the source is exhausted.
	ReadPCM16(ctx context.Context, chunkSize int) ([]int16, error)
}

// AudioNode is a bidirectional audio endpoint: it plays PCM16 audio to a device
// and delivers captured microphone audio (mono float32 in [-1, 1]) via a callback.
type AudioNode interface {
	// Connect establishes the transport and begins streaming. It returns once the
	// endpoint is ready or the context is cancelled.
	Connect(ctx context.Context) error

	// Play sends PCM16 samples (at sampleRate) to the device output, blocking
	// until the audio has been streamed or ctx is cancelled.
	Play(ctx context.Context, pcm16 []int16, sampleRate int) error

	// PlayStream plays PCM16 audio pulled incrementally from src until io.EOF,
	// letting playback begin before synthesis completes. It blocks until all
	// audio has been streamed or ctx is cancelled.
	PlayStream(ctx context.Context, src PCM16Source) error

	// OnAudio registers the callback invoked for each chunk of captured
	// microphone audio.
	OnAudio(callback func(samples []float32))

	// Close tears down capture and waits until all microphone callbacks finish.
	// The owner must cancel and join turns before closing their transport.
	Close() error
}

// OnDemand is implemented by the audio node of an endpoint that is connected
// only while something uses it (an rtc_stream node with autowake: false), as
// opposed to one connected from start to shutdown. The brain holds such a node
// for every turn on it (speech, a clip, an ask, an intercom call): the node is
// connected before the turn starts and stays connected until the turn is over,
// then for the node's idle timeout. A node that is always connected may
// implement it too and return at once.
type OnDemand interface {
	// EnsureReady connects the node unless it is connected already, waits
	// (bounded by the node's own ready timeout, or ctx) until audio can flow
	// both ways, and holds the connection until release is called. It fails
	// with a clear error when the node cannot be connected. Concurrent calls
	// share one connect.
	EnsureReady(ctx context.Context) (release func(), err error)
}

// SliceSource reads immutable PCM clips without copying the complete recording.
type SliceSource struct {
	samples      []int16
	rate, offset int
}

func NewSliceSource(samples []int16, rate int) *SliceSource {
	return &SliceSource{samples: samples, rate: rate}
}
func (s *SliceSource) SampleRate() int { return s.rate }
func (s *SliceSource) ReadPCM16(ctx context.Context, size int) ([]int16, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if size <= 0 {
		return nil, fmt.Errorf("chunk size must be positive")
	}
	if s.offset == len(s.samples) {
		return nil, io.EOF
	}
	end := min(len(s.samples), s.offset+size)
	chunk := s.samples[s.offset:end]
	s.offset = end
	return chunk, nil
}

// EchoFree is implemented by the audio node of an endpoint whose capture never
// carries what gocalis plays on it: the far side cancels its own echo, or the
// transport sends each member only the others (a conference). Such a node is
// listened to while it plays (full duplex), and what it captures right after
// an intercom call is not held back as the call's echo. A node that does not
// implement it is taken to hear itself, unless its configuration says
// otherwise (rtc_stream.echo_cancellation).
type EchoFree interface {
	EchoFree() bool
}

// IsEchoFree tells whether the node declares its capture free of its own
// playback.
func IsEchoFree(n AudioNode) bool {
	e, ok := n.(EchoFree)
	return ok && e.EchoFree()
}

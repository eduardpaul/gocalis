package localaudio

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"gocalis/internal/audionode"
	"gocalis/internal/config"
)

// The microphone is opened again when arecord stops (the USB speakerphone dropped off the bus
// and came back, 2026-12-14): first after reopenMin, then twice as long each time up to
// reopenMax; a capture that ran stableAfter starts again from reopenMin. Variables for the tests.
var (
	recordCommand = "arecord"
	playCommand   = "aplay"
	reopenMin     = time.Second
	reopenMax     = 10 * time.Second
	stableAfter   = 30 * time.Second
)

// What was handed over and not heard yet plays on after a change of level, such
// as music getting quieter for a voice: what aplay has in its own buffer, and
// what waits in the pipe to it. The pipe takes 64 KB, over a second of a voice,
// and cannot be made smaller than a page (16 KB on a Raspberry Pi 5), so it is
// not filled.
const (
	playBuffer = 80 * time.Millisecond
	pipeAhead  = 60 * time.Millisecond
	pipePoll   = 5 * time.Millisecond
)

// unread is how many bytes the pipe holds.
func unread(w *os.File) int {
	n := 0
	if conn, err := w.SyscallConn(); err == nil {
		_ = conn.Control(func(fd uintptr) { n, _ = unix.IoctlGetInt(int(fd), unix.TIOCINQ) })
	}
	return n
}

// LocalAudioNode implements audionode.AudioNode by running arecord and aplay subprocesses.
type LocalAudioNode struct {
	nodeCfg   config.NodeConfig
	onAudioCb func([]float32)
	recordCmd *exec.Cmd
	recordOut io.ReadCloser
	mu        sync.Mutex
	running   bool
	closed    bool
	cancel    context.CancelFunc
	done      chan struct{}
}

// New creates a new LocalAudioNode.
func New(nodeCfg config.NodeConfig) *LocalAudioNode {
	return &LocalAudioNode{
		nodeCfg: nodeCfg,
	}
}

// resolveALSADevice parses aplay -l or arecord -l to find the card shortname matching deviceStr;
// "default" when none matches.
func resolveALSADevice(ctx context.Context, deviceStr string, isCapture bool) string {
	device, _ := findALSADevice(ctx, deviceStr, isCapture)
	return device
}

// findALSADevice is resolveALSADevice that also says whether the card asked for was found (an
// empty or "default" deviceStr is always found).
func findALSADevice(ctx context.Context, deviceStr string, isCapture bool) (string, bool) {
	if deviceStr == "" || strings.ToLower(deviceStr) == "default" {
		return "default", true
	}

	cmdName := "aplay"
	if isCapture {
		cmdName = recordCommand
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, cmdName, "-l").Output()
	if err != nil {
		return "default", false
	}

	// Format: card <num>: <shortname> [<longname>], device <dev>...
	re := regexp.MustCompile(`card\s+(\d+):\s+([^\s\[]+)\s+\[([^\]]+)\]`)
	lines := strings.Split(string(out), "\n")
	for _, line := range lines {
		matches := re.FindStringSubmatch(line)
		if len(matches) >= 4 {
			num := matches[1]
			shortname := matches[2]
			longname := matches[3]

			if strings.Contains(strings.ToLower(shortname), strings.ToLower(deviceStr)) ||
				strings.Contains(strings.ToLower(longname), strings.ToLower(deviceStr)) ||
				strings.Contains(strings.ToLower(num), strings.ToLower(deviceStr)) {
				return fmt.Sprintf("plughw:%s", shortname), true
			}
		}
	}

	return "default", false
}

// Connect implements audionode.AudioNode.
func (l *LocalAudioNode) Connect(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return fmt.Errorf("audio node is closed")
	}
	if l.running {
		return nil
	}

	ctx, cancel := context.WithCancel(ctx)
	device := resolveALSADevice(ctx, l.nodeCfg.Audio.InputDeviceIndex, true)
	cmd, stdout, err := l.startRecord(ctx, device)
	if err != nil {
		cancel()
		return err
	}

	l.running = true
	l.cancel = cancel
	l.done = make(chan struct{})

	// Read audio in a background goroutine, opening the microphone again whenever arecord stops
	go l.capture(ctx, cmd, stdout, l.done)

	return nil
}

// startRecord starts arecord on device and keeps it as the node's current capture.
func (l *LocalAudioNode) startRecord(ctx context.Context, device string) (*exec.Cmd, io.ReadCloser, error) {
	sampleRate := l.nodeCfg.Audio.SampleRate
	if sampleRate <= 0 {
		sampleRate = 16000
	}

	log.Printf("[LocalAudioNode:%s] Starting arecord on device %s (sample rate: %d)...\n", l.nodeCfg.NodeID, device, sampleRate)

	// arecord -t raw -f S16_LE -r <rate> -c 1 -D <device>
	cmd := exec.CommandContext(ctx, recordCommand,
		"-t", "raw",
		"-f", "S16_LE",
		"-r", fmt.Sprintf("%d", sampleRate),
		"-c", "1",
		"-D", device,
	)

	cmd.Stderr = os.Stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create arecord stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		return nil, nil, fmt.Errorf("failed to start arecord: %w", err)
	}

	l.recordCmd = cmd
	l.recordOut = stdout
	return cmd, stdout, nil
}

// capture reads the microphone until the node is closed: when arecord stops by itself (the device
// gone: "read error: No such device"), it is started again once the card is there.
func (l *LocalAudioNode) capture(ctx context.Context, cmd *exec.Cmd, out io.ReadCloser, done chan struct{}) {
	defer close(done)
	defer func() { l.mu.Lock(); l.running = false; l.mu.Unlock() }()

	delay := reopenMin
	for {
		started := time.Now()
		why := l.readLoop(cmd, out)
		if !l.capturing(ctx) {
			return
		}
		if time.Since(started) >= stableAfter {
			delay = reopenMin
		}
		log.Printf("[LocalAudioNode:%s] arecord stopped (%s); opening the microphone again\n", l.nodeCfg.NodeID, why)

		for tries := 1; ; tries++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			wait := delay
			delay = min(delay*2, reopenMax)
			say := tries <= 5 || tries%30 == 0 // not every 10 s for hours while the card is gone

			device, found := findALSADevice(ctx, l.nodeCfg.Audio.InputDeviceIndex, true)
			if !found {
				if say {
					log.Printf("[LocalAudioNode:%s] the input device %q is not there (try %d, after %s); trying again\n", l.nodeCfg.NodeID, l.nodeCfg.Audio.InputDeviceIndex, tries, wait)
				}
				continue
			}
			l.mu.Lock()
			if !l.running || l.closed {
				l.mu.Unlock()
				return
			}
			var err error
			cmd, out, err = l.startRecord(ctx, device)
			l.mu.Unlock()
			if err == nil {
				log.Printf("[LocalAudioNode:%s] microphone open again (try %d)\n", l.nodeCfg.NodeID, tries)
				break
			}
			if say {
				log.Printf("[LocalAudioNode:%s] could not open the microphone (try %d): %v\n", l.nodeCfg.NodeID, tries, err)
			}
		}
	}
}

// capturing: the node still wants the microphone (not closed).
func (l *LocalAudioNode) capturing(ctx context.Context) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.running && !l.closed && ctx.Err() == nil
}

// readLoop passes the audio of one arecord run to the callback until it ends; it says why.
func (l *LocalAudioNode) readLoop(cmd *exec.Cmd, out io.ReadCloser) string {
	// 20ms chunk size in samples.
	// At 16000Hz, 20ms is 320 samples. Each sample is 2 bytes (int16).
	chunkSamples := 320
	byteBuf := make([]byte, chunkSamples*2)
	why := "end of its output"

	for {
		l.mu.Lock()
		if !l.running {
			l.mu.Unlock()
			break
		}
		l.mu.Unlock()

		if out == nil {
			break
		}

		_, err := io.ReadFull(out, byteBuf)
		if err != nil {
			if err != io.EOF && err != io.ErrUnexpectedEOF {
				log.Printf("[LocalAudioNode] Read error: %v\n", err)
				why = err.Error()
			}
			break
		}

		// Convert bytes to float32 samples in range [-1.0, 1.0]
		floatSamples := make([]float32, chunkSamples)
		for i := 0; i < chunkSamples; i++ {
			rawSample := int16(binary.LittleEndian.Uint16(byteBuf[i*2 : (i+1)*2]))
			floatSamples[i] = float32(rawSample) / 32767.0
		}

		// Apply gain if configured
		gain := l.nodeCfg.Audio.Gain
		if gain > 0 && gain != 1.0 {
			for i := range floatSamples {
				floatSamples[i] *= gain
				if floatSamples[i] > 1.0 {
					floatSamples[i] = 1.0
				} else if floatSamples[i] < -1.0 {
					floatSamples[i] = -1.0
				}
			}
		}

		l.mu.Lock()
		cb := l.onAudioCb
		l.mu.Unlock()

		if cb != nil {
			cb(floatSamples)
		}
	}
	_ = out.Close()
	if err := cmd.Wait(); err != nil {
		why = fmt.Sprintf("%s, %v", why, err)
	}
	return why
}

// PlayStream implements audionode.AudioNode.
func (l *LocalAudioNode) PlayStream(ctx context.Context, src audionode.PCM16Source) error {
	l.mu.Lock()
	closed := l.closed
	l.mu.Unlock()
	if closed {
		return fmt.Errorf("audio node is closed")
	}
	device := resolveALSADevice(ctx, l.nodeCfg.Audio.OutputDeviceIndex, false)
	sampleRate := src.SampleRate()
	log.Printf("[LocalAudioNode:%s] Playing stream on device %s via aplay...\n", l.nodeCfg.NodeID, device)

	cmd := exec.CommandContext(ctx, playCommand,
		"--buffer-time", strconv.FormatInt(playBuffer.Microseconds(), 10),
		"-t", "raw",
		"-f", "S16_LE",
		"-r", fmt.Sprintf("%d", sampleRate),
		"-c", "1",
		"-D", device,
	)

	cmd.Stderr = os.Stderr

	out, stdin, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("failed to create aplay stdin pipe: %w", err)
	}
	cmd.Stdin = out
	err = cmd.Start()
	_ = out.Close()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("failed to start aplay: %w", err)
	}

	defer stdin.Close()
	exited := make(chan struct{})
	var exit error
	go func() { exit = cmd.Wait(); close(exited) }()
	defer func() { _ = cmd.Process.Kill(); <-exited }()

	ahead := int(pipeAhead*time.Duration(sampleRate)/time.Second) * 2
	room := time.NewTicker(pipePoll)
	defer room.Stop()
	chunkSize := 1024
	byteBuf := make([]byte, chunkSize*2)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		chunk, readErr := src.ReadPCM16(ctx, chunkSize)
		if len(chunk) > 0 {
			for i, value := range chunk {
				binary.LittleEndian.PutUint16(byteBuf[i*2:], uint16(value))
			}
			for unread(stdin) > ahead {
				select {
				case <-room.C:
				case <-exited:
					return fmt.Errorf("aplay ended: %w", errors.Join(ctx.Err(), exit))
				}
			}
			if _, err := stdin.Write(byteBuf[:len(chunk)*2]); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	_ = stdin.Close()
	<-exited
	if exit != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("aplay failed: %w", exit)
	}

	return nil
}

// OnAudio implements audionode.AudioNode.
func (l *LocalAudioNode) OnAudio(callback func(samples []float32)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onAudioCb = callback
}

// Close implements audionode.AudioNode.
func (l *LocalAudioNode) Close() error {
	l.mu.Lock()
	l.closed = true
	l.running = false
	if l.cancel != nil {
		l.cancel()
	}
	if l.recordOut != nil {
		_ = l.recordOut.Close()
	}
	done := l.done
	l.mu.Unlock()
	if done != nil {
		<-done
	}
	return nil
}

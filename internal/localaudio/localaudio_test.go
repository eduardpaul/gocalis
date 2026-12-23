package localaudio

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gocalis/internal/config"
)

// A fake arecord: `-l` lists the S330 while $DIR/present exists; a capture writes its arguments to
// $DIR/run<n>. The first capture sends 3 chunks, takes the card away and fails as arecord did on
// 2026-12-14 («read error: No such device»); the next ones send 2 chunks and keep running.
const fakeArecord = `#!/bin/sh
DIR="$(dirname "$0")"
if [ "$1" = "-l" ]; then
  [ -f "$DIR/present" ] && echo 'card 2: S330 [Anker PowerConf S330], device 0: USB Audio [USB Audio]'
  exit 0
fi
n=$(ls "$DIR" | grep -c '^run')
n=$((n + 1))
echo "$@" > "$DIR/run$n"
if [ "$n" = 1 ]; then
  head -c 1920 /dev/zero
  rm -f "$DIR/present"
  echo "arecord: pcm_read:2221: read error: No such device" >&2
  exit 1
fi
head -c 1280 /dev/zero
exec sleep 60
`

func TestMicrophoneOpensAgainWhenTheCardComesBack(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "arecord")
	if err := os.WriteFile(script, []byte(fakeArecord), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "present"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer func(c string, a, b time.Duration) { recordCommand, reopenMin, reopenMax = c, a, b }(recordCommand, reopenMin, reopenMax)
	recordCommand, reopenMin, reopenMax = script, 20*time.Millisecond, 40*time.Millisecond

	node := New(config.NodeConfig{NodeID: "living_room", Audio: config.AudioConfig{InputDeviceIndex: "S330", SampleRate: 16000}})
	var chunks atomic.Int32
	node.OnAudio(func([]float32) { chunks.Add(1) })
	if err := node.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer node.Close()

	runs := func() int { m, _ := filepath.Glob(filepath.Join(dir, "run*")); return len(m) }
	waitFor(t, "the first capture to end", func() bool { return chunks.Load() == 3 && runs() == 1 })
	time.Sleep(200 * time.Millisecond) // several tries while the card is gone
	if runs() != 1 {
		t.Fatalf("arecord started %d times while the card was gone (on ALSA's default?)", runs())
	}

	if err := os.WriteFile(filepath.Join(dir, "present"), nil, 0o644); err != nil { // plugged back in
		t.Fatal(err)
	}
	waitFor(t, "the microphone to open again", func() bool { return chunks.Load() == 5 && runs() == 2 })
	args, _ := os.ReadFile(filepath.Join(dir, "run2"))
	if !strings.Contains(string(args), "-D plughw:S330") {
		t.Fatalf("reopened with %q, want the S330", args)
	}

	done := make(chan struct{})
	go func() { _ = node.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not stop the capture")
	}
	time.Sleep(100 * time.Millisecond)
	if runs() != 2 {
		t.Fatalf("arecord started again after Close (%d runs)", runs())
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

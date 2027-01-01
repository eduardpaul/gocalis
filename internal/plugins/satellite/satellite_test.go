package satellite

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"net/http"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gopkg.in/yaml.v3"

	"gocalis/internal/audionode"
	"gocalis/internal/brain"
	"gocalis/internal/config"
	"gocalis/internal/focus"
	"gocalis/internal/plugin"
	"gocalis/internal/protocol"
	"gocalis/internal/runtime"
)

const token = "a-test-token"

func settings(t *testing.T, text string) config.PluginConfig {
	t.Helper()
	cfg := config.PluginConfig{ID: "kitchen", Type: "satellite"}
	if err := yaml.Unmarshal([]byte(text), &cfg.Settings); err != nil {
		t.Fatal(err)
	}
	cfg.Settings = *cfg.Settings.Content[0]
	return cfg
}

// rig is a running plugin and what became of its node.
type rig struct {
	*Plugin
	url  string
	stop func()

	mu             sync.Mutex
	added, removed int
}

func (r *rig) counts() (added, removed int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.added, r.removed
}

func start(t *testing.T, addNode func(audionode.AudioNode) (func(), error)) *rig {
	t.Helper()
	r := &rig{}
	host := plugin.Host{ID: "kitchen", AddNode: func(a audionode.AudioNode) (func(), error) {
		remove := func() {}
		if addNode != nil {
			var err error
			if remove, err = addNode(a); err != nil {
				return nil, err
			}
		}
		r.mu.Lock()
		r.added++
		r.mu.Unlock()
		return func() {
			remove()
			r.mu.Lock()
			r.removed++
			r.mu.Unlock()
		}, nil
	}}
	p, err := New(settings(t, "{listen: '127.0.0.1:0', token: "+token+"}"), host)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.serve(ctx, ln) }()
	var once sync.Once
	r.Plugin, r.url = p, "ws://"+ln.Addr().String()
	r.stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Run: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("the plugin did not stop")
			}
		})
	}
	t.Cleanup(r.stop)
	return r
}

// device is the far end: it keeps what it is played, and when it came.
type device struct {
	conn *websocket.Conn
	gone chan struct{}

	mu    sync.Mutex
	heard []int16
	last  time.Time
	signs []string
}

func connect(t *testing.T, r *rig) *device {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(r.url, http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	d := &device{conn: conn, gone: make(chan struct{})}
	t.Cleanup(func() { conn.Close() })
	go func() {
		defer close(d.gone)
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			d.mu.Lock()
			if kind == websocket.TextMessage {
				d.signs = append(d.signs, string(data))
				d.mu.Unlock()
				continue
			}
			for i := 0; i+1 < len(data); i += 2 {
				d.heard = append(d.heard, int16(binary.LittleEndian.Uint16(data[i:])))
			}
			d.last = time.Now()
			d.mu.Unlock()
		}
	}()
	return d
}

func (d *device) say(t *testing.T, value int16) {
	t.Helper()
	data := make([]byte, 2*frameSamples)
	for i := range frameSamples {
		binary.LittleEndian.PutUint16(data[2*i:], uint16(value))
	}
	if err := d.conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
		t.Fatal(err)
	}
}

func (d *device) played() []int16 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int16(nil), d.heard...)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not in time: %s", what)
		}
	}
}

func tone(rate int, d time.Duration) []int16 {
	pcm := make([]int16, int(d.Seconds()*float64(rate)))
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
	}
	return pcm
}

func TestSettings(t *testing.T) {
	for text, valid := range map[string]bool{
		"{listen: ':9095', token: x}":                              true,
		"{listen: '10.0.0.2:9095', token: x, output_gain_db: -12}": true,
		"{listen: '9095', token: x}":                               false,
		"{listen: ':9095'}":                                        false,
		"{listen: ':9095', token: x, output_gain_db: 90}":          false,
		"{listen: ':9095', token: x, volume: 3}":                   false,
	} {
		if _, err := New(settings(t, text), plugin.Host{}); (err == nil) != valid {
			t.Errorf("%s: %v", text, err)
		}
	}
}

// The device says whether it takes its own sound out of its microphone.
func TestEchoFree(t *testing.T) {
	for text, want := range map[string]bool{
		"{listen: ':9095', token: x}":                  false,
		"{listen: ':9095', token: x, echo_free: true}": true,
	} {
		p, err := New(settings(t, text), plugin.Host{})
		if err != nil {
			t.Fatal(err)
		}
		if got := audionode.IsEchoFree(p); got != want {
			t.Errorf("%s: echo free = %v", text, got)
		}
	}
}

func TestRefusesAWrongToken(t *testing.T) {
	r := start(t, nil)
	for _, header := range []http.Header{nil, {"Authorization": {"Bearer nope"}}} {
		_, resp, err := websocket.DefaultDialer.Dial(r.url, header)
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%v: got %v, %v", header, resp, err)
		}
	}
	if added, _ := r.counts(); added != 0 {
		t.Error("the node was added")
	}
}

func TestTheNodeIsThereWhileTheDeviceIs(t *testing.T) {
	r := start(t, nil)
	var mu sync.Mutex
	var heard []float32
	r.OnAudio(func(s []float32) {
		mu.Lock()
		defer mu.Unlock()
		heard = append(heard, s...)
	})
	if r.Status().Ready {
		t.Error("ready without a device")
	}
	d := connect(t, r)
	d.say(t, 16384)
	eventually(t, "the microphone reaches the node", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(heard) == frameSamples && heard[0] == 0.5
	})
	if !r.Status().Ready {
		t.Error("not ready with a device")
	}
	d.conn.Close()
	eventually(t, "the node goes with the device", func() bool { _, removed := r.counts(); return removed == 1 })
	eventually(t, "the plugin waits again", func() bool { return !r.Status().Ready })
	if err := r.PlayStream(context.Background(), audionode.NewSliceSource(tone(wireRate, time.Second), wireRate)); !errors.Is(err, errGone) {
		t.Errorf("Play without a device: %v", err)
	}
}

func TestANewConnectionTakesOver(t *testing.T) {
	r := start(t, nil)
	first := connect(t, r)
	eventually(t, "first", func() bool { added, _ := r.counts(); return added == 1 })
	connect(t, r)
	<-first.gone
	eventually(t, "second", func() bool { added, removed := r.counts(); return added == 2 && removed == 1 })
	if !r.Status().Ready {
		t.Error("the end of the old connection took the new one out")
	}
}

func TestPlaysAtThePaceOfTheSpeaker(t *testing.T) {
	r := start(t, nil)
	d := connect(t, r)
	eventually(t, "connected", func() bool { return r.Status().Ready })
	go func() { // a device always sends
		for range 100 {
			if d.conn.WriteMessage(websocket.BinaryMessage, make([]byte, 640)) != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	const length = 600 * time.Millisecond
	began := time.Now()
	if err := r.PlayStream(context.Background(), audionode.NewSliceSource(tone(24000, length), 24000)); err != nil {
		t.Fatal(err)
	}
	took := time.Since(began)
	if want := cushion + length + tail; took < want-20*time.Millisecond || took > want+150*time.Millisecond {
		t.Errorf("returned after %v, want about %v (when the device has played it)", took, want)
	}
	got := d.played()
	if want := int((cushion + length).Seconds() * wireRate); len(got) != want {
		t.Errorf("the device got %d samples, want %d", len(got), want)
	}
	for _, s := range got[:int(cushion.Seconds()*wireRate)] {
		if s != 0 {
			t.Fatal("it does not start with the cushion")
		}
	}
	if ahead := began.Add(cushion + length).Sub(d.last); ahead > lead+20*time.Millisecond {
		t.Errorf("the last frame came %v before its time, more than the %v lead", ahead, lead)
	}
}

func TestPlaybackEndsWithItsTurnOrTheDevice(t *testing.T) {
	r := start(t, nil)
	d := connect(t, r)
	eventually(t, "connected", func() bool { return r.Status().Ready })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := r.PlayStream(ctx, audionode.NewSliceSource(tone(wireRate, 3*time.Second), wireRate)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a turn cut short: %v", err)
	}
	if got := time.Duration(len(d.played())) * time.Second / wireRate; got > 100*time.Millisecond+lead+40*time.Millisecond {
		t.Errorf("%v of audio went out in 100 ms", got)
	}
	time.AfterFunc(100*time.Millisecond, func() { d.conn.Close() })
	if err := r.PlayStream(context.Background(), audionode.NewSliceSource(tone(wireRate, 3*time.Second), wireRate)); !errors.Is(err, errGone) {
		t.Errorf("a device that went: %v", err)
	}
}

func TestRateCheck(t *testing.T) {
	for rate, wrong := range map[int]bool{16000: false, 48000: true, 8000: true} {
		var check rateCheck
		now := time.Now()
		check.add(5*rate, now) // what waited in the network
		var hz int
		var said bool
		for range 1000 {
			now = now.Add(20 * time.Millisecond)
			if h, w := check.add(rate/50, now); h != 0 {
				hz, said = h, w
			}
		}
		if said != wrong || hz < rate*99/100 || hz > rate*101/100 {
			t.Errorf("%d: measured %d, wrong %v", rate, hz, said)
		}
	}
}

type gate struct{}

func (gate) Speech([]float32) bool { return false }
func (gate) Reset()                {}
func (gate) Close()                {}

type noEvents struct{}

func (noEvents) Publish(protocol.Response) {}

// The node in the brain, run by gocalis's own runtime.
func TestInGocalis(t *testing.T) {
	b := brain.New(nil)
	endpoints := runtime.NewEndpointsWithGate(noEvents{}, b, func() (runtime.SpeechGate, error) { return gate{}, nil })
	r := start(t, func(a audionode.AudioNode) (func(), error) {
		return endpoints.Add(config.NodeConfig{NodeID: "kitchen", Type: "satellite"}, a)
	})
	for range 2 { // the device, and the device again after a restart
		d := connect(t, r)
		eventually(t, "the node is in the brain", func() bool { return b.GetNodeHandle("kitchen") != nil })
		turn, err := b.Acquire(context.Background(), "kitchen", focus.Claim{Use: focus.Asked})
		if err != nil {
			t.Fatal(err)
		}
		if err := turn.PlayStream(context.Background(), audionode.NewSliceSource(tone(wireRate, 100*time.Millisecond), wireRate)); err != nil {
			t.Error(err)
		}
		if len(d.played()) == 0 {
			t.Error("the device played nothing")
		}
		// It goes in the middle of a turn.
		time.AfterFunc(50*time.Millisecond, func() { d.conn.Close() })
		if err := turn.PlayStream(context.Background(), audionode.NewSliceSource(tone(wireRate, 3*time.Second), wireRate)); !errors.Is(err, errGone) {
			t.Error(err)
		}
		turn.Release()
		eventually(t, "the node is out of the brain", func() bool { return b.GetNodeHandle("kitchen") == nil })
	}
}

func TestSignsReachTheDevice(t *testing.T) {
	r := start(t, nil)
	r.Indicate(audionode.SignListening) // nobody there: nothing happens
	d := connect(t, r)
	deadline := time.Now().Add(2 * time.Second)
	for added, _ := r.counts(); added == 0 && time.Now().Before(deadline); added, _ = r.counts() {
		time.Sleep(5 * time.Millisecond)
	}
	r.Indicate(audionode.SignListening)
	r.Indicate(audionode.SignOff)
	for {
		d.mu.Lock()
		got := slices.Clone(d.signs)
		d.mu.Unlock()
		if slices.Equal(got, []string{"listening", "off"}) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the device got %v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// After a power cut the address may come later than gocalis.
func TestWaitsForItsAddress(t *testing.T) {
	defer func(d time.Duration) { listenRetry = d }(listenRetry)
	listenRetry = 20 * time.Millisecond
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := taken.Addr().String()
	host := plugin.Host{ID: "kitchen", AddNode: func(audionode.AudioNode) (func(), error) { return func() {}, nil }}
	p, err := New(settings(t, "{listen: '"+addr+"', token: "+token+"}"), host)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	time.Sleep(60 * time.Millisecond)
	taken.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, _, err := websocket.DefaultDialer.Dial("ws://"+addr, http.Header{"Authorization": {"Bearer " + token}})
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never listened: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// A network that stalls holds the playback back: Play returns when the device
// is about done, not when it would have been without the stall.
func TestPlaybackWaitsOutAStall(t *testing.T) {
	r := start(t, nil)
	// The device's window and segment size: the loopback's own would hold
	// seconds of audio.
	netDialer := net.Dialer{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) {
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_MAXSEG, 1440)
			_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 5760)
		})
	}}
	dialer := websocket.Dialer{NetDial: netDialer.Dial}
	conn, _, err := dialer.Dial(r.url, http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() { // the microphone
		for {
			select {
			case <-stop:
				return
			case <-time.After(frameTime):
				_ = conn.WriteMessage(websocket.BinaryMessage, make([]byte, 2*frameSamples))
			}
		}
	}()
	finished := make(chan time.Time, 1)
	go func() {
		var speaker time.Time // when it has played what it got
		for frames := 0; ; frames++ {
			if frames == 50 {
				time.Sleep(1500 * time.Millisecond)
			}
			_ = conn.SetReadDeadline(time.Now().Add(1200 * time.Millisecond))
			if _, _, err := conn.ReadMessage(); err != nil {
				finished <- speaker
				return
			}
			if now := time.Now(); now.After(speaker) {
				speaker = now
			}
			speaker = speaker.Add(frameTime)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !r.Status().Ready || r.Status().Detail == "waiting for the device to connect" {
		if time.Now().After(deadline) {
			t.Fatal("not connected")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := r.PlayStream(context.Background(), audionode.NewSliceSource(make([]int16, 3*wireRate), wireRate)); err != nil {
		t.Fatal(err)
	}
	returned := time.Now()
	if late := (<-finished).Sub(returned); late > 900*time.Millisecond {
		t.Errorf("the device still spoke for %s after Play returned", late)
	} else {
		t.Logf("the device ended %s after Play returned", late)
	}
}

package brain

import (
	"sync"
	"time"
)

// sameWake is how far apart two devices in a room may hear one wake word: the
// detectors differ by about a quarter of a second, and a device on Wi-Fi may
// be late by a stall of its network.
const sameWake = 2 * time.Second

// Rooms makes devices that share a room (kws.room) answer a wake word once:
// the first whose wake word stands takes the room, and the others leave the
// turn to it. The zero value is ready to use, by several nodes at once.
type Rooms struct {
	mu    sync.Mutex
	taken map[string]*roomTurn
}

// roomTurn is the last wake word a room answered.
type roomTurn struct {
	node  string
	heard time.Time
	over  bool
}

// Take gives node the room for the wake word it heard at heard. It is refused,
// with the node that has the room, while that one's turn goes on, and for a wake
// word heard within sameWake of that one's: the same one. The caller calls
// release when its turn is over. A node in no room ("") is never refused.
func (r *Rooms) Take(room, node string, heard time.Time) (release func(), by string, ok bool) {
	if room == "" {
		return func() {}, "", true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if last := r.taken[room]; last != nil && last.node != node && (!last.over || heard.Sub(last.heard).Abs() < sameWake) {
		return nil, last.node, false
	}
	turn := &roomTurn{node: node, heard: heard}
	if r.taken == nil {
		r.taken = map[string]*roomTurn{}
	}
	r.taken[room] = turn
	return func() {
		r.mu.Lock()
		turn.over = true
		r.mu.Unlock()
	}, "", true
}

package brain

import (
	"log"
	"time"

	"gocalis/internal/wakeflow"
)

// WakeHeard enters a wake word nodeID heard between from and to, level dBFS
// loud: of the nodes that heard the same one, the claims let one answer. Only
// where another node has its wake word on is it waited for. A last one answers
// only when none that is not heard it.
func (b *Brain) WakeHeard(nodeID string, from, to time.Time, level float64, last bool) *wakeflow.Claim {
	hold := time.Duration(0)
	b.nodesMutex.RLock()
	for id, h := range b.nodes {
		if id != nodeID && h.WakeOn() {
			hold = wakeflow.RoomsHold
		}
	}
	b.nodesMutex.RUnlock()
	log.Printf("[Node:%s] Wake word heard at %.0f dBFS\n", nodeID, level)
	if last {
		level -= 200 // below any level there is
	}
	return b.rooms.Heard(nodeID, from, to, level, hold)
}

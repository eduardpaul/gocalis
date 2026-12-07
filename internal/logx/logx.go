// Package logx adds a debug level to the standard log package: what is only
// of use when looking for a fault (per-stream audio levels, what a recognizer
// wrote for speech that was not for gocalis) is logged with Debugf and stays
// out of the log unless log_level is "debug".
package logx

import (
	"fmt"
	"log"
	"sync/atomic"
)

var debug atomic.Bool

// SetLevel selects what is logged: "info" (the default) or "debug".
func SetLevel(level string) error {
	switch level {
	case "", "info":
		debug.Store(false)
	case "debug":
		debug.Store(true)
	default:
		return fmt.Errorf("unknown log level %q (want info or debug)", level)
	}
	return nil
}

// Debug tells whether debug lines are logged, for a caller whose line is
// costly to work out.
func Debug() bool { return debug.Load() }

// Debugf logs like log.Printf when the level is "debug".
func Debugf(format string, args ...any) {
	if debug.Load() {
		log.Printf(format, args...)
	}
}

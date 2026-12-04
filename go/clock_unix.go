//go:build linux || darwin

package pail

import (
	"time"

	"golang.org/x/sys/unix"
)

// sinceBoot is the time since the machine started, suspends included. Go's own monotonic clock
// stops while it is suspended, so a laptop that slept through its lease woke up believing it
// fresh.
func sinceBoot() time.Duration {
	var t unix.Timespec
	if err := unix.ClockGettime(bootClock, &t); err != nil {
		panic("pail: reading the clock: " + err.Error())
	}
	return time.Duration(t.Nano())
}

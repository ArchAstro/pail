package pail

import "golang.org/x/sys/unix"

// On Darwin this one runs on during sleep.
const bootClock = unix.CLOCK_MONOTONIC

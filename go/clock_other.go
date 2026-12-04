//go:build !linux && !darwin

package pail

import "time"

var processStart = time.Now()

func sinceBoot() time.Duration { return time.Since(processStart) }

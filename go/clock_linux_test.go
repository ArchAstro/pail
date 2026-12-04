package pail

import (
	"fmt"
	"math"
	"os"
	"testing"
)

// Leases are judged by the time since boot, suspends included, as /proc/uptime counts it.
func TestMonoCountsSuspends(t *testing.T) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		t.Fatal(err)
	}
	var up float64
	if _, err := fmt.Sscan(string(data), &up); err != nil {
		t.Fatal(err)
	}
	if now := (systemClock{}).Mono().Seconds(); math.Abs(now-up) > 5 {
		t.Errorf("%f seconds since boot, not %f", now, up)
	}
}

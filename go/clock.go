package pail

import (
	"context"
	"math/rand/v2"
	"time"
)

// clock is the time the write protocol runs on (src/clock.rs): lease ages, waits, deadlines
// and intent ids all read it, so a test can move time instead of waiting.
type clock interface {
	// Mono is a monotonic reading; only differences mean anything. How long ago this process
	// refreshed its own lease is judged by it.
	Mono() time.Duration
	// Now is the wall clock. Another holder's lease is judged by it, against the store's
	// LastModified; intents are named and aged by it.
	Now() time.Time
	// Sleep returns nil once d has passed, or ctx's error if it ends first.
	Sleep(ctx context.Context, d time.Duration) error
}

type systemClock struct{}

var processStart = time.Now()

func (systemClock) Mono() time.Duration { return time.Since(processStart) }

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// jitter is a random duration in [0, d).
func jitter(d time.Duration) time.Duration { return rand.N(d) }

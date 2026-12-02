package pail

// What the lease and combining tests drive the writer with: a clock they move and a bucket
// that shows them, and lets them fail, each request.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArchAstro/pail/go/store"
)

// testClock moves only when told to, except that a short sleep (a poll, a backoff) moves it
// by itself and then calls onSleep. A long one (a refresher's) waits for advance.
type testClock struct {
	mu      sync.Mutex
	at      time.Duration
	wake    chan struct{}
	onSleep func()
}

func newTestClock() *testClock { return &testClock{wake: make(chan struct{})} }

var testEpoch = time.Unix(1_800_000_000, 0)

func (c *testClock) Mono() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) Now() time.Time { return testEpoch.Add(c.Mono()) }

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at += d
	close(c.wake)
	c.wake = make(chan struct{})
}

func (c *testClock) Sleep(ctx context.Context, d time.Duration) error {
	if d < leaseTTL/3 {
		c.advance(d)
		if c.onSleep != nil {
			c.onSleep()
		}
		return ctx.Err()
	}
	until := c.Mono() + d
	for {
		c.mu.Lock()
		wake, done := c.wake, c.at >= until
		c.mu.Unlock()
		if done {
			return nil
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// testBucket is a bucket in memory whose LastModified times are its clock's.
type testBucket struct {
	store.Backend
	clock *testClock

	mu       sync.Mutex
	modified map[string]time.Time
}

func newTestBucket(t *testing.T) *testBucket {
	b := &testBucket{Backend: store.NewMemory(), clock: newTestClock(), modified: map[string]time.Time{}}
	r := b.repo(nil)
	if err := r.Store.Put(t.Context(), HeadKey, []byte(`{"branch":"main"}`)); err != nil {
		t.Fatal(err)
	}
	return b
}

// request is one request a repo made. Before it is performed, done is false.
type request struct {
	op, key string
	done    bool
}

func (q request) is(op, prefix string) bool { return q.op == op && strings.HasPrefix(q.key, prefix) }

// repo is a client of the bucket with its own lease. hook, if not nil, sees each request
// before it is performed and after; its error fails the request, before (it never reaches the
// bucket) or after (the reply is lost).
func (b *testBucket) repo(hook func(request) error) *Repo {
	r := NewRepo(store.New(&testGate{testBucket: b, hook: hook}, "", "memory://"))
	r.clock = b.clock
	return r
}

type testGate struct {
	*testBucket
	hook func(request) error
}

func (g *testGate) around(ctx context.Context, op, key string, do func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if g.hook != nil {
		if err := g.hook(request{op, key, false}); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := do()
	if g.hook != nil {
		if herr := g.hook(request{op, key, true}); herr != nil {
			return herr
		}
	}
	return err
}

func (g *testGate) Get(ctx context.Context, key string, max int64) (data []byte, v store.Version, err error) {
	err = g.around(ctx, "get", key, func() (e error) { data, v, e = g.Backend.Get(ctx, key, max); return e })
	return data, v, err
}

func (g *testGate) Head(ctx context.Context, key string) (info store.ObjInfo, err error) {
	err = g.around(ctx, "head", key, func() (e error) { info, e = g.Backend.Head(ctx, key); return e })
	return info, err
}

func (g *testGate) Put(ctx context.Context, key string, data []byte, cond store.Cond) (v store.Version, err error) {
	err = g.around(ctx, "put", key, func() (e error) {
		if v, e = g.Backend.Put(ctx, key, data, cond); e == nil {
			g.mu.Lock()
			g.modified[key] = g.clock.Now()
			g.mu.Unlock()
		}
		return e
	})
	return v, err
}

func (g *testGate) Delete(ctx context.Context, key string) error {
	return g.around(ctx, "delete", key, func() error { return g.Backend.Delete(ctx, key) })
}

func (g *testGate) List(ctx context.Context, prefix string) (out []store.ObjInfo, err error) {
	err = g.around(ctx, "list", prefix, func() (e error) {
		out, e = g.Backend.List(ctx, prefix)
		g.mu.Lock()
		defer g.mu.Unlock()
		for i := range out {
			out[i].Modified = g.modified[out[i].Key]
		}
		return e
	})
	return out, err
}

// keys lists the bucket's objects under prefix.
func (b *testBucket) keys(t *testing.T, prefix string) []string {
	t.Helper()
	objs, err := b.repo(nil).Store.List(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, o := range objs {
		out = append(out, o.Key)
	}
	return out
}

func (b *testBucket) wantEmpty(t *testing.T, prefixes ...string) {
	t.Helper()
	for _, p := range prefixes {
		if left := b.keys(t, p); len(left) > 0 {
			t.Errorf("left behind: %v", left)
		}
	}
}

// putExclusive is a gc taking its lease.
func (b *testBucket) putExclusive(t *testing.T) (key string) {
	t.Helper()
	key = fmt.Sprintf("locks/exclusive-%020d-00000000", b.clock.Now().UnixNano())
	if err := b.repo(nil).Store.Put(t.Context(), key, []byte(`{"kind":"exclusive","pid":1}`)); err != nil {
		t.Fatal(err)
	}
	return key
}

var errLost = errors.New("the reply was lost")

// losing is a hook that makes a repo lose its first n ref swaps, calling rival before each.
func losing(n int, rival func()) func(request) error {
	return func(q request) error {
		if n > 0 && !q.done && q.is("put", "refs/") {
			n--
			rival()
		}
		return nil
	}
}

// eventually waits for something another goroutine is about to do.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

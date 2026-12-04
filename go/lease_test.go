package pail

// Write leases (lease.go): tests/lease.rs and the lease scenarios of verify/scenarios.qnt,
// on the Go writer.

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArchAstro/pail/go/store"
)

// writes are the operations that hold a lease, each on a branch main at base.
var writes = map[string]func(ctx context.Context, r *Repo, base Hash) error{
	"CommitChanges": func(ctx context.Context, r *Repo, base Hash) error {
		_, err := r.CommitChanges(ctx, "main", base, map[string]FileEdit{"b.txt": write("b")}, testFields)
		return err
	},
	"CreateBranch": func(ctx context.Context, r *Repo, base Hash) error {
		return r.CreateBranch(ctx, "other", base)
	},
}

func eachWrite(t *testing.T, test func(t *testing.T, b *testBucket, base Hash, write func(context.Context, *Repo, Hash) error)) {
	for name, w := range writes {
		t.Run(name, func(t *testing.T) {
			b := newTestBucket(t)
			base := mustCommit(t, b.repo(nil), "main", Hash{}, map[string]FileEdit{"a.txt": write("a")})
			test(t, b, base, w)
		})
	}
}

func TestWriterWaitsOutGC(t *testing.T) {
	eachWrite(t, func(t *testing.T, b *testBucket, base Hash, write func(context.Context, *Repo, Hash) error) {
		gc := b.putExclusive(t)
		before := b.keys(t, "")
		polls := 0
		b.clock.onSleep = func() {
			if got := b.keys(t, ""); !slices.Equal(got, before) {
				t.Errorf("under gc's lease the writer left %v, want %v", got, before)
			}
			if polls++; polls == 5 {
				if err := b.repo(nil).Store.Delete(t.Context(), gc); err != nil {
					t.Error(err)
				}
			}
		}

		if err := write(t.Context(), b.repo(nil), base); err != nil {
			t.Fatal(err)
		}

		if polls != 5 {
			t.Fatalf("the writer waited %d times, want 5: until gc let go", polls)
		}
		b.wantEmpty(t, "locks/")
	})
}

func TestWriterGivesUpOnGC(t *testing.T) {
	eachWrite(t, func(t *testing.T, b *testBucket, base Hash, write func(context.Context, *Repo, Hash) error) {
		gc := b.putExclusive(t)
		r := b.repo(nil)
		r.LeaseWait = 30 * time.Second
		started := b.clock.Mono()

		err := write(t.Context(), r, base)

		if !errors.Is(err, ErrGCRunning) {
			t.Fatalf("err %v, want ErrGCRunning", err)
		}
		if waited := b.clock.Mono() - started; waited < 30*time.Second || waited > 35*time.Second {
			t.Errorf("gave up after %s, want 30s", waited)
		}
		if got := b.keys(t, "locks/"); !slices.Equal(got, []string{gc}) {
			t.Errorf("leases left: %v, want gc's alone", got)
		}
	})
}

func TestDeadExclusiveLeaseIsIgnored(t *testing.T) {
	b := newTestBucket(t)
	r := b.repo(nil)
	r.LeaseWait = 0
	b.putExclusive(t)
	b.clock.advance(leaseTTL)

	if err := writes["CommitChanges"](t.Context(), r, Hash{}); !errors.Is(err, ErrGCRunning) {
		t.Fatalf("a lease %s old: %v, want ErrGCRunning", leaseTTL, err)
	}
	b.clock.advance(time.Second)
	if err := writes["CommitChanges"](t.Context(), r, Hash{}); err != nil {
		t.Fatalf("a lease past its lifetime is a dead gc's: %v", err)
	}
}

// aheadClock is a clock whose wall time is ahead of the store's.
type aheadClock struct {
	*testClock
	by time.Duration
}

func (c aheadClock) Now() time.Time { return c.testClock.Now().Add(c.by) }

// A client whose clock is wrong does not take a running gc for a dead one.
func TestClockAheadDoesNotExpireALiveLease(t *testing.T) {
	for _, by := range []time.Duration{0, maxSkew, leaseTTL + time.Second, 24 * time.Hour} {
		b := newTestBucket(t)
		r := b.repo(nil)
		r.clock = aheadClock{b.clock, by}
		r.LeaseWait = 0
		b.putExclusive(t)
		b.clock.advance(leaseTTL / 2) // as old as a live one gets
		if err := writes["CommitChanges"](t.Context(), r, Hash{}); !errors.Is(err, ErrGCRunning) {
			t.Errorf("%s ahead: %v, want ErrGCRunning", by, err)
		}
		b.clock.advance(leaseTTL)
		if err := writes["CommitChanges"](t.Context(), r, Hash{}); err != nil {
			t.Errorf("%s ahead, gc dead: %v", by, err)
		}
	}
}

// A store that lets a writer put its lease but not take it back is not one that refuses leases:
// the writer saw that gc is running.
func TestRefusedLeaseDeleteDoesNotLetAWriterPastGC(t *testing.T) {
	eachWrite(t, func(t *testing.T, b *testBucket, base Hash, write func(context.Context, *Repo, Hash) error) {
		b.putExclusive(t)
		before := b.keys(t, "refs/")
		r := b.repo(func(q request) error {
			if q.is("delete", locksPrefix) {
				return store.ErrPermission
			}
			return nil
		})
		r.LeaseWait = 0
		if err := write(t.Context(), r, base); !errors.Is(err, ErrGCRunning) {
			t.Errorf("%v, want ErrGCRunning", err)
		}
		if got := b.keys(t, "refs/"); !slices.Equal(got, before) {
			t.Errorf("refs %v, want %v", got, before)
		}
	})
}

// A writer whose refreshes do not land stops swapping once its lease is older than half its
// lifetime, before the others stop seeing it.
func TestStaleWriterMovesNoRef(t *testing.T) {
	for _, tc := range []struct {
		name  string
		age   time.Duration
		stale bool
	}{{"at the margin", leaseTTL / 2, false}, {"past it", leaseTTL/2 + time.Second, true}} {
		t.Run(tc.name, func(t *testing.T) {
			eachWrite(t, func(t *testing.T, b *testBucket, base Hash, write func(context.Context, *Repo, Hash) error) {
				before := b.keys(t, "refs/")
				stalled, leased := false, false
				r := b.repo(func(q request) error {
					if !q.done && q.is("put", locksPrefix) {
						if leased {
							return store.ErrPermission // a refresh; Store.Put does not retry this
						}
						leased = true
					}
					if q.done && q.is("list", locksPrefix) && !stalled {
						stalled = true
						b.clock.advance(tc.age)
					}
					if q.is("put", "refs/") && tc.stale {
						t.Error("a stale writer sent a swap")
					}
					return nil
				})

				err := write(t.Context(), r, base)

				if tc.stale != errors.Is(err, errLeaseStale) || !tc.stale && err != nil {
					t.Fatalf("err %v, want stale: %v", err, tc.stale)
				}
				if moved := head(t, b.repo(nil), "main") != base || !slices.Equal(b.keys(t, "refs/"), before); moved == tc.stale {
					t.Errorf("ref moved: %v", moved)
				}
				b.wantEmpty(t, "locks/")
			})
		})
	}
}

// A lease kept refreshed lets a commit take longer than the lease lives.
func TestRefreshKeepsALongWriteAlive(t *testing.T) {
	b := newTestBucket(t)
	base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
	var r *Repo
	slow := false
	clk := &refresherClock{testClock: b.clock, asleep: make(chan struct{}), wake: make(chan struct{})}
	r = b.repo(func(q request) error {
		if !q.done && q.is("put", "commits/") && !slow {
			slow = true
			for range 6 {
				l := r.leases.current
				was := l.refreshedAt()
				<-clk.asleep
				b.clock.advance(leaseTTL / 3)
				clk.wake <- struct{}{}
				eventually(t, "a refresh", func() bool { return l.refreshedAt() > was })
			}
		}
		return nil
	})
	r.clock = clk

	if err := writes["CommitChanges"](t.Context(), r, base); err != nil {
		t.Fatal(err)
	}
	b.wantEmpty(t, "locks/")
}

// A refresh counts from when it was sent, and not at all once the holder is stale: the others
// may have stopped seeing the lease before it landed (lateRefreshDoesNotReviveRun).
func TestRefreshCountsFromItsSend(t *testing.T) {
	c := newTestClock()
	l := &lease{clock: c}
	c.advance(250 * time.Second)
	l.advance(200 * time.Second)
	if got := l.refreshedAt(); got != 200*time.Second {
		t.Fatalf("refreshed at %s, want when it was sent, 200s", got)
	}
	c.advance(leaseTTL / 2)
	l.advance(c.Mono())
	if got := l.refreshedAt(); got != 200*time.Second || l.check() == nil {
		t.Fatalf("a late refresh revived the lease: refreshed at %s, check %v", got, l.check())
	}
}

// refresherClock lets a test decide when the refresher sleeps and wakes.
type refresherClock struct {
	*testClock
	asleep, wake chan struct{}
}

func (c *refresherClock) Sleep(ctx context.Context, d time.Duration) error {
	if d < leaseTTL/3 {
		return c.testClock.Sleep(ctx, d)
	}
	select {
	case c.asleep <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-c.wake:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A refresh that got no reply does not count, landed or not: the writer goes stale as if it
// had sent none.
func TestUnansweredRefreshDoesNotCount(t *testing.T) {
	for _, tc := range []struct {
		name   string
		landed bool
	}{{"reply lost", true}, {"never arrived", false}} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBucket(t)
			base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
			clk := &refresherClock{b.clock, make(chan struct{}), make(chan struct{})}
			var leasePuts, refreshes int
			slow := false
			var r *Repo
			r = b.repo(func(q request) error {
				switch {
				case q.is("put", locksPrefix):
					if !q.done {
						leasePuts++
					}
					if leasePuts > 1 && q.done == tc.landed {
						refreshes++
						return errLost
					}
				case !q.done && q.is("put", "commits/") && !slow:
					slow = true
					l := r.leases.current
					was := l.refreshedAt()
					<-clk.asleep
					clk.advance(leaseTTL / 3)
					clk.wake <- struct{}{}
					<-clk.asleep // it has seen the refresh fail
					if got := l.refreshedAt(); got != was {
						t.Errorf("refreshed at %s by a refresh without a reply, want still %s", got, was)
					}
					clk.advance(leaseTTL/2 - leaseTTL/3 + time.Second)
				case q.is("put", "refs/"):
					t.Error("a stale writer sent a swap")
				}
				return nil
			})
			r.clock = clk

			err := writes["CommitChanges"](t.Context(), r, base)

			if !errors.Is(err, errLeaseStale) {
				t.Errorf("err %v, want a stale lease", err)
			}
			if refreshes != 1 {
				t.Errorf("%d refreshes went unanswered, want 1", refreshes)
			}
			b.wantEmpty(t, locksPrefix)
		})
	}
}

// The lease is taken before the first read and released after the last request.
func TestLeaseSpansTheWholeWrite(t *testing.T) {
	eachWrite(t, func(t *testing.T, b *testBucket, base Hash, write func(context.Context, *Repo, Hash) error) {
		var mu sync.Mutex
		var log []string
		r := b.repo(func(q request) error {
			if !q.done {
				kind, _, _ := strings.Cut(q.key, "/")
				mu.Lock()
				log = append(log, q.op+" "+kind)
				mu.Unlock()
			}
			return nil
		})
		if err := write(t.Context(), r, base); err != nil {
			t.Fatal(err)
		}
		if n := len(log); n < 4 || log[0] != "put locks" || log[1] != "list locks" || log[n-1] != "delete locks" {
			t.Fatalf("requests: %v", log)
		}
		if slices.Contains(log[1:len(log)-1], "delete locks") {
			t.Fatalf("the lease was released early: %v", log)
		}
	})
}

func TestLeaseIsReleasedOnEveryReturn(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		hook func(cancel func()) func(request) error
		edit string
		want error
	}{
		{name: "success"},
		{name: "conflict", edit: "a.txt", want: ErrConflict},
		{name: "store error", want: boom, hook: func(func()) func(request) error {
			return func(q request) error {
				if q.is("put", "commits/") {
					return boom
				}
				return nil
			}
		}},
		{name: "cancelled uploading", want: context.Canceled, hook: func(cancel func()) func(request) error {
			return func(q request) error {
				if q.is("put", "commits/") {
					cancel()
				}
				return nil
			}
		}},
		{name: "cancelled taking it", want: context.Canceled, hook: func(cancel func()) func(request) error {
			return func(q request) error {
				if q.done && q.is("put", locksPrefix) {
					cancel()
				}
				return nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBucket(t)
			setup := b.repo(nil)
			base := mustCommit(t, setup, "main", Hash{}, map[string]FileEdit{"a.txt": write("a")})
			mustCommit(t, setup, "main", base, map[string]FileEdit{"a.txt": write("theirs")})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var hook func(request) error
			if tc.hook != nil {
				hook = tc.hook(cancel)
			}
			var held *lease
			var r *Repo
			r = b.repo(func(q request) error {
				if q.is("get", "refs/") {
					held = r.leases.current
				}
				if hook != nil {
					return hook(q)
				}
				return nil
			})
			path := "b.txt"
			if tc.edit != "" {
				path = tc.edit
			}

			_, err := r.CommitChanges(ctx, "main", base, map[string]FileEdit{path: write("mine")}, testFields)

			if !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
			b.wantEmpty(t, "locks/")
			if r.leases.current != nil {
				t.Error("the repo still holds a lease")
			}
			if held != nil {
				select {
				case <-held.stopped:
				default:
					t.Error("the refresher outlived its lease")
				}
			}
		})
	}
}

func TestOneRepoSharesOneLease(t *testing.T) {
	b := newTestBucket(t)
	r := b.repo(nil)
	enter := func() *lease {
		t.Helper()
		l, err := r.leases.enter(t.Context(), r.Store, r.clock, 0)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	first, second := enter(), enter()
	if first != second || len(b.keys(t, "locks/")) != 1 {
		t.Fatal("two operations at once took two leases")
	}
	r.leases.leave(t.Context(), first)
	if len(b.keys(t, "locks/")) != 1 {
		t.Fatal("the lease went before its last operation")
	}

	// gc now waits for the lease. Newcomers may join for a while, not forever.
	gc := b.putExclusive(t)
	r.leases.leave(t.Context(), enter())
	b.clock.advance(leaseJoin)
	if _, err := r.leases.enter(t.Context(), r.Store, r.clock, 0); !errors.Is(err, ErrGCRunning) {
		t.Fatalf("a busy repo kept gc out: %v", err)
	}
	r.leases.leave(t.Context(), second)
	if got := b.keys(t, "locks/"); !slices.Equal(got, []string{gc}) {
		t.Fatalf("leases %v, want gc's alone", got)
	}
}

// Waiting for another operation to take the lease ends with one's own context, and an
// operation cancelled while taking it leaves the others to take it themselves.
func TestWaitingForTheLeaseIsCancellable(t *testing.T) {
	b := newTestBucket(t)
	taking, stuck := make(chan struct{}), make(chan struct{})
	first := true
	r := b.repo(func(q request) error {
		if first && !q.done && q.is("put", locksPrefix) {
			first = false
			close(taking)
			<-stuck
		}
		return nil
	})
	one, cancelOne := context.WithCancel(t.Context())
	errs := make(chan error)
	go func() { _, err := r.leases.enter(one, r.Store, r.clock, 0); errs <- err }()
	<-taking
	two, cancelTwo := context.WithCancel(t.Context())
	go func() { _, err := r.leases.enter(two, r.Store, r.clock, 0); errs <- err }()
	cancelTwo()
	if err := <-errs; !errors.Is(err, context.Canceled) {
		t.Fatalf("the waiting operation: %v", err)
	}
	cancelOne()
	close(stuck)
	if err := <-errs; !errors.Is(err, context.Canceled) {
		t.Fatalf("the taking operation: %v", err)
	}
	l, err := r.leases.enter(t.Context(), r.Store, r.clock, 0)
	if err != nil {
		t.Fatal(err)
	}
	r.leases.leave(t.Context(), l)
	b.wantEmpty(t, "locks/")
}

// A store that refuses leases (a proxy from before them) is still written to.
func TestStoreThatRefusesLeases(t *testing.T) {
	eachWrite(t, func(t *testing.T, b *testBucket, base Hash, write func(context.Context, *Repo, Hash) error) {
		r := b.repo(func(q request) error {
			if q.is("put", locksPrefix) {
				return store.ErrPermission
			}
			return nil
		})
		if err := write(t.Context(), r, base); err != nil {
			t.Fatal(err)
		}
	})
}

// A commit remembered from before gc deleted it is no commit to branch from.
func TestCreateBranchAtACollectedCommit(t *testing.T) {
	b := newTestBucket(t)
	r := b.repo(nil)
	id := mustCommit(t, r, "main", Hash{}, nil)
	if _, err := r.Commit(t.Context(), id); err != nil { // cached now
		t.Fatal(err)
	}
	if err := r.Store.Delete(t.Context(), CommitKey(id)); err != nil {
		t.Fatal(err)
	}
	if err := r.CreateBranch(t.Context(), "other", id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err %v, want ErrNotFound", err)
	}
}

// Content reused from a base that gc has since collected is stored again.
func TestReuseFromACollectedBase(t *testing.T) {
	b := newTestBucket(t)
	r := b.repo(nil)
	big, huge := string(noise(5000, 3)), string(noise(2_000_000, 4))
	root := mustCommit(t, r, "main", Hash{}, nil)
	if err := r.CreateBranch(t.Context(), "gone", root); err != nil {
		t.Fatal(err)
	}
	gone := mustCommit(t, r, "gone", root, map[string]FileEdit{"big": write(big), "huge": write(huge)})
	files(t, r, gone) // cached now
	if err := r.DeleteBranch(t.Context(), "gone", gone); err != nil {
		t.Fatal(err)
	}
	for _, key := range slices.Concat(b.keys(t, "packs/"), b.keys(t, "chunks/")) {
		if err := r.Store.Delete(t.Context(), key); err != nil {
			t.Fatal(err)
		}
	}

	id := mustCommit(t, r, "main", gone, map[string]FileEdit{"copy": write(big), "hugecopy": write(huge)})

	if got := files(t, b.repo(nil), id); got["copy"] != big || got["hugecopy"] != huge {
		t.Fatal("the copies do not read back")
	}
}

// The pail CLI's gc meets a live Go writer, and a Go writer a live gc.
func TestRustGCMeetsAGoLease(t *testing.T) {
	pailBin(t)
	dir := t.TempDir()
	url := "file://" + filepath.Join(dir, "bucket")
	pail(t, dir, "init", url)
	f, err := store.NewFile(filepath.Join(dir, "bucket"))
	if err != nil {
		t.Fatal(err)
	}
	// An abandoned commit's chunks: unreachable, and old to a gc without a grace period.
	huge := noise(3_000_000, 21)
	_, orphans, _ := prepareFiles(map[string]FileEdit{"huge": {Data: huge}}, nil)
	plain := NewRepo(store.New(f, "", url))
	if err := together(t.Context(), plain.storing(nil, orphans)...); err != nil {
		t.Fatal(err)
	}
	gc := []string{"gc", url, "--grace-hours", "0"}

	var id Hash
	swapping := false
	r := NewRepo(store.New(&hookedBackend{Backend: f, hook: func(q request) {
		if swapping || !q.is("put", "refs/") {
			return
		}
		// The commit names the chunks, reused, and only the lease tells gc so.
		swapping = true
		out, err := tryPail(dir, append(gc, "--wait-secs", "1")...)
		if err == nil || !strings.Contains(out, "1 writer(s) still hold leases") {
			t.Errorf("gc under a live Go lease: %v\n%s", err, out)
		}
	}}, "", url))
	branch, err := r.DefaultBranch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	id, err = r.CommitChanges(t.Context(), branch, head(t, r, branch), map[string]FileEdit{"huge": {Data: huge}}, testFields)
	if err != nil {
		t.Fatal(err)
	}
	if !swapping {
		t.Fatal("the commit never swapped")
	}
	if out, err := tryPail(dir, append(gc, "--wait-secs", "1")...); err != nil {
		t.Fatalf("gc after the commit: %v\n%s", err, out)
	}
	if got := files(t, NewRepo(store.New(f, "", url)), id)["huge"]; got != string(huge) {
		t.Fatal("gc deleted what the commit reused")
	}

	// gc, waiting for a lease that stays, keeps new Go writers out.
	l, err := r.leases.enter(t.Context(), r.Store, r.clock, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := tryPail(dir, append(gc, "--wait-secs", "60")...); done <- err }()
	eventually(t, "gc's lease", func() bool {
		key, err := exclusiveLease(t.Context(), plain.Store, systemClock{}, "", 0)
		return err == nil && key != ""
	})
	plain.LeaseWait = 0
	if err := plain.CreateBranch(t.Context(), "late", id); !errors.Is(err, ErrGCRunning) {
		t.Errorf("a write under gc's lease: %v, want ErrGCRunning", err)
	}
	r.leases.leave(t.Context(), l)
	if err := <-done; err != nil {
		t.Errorf("gc, once the writer left: %v", err)
	}
	if left, err := plain.Store.List(t.Context(), locksPrefix); err != nil || len(left) > 0 {
		t.Errorf("leases left: %v (%v)", left, err)
	}
}

// hookedBackend calls hook before each write.
type hookedBackend struct {
	store.Backend
	hook func(request)
}

func (h *hookedBackend) Put(ctx context.Context, key string, data []byte, cond store.Cond) (store.Version, error) {
	h.hook(request{op: "put", key: key})
	return h.Backend.Put(ctx, key, data, cond)
}

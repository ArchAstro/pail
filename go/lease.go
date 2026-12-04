package pail

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ArchAstro/pail/go/store"
)

// Leases under locks/ (src/lease.rs, modelled in verify/gc.qnt and clock.qnt): writers hold
// shared ones, gc an exclusive one, so gc never deletes while a commit is in flight. A
// commit may reuse an object that is already stored without writing it again, so the object
// stays old, and only the lease tells gc that it is needed.
//
// A writer puts its lease, then lists: if gc holds the exclusive one, it takes its own back
// and waits. gc puts first and lists second too, so whichever of them lists last sees the
// other. A lease is rewritten every third of leaseTTL; one not written for a whole leaseTTL
// belongs to a dead process and is ignored. A holder that has not refreshed for half of it
// moves no more refs, so that it stops before the others stop seeing it.

const (
	locksPrefix = "locks/"
	// leaseTTL is how long a lease lives without a refresh, by the store's LastModified.
	leaseTTL = 600 * time.Second
	// maxSkew is how far ahead of the store's clock a lister's may run (SKEW in
	// verify/bucket.qnt): a holder stops at half its lease's lifetime, long before such a lister
	// stops seeing it.
	maxSkew = leaseTTL / 6
	// leaseJoin is how long operations go on joining a lease the Repo already holds. After
	// it the next one takes a new lease, and so sees a gc that is waiting for the old one: a
	// Repo that is never idle would otherwise keep gc out forever.
	leaseJoin = leaseTTL / 10
	// refreshTimeout bounds one refresh, and releaseTimeout the delete of a lease or an
	// intent by a call that is about to return, perhaps because it was cancelled.
	refreshTimeout = 60 * time.Second
	releaseTimeout = 10 * time.Second
)

// ErrGCRunning: a write waited Repo.LeaseWait for a running `pail gc` to finish.
var ErrGCRunning = errors.New("pail: gc is running")

// errLeaseStale: this process went too long without refreshing its lease to move a ref.
var errLeaseStale = errors.New("pail: write lease not refreshed in time; refusing to move a ref")

// lease is a shared lease this process holds.
type lease struct {
	store *store.Store
	clock clock
	key   string
	// taken is when it was first put.
	taken time.Duration
	// refused: the store lets this client write no lease (a proxy from before locks/). It
	// writes without one, protected by gc's grace period alone, as the Rust pail does.
	refused bool

	mu sync.Mutex
	// refreshed is the start of the last put that counts, by clock.Mono. That is no later
	// than the LastModified the put got, however long it took.
	refreshed time.Duration

	// stop ends the refresher, which closes stopped.
	stop    context.CancelFunc
	stopped chan struct{}

	// users counts the operations under the lease; writeLeases.mu guards it.
	users int
}

func leaseBody() []byte { return fmt.Appendf(nil, `{"kind":"shared","pid":%d}`, os.Getpid()) }

// takeLease takes a shared lease, waiting up to wait while gc holds the exclusive one.
func takeLease(ctx context.Context, s *store.Store, clk clock, wait time.Duration) (*lease, error) {
	started := clk.Mono()
	for attempt := 0; ; attempt++ {
		key := fmt.Sprintf("%sshared-%020d-%08x", locksPrefix, clk.Now().UnixNano(), rand.Uint32())
		sent := clk.Mono()
		err := s.Put(ctx, key, leaseBody())
		if errors.Is(err, store.ErrPermission) {
			return nil, err
		}
		var gc string
		if err == nil {
			gc, err = exclusiveLease(ctx, s, clk, key, sent)
		}
		if err == nil && gc == "" {
			l := &lease{store: s, clock: clk, key: key, taken: sent, refreshed: sent, stopped: make(chan struct{})}
			var rctx context.Context
			rctx, l.stop = context.WithCancel(context.Background())
			go l.refresh(rctx)
			return l, nil
		}
		derr := deleteDetached(ctx, s, key)
		if err != nil {
			return nil, err
		}
		if derr != nil {
			// Not passed on as it is: a refusal here is not the store refusing leases (enter then
			// writes without one), and gc is running.
			return nil, fmt.Errorf("%w (%s), and the lease %s cannot be taken back: %v", ErrGCRunning, gc, key, derr)
		}
		if clk.Mono()-started >= wait {
			return nil, fmt.Errorf("%w (%s); try again when it finishes", ErrGCRunning, gc)
		}
		most := min(50*time.Millisecond<<min(attempt, 6), 2*time.Second)
		if err := clk.Sleep(ctx, most/2+jitter(most/2+1)); err != nil {
			return nil, err
		}
	}
}

// exclusiveLease is the key of a live exclusive lease, or "". mine is the caller's own lease,
// written by a put that started at sent.
//
// A lease's age is the wall clock's time less its LastModified, and the margins allow for a
// clock maxSkew ahead of the store's. One further ahead counts as that far: the store's time is
// that of mine, in the same listing, plus how long ago it was written. So a clock that is off
// can make a dead lease look alive, but not a live one dead.
//
// It fails if the bucket is in a newer format.
func exclusiveLease(ctx context.Context, s *store.Store, clk clock, mine string, sent time.Duration) (string, error) {
	objs, err := s.List(ctx, locksPrefix)
	if err != nil {
		return "", err
	}
	now := clk.Now().Unix()
	for _, o := range objs {
		if err := checkMarker(o.Key); err != nil {
			return "", err
		}
		if o.Key == mine && !o.Modified.IsZero() {
			now = min(now, o.Modified.Add(clk.Mono()-sent+maxSkew).Unix())
		}
	}
	for _, o := range objs {
		// A listing without a time says nothing about the lease's age: it counts as live.
		live := o.Modified.IsZero() || now-o.Modified.Unix() <= int64(leaseTTL/time.Second)
		if live && strings.HasPrefix(o.Key, locksPrefix+"exclusive-") {
			return o.Key, nil
		}
	}
	return "", nil
}

// refresh rewrites the lease until it is released.
func (l *lease) refresh(ctx context.Context) {
	defer close(l.stopped)
	for l.clock.Sleep(ctx, leaseTTL/3) == nil {
		sent := l.clock.Mono()
		pctx, cancel := context.WithTimeout(ctx, refreshTimeout)
		err := l.store.Put(pctx, l.key, leaseBody())
		cancel()
		if err == nil {
			l.advance(sent)
		}
	}
}

// advance records a refresh sent at sent and answered now. One answered after the holder
// went stale does not count: the others may have stopped seeing the lease before it landed
// (verify/clock.qnt refreshAckNext).
func (l *lease) advance(sent time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.clock.Mono()-l.refreshed <= leaseTTL/2 {
		l.refreshed = sent
	}
}

// refreshedAt is when the lease counts as last refreshed, by clock.Mono.
func (l *lease) refreshedAt() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.refreshed
}

// check fails unless the lease is certainly still held: refreshed within half its lifetime.
// Every ref swap is preceded by it.
func (l *lease) check() error {
	if l.refused {
		return nil
	}
	if age := l.clock.Mono() - l.refreshedAt(); age > leaseTTL/2 {
		return fmt.Errorf("%w: %s is %s old", errLeaseStale, l.key, age.Round(time.Second))
	}
	return nil
}

// release stops the refresher, waits for it (a refresh that landed after the delete would
// bring the lease back) and deletes the lease. One left behind only expires.
func (l *lease) release(ctx context.Context) {
	if l.refused {
		return
	}
	l.stop()
	<-l.stopped
	_ = deleteDetached(ctx, l.store, l.key)
}

// deleteDetached deletes key even if ctx is cancelled, within releaseTimeout.
func deleteDetached(ctx context.Context, s *store.Store, key string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	return s.Delete(ctx, key)
}

// writeLeases is a Repo's shared lease, held while any of its operations writes
// (src/lease.rs WriteLeases).
type writeLeases struct {
	// taking is held by the operation taking a lease; the others wait for it, or for their
	// context.
	taking chan struct{}
	warn   sync.Once

	mu sync.Mutex
	// current is the lease new operations join.
	current *lease
}

// enter joins the Repo's lease, or takes one. Each operation checks the lease it entered
// with, so one whose lease went stale stays refused while new operations start afresh.
func (w *writeLeases) enter(ctx context.Context, s *store.Store, clk clock, wait time.Duration) (*lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case w.taking <- struct{}{}:
		defer func() { <-w.taking }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	w.mu.Lock()
	if l := w.current; l != nil && clk.Mono()-l.taken < leaseJoin && l.check() == nil {
		l.users++
		w.mu.Unlock()
		return l, nil
	}
	w.mu.Unlock()
	l, err := takeLease(ctx, s, clk, wait)
	if errors.Is(err, store.ErrPermission) {
		w.warn.Do(func() {
			slog.WarnContext(ctx, "pail: this store refuses write leases; writing without one, so a concurrent gc relies on its grace period alone", "store", s.URL, "error", err)
		})
		l, err = &lease{clock: clk, taken: clk.Mono(), refused: true}, nil
	}
	if err != nil {
		return nil, err
	}
	l.users = 1
	w.mu.Lock()
	w.current = l
	w.mu.Unlock()
	return l, nil
}

// leave ends an operation that entered with l; the last one out releases the lease.
func (w *writeLeases) leave(ctx context.Context, l *lease) {
	w.mu.Lock()
	l.users--
	last := l.users == 0
	if last && w.current == l {
		w.current = nil
	}
	w.mu.Unlock()
	if last {
		l.release(ctx)
	}
}

// leased runs op under the Repo's write lease, from before its first read until it returns.
func (r *Repo) leased(ctx context.Context, op func(*lease) error) error {
	l, err := r.leases.enter(ctx, r.Store, r.clock, r.LeaseWait)
	if err != nil {
		return err
	}
	defer r.leases.leave(ctx, l)
	return op(l)
}

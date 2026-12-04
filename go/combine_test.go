package pail

// Combining (combine.go): the scenarios of verify/scenarios.qnt on the Go writer, Go and
// Rust landing each other's intents, and many writers at once.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArchAstro/pail/go/store"
)

func edit(path, data string) map[string]FileEdit { return map[string]FileEdit{path: write(data)} }

// rival commits a new file with a writer of its own.
func (b *testBucket) rival(t *testing.T, n *int) func() {
	return func() {
		*n++
		r := b.repo(nil)
		mustCommit(t, r, "main", head(t, r, "main"), edit(fmt.Sprintf("rival%d", *n), "x"))
	}
}

// putIntent stores an intent as a writer that died right after would leave it.
func (b *testBucket) putIntent(t *testing.T, branch string, in *intent) {
	t.Helper()
	data, err := in.encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.repo(nil).Store.Put(t.Context(), intentKey(branch, in.id), data); err != nil {
		t.Fatal(err)
	}
}

func (b *testBucket) intentID(rank int) string {
	return fmt.Sprintf("%020d-%08x", b.clock.Now().UnixNano(), rank)
}

// history is branch main's commits, newest first, by message and as the intents they landed.
func history(t *testing.T, r *Repo) (log []LogEntry, landed []string) {
	t.Helper()
	log, err := r.Log(t.Context(), head(t, r, "main"), 100_000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range log {
		if id := e.Commit.Meta["pail.intent"]; id != "" {
			landed = append(landed, id)
		}
	}
	return log, landed
}

func recent(t *testing.T, r *Repo) []Landed {
	t.Helper()
	ref, _, _, err := r.ReadRef(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	return ref.Recent
}

// Twice beaten to the swap, a writer lands through an intent of its own, recorded in the ref.
func TestCombineAlone(t *testing.T) {
	b := newTestBucket(t)
	base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
	rivals := 0
	swaps := 0
	lose := losing(2, b.rival(t, &rivals))
	r := b.repo(func(q request) error {
		if !q.done && q.is("put", "refs/") {
			swaps++
		}
		return lose(q)
	})

	id := mustCommit(t, r, "main", base, edit("mine", "mine"))

	if swaps != 3 || rivals != 2 {
		t.Fatalf("%d swaps against %d rivals, want 3 and 2", swaps, rivals)
	}
	log, landed := history(t, r)
	if len(log) != 4 || log[0].ID != id || len(landed) != 1 {
		t.Fatalf("history: %d commits, intents %v", len(log), landed)
	}
	if got := recent(t, r); len(got) != 1 || got[0] != (Landed{landed[0], id}) {
		t.Fatalf("recent: %v", got)
	}
	b.wantEmpty(t, "intents/", "locks/")

	// A direct commit carries recent forward.
	mustCommit(t, r, "main", id, edit("next", "x"))
	if got := recent(t, r); len(got) != 1 || got[0].Commit != id {
		t.Fatalf("recent after a direct commit: %v", got)
	}
}

// A writer that finds an intent pending does not swap past it: it joins, and, as the oldest
// intent's writer stands still, lands both. That writer finds its intent landed.
func TestIntentLandedByAnotherWriter(t *testing.T) {
	b := newTestBucket(t)
	base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
	rivals, swaps := 0, 0
	var joined Hash
	lose := losing(2, b.rival(t, &rivals))
	slow := b.repo(func(q request) error {
		if q.done && q.is("put", "intents/") {
			b.clock.advance(time.Millisecond) // the joining writer's intent is the younger
			started := b.clock.Mono()
			other := b.repo(nil)
			joined = mustCommit(t, other, "main", head(t, other, "main"), edit("joined", "joined"))
			if waited := b.clock.Mono() - started; waited < combinerTakeover {
				t.Errorf("took over from the oldest intent's writer after %s", waited)
			}
		}
		if !q.done && q.is("put", "refs/") {
			swaps++
		}
		return lose(q)
	})

	id := mustCommit(t, slow, "main", base, edit("slow", "slow"))

	if swaps != 2 {
		t.Errorf("the slow writer swapped %d times, want its 2 direct attempts", swaps)
	}
	log, landed := history(t, slow)
	if len(log) != 5 || log[0].ID != joined || log[1].ID != id || len(landed) != 2 {
		t.Fatalf("history: %d commits, intents %v, want the slow writer's, then the joined one's", len(log), landed)
	}
	if got := files(t, slow, joined); got["slow"] != "slow" || got["joined"] != "joined" {
		t.Fatalf("files %v", got)
	}
	b.wantEmpty(t, "intents/", "locks/")
}

// A batch moves a rewritten branch forward and keeps its lineage, which is how others learn
// of the rewrite.
func TestCombineKeepsTheLineage(t *testing.T) {
	b := newTestBucket(t)
	base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
	b.rewriteAway(t, mustCommit(t, b.repo(nil), "main", base, edit("a", "a")))
	rivals := 0
	r := b.repo(losing(2, b.rival(t, &rivals)))

	id := mustCommit(t, r, "main", base, edit("mine", "mine"))

	ref, _, _, err := r.ReadRef(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Commit != id || len(ref.Recent) != 1 {
		t.Fatalf("main is at %s with recent %v, want a batch of %s", ref.Commit.Short(), ref.Recent, id.Short())
	}
	if ref.Epoch != 1 || ref.Rewrite == nil || *ref.Rewrite != "rw1" {
		t.Errorf("lineage %+v after the batch, want epoch 1 by rw1", ref.Lineage)
	}
}

// An intent whose path changed since its base is not landed; its writer gets the conflict
// and withdraws it.
func TestCombineSkipsConflicts(t *testing.T) {
	b := newTestBucket(t)
	base := mustCommit(t, b.repo(nil), "main", Hash{}, edit("a", "0"))
	rivals := 0
	var theirs Hash
	lose := losing(2, b.rival(t, &rivals))
	loser := b.repo(func(q request) error {
		if !q.done && q.is("put", "intents/") {
			r := b.repo(nil)
			theirs = mustCommit(t, r, "main", head(t, r, "main"), edit("a", "theirs"))
		}
		if q.done && q.is("put", "intents/") {
			r := b.repo(nil)
			b.clock.advance(time.Millisecond)
			theirs = mustCommit(t, r, "main", theirs, edit("b", "joined"))
		}
		return lose(q)
	})

	_, err := loser.CommitChanges(t.Context(), "main", base, edit("a", "mine"), testFields)

	var conflict *ConflictError
	if !errors.As(err, &conflict) || conflict.Head != theirs || !slices.Equal(conflict.Paths, []string{"a"}) {
		t.Fatalf("err %v, want a conflict on a at %s", err, theirs.Short())
	}
	if got := files(t, b.repo(nil), theirs); got["a"] != "theirs" || got["b"] != "joined" {
		t.Fatalf("files %v", got)
	}
	b.wantEmpty(t, "intents/", "locks/")
}

// A lost reply is not a lost swap: the branch says whether the commit landed, also when
// others have built on it since, or a rewrite has replaced it.
func TestUnansweredSwap(t *testing.T) {
	for _, tc := range []struct {
		name string
		then func(t *testing.T, b *testBucket, landed Hash)
	}{
		{"at the head", func(*testing.T, *testBucket, Hash) {}},
		{"under the head", func(t *testing.T, b *testBucket, landed Hash) {
			mustCommit(t, b.repo(nil), "main", landed, edit("mine", "changed again"))
		}},
		{"rewritten since", func(t *testing.T, b *testBucket, landed Hash) {
			b.rewriteAway(t, landed)
			b.rewriteAway(t, head(t, b.repo(nil), "main"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBucket(t)
			base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
			base = mustCommit(t, b.repo(nil), "main", base, edit("a", "a"))
			base = mustCommit(t, b.repo(nil), "main", base, edit("b", "b"))
			swaps := 0
			r := b.repo(func(q request) error {
				if q.done && q.is("put", "refs/") {
					swaps++
					tc.then(t, b, head(t, b.repo(nil), "main"))
					return errLost
				}
				return nil
			})

			id, err := r.CommitChanges(t.Context(), "main", base, edit("mine", "mine"), testFields)

			if err != nil || swaps != 1 {
				t.Fatalf("err %v after %d swaps, want success after the one that landed", err, swaps)
			}
			if c, err := r.Commit(t.Context(), id); err != nil || *c.Parent != base {
				t.Fatalf("returned %s: %v", id.Short(), err)
			}
		})
	}
}

// rewriteAway resets main from tip to its parent, as `pail rebase` publishes a rewrite.
func (b *testBucket) rewriteAway(t *testing.T, tip Hash) {
	t.Helper()
	r := b.repo(nil)
	ref, v, _, err := r.ReadRef(t.Context(), "main")
	if err != nil || ref.Commit != tip {
		t.Fatalf("main is not at %s: %v", tip.Short(), err)
	}
	c, err := r.Commit(t.Context(), tip)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprint("rw", ref.Epoch+1)
	prev := ""
	if ref.Rewrite != nil {
		prev = fmt.Sprintf(`"prev":%q,`, *ref.Rewrite)
	}
	record := fmt.Sprintf(`{"old":%q,"new":%q,%s"epoch":%d}`, tip, *c.Parent, prev, ref.Epoch+1)
	if err := r.Store.Put(t.Context(), ReflogKey("main", id), []byte(record)); err != nil {
		t.Fatal(err)
	}
	next := RefValue{Commit: *c.Parent, Recent: ref.Recent, Lineage: Lineage{Epoch: ref.Epoch + 1, Rewrite: &id}}
	if _, ok, err := r.Store.Cas(t.Context(), RefKey("main"), next.Encode(), &v); err != nil || !ok {
		t.Fatalf("rewrite: %v %v", ok, err)
	}
}

// A rewrite from before an attempt says nothing about it. Here one took the very commit (same
// parent, change and dates) off the branch that the writer then makes again: after a swap that
// never arrived, the old record must not pass for it.
func TestUnansweredSwapIgnoresOlderRewrites(t *testing.T) {
	for _, rewrittenSince := range []bool{false, true} {
		t.Run(fmt.Sprintf("rewritten since: %v", rewrittenSince), func(t *testing.T) {
			b := newTestBucket(t)
			base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
			base = mustCommit(t, b.repo(nil), "main", base, edit("a", "a"))
			before := mustCommit(t, b.repo(nil), "main", base, edit("mine", "mine"))
			b.rewriteAway(t, before)
			swaps := 0
			r := b.repo(func(q request) error {
				if q.done || !q.is("put", "refs/") {
					return nil
				}
				if swaps++; swaps > 1 {
					return nil
				}
				if rewrittenSince {
					b.rewriteAway(t, base)
				}
				return errLost
			})

			id := mustCommit(t, r, "main", base, edit("mine", "mine"))

			if swaps != 2 {
				t.Errorf("%d swaps, want another after the one that never arrived", swaps)
			}
			if got := head(t, b.repo(nil), "main"); got != id {
				t.Errorf("returned %s, but main is at %s", id.Short(), got.Short())
			}
			if !rewrittenSince && id != before {
				t.Errorf("made %s, not %s again: the old record was never in question", id.Short(), before.Short())
			}
		})
	}
}

// A swap that never arrived is tried once more, then reported.
func TestDroppedSwap(t *testing.T) {
	for drops, want := range []error{nil, nil, errLost} {
		b := newTestBucket(t)
		base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
		dropped := 0
		r := b.repo(func(q request) error {
			if !q.done && q.is("put", "refs/") && dropped < drops {
				dropped++
				return errLost
			}
			return nil
		})
		id, err := r.CommitChanges(t.Context(), "main", base, edit("a", "a"), testFields)
		if !errors.Is(err, want) || err == nil && head(t, r, "main") != id {
			t.Errorf("%d dropped: %v, want %v", drops, err, want)
		}
		b.wantEmpty(t, "locks/", "intents/")
	}
}

// lateSwap is a bucket that the first swap of a ref reaches late: the writer gets an error, and
// the swap takes effect when the next one arrives.
type lateSwap struct {
	store.Backend
	held func()
	done bool
}

func (b *lateSwap) Put(ctx context.Context, key string, data []byte, cond store.Cond) (store.Version, error) {
	if strings.HasPrefix(key, "refs/") && cond.IfMatch != nil && !b.done {
		if b.held == nil {
			b.held = func() { b.Backend.Put(ctx, key, data, cond) }
			return store.Version{}, errors.New("connection lost")
		}
		b.done = true
		b.held()
	}
	return b.Backend.Put(ctx, key, data, cond)
}

// A swap that lands after the writer looked for it is in the way of the writer's next one.
// That is no conflict: the change is on the branch.
func TestSwapThatLandsLate(t *testing.T) {
	mem := store.NewMemory()
	other := NewRepo(store.New(mem, "", "memory://"))
	base := mustCommit(t, other, "main", Hash{}, nil)
	r := NewRepo(store.New(&lateSwap{Backend: mem}, "", "memory://"))
	r.clock = newTestClock()
	id := mustCommit(t, r, "main", base, edit("a", "a"))
	if got := head(t, other, "main"); got != id {
		t.Fatalf("main is at %s, want %s", got.Short(), id.Short())
	}
	if log, _ := other.Log(t.Context(), id, 10); len(log) != 2 {
		t.Fatalf("%d commits, want 2", len(log))
	}
	if left, _ := other.Store.List(t.Context(), "intents/"); len(left) > 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// A batch's swap that landed unanswered: the writer reads its intent off the ref, whether
// its batch is still the head or not.
func TestUnansweredBatchSwap(t *testing.T) {
	for _, under := range []bool{false, true} {
		b := newTestBucket(t)
		base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
		rivals, swaps := 0, 0
		lose := losing(2, b.rival(t, &rivals))
		r := b.repo(func(q request) error {
			if q.done && q.is("put", "refs/") {
				if swaps++; swaps == 3 {
					if under {
						b.rival(t, &rivals)()
					}
					return errLost
				}
			}
			return lose(q)
		})

		id := mustCommit(t, r, "main", base, edit("mine", "mine"))

		log, landed := history(t, r)
		if swaps != 3 || len(landed) != 1 || len(log) != 2+rivals {
			t.Fatalf("under=%v: %d swaps, %d commits, intents %v", under, swaps, len(log), landed)
		}
		if !slices.ContainsFunc(log, func(e LogEntry) bool { return e.ID == id }) {
			t.Fatalf("under=%v: the returned commit is not on main", under)
		}
	}
}

// A combining writer whose lease went stale sends no swap and withdraws its intent.
func TestStaleCombinerMovesNoRef(t *testing.T) {
	b := newTestBucket(t)
	base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
	rivals, leases := 0, 0
	intended := false
	lose := losing(2, b.rival(t, &rivals))
	r := b.repo(func(q request) error {
		if !q.done && q.is("put", locksPrefix) {
			if leases++; leases > 1 {
				return store.ErrPermission
			}
		}
		if q.done && q.is("put", "intents/") {
			intended = true
			b.clock.advance(leaseTTL/2 + time.Second)
		}
		if intended && q.is("put", "refs/") {
			t.Error("a stale combiner sent a swap")
		}
		return lose(q)
	})
	r.commitDeadline = time.Hour

	_, err := r.CommitChanges(t.Context(), "main", base, edit("mine", "mine"), testFields)

	if !intended || !errors.Is(err, errLeaseStale) {
		t.Fatalf("intended %v, err %v, want a stale lease", intended, err)
	}
	b.wantEmpty(t, "intents/", "locks/")
}

// A writer that fails while its intent is pending withdraws it, before its lease goes: the
// lease alone keeps the objects the intent names.
func TestFailedCombinerWithdraws(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		want error
		hook func(cancel func()) func(request) error
	}{
		{"cancelled", context.Canceled, func(cancel func()) func(request) error {
			return func(q request) error {
				if q.done && q.is("put", "intents/") {
					cancel()
				}
				return nil
			}
		}},
		{"intent's reply lost", boom, func(func()) func(request) error {
			return func(q request) error {
				if q.done && q.is("put", "intents/") {
					return boom
				}
				return nil
			}
		}},
		{"round fails", boom, func(func()) func(request) error {
			intended := false
			return func(q request) error {
				if q.is("put", "intents/") {
					intended = true
				}
				if intended && q.is("put", "commits/") {
					return boom
				}
				return nil
			}
		}},
		{"deadline", errContended, func(func()) func(request) error {
			intended := false
			return func(q request) error {
				if q.is("put", "intents/") {
					intended = true
				}
				if intended && !q.done && q.is("put", "refs/") {
					return store.ErrPrecondition // always beaten
				}
				return nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBucket(t)
			base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rivals := 0
			lose := losing(2, b.rival(t, &rivals))
			hook := tc.hook(cancel)
			var last []string
			r := b.repo(func(q request) error {
				if q.done && q.op == "delete" {
					last = append(last, strings.SplitAfter(q.key, "/")[0])
				}
				if err := lose(q); err != nil {
					return err
				}
				return hook(q)
			})
			r.commitDeadline = time.Second

			_, err := r.CommitChanges(ctx, "main", base, edit("mine", "mine"), testFields)

			if !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
			b.wantEmpty(t, "intents/", "locks/")
			if !slices.Equal(last, []string{"intents/", "locks/"}) {
				t.Errorf("deleted %v, want the intent and then the lease", last)
			}
		})
	}
}

// Intents that must not land: gone stale, undecodable, on a branch below this one's name, or
// whose objects gc deleted after their writer died. None holds up the branch.
func TestIntentsThatDoNotLand(t *testing.T) {
	packed := string(noise(5000, 9))
	for _, tc := range []struct {
		name string
		// join: the writer still combines, but lands only itself.
		join bool
		put  func(t *testing.T, b *testBucket, in *intent)
	}{
		{"older than its writer's patience", false, func(t *testing.T, b *testBucket, in *intent) {
			b.putIntent(t, "main", in)
			b.clock.advance(intentMaxAge)
		}},
		{"of another branch", false, func(t *testing.T, b *testBucket, in *intent) { b.putIntent(t, "main/sub", in) }},
		{"not an intent", true, func(t *testing.T, b *testBucket, in *intent) {
			if err := b.repo(nil).Store.Put(t.Context(), intentKey("main", in.id), []byte(`{"id":1}`)); err != nil {
				t.Fatal(err)
			}
		}},
		{"its pack is gone", true, func(t *testing.T, b *testBucket, in *intent) {
			in.delta, _, _ = prepareFiles(map[string]FileEdit{"dead": write(packed)}, nil)
			b.putIntent(t, "main", in)
		}},
		{"its file is the head's directory", true, func(t *testing.T, b *testBucket, in *intent) {
			r := b.repo(nil)
			mustCommit(t, r, "main", head(t, r, "main"), map[string]FileEdit{"dead/x": write("x")})
			b.putIntent(t, "main", in)
		}},
		{"its base is gone", true, func(t *testing.T, b *testBucket, in *intent) {
			in.base = HashOf([]byte("collected"))
			b.putIntent(t, "main", in)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBucket(t)
			base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
			delta, _, _ := prepareFiles(edit("dead", "dead"), nil)
			tc.put(t, b, &intent{id: b.intentID(0), base: base, delta: delta, fields: Commit{Author: "x", Message: "dead"}})

			id := mustCommit(t, b.repo(nil), "main", base, edit("mine", "mine"))

			got := files(t, b.repo(nil), id)
			if _, dead := got["dead"]; dead || got["mine"] != "mine" {
				t.Errorf("files %v, want mine and not dead", keys(got))
			}
			if _, landed := history(t, b.repo(nil)); (len(landed) == 1) != tc.join {
				t.Errorf("landed by intent: %v, want %v", landed, tc.join)
			}
		})
	}
}

// Another writer's intent has a base this client cannot read: its commit is over MaxObject, or
// corrupt. The client's own change lands all the same.
func TestAnIntentWhoseBaseIsUnreadableStopsNoOne(t *testing.T) {
	b := newTestBucket(t)
	r := b.repo(nil)
	fields := testFields
	fields.Message = strings.Repeat("long ", 50_000)
	big, err := r.CommitChanges(t.Context(), "main", Hash{}, nil, fields)
	if err != nil {
		t.Fatal(err)
	}
	base := mustCommit(t, r, "main", big, edit("a", "a"))
	corrupt := HashOf([]byte("corrupt"))
	if err := r.Store.Put(t.Context(), CommitKey(corrupt), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	for i, at := range []Hash{big, corrupt} {
		delta, _, _ := prepareFiles(edit("theirs", "x"), nil)
		b.putIntent(t, "main", &intent{id: b.intentID(i), base: at, delta: delta})
	}
	capped := b.repo(nil)
	capped.MaxObject = 100_000
	id := mustCommit(t, capped, "main", base, edit("mine", "mine"))
	if got := files(t, capped, id); len(got) != 2 || got["mine"] != "mine" {
		t.Fatalf("files %v", keys(got))
	}
}

// Intents of a deleted branch do not stand in the way of a new one of its name.
func TestCreatingABranchIgnoresOldIntents(t *testing.T) {
	b := newTestBucket(t)
	delta, _, _ := prepareFiles(edit("dead", "dead"), nil)
	b.putIntent(t, "main", &intent{id: b.intentID(0), delta: delta, fields: Commit{Message: "dead"}})
	id := mustCommit(t, b.repo(nil), "main", Hash{}, edit("a", "a"))
	if got := files(t, b.repo(nil), id); len(got) != 1 {
		t.Fatalf("files %v", keys(got))
	}
}

func TestRecentIsBounded(t *testing.T) {
	b := newTestBucket(t)
	r := b.repo(nil)
	base := mustCommit(t, r, "main", Hash{}, nil)
	ref, v, _, _ := r.ReadRef(t.Context(), "main")
	for i := range recentMax {
		ref.Recent = append(ref.Recent, Landed{Intent: b.intentID(i), Commit: base})
	}
	old := ref.Recent
	if _, ok, err := r.Store.Cas(t.Context(), RefKey("main"), ref.Encode(), &v); !ok || err != nil {
		t.Fatal(ok, err)
	}
	b.clock.advance(time.Second)
	delta, _, _ := prepareFiles(edit("a", "a"), nil)
	b.putIntent(t, "main", &intent{id: b.intentID(0), base: base, delta: delta})

	id := mustCommit(t, r, "main", base, edit("b", "b"))

	got := recent(t, r)
	if len(got) != recentMax || !slices.Equal(got[:recentMax-2], old[2:]) || got[recentMax-1].Commit != id {
		t.Fatalf("recent has %d, want the newest %d", len(got), recentMax)
	}
}

// More intents wait than a ref remembers. A batch of them all pushed its oldest, the
// combiner's own, out of recent, and the combiner reported its landed change as a conflict.
func TestABatchFitsInRecent(t *testing.T) {
	b := newTestBucket(t)
	base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
	rivals, waiting := 0, false
	lose := losing(2, b.rival(t, &rivals))
	r := b.repo(func(q request) error {
		if q.done && q.is("put", "intents/") && !waiting {
			waiting = true
			for i := range recentMax + 1 {
				delta, _, _ := prepareFiles(edit(fmt.Sprintf("other%d", i), "x"), nil)
				b.putIntent(t, "main", &intent{id: fmt.Sprintf("%020d-%08x", b.clock.Now().UnixNano()+1, i), base: base, delta: delta})
			}
		}
		return lose(q)
	})

	id := mustCommit(t, r, "main", base, edit("mine", "mine"))

	if got := files(t, r, id); got["mine"] != "mine" {
		t.Fatalf("files %v", keys(got))
	}
	ref := recent(t, r)
	if _, landed := history(t, r); len(landed) != len(ref) || len(ref) != batchMax {
		t.Fatalf("%d intents landed, the ref remembers %d, want %d", len(landed), len(ref), batchMax)
	}
}

// Where writes to one object are rate-limited, a writer that lost once combines, and no
// sooner than the interval after it saw the ref move.
func TestRateLimitedSwaps(t *testing.T) {
	t.Setenv("PAIL_SWAP_INTERVAL_MS", "1000")
	b := newTestBucket(t)
	base := mustCommit(t, b.repo(nil), "main", Hash{}, nil)
	rivals := 0
	var swaps []time.Duration
	lose := losing(1, b.rival(t, &rivals))
	r := b.repo(func(q request) error {
		if !q.done && q.is("put", "refs/") {
			swaps = append(swaps, b.clock.Mono())
		}
		return lose(q)
	})
	mustCommit(t, r, "main", base, edit("a", "a"))
	if len(swaps) != 2 || swaps[1]-swaps[0] < time.Second {
		t.Fatalf("swaps at %v, want 2 a second apart", swaps)
	}
	if _, landed := history(t, r); len(landed) != 1 {
		t.Fatalf("landed by intent: %v, want the second attempt", landed)
	}
}

// An intent's soft relocations land where the head still has the file as the base did, and
// are dropped, without a conflict, where it does not.
func TestSoftRelocations(t *testing.T) {
	b := newTestBucket(t)
	r := b.repo(nil)
	contents := map[string]string{}
	edits := map[string]FileEdit{}
	for i, p := range []string{"changed", "deleted", "kept", "written"} {
		contents[p] = string(noise(5000, uint64(2*i+1)))
		edits[p] = write(contents[p])
	}
	base := mustCommit(t, r, "main", Hash{}, edits)
	c, err := r.Commit(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	was, err := r.Entries(t.Context(), c.Root)
	if err != nil {
		t.Fatal(err)
	}
	// The intent's writer packed all four again with its own file, so they moved.
	moved := map[string]FileEdit{"aaa": write(string(noise(5000, 77)))}
	for p, e := range edits {
		moved[p] = e
	}
	delta, uploads, _ := prepareFiles(moved, nil)
	if err := together(t.Context(), r.storing(nil, uploads)...); err != nil {
		t.Fatal(err)
	}
	in := &intent{id: b.intentID(0), base: base, fields: Commit{Message: "theirs"}, delta: map[string]*Entry{"aaa": delta["aaa"]}}
	rewritten, _, _ := prepareFiles(edit("written", "new"), nil)
	in.delta["written"] = rewritten["written"]
	for i := range was {
		in.relocs = append(in.relocs, reloc{from: was[i], to: *delta[was[i].Path]})
	}
	mustCommit(t, r, "main", base, map[string]FileEdit{"changed": write("now inline"), "deleted": {Delete: true}})
	putWithRelocs(t, r, in)

	id := mustCommit(t, r, "main", base, edit("mine", "mine"))

	got := files(t, b.repo(nil), id)
	want := map[string]string{"aaa": string(noise(5000, 77)), "changed": "now inline", "kept": contents["kept"], "mine": "mine", "written": "new"}
	if len(got) != len(want) {
		t.Fatalf("files %v", keys(got))
	}
	for p := range want {
		if got[p] != want[p] {
			t.Errorf("%s: wrong content", p)
		}
	}
	c, _ = r.Commit(t.Context(), id)
	kept, _, _ := r.Entry(t.Context(), c.Root, "kept")
	if !sameEntry(kept, *delta["kept"]) {
		t.Errorf("kept is at %+v, want where the intent moved it, %+v", kept.Loc, delta["kept"].Loc)
	}
	theirs, _ := r.Commit(t.Context(), *c.Parent)
	if changes, err := theirs.ChangeList(); err != nil || len(changes) != 2 {
		t.Errorf("the intent's commit lists %d changes (%v), want its 2 own: a move is none", len(changes), err)
	}
}

// A soft relocation is dropped where another has moved the file since its base, in the head or
// earlier in the same batch, though the content is the same.
func TestSoftRelocationOfAMovedFile(t *testing.T) {
	for _, oneBatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("one batch: %v", oneBatch), func(t *testing.T) {
			b := newTestBucket(t)
			r := b.repo(nil)
			big := write(string(noise(5000, 1)))
			base := mustCommit(t, r, "main", Hash{}, map[string]FileEdit{"big": big})
			c, err := r.Commit(t.Context(), base)
			if err != nil {
				t.Fatal(err)
			}
			was, _, err := r.Entry(t.Context(), c.Root, "big")
			if err != nil {
				t.Fatal(err)
			}
			// relocate leaves an intent that packed big again, with a file of its own.
			relocate := func(rank int, own string) Entry {
				delta, uploads, _ := prepareFiles(map[string]FileEdit{own: write(string(noise(5000, uint64(rank+10)))), "big": big}, nil)
				if err := together(t.Context(), r.storing(nil, uploads)...); err != nil {
					t.Fatal(err)
				}
				putWithRelocs(t, r, &intent{
					id: b.intentID(rank), base: base, fields: Commit{Message: own},
					delta: map[string]*Entry{own: delta[own]}, relocs: []reloc{{from: was, to: *delta["big"]}},
				})
				return *delta["big"]
			}

			first := relocate(1, "one")
			if !oneBatch {
				mustCommit(t, r, "main", base, edit("x", "x"))
			}
			second := relocate(2, "two")
			id := mustCommit(t, r, "main", base, edit("y", "y"))

			if got := files(t, r, id); got["one"] == "" || got["two"] == "" {
				t.Fatalf("files %v, want both intents landed", keys(got))
			}
			c, err = r.Commit(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := r.Entry(t.Context(), c.Root, "big")
			if err != nil {
				t.Fatal(err)
			}
			if sameEntry(first, second) || sameEntry(first, was) {
				t.Fatal("the intents did not move big to packs of their own")
			}
			if !sameEntry(got, first) {
				t.Errorf("big is in pack %s, want the first intent's, %s (the second's is %s)",
					got.Loc.Pack.Short(), first.Loc.Pack.Short(), second.Loc.Pack.Short())
			}
		})
	}
}

// putWithRelocs stores in as a Rust writer would, with its relocations.
func putWithRelocs(t *testing.T, r *Repo, in *intent) {
	t.Helper()
	data, err := in.encode()
	if err != nil {
		t.Fatal(err)
	}
	var from, to []Entry
	for _, rl := range in.relocs {
		from, to = append(from, rl.from), append(to, rl.to)
	}
	page := func(es []Entry) string {
		raw, err := EncodePage(&Page{Entries: es})
		if err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(raw)
	}
	data = bytes.Replace(data, []byte(`"fields":`), fmt.Appendf(nil, `"reloc_from":%q,"reloc_to":%q,"fields":`, page(from), page(to)), 1)
	if err := r.Store.Put(t.Context(), intentKey("main", in.id), data); err != nil {
		t.Fatal(err)
	}
}

// One request of a commit fails, whichever it is: the context is cancelled before it or after
// it, its reply is lost, or it never arrives. The call leaves no lease and no intent, reports
// success only for a commit on the branch, reports no conflict with itself, and lands the
// change at most once.
func TestAnyRequestMayFail(t *testing.T) {
	boom := errors.New("boom")
	for _, contended := range []bool{false, true} {
		for _, fault := range []string{"cancelled before", "cancelled after", "lost request", "lost reply"} {
			for n := 1; ; n++ {
				b := newTestBucket(t)
				setup := b.repo(nil)
				base := mustCommit(t, setup, "main", Hash{}, edit("old", "old"))
				if contended {
					mustCommit(t, setup, "main", base, edit("other", "other"))
				}
				ctx, cancel := context.WithCancel(t.Context())
				rivals := 0
				lose := func(request) error { return nil }
				if contended {
					lose = losing(2, b.rival(t, &rivals))
				}
				var mu sync.Mutex
				requests, hit := 0, ""
				r := b.repo(func(q request) error {
					if err := lose(q); err != nil {
						return err
					}
					if q.done != (fault == "cancelled after" || fault == "lost reply") {
						return nil
					}
					mu.Lock()
					defer mu.Unlock()
					if requests++; requests != n {
						return nil
					}
					hit = q.op + " " + q.key
					if strings.HasPrefix(fault, "cancelled") {
						cancel()
						return nil
					}
					return boom
				})
				r.commitDeadline = time.Second
				id, err := r.CommitChanges(ctx, "main", base, map[string]FileEdit{
					"mine": write("mine"), "packed": write(strings.Repeat("packed ", 50)),
				}, testFields)
				cancel()
				what := fmt.Sprintf("contended %v, request %d (%s) %s", contended, n, hit, fault)
				if hit == "" && err == nil {
					if n < 6 {
						t.Fatalf("%s: a commit of %d requests", what, n)
					}
					break
				}
				if errors.Is(err, ErrConflict) {
					t.Errorf("%s: %v", what, err)
				}
				log, _ := history(t, setup)
				landed := 0
				for _, e := range log {
					changes, cerr := ParseChanges(e.Commit.Changes)
					if cerr != nil {
						t.Fatal(cerr)
					}
					if _, mine := changes["mine"]; mine {
						landed++
						if err == nil && e.ID != id {
							t.Errorf("%s: returned %s, landed as %s", what, id.Short(), e.ID.Short())
						}
					}
				}
				if landed > 1 || err == nil && landed != 1 {
					t.Errorf("%s: landed %d times, error %v", what, landed, err)
				}
				files(t, setup, head(t, setup, "main"))
				for _, prefix := range []string{"intents/", "locks/"} {
					left := b.keys(t, prefix)
					if hit == "put refs/main" && prefix == "intents/" && err == nil {
						continue // a batch that landed unanswered leaves its intents (batchSwapLostRun)
					}
					// A delete that never arrives leaves what it was for, until it is too old to count.
					if len(left) > 0 && hit != "delete "+left[0] {
						t.Errorf("%s: left behind %v", what, left)
					}
				}
			}
		}
	}
}

// Many writers on one branch, some sharing a Repo: every change lands once, in one line, and
// nothing is left behind.
func TestContendedWritersLoseNothing(t *testing.T) {
	const repos, each, commits = 4, 5, 8
	backend := store.NewMemory()
	client := func() *Repo { return NewRepo(store.New(backend, "", "memory://")) }
	first := mustCommit(t, client(), "main", Hash{}, nil)
	var wg sync.WaitGroup
	for i := range repos {
		r := client()
		for j := range each {
			wg.Go(func() {
				at := first
				for k := range commits {
					path := fmt.Sprintf("%d/%d/%d", i, j, k)
					id, err := r.CommitChanges(t.Context(), "main", at, edit(path, path), testFields)
					if err != nil {
						t.Errorf("%s: %v", path, err)
						return
					}
					at = id
				}
			})
		}
	}
	wg.Wait()

	r := client()
	log, landed := history(t, r)
	if len(log) != repos*each*commits+1 {
		t.Errorf("history has %d commits, want %d", len(log), repos*each*commits+1)
	}
	got := files(t, r, head(t, r, "main"))
	if len(got) != repos*each*commits {
		t.Errorf("%d files, want %d", len(got), repos*each*commits)
	}
	for p, data := range got {
		if p != data {
			t.Errorf("%s has %q", p, data)
		}
	}
	for _, prefix := range []string{"locks/", "intents/"} {
		if left, err := r.Store.List(t.Context(), prefix); err != nil || len(left) > 0 {
			t.Errorf("left behind: %v (%v)", left, err)
		}
	}
	t.Logf("%d of %d commits landed by combining", len(landed), len(log))
}

// stallOnIntent makes the CLI writer args (in wc) publish an intent and then kills it, so
// that the intent stays pending. An older intent that nobody can land keeps it from combining
// at once.
func stallOnIntent(t *testing.T, r *Repo, branch, wc string, args ...string) (id string, data []byte) {
	t.Helper()
	decoy := fmt.Sprintf("%020d-00000000", time.Now().UnixNano())
	if err := r.Store.Put(t.Context(), intentKey(branch, decoy), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	cmd := pailCmd(wc, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the CLI's intent", func() bool {
		ids, err := r.listIntents(t.Context(), branch)
		if err != nil || len(ids) < 2 {
			return false
		}
		id = ids[1]
		return true
	})
	cmd.Process.Kill()
	cmd.Wait()
	data, err := r.Store.Get(t.Context(), intentKey(branch, id))
	if err != nil {
		t.Fatalf("the CLI landed before it was killed: %v\n%s", err, out.String())
	}
	if err := r.Store.Delete(t.Context(), intentKey(branch, decoy)); err != nil {
		t.Fatal(err)
	}
	return id, data
}

// Go lands the intent of a Rust writer that died: its change, message and relocations.
func TestGoLandsARustIntent(t *testing.T) {
	pailBin(t)
	dir := t.TempDir()
	url := "file://" + filepath.Join(dir, "bucket")
	pail(t, dir, "init", url)
	pail(t, dir, "clone", url, "wc")
	wc := filepath.Join(dir, "wc")
	put := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(wc, path), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 16 small packs at the tip, from which the CLI's next commit relocates (amortize.rs).
	want := map[string]string{}
	for i := range 17 {
		p := fmt.Sprintf("old%02d", i)
		want[p] = string(noise(600, uint64(2*i+1)))
		if i == 0 {
			want[p] = "inline"
		}
		put(p, []byte(want[p]))
		pail(t, wc, "add", "-A")
		pail(t, wc, "commit", "-m", p)
	}
	s, err := store.Open(t.Context(), url, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRepo(s)
	branch, err := r.DefaultBranch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	base := head(t, r, branch)
	want["new"] = string(noise(5000, 99))
	put("new", []byte(want["new"]))
	if err := os.Remove(filepath.Join(wc, "old00")); err != nil {
		t.Fatal(err)
	}
	delete(want, "old00")
	pail(t, wc, "add", "-A")
	const message = "from Rust <&>  "
	id, data := stallOnIntent(t, r, branch, wc, "commit", "-m", message)

	in, err := decodeIntent(id, data)
	if err != nil {
		t.Fatal(err)
	}
	if in.base != base || len(in.delta) != 2 || in.delta["new"] == nil || in.delta["old00"] != nil {
		t.Fatalf("decoded base %s, delta %v", in.base.Short(), in.delta)
	}
	if len(in.relocs) == 0 {
		t.Fatal("the CLI's intent has no relocations; the test means to land some")
	}
	// Go's own encoding is Rust's, but for the relocations Go does not write.
	ours, err := in.encode()
	if err != nil {
		t.Fatal(err)
	}
	i, j := bytes.Index(data, []byte(`"reloc_from"`)), bytes.Index(data, []byte(`"fields"`))
	if theirs := slices.Concat(data[:i], data[j:]); !bytes.Equal(ours, theirs) {
		t.Fatalf("encoded\n%s\nwant\n%s", ours, theirs)
	}

	mine := mustCommit(t, r, branch, base, edit("mine", "mine"))
	want["mine"] = "mine"

	c, err := r.Commit(t.Context(), mine)
	if err != nil || c.Parent == nil {
		t.Fatal(err)
	}
	theirs, err := r.Commit(t.Context(), *c.Parent)
	if err != nil || theirs.Meta["pail.intent"] != id || theirs.Message != message || theirs.Author != "Tester <t@example.com>" {
		t.Fatalf("under Go's commit: %+v %v, want the Rust writer's", theirs, err)
	}
	for _, rl := range in.relocs {
		if e, _, err := r.Entry(t.Context(), c.Root, rl.to.Path); err != nil || !sameEntry(e, rl.to) {
			t.Errorf("%s was not relocated (%v)", rl.to.Path, err)
		}
	}
	pail(t, dir, "clone", url, "check")
	for p, data := range want {
		if got, err := os.ReadFile(filepath.Join(dir, "check", p)); err != nil || string(got) != data {
			t.Errorf("the CLI reads %s wrong (%v)", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "check", "old00")); err == nil {
		t.Error("old00 was not deleted")
	}
}

// The CLI lands the intent of a Go writer that died.
func TestRustLandsAGoIntent(t *testing.T) {
	pailBin(t)
	dir := t.TempDir()
	url := "file://" + filepath.Join(dir, "bucket")
	pail(t, dir, "init", url)
	pail(t, dir, "clone", url, "wc")
	wc := filepath.Join(dir, "wc")
	s, err := store.Open(t.Context(), url, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRepo(s)
	branch, err := r.DefaultBranch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	base := head(t, r, branch)
	contents := map[string]string{"inline": "go <&>  ", "packed": string(noise(5000, 5)), "huge": string(noise(3_000_000, 6))}
	edits := map[string]FileEdit{}
	for p, data := range contents {
		edits[p] = write(data)
	}
	delta, uploads, _ := prepareFiles(edits, nil)
	if err := together(t.Context(), r.storing(nil, uploads)...); err != nil {
		t.Fatal(err)
	}
	in := &intent{
		id: fmt.Sprintf("%020d-00000000", time.Now().UnixNano()), base: base, delta: delta,
		fields: Commit{Author: "Go <g@example.com>", AuthorDate: "1 +0000", Committer: "Go <g@example.com>", CommitterDate: "1 +0000", Message: "from Go  ", Meta: map[string]string{"k": "v"}},
	}
	data, err := in.encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Store.Put(t.Context(), intentKey(branch, in.id), data); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(wc, "rust"), []byte("rust"), 0o644); err != nil {
		t.Fatal(err)
	}
	pail(t, wc, "add", "-A")
	pail(t, wc, "commit", "-m", "from Rust")

	ref, _, _, err := r.ReadRef(t.Context(), branch)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := landedAs(ref.Recent, in.id)
	if !ok {
		t.Fatalf("recent %v lacks Go's intent", ref.Recent)
	}
	c, err := r.Commit(t.Context(), id)
	if err != nil || c.Message != in.fields.Message || c.Meta["k"] != "v" || c.Meta["pail.intent"] != in.id {
		t.Fatalf("landed as %+v %v", c, err)
	}
	got := files(t, r, ref.Commit)
	contents["rust"] = "rust"
	for p, data := range contents {
		if got[p] != data {
			t.Errorf("%s: wrong content", p)
		}
	}
}

// Rust and Go writers on one branch of one bucket at once, with gc running: every commit
// lands once and reads back.
func TestRustAndGoWritersLoseNothing(t *testing.T) {
	pailBin(t)
	dir := t.TempDir()
	url := "file://" + filepath.Join(dir, "bucket")
	pail(t, dir, "init", url)
	const rustWriters, goWriters, rustCommits, goCommits = 4, 6, 6, 12
	for i := range rustWriters {
		pail(t, dir, "clone", url, fmt.Sprint("wc", i))
	}
	client := func() *Repo {
		s, err := store.Open(t.Context(), url, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return NewRepo(s)
	}
	r := client()
	branch, err := r.DefaultBranch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	base := head(t, r, branch)
	// Some inline, some packed.
	content := func(path string) string { return strings.Repeat(path+"\n", 1+len(path)%3*40) }

	want := map[string]string{}
	var wg sync.WaitGroup
	for i := range rustWriters {
		for k := range rustCommits {
			p := fmt.Sprintf("rust%d-%d", i, k)
			want[p] = content(p)
		}
		wg.Go(func() {
			wc := filepath.Join(dir, fmt.Sprint("wc", i))
			for k := range rustCommits {
				p := fmt.Sprintf("rust%d-%d", i, k)
				if err := os.WriteFile(filepath.Join(wc, p), []byte(content(p)), 0o644); err != nil {
					t.Error(err)
				}
				for _, args := range [][]string{{"add", "-A"}, {"commit", "-m", p}} {
					if out, err := tryPail(wc, args...); err != nil {
						t.Errorf("pail %v: %v\n%s", args, err, out)
						return
					}
				}
			}
		})
	}
	for i := range goWriters {
		for k := range goCommits {
			p := fmt.Sprintf("go%d-%d", i, k)
			want[p] = content(p)
		}
		c := r // half of them share a Repo
		if i%2 == 1 {
			c = client()
		}
		wg.Go(func() {
			at := base
			for k := range goCommits {
				p := fmt.Sprintf("go%d-%d", i, k)
				fields := testFields
				fields.Message = p
				id, err := c.CommitChanges(t.Context(), branch, at, edit(p, content(p)), fields)
				if err != nil {
					t.Errorf("%s: %v", p, err)
					return
				}
				at = id
			}
		})
	}
	stop, collected := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(collected)
		for {
			if out, err := tryPail(dir, "gc", url, "--grace-hours", "0", "--wait-secs", "60"); err != nil {
				t.Errorf("gc: %v\n%s", err, out)
			}
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	wg.Wait()
	close(stop)
	<-collected

	fresh := client()
	tip := head(t, fresh, branch)
	log, err := fresh.Log(t.Context(), tip, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	combined := 0
	for _, e := range log {
		seen[e.Commit.Subject()]++
		if e.Commit.Meta["pail.intent"] != "" {
			combined++
		}
	}
	got := files(t, fresh, tip)
	for p, data := range want {
		if seen[p] != 1 || got[p] != data {
			t.Errorf("%s: landed %d times, reads back %v", p, seen[p], got[p] == data)
		}
	}
	if len(log) != len(want)+1 {
		t.Errorf("history has %d commits, want %d", len(log), len(want)+1)
	}
	for _, prefix := range []string{"locks/", "intents/"} {
		if left, err := fresh.Store.List(t.Context(), prefix); err != nil || len(left) > 0 {
			t.Errorf("left behind: %v (%v)", left, err)
		}
	}
	t.Logf("%d of %d commits landed by combining", combined, len(log))
}

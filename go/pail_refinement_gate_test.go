package pail

// The bucket the refinement harness (pail_refinement_test.go) runs on: its clock, its book
// of writes, and the gate each real Go client sees it through.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ArchAstro/pail/go/store"
)

const (
	// modelTick is a tick of the model's clock (verify/bucket.qnt): a sixth of leaseTTL.
	modelTick = 100 * time.Second
	// modelSkew is SKEW in bucket.qnt: how far a client's wall clock runs ahead of the store's.
	modelSkew = 1 * modelTick
	// settleTimeout is how long, in real time, a released client may take to its next request.
	settleTimeout = 20 * time.Second
)

// modelEpoch is the store's clock at tick 0.
var modelEpoch = time.Unix(1_700_000_000, 0)

// modelClock is every client's clock. It stands still until the scenario ticks. Only a
// refresher's sleep waits for that; a shorter one (a poll's, a backoff's) is over at once, as
// what the client does next waits at the gate anyway.
type modelClock struct {
	// changed is told when a sleep begins.
	changed func()

	mu       sync.Mutex
	at       time.Duration
	reads    time.Duration
	sleepers map[chan struct{}]time.Duration
}

func (c *modelClock) ticks() int64 { return int64(c.Mono() / modelTick) }

func (c *modelClock) Mono() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

// Now never gives a time twice: intents made in one tick sort in the order they were made.
func (c *modelClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	return modelEpoch.Add(c.at + modelSkew + c.reads)
}

func (c *modelClock) Sleep(ctx context.Context, d time.Duration) error {
	if d < modelTick {
		return ctx.Err()
	}
	woken := make(chan struct{})
	c.mu.Lock()
	c.sleepers[woken] = c.at + d
	c.mu.Unlock()
	c.changed()
	select {
	case <-woken:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.sleepers, woken)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// tick moves time on by one tick and ends the sleeps that are over.
func (c *modelClock) tick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at += modelTick
	for woken, until := range c.sleepers {
		if until <= c.at {
			delete(c.sleepers, woken)
			close(woken)
		}
	}
}

func (c *modelClock) sleeping() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sleepers)
}

// book is what every write to the bucket leaves for the refinement map, whoever made it.
type book struct {
	// epoch counts the times the grace period elapsed.
	epoch int
	// versions counts each object's writes and deletes (store.qnt's versions), and written is
	// the epoch of its last write.
	versions map[string]int64
	written  map[string]int
	// holders is who wrote each lease, and leasedAt the tick of its last write.
	holders  map[string]string
	leasedAt map[string]int64
	// refVersions numbers the versions the store gave the branch's ref, and refs has each one's
	// value: refs[n-1] is version n's.
	refVersions map[store.Version]int64
	refs        []*RefValue
	// packs is what each pack held when it was written.
	packs map[Hash][]PackBlob
}

// put writes an object for actor. h.mu is held.
func (h *pailHarness) put(actor, key string, data []byte, cond store.Cond) (store.Version, error) {
	// Checked even if the object is there already, when the create changes nothing: a writer
	// that should have reused another's pack would store the same bytes again.
	if err := h.checkNamed(actor, key, data); err != nil {
		h.fail("%s stores a bad %s: %v", actor, key, err)
	}
	v, err := h.bucket.Put(h.ctx, key, data, cond)
	if err != nil {
		return v, err
	}
	b := &h.book
	b.versions[key]++
	b.written[key] = b.epoch
	switch {
	case key == RefKey(modelBranch):
		ref, err := DecodeRef(data)
		if err != nil {
			h.fail("%s wrote a ref that does not decode: %v", actor, err)
			return v, nil
		}
		b.refs = append(b.refs, ref)
		b.refVersions[v] = int64(len(b.refs))
	case strings.HasPrefix(key, locksPrefix):
		b.holders[key] = actor
		b.leasedAt[key] = h.clock.ticks()
	}
	return v, nil
}

// checkNamed checks that an object named by its content holds it, and notes a pack's
// contents. The model names a pack by its writer.
func (h *pailHarness) checkNamed(actor, key string, data []byte) error {
	kind, name, _ := strings.Cut(key, "/")
	if !slices.Contains([]string{"commits", "pages", "packs", "chunks"}, kind) {
		return nil
	}
	id, err := ParseHash(strings.TrimSuffix(name, ".pack"))
	if err != nil {
		return err
	}
	switch kind {
	case "commits":
		_, err := DecodeCommit(id, data)
		return err
	case "pages":
		_, err := DecodeStoredPage(id, data)
		return err
	case "chunks":
		if data, err = DecodeBlob(data, uint64(len(modelChunk(storedNames()[id])))); err != nil {
			return err
		}
	case "packs":
		blobs, err := PackIndex(data)
		if err != nil {
			return err
		}
		for _, b := range blobs {
			raw, err := DecodeBlob(data[b.Off:b.Off+b.Len], b.RawLen)
			if err != nil || HashOf(raw) != b.Hash {
				return fmt.Errorf("blob %s does not read back (%v)", b.Hash.Short(), err)
			}
		}
		mine := commitIDOf(actor)
		if was, ok := h.packNames[id]; ok && was != mine {
			return fmt.Errorf("it is %s's as well, which the model counts as another pack", was)
		}
		if was, ok := h.packOf[mine]; ok && was != id {
			return fmt.Errorf("it is their second pack, after %s", was.Short())
		}
		h.packNames[id], h.packOf[mine], h.packData[mine], h.book.packs[id] = mine, id, data, blobs
	}
	if HashOf(data) != id {
		return errors.New("its name is not its content's")
	}
	return nil
}

// remove deletes an object. Deleting what is gone changes nothing (store.qnt's deleted).
// h.mu is held.
func (h *pailHarness) remove(key string) error {
	err := h.bucket.Delete(h.ctx, key)
	if err == nil {
		h.book.versions[key]++
	}
	return err
}

// ---------- the gate ----------

// reqKind is a request the model counts as a step.
type reqKind string

const (
	putLease     reqKind = "PutLease"
	listLeases   reqKind = "ListLeases"
	readRef      reqKind = "ReadRef"
	putCommit    reqKind = "PutCommit"
	swapBranch   reqKind = "Swap"
	createRef    reqKind = "CreateBranch"
	putIntent    reqKind = "PutIntent"
	listIntents  reqKind = "ListIntents"
	getIntent    reqKind = "GetIntent"
	deleteIntent reqKind = "DeleteIntent"
	// A refresher's put, which the store applies when released, and then its reply.
	refreshLease reqKind = "RefreshLease"
	ackLease     reqKind = "AckLease"
)

// delivery is what becomes of a released request (Delivery in store.qnt).
type delivery string

const (
	answered delivery = "Answered"
	lost     delivery = "Lost"
	dropped  delivery = "Dropped"
)

// held is a request waiting at the gate.
type held struct {
	kind    reqKind
	key     string
	release chan delivery
}

var (
	errNoReply = errors.New("the request timed out")
	errOver    = errors.New("the scenario is over")
)

// gate is the bucket as one Go client sees it. It holds each request the model counts as a
// step until the scenario releases it, and lets the rest through: commit and page reads, and
// the delete of a writer's lease, which the model makes part of its return.
type gate struct {
	h *pailHarness
	w *goWriter
	// free holds nothing: for a step the model takes whole (making a stack).
	free bool
}

var _ store.Backend = (*gate)(nil)

// hold waits for the scenario to release a request.
func (g *gate) hold(ctx context.Context, kind reqKind, key string) (delivery, error) {
	if g.free {
		return answered, ctx.Err()
	}
	h, w := g.h, g.w
	q := &held{kind, key, make(chan delivery, 1)}
	h.mu.Lock()
	h.arrived(w, q)
	h.mu.Unlock()
	h.notify()
	done := ctx.Done()
	if _, ok := ctx.Deadline(); ok && kind != refreshLease && kind != ackLease {
		// A request's deadline is real time, and a scenario takes no model time for its steps:
		// on a machine that is slow enough the writer would give up where the model's waits.
		done = nil
	}
	select {
	case d := <-q.release:
		return d, nil
	case <-h.over:
		return "", errOver
	case <-done:
		h.mu.Lock()
		defer h.mu.Unlock()
		select {
		case d := <-q.release:
			return d, nil
		default:
		}
		if w.unhold(q); kind != refreshLease && kind != ackLease {
			h.fail("%s gave up its %s %s: %v", w.name, kind, key, ctx.Err())
		}
		return "", ctx.Err()
	}
}

// through performs a request that the scenario released, with the harness locked, and tells
// the harness that it is answered.
func (g *gate) through(do func()) {
	g.h.mu.Lock()
	do()
	g.w.awaiting--
	g.h.mu.Unlock()
	g.h.notify()
}

func (g *gate) Put(ctx context.Context, key string, data []byte, cond store.Cond) (v store.Version, err error) {
	h, w := g.h, g.w
	var kind reqKind
	switch {
	case key == RefKey(modelBranch):
		kind = swapBranch
	case strings.HasPrefix(key, "refs/"):
		kind = createRef
	case strings.HasPrefix(key, "commits/"):
		kind = putCommit
	case strings.HasPrefix(key, "intents/"):
		kind = putIntent
	case strings.HasPrefix(key, locksPrefix):
		kind = putLease
		h.mu.Lock()
		if h.book.versions[key] > 0 {
			kind = refreshLease
		}
		h.mu.Unlock()
	case strings.HasPrefix(key, "pages/"), strings.HasPrefix(key, "packs/"), strings.HasPrefix(key, "chunks/"):
		// The model stores a commit's pages, pack and chunks with it, in one step.
		if err := g.uploading(ctx); err != nil {
			return v, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.put(w.name, key, data, cond)
	default:
		return v, fmt.Errorf("the harness does not know the object %s", key)
	}
	how, err := g.hold(ctx, kind, key)
	if err != nil {
		return v, err
	}
	g.through(func() {
		if how != dropped {
			v, err = h.put(w.name, key, data, cond)
		}
		if how != answered {
			// Not a transient error: the store would send the request again, unseen by the model.
			v, err = store.Version{}, errNoReply
		}
		h.wrote(w, kind, key, v, err)
	})
	if kind == refreshLease && how == answered {
		if _, herr := g.hold(ctx, ackLease, key); herr != nil {
			return store.Version{}, herr
		}
		g.through(func() {})
	}
	return v, err
}

// uploading waits for the scenario to release the upload of w's commits.
func (g *gate) uploading(ctx context.Context) error {
	if g.free {
		return ctx.Err()
	}
	g.h.mu.Lock()
	open := g.w.uploads
	g.h.mu.Unlock()
	select {
	case <-open:
		return nil
	case <-g.h.over:
		return errOver
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gate) Get(ctx context.Context, key string, max int64) (data []byte, v store.Version, err error) {
	var kind reqKind
	switch {
	case key == RefKey(modelBranch):
		kind = readRef
	case strings.HasPrefix(key, "intents/"):
		kind = getIntent
	default:
		if err := ctx.Err(); err != nil {
			return nil, v, err
		}
		return g.h.bucket.Get(ctx, key, max)
	}
	if _, err := g.hold(ctx, kind, key); err != nil {
		return nil, v, err
	}
	g.through(func() {
		data, v, err = g.h.bucket.Get(g.h.ctx, key, max)
		if kind == readRef && !g.free {
			g.h.readBranch(g.w, v, err)
		}
	})
	return data, v, err
}

func (g *gate) GetRange(ctx context.Context, key string, off, length int64) ([]byte, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return g.h.bucket.GetRange(ctx, key, off, length)
}

func (g *gate) Head(ctx context.Context, key string) (store.ObjInfo, error) {
	if err := ctx.Err(); err != nil {
		return store.ObjInfo{}, err
	}
	return g.h.bucket.Head(ctx, key)
}

func (g *gate) Delete(ctx context.Context, key string) (err error) {
	if !strings.HasPrefix(key, "intents/") {
		g.h.mu.Lock()
		defer g.h.mu.Unlock()
		return g.h.remove(key)
	}
	if _, err := g.hold(ctx, deleteIntent, key); err != nil {
		return err
	}
	g.through(func() { err = g.h.remove(key) })
	return err
}

func (g *gate) List(ctx context.Context, prefix string) (out []store.ObjInfo, err error) {
	h := g.h
	var kind reqKind
	switch prefix {
	case locksPrefix:
		kind = listLeases
	case intentPrefix(modelBranch):
		kind = listIntents
	default:
		if g.free {
			return h.bucket.List(ctx, prefix)
		}
		return nil, fmt.Errorf("the harness does not know the listing of %s", prefix)
	}
	sent := h.clock.ticks()
	if _, err := g.hold(ctx, kind, prefix); err != nil {
		return nil, err
	}
	g.through(func() {
		out, err = h.bucket.List(h.ctx, prefix)
		// A lease's LastModified is the tick it landed at. The lister reads its clock when it
		// sends the request and the model lists when the scenario releases it, so the time
		// moves back by the ticks between: the lease is as old to the lister as to the model.
		waited := h.clock.ticks() - sent
		for i := range out {
			if at, ok := h.book.leasedAt[out[i].Key]; ok {
				out[i].Modified = modelEpoch.Add(time.Duration(at-waited) * modelTick)
			}
		}
		if kind == listIntents {
			h.listedIntents(g.w, out)
		}
	})
	return out, err
}

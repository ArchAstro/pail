package pail

// The Go write path checked against the Quint model of pail (verify/pail.qnt), by the same
// scenarios as the Rust one (verify/scenarios.qnt, tests/refinement.rs).
//
// A model action is one request a client makes to the bucket. Each client that Go implements
// is a real Repo with a goroutine in CommitChanges or CreateBranch, behind a gate that holds
// the requests the model counts as steps until the scenario releases them
// (pail_refinement_gate_test.go). What Go does not implement (gc, rewrites, landing a stack,
// and commits that relocate files or start from a known head) the model plays itself: the
// harness makes the model's writes to the bucket for it (pail_refinement_standin_test.go). After
// every action the whole bucket and every real client, as read off its requests and its
// lease (pail_refinement_state_test.go), must equal the model's state. verify/README.md has the
// mapping.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	refinements "github.com/ArchAstro/quint-refinements/bindings/go"

	"github.com/ArchAstro/pail/go/store"
)

const modelBranch = "main"

// Every scenario runs. In these not every client is Go's: the model plays those named, from
// their first step that Go does not implement. (It plays gc too, in all of them.)
var (
	// playedThenGo: Go's clients take steps after the model's, on what those left.
	playedThenGo = map[string]string{
		"rewordCarriesRun":              "carol",
		"rewordAfterLostSwapRun":        "carol",
		"gcKeepsRewrittenHistoryRun":    "carol",
		"undoCarriesRun":                "carol dave",
		"resetAfterLostSwapRun":         "carol dave",
		"resetCarriesRun":               "carol",
		"resetConflictRun":              "carol",
		"landTwiceRun":                  "alice",
		"rebaseDropParentRun":           "carol",
		"locateAfterDropRun":            "bob carol dave",
		"locateThroughUndoRun":          "bob carol dave",
		"locateThroughRewordsRun":       "bob carol dave",
		"knownHeadAfterRewriteRun":      "bob carol",
		"repackRacesStaleWriterRun":     "carol",
		"repackRacesChangedPathRun":     "carol dave",
		"carryKeepsPacksRun":            "carol",
		"softDroppedWhenHeadChangedRun": "bob",
		"softDroppedInCombineRun":       "bob",
	}
	// goThenPlayed: Go's clients only make what the model's then act on. The scenario's
	// subject is not checked in Go.
	goThenPlayed = map[string]string{
		"rewriteMovedRun":                      "carol dave",
		"rewriteLostThenRewrittenRun":          "carol dave",
		"rewriteSwapDroppedRun":                "carol",
		"rewordKeepsRecentRun":                 "dave",
		"undoTwiceRun":                         "alice bob dave",
		"landAfterResetRun":                    "alice bob",
		"landFastForwardRun":                   "alice carol",
		"landAfterRewordRun":                   "alice dave",
		"landConflictRun":                      "alice",
		"landAfterResetDropRun":                "alice carol",
		"rebaseDropTipRun":                     "carol",
		"rebaseReorderRun":                     "carol",
		"rebaseConflictRun":                    "carol",
		"rebaseEmptyRun":                       "dave",
		"knownHeadRun":                         "bob",
		"knownHeadStaleRun":                    "bob",
		"knownHeadAfterCombineRun":             "dave",
		"locateThroughReorderRun":              "carol dave",
		"rebaseSquashRun":                      "carol",
		"rebaseSquashUnderRun":                 "carol",
		"rebaseSquashConflictRun":              "carol",
		"rebaseSquashOverwritesRun":            "carol",
		"rebaseSquashEmptyRun":                 "carol",
		"staleRewriterRefusesRun":              "carol",
		"staleLanderRefusesRun":                "alice",
		"repackKeepsContentRun":                "carol",
		"gcWaitsForARepackReusingAnOldPackRun": "carol",
		"rebaseReorderKeepsPacksRun":           "carol",
		"rebaseSquashKeepsPacksRun":            "carol",
		"rebaseSquashLaterPackWinsRun":         "carol",
		"landCopyKeepsPacksRun":                "alice",
		"softKeptRun":                          "bob",
		"softDroppedWhenHeadRelocatedRun":      "bob carol",
	}
)

func TestPailRefinesTheModel(t *testing.T) {
	artifact, err := Artifact()
	if err != nil {
		t.Fatal(err)
	}
	fixtures, err := refinements.FixtureTableFromArtifact("scenarios", artifact)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixtures.Validate(artifact); err != nil {
		t.Fatal(err)
	}
	if n := len(artifact.Scenarios); n != 89 {
		t.Fatalf("%d scenarios, want every one of verify/scenarios.qnt (89)", n)
	}
	for _, played := range []map[string]string{playedThenGo, goThenPlayed} {
		for name := range played {
			if !slices.ContainsFunc(artifact.Scenarios, func(s refinements.ArtifactScenario) bool { return s.Name == name }) {
				t.Errorf("%s is no scenario", name)
			}
		}
	}
	for i := range artifact.Scenarios {
		s := &artifact.Scenarios[i]
		t.Run(s.Name, func(t *testing.T) {
			t.Parallel()
			refineScenario(t, s, fixtures)
		})
	}
}

func refineScenario(t *testing.T, s *refinements.ArtifactScenario, fixtures *refinements.FixtureTable) {
	initial, err := refinements.FromITFJSON(s.InitialState)
	if err != nil {
		t.Fatal(err)
	}
	h, err := newPailHarness(t, initial, fixtures)
	if err != nil {
		t.Fatal(err)
	}
	session, err := refinements.NewRefinementSession(s, h.Snapshot(), Retrieve, fixtures)
	if err != nil {
		t.Fatal(err)
	}
	driver := &Driver[*pailHarness]{Implementation: h}
	var trace []string
	broken := func(err error) {
		t.Helper()
		t.Fatalf("%v\nafter:\n  %s\nclients:\n%s", err, strings.Join(trace, "\n  "), h.describe())
	}
	byGo, goAfter, byModel := 0, false, map[string]bool{}
	for i := range s.Steps {
		if s.Steps[i].Kind != refinements.StepAction {
			continue
		}
		action, err := session.NextAction()
		if err != nil {
			broken(err)
		}
		h.actor = ""
		if h.next, err = h.modelNext(&s.Steps[i]); err != nil {
			broken(err)
		}
		evidence, err := driver.RunPrimitive("scenarios."+action.Name, []refinements.ResolvedAction{*action})
		step := fmt.Sprintf("%d %s %v", s.Steps[i].Index, action.Name, action.Arguments)
		switch {
		case h.actor == "":
		case h.standIns[h.actor]:
			step += " (played by the model)"
			if h.actor != gcName {
				byModel[h.actor] = true
			}
		default:
			byGo++
			goAfter = goAfter || len(byModel) > 0
		}
		trace = append(trace, step)
		if err == nil {
			err = h.failed()
		}
		if err != nil {
			broken(err)
		}
		if err := session.Record(evidence[0]); err != nil {
			broken(err)
		}
		// The binding takes a field that the snapshot lacks from the model. None may be.
		if !refinements.Equal(h.state, h.next) {
			broken(errors.New("the snapshot is not all of the model's state"))
		}
	}
	run, err := session.Finish()
	if err != nil {
		broken(err)
	}
	if byGo == 0 {
		t.Error("no step was Go's")
	}
	before, after := goThenPlayed[s.Name], playedThenGo[s.Name]
	if played := strings.Join(slices.Sorted(maps.Keys(byModel)), " "); played != before+after || goAfter != (after != "") {
		t.Errorf("the model played %q (Go's clients acting after: %t), which is not as listed above", played, goAfter)
	}
	t.Logf("refined %d obligations; %d of %d steps by Go clients", run.Evaluated, byGo, len(trace))
}

// ---------- the clients ----------

// goWriter is a model client that Go runs, and what its requests show of it.
type goWriter struct {
	name   string
	repo   *Repo
	cancel context.CancelFunc

	// held are the requests it waits at (it makes some together: an upload and a listing, a
	// poll's two reads, a round's uploads or deletes), and refresh its refresher's, beside them.
	held, refresh []*held
	// awaiting counts the requests released and not yet answered.
	awaiting int
	// uploads is closed while a released upload may store pages, packs and chunks.
	uploads chan struct{}

	// The call: CreateBranch (branching) or CommitChanges of delta on base. reuse are the
	// paths it writes with content its base has elsewhere, each to where (bucket.qnt reuseOf).
	base      commitID
	delta     map[string]string
	reuse     map[string]commitID
	branching bool
	stacked   bool

	// outcome is what it returned, as the model names it ("" until then).
	outcome  string
	err      error
	returned Hash

	// attempts counts the ref reads that began one; seen is the version the last one read.
	attempts int64
	seen     int64
	// latest is the ref's version as the client last read it or won it.
	latest int64
	// reading: an attempt's ref read went through, and its swap has not been sent.
	// rechecking: a swap went unanswered, or was never sent (the lease check refused it), so
	// the next ref read is the recheck.
	reading, rechecking bool

	// combining is where it is on the combining path ("" before its intent).
	combining string
	intent    string
	intentAt  int64
	round     goRound

	// Its lease's refresher (Timing in world.qnt), but for what the lease itself tells.
	leased    bool
	leaseSent int64
	timer     goTimer
}

// goRound is a combining writer's poll and round (Comb in world.qnt).
type goRound struct {
	// head is the version of the ref that the poll read, 0 until then.
	head   int64
	polled bool
	listed []string
	batch  []Hash
}

type goTimer struct {
	done, sent, checked int64
	inflight, landed    bool
}

func (w *goWriter) holds(kinds ...reqKind) bool {
	return slices.ContainsFunc(w.held, func(q *held) bool { return slices.Contains(kinds, q.kind) })
}

func (w *goWriter) unhold(q *held) {
	gone := func(p *held) bool { return p == q }
	w.held, w.refresh = slices.DeleteFunc(w.held, gone), slices.DeleteFunc(w.refresh, gone)
}

// pailHarness is one scenario's bucket and clients.
type pailHarness struct {
	// ctx is for the harness's own reads and writes.
	ctx      context.Context
	clock    *modelClock
	bucket   *store.Memory
	fixtures *refinements.FixtureTable
	// observer reads the bucket past every gate.
	observer *Repo
	// changed is told of every request held or answered; over ends every request.
	changed, over chan struct{}
	running       sync.WaitGroup

	// mu guards what the clients' goroutines change: the book, the writers, err.
	mu      sync.Mutex
	book    book
	writers map[string]*goWriter
	err     error

	// Only the scenario's goroutine uses the rest.

	// names and hashes relate commits to their model names.
	names  map[Hash]commitID
	hashes map[commitID]Hash
	// packNames are the packs' model names, packOf their hashes and packData their bytes.
	packNames map[Hash]commitID
	packOf    map[commitID]Hash
	packData  map[commitID][]byte
	// records are the reflog records the model made, by their number, and back.
	records   map[int64]string
	recordNos map[string]int64
	// tombs are the model's keys and bodies of objects as last seen, kept for when they go.
	tombs map[string]refinements.MapEntry

	// state is the model's state, which the last snapshot equals, and next the one that the
	// step being taken leads to.
	state, next refinements.Record
	// actor is who takes the step: a client, gc, or "" for the world.
	actor string
	// standIns are the clients (and gc) the model plays.
	standIns map[string]bool
}

const gcName = "gc"

func newPailHarness(t *testing.T, initial refinements.RuntimeValue, fixtures *refinements.FixtureTable) (*pailHarness, error) {
	h := &pailHarness{
		ctx:    context.Background(),
		bucket: store.NewMemory(), fixtures: fixtures,
		changed: make(chan struct{}, 1), over: make(chan struct{}),
		book: book{
			versions: map[string]int64{}, written: map[string]int{},
			holders: map[string]string{}, leasedAt: map[string]int64{},
			refVersions: map[store.Version]int64{}, packs: map[Hash][]PackBlob{},
		},
		writers: map[string]*goWriter{},
		names:   map[Hash]commitID{}, hashes: map[commitID]Hash{},
		packNames: map[Hash]commitID{}, packOf: map[commitID]Hash{}, packData: map[commitID][]byte{},
		records: map[int64]string{}, recordNos: map[string]int64{},
		tombs:    map[string]refinements.MapEntry{},
		standIns: map[string]bool{gcName: true},
	}
	h.clock = &modelClock{changed: h.notify, sleepers: map[chan struct{}]time.Duration{}}
	h.observer = NewRepo(store.New(h.bucket, "", "memory://"))
	t.Cleanup(func() {
		close(h.over)
		h.mu.Lock()
		for _, w := range h.writers {
			if w.cancel != nil {
				w.cancel()
			}
		}
		h.mu.Unlock()
		h.running.Wait()
	})
	if err := checkModelContents(); err != nil {
		return nil, err
	}
	state, ok := initial.(refinements.Record)
	if !ok {
		return nil, fmt.Errorf("the initial state is %s", initial)
	}
	h.state = state
	for _, c := range entries(state["clients"]) {
		h.writers[textOf(c.Key)] = &goWriter{name: textOf(c.Key), uploads: make(chan struct{})}
	}
	// The branch's root commit, made by a client of its own, long ago.
	root := idOf(at(state, "bucket", "refs", modelBranch, "body", "commit"))
	files := deltaOf(at(state, "bucket", "commits", root, "body", "tree"))
	made, err := h.freeRepo(root.last()).CommitChanges(h.ctx, modelBranch, Hash{}, editsOf(files), modelFields(root.last()))
	if err != nil {
		return nil, err
	}
	h.names[made], h.hashes[root] = root, made
	for key := range h.book.holders {
		delete(h.book.holders, key)
		delete(h.book.versions, key)
	}
	h.book.epoch++
	return h, h.failed()
}

func (h *pailHarness) repoOn(g *gate) *Repo {
	r := NewRepo(store.New(g, "", "memory://"))
	r.clock = h.clock
	// The model has no deadlines, and lets any writer combine or wait: one that is not the
	// oldest combines once the ref has stood still for a tick.
	r.LeaseWait, r.commitDeadline, r.takeover = 1e6*time.Hour, 1e6*time.Hour, modelTick
	return r
}

// freeRepo is a client of the writer named, whose requests nothing holds.
func (h *pailHarness) freeRepo(name string) *Repo {
	return h.repoOn(&gate{h: h, w: &goWriter{name: name}, free: true})
}

func (h *pailHarness) notify() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

// fail records that a client did what the model has no word for. h.mu is held.
func (h *pailHarness) fail(format string, args ...any) {
	if h.err == nil {
		h.err = fmt.Errorf(format, args...)
	}
}

func (h *pailHarness) failed() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

// until waits for something the clients are about to do; ready runs with h.mu held.
func (h *pailHarness) until(what string, ready func() bool) error {
	end := time.Now().Add(settleTimeout)
	for {
		h.mu.Lock()
		ok, err := ready(), h.err
		h.mu.Unlock()
		if err != nil || ok {
			return err
		}
		if time.Now().After(end) {
			return fmt.Errorf("not within %s: %s", settleTimeout, what)
		}
		select {
		case <-h.changed:
		case <-time.After(time.Millisecond):
		}
	}
}

// start runs a client's call, and notes what it returns.
func (h *pailHarness) start(w *goWriter, call func(ctx context.Context, r *Repo) (Hash, error)) error {
	ctx, cancel := context.WithCancel(context.Background())
	h.mu.Lock()
	w.repo, w.cancel = h.repoOn(&gate{h: h, w: w}), cancel
	h.mu.Unlock()
	h.running.Go(func() {
		defer cancel()
		id, err := call(ctx, w.repo)
		h.mu.Lock()
		h.finished(w, id, err)
		h.mu.Unlock()
		h.notify()
	})
	return h.settle(w)
}

// ---------- what the requests show (h.mu is held) ----------

func (h *pailHarness) finished(w *goWriter, id Hash, err error) {
	var conflict *ConflictError
	switch {
	case err == nil && w.branching:
		w.outcome = "Branched"
	case err == nil:
		w.outcome, w.returned = "Published", id
	case errors.As(err, &conflict):
		w.outcome = "Conflicted"
		if head := h.refAt(w.latest).Commit; conflict.Head != head {
			h.fail("%s's conflict is at %s, but the head it read is %s", w.name, conflict.Head.Short(), head.Short())
		}
	default:
		w.outcome = "Unknown"
	}
	w.err = err
	w.leased, w.leaseSent, w.timer = false, 0, goTimer{}
	if len(w.held) > 0 || len(w.refresh) > 0 {
		h.fail("%s returned with requests on their way", w.name)
	}
}

// noteLease notes when w comes to hold a lease: its refresher sleeps from then.
func (h *pailHarness) noteLease(w *goWriter) {
	if _, held := w.refreshed(); held != w.leased {
		w.leased, w.timer = held, goTimer{done: h.clock.ticks()}
	}
}

// refreshed is when w's lease counts as last refreshed, in ticks, if it holds one.
func (w *goWriter) refreshed() (int64, bool) {
	if w.repo == nil {
		return 0, false
	}
	w.repo.leases.mu.Lock()
	defer w.repo.leases.mu.Unlock()
	l := w.repo.leases.current
	if l == nil {
		return 0, false
	}
	return int64(l.refreshedAt() / modelTick), true
}

// arrived notes a request w makes.
func (h *pailHarness) arrived(w *goWriter, q *held) {
	now := h.clock.ticks()
	if w.outcome != "" {
		h.fail("%s makes a %s request after it returned", w.name, q.kind)
	}
	h.noteLease(w)
	switch q.kind {
	case refreshLease:
		w.timer.inflight, w.timer.sent = true, now
		w.refresh = append(w.refresh, q)
		return
	case ackLease:
		w.refresh = append(w.refresh, q)
		return
	case putLease:
		w.leaseSent = now
	case swapBranch, createRef:
		w.timer.checked = now // only a passed lease.check lets it go
	case readRef:
		if w.reading && w.combining == "" {
			w.reading, w.rechecking = false, true
		}
		if !w.rechecking && w.combining == "" {
			w.attempts++
		}
	case putIntent:
		w.combining = "Intending"
	}
	if w.holds(q.kind) && !slices.Contains([]reqKind{putCommit, getIntent, deleteIntent}, q.kind) {
		h.fail("%s makes a second %s request at once", w.name, q.kind)
	}
	w.held = append(w.held, q)
}

// wrote notes an answered write.
func (h *pailHarness) wrote(w *goWriter, kind reqKind, key string, v store.Version, err error) {
	switch kind {
	case swapBranch:
		if err == nil {
			w.latest = h.book.refVersions[v]
		}
	case putIntent:
		w.intent = strings.TrimSuffix(strings.TrimPrefix(key, intentPrefix(modelBranch)), ".json")
	case putCommit:
		if w.combining != "" {
			id, _ := ParseHash(strings.TrimPrefix(key, "commits/"))
			w.round.batch = append(w.round.batch, id)
		}
	}
}

// readBranch notes an answered read of the branch's ref.
func (h *pailHarness) readBranch(w *goWriter, v store.Version, err error) {
	n := h.book.refVersions[v]
	if err != nil || n == 0 {
		h.fail("%s's read of the ref failed: %v", w.name, err)
		return
	}
	w.latest = n
	switch {
	case w.rechecking:
		w.rechecking = false
	case w.combining != "":
		w.round.head = n
	default:
		w.seen = n
	}
}

// listedIntents notes an answered listing of the intents.
func (h *pailHarness) listedIntents(w *goWriter, objs []store.ObjInfo) {
	if w.combining == "" {
		return
	}
	w.round.polled, w.round.listed = true, nil
	for _, o := range objs {
		id := strings.TrimSuffix(strings.TrimPrefix(o.Key, intentPrefix(modelBranch)), ".json")
		w.round.listed = append(w.round.listed, h.intentWriter(id))
	}
}

func (h *pailHarness) intentWriter(id string) string {
	for _, w := range h.writers {
		if w.intent == id {
			return w.name
		}
	}
	h.fail("intent %s is no client's", id)
	return ""
}

// ---------- releasing requests ----------

// settle waits until w waits at a request or has returned, with every released one answered.
func (h *pailHarness) settle(w *goWriter) error {
	return h.until(w.name+" makes its next request or returns", func() bool {
		return w.awaiting == 0 && (w.outcome != "" || len(w.held) > 0)
	})
}

// releaseOne lets w's request of a kind through, waiting for it if w makes it alongside
// another. The model says it is w's next step.
func (h *pailHarness) releaseOne(w *goWriter, kind reqKind, how delivery) error {
	stuck := false
	err := h.until(w.name+" makes a "+string(kind), func() bool {
		if w.awaiting > 0 {
			return false
		}
		if w.holds(kind) {
			return true
		}
		stuck = w.outcome != "" || len(w.held) > 0 && !togetherWith(kind, w.held)
		return stuck
	})
	if err != nil {
		return err
	}
	if stuck {
		return fmt.Errorf("the model's next step for %s is %s, but %s", w.name, kind, w.describe())
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch kind {
	case readRef:
		w.reading = !w.rechecking && w.combining == ""
	case swapBranch:
		w.reading, w.rechecking = false, how != answered
	}
	h.send(w, w.held[slices.IndexFunc(w.held, func(q *held) bool { return q.kind == kind })], how)
	return nil
}

// togetherWith reports whether a writer makes a request of kind at once with those it has
// made, so that it may be yet to come.
func togetherWith(kind reqKind, made []*held) bool {
	for _, pair := range [][2]reqKind{{putCommit, listIntents}, {readRef, listIntents}} {
		for _, q := range made {
			if kind == pair[0] && q.kind == pair[1] || kind == pair[1] && q.kind == pair[0] {
				return true
			}
		}
	}
	return false
}

// send lets a held request through. h.mu is held.
func (h *pailHarness) send(w *goWriter, q *held, how delivery) {
	w.unhold(q)
	w.awaiting++
	q.release <- how
}

// release lets w's request of a kind through, and waits for what w does next.
func (h *pailHarness) release(w *goWriter, kind reqKind, how delivery) error {
	if err := h.releaseOne(w, kind, how); err != nil {
		return err
	}
	return h.settle(w)
}

// drain releases every request of the kinds as w makes it, until it waits at another or
// returns.
func (h *pailHarness) drain(w *goWriter, kinds ...reqKind) error {
	for {
		if err := h.settle(w); err != nil {
			return err
		}
		h.mu.Lock()
		i := slices.IndexFunc(w.held, func(q *held) bool { return slices.Contains(kinds, q.kind) })
		if i >= 0 {
			h.send(w, w.held[i], answered)
		}
		h.mu.Unlock()
		if i < 0 {
			return nil
		}
	}
}

// uploading runs f while w's pages, packs and chunks may be stored.
func (h *pailHarness) uploading(w *goWriter, f func() error) error {
	h.mu.Lock()
	open := w.uploads
	h.mu.Unlock()
	close(open)
	defer func() {
		h.mu.Lock()
		w.uploads = make(chan struct{})
		h.mu.Unlock()
	}()
	return f()
}

// refreshersSettle waits until every refresher sleeps or waits at the gate.
func (h *pailHarness) refreshersSettle() error {
	return h.until("every refresher sleeps or has sent its request", func() bool {
		leases, waiting := 0, h.clock.sleeping()
		for _, w := range h.writers {
			if _, held := w.refreshed(); held {
				leases++
			}
			waiting += len(w.refresh)
		}
		return waiting == leases
	})
}

// then is what the harness makes of a step that went through (err is nil), with h.mu held: w
// may still be making the second of two requests.
func (h *pailHarness) then(err error, note func() error) error {
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return note()
}

// ---------- the actions ----------

// goStep is the step's client if Go runs it.
func (h *pailHarness) goStep(args []refinements.RuntimeValue) *goWriter {
	h.actor = textOf(args[0])
	if h.standIns[h.actor] {
		return nil
	}
	return h.writers[h.actor]
}

// Begin starts CommitChanges. A delta that writes a big file with the content it has is a
// repack, which moves the file to another pack. Go has none.
func (h *pailHarness) Begin(args []refinements.RuntimeValue) error {
	w, base, delta := h.goStep(args), idOf(args[1]), deltaOf(args[2])
	if w == nil {
		return h.modelPlays(args)
	}
	tree := deltaOf(at(h.state, "bucket", "commits", base, "body", "tree"))
	for path, content := range delta {
		if tree[path] == content && len(content) > 1 {
			return h.modelPlays(args)
		}
	}
	w.base, w.delta, w.reuse = base, delta, h.reuseOf(base, tree, delta)
	expected := h.hashes[base]
	return h.start(w, func(ctx context.Context, r *Repo) (Hash, error) {
		return r.CommitChanges(ctx, modelBranch, expected, editsOf(delta), modelFields(w.name))
	})
}

// reuseOf is what a commit of delta on base reuses (bucket.qnt reuseOf): the big files whose
// content the base has at another path, each to the pack it is in there (huge ones, whose
// chunks are named by their content, to the root).
func (h *pailHarness) reuseOf(base commitID, tree, delta map[string]string) map[string]commitID {
	out := map[string]commitID{}
	locs := at(h.state, "bucket", "commits", base, "body", "locs")
	for path, content := range delta {
		for other, has := range tree {
			switch {
			case other == path || has != content || tree[path] == content:
			case isBig(content):
				out[path] = idOf(at(locs, other))
			case isHuge(content):
				out[path] = "root"
			}
		}
	}
	return out
}

func (h *pailHarness) Lease(args []refinements.RuntimeValue) error {
	if w := h.goStep(args); w != nil {
		return h.release(w, putLease, answered)
	}
	return h.modelPlays(args)
}

func (h *pailHarness) CheckLeases(args []refinements.RuntimeValue) error {
	if w := h.goStep(args); w != nil {
		return h.release(w, listLeases, answered)
	}
	return h.modelPlays(args)
}

func (h *pailHarness) ReadRef(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	if err := h.then(nil, func() error {
		if w.rechecking {
			return fmt.Errorf("%s rechecks a swap where the model begins an attempt", w.name)
		}
		return nil
	}); err != nil {
		return err
	}
	return h.release(w, readRef, answered)
}

func (h *pailHarness) Recheck(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	if err := h.then(nil, func() error {
		if !w.rechecking {
			return fmt.Errorf("%s has no unanswered swap to recheck", w.name)
		}
		return nil
	}); err != nil {
		return err
	}
	return h.release(w, readRef, answered)
}

// Upload is the commit stored with its pages, pack and chunks, and the listing of the
// intents made meanwhile.
func (h *pailHarness) Upload(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	if err := h.releaseOne(w, listIntents, answered); err != nil {
		return err
	}
	return h.uploading(w, func() error { return h.release(w, putCommit, answered) })
}

func (h *pailHarness) Swap(args []refinements.RuntimeValue) error {
	if w := h.goStep(args); w != nil {
		return h.release(w, swapBranch, deliveryOf(args[1]))
	}
	return h.modelPlays(args)
}

// Intend is the intent written. The scenario's times must follow the order they are written
// in, as the real ids do.
func (h *pailHarness) Intend(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	w.intentAt = intOf(args[1])
	return h.then(h.release(w, putIntent, answered), func() error {
		w.newRound()
		return h.intentsInOrder(w)
	})
}

// intentsInOrder checks that w's intent sorts among the others' as the scenario has them: by
// time, then by writer (before in combine.qnt).
func (h *pailHarness) intentsInOrder(w *goWriter) error {
	for _, o := range h.writers {
		if o.intent == "" || o == w {
			continue
		}
		before := cmp.Or(cmp.Compare(o.intentAt, w.intentAt), strings.Compare(o.name, w.name)) < 0
		if before != (o.intent < w.intent) {
			return fmt.Errorf("the intents of %s and %s sort otherwise than the scenario's times %d and %d",
				o.name, w.name, o.intentAt, w.intentAt)
		}
	}
	return nil
}

func (w *goWriter) newRound() { w.combining, w.round = "Polling", goRound{} }

func (w *goWriter) returnedOrPolls() error {
	if w.outcome == "" {
		w.newRound()
	}
	return nil
}

func (h *pailHarness) PollRef(args []refinements.RuntimeValue) error {
	return h.poll(args, readRef)
}

func (h *pailHarness) PollList(args []refinements.RuntimeValue) error {
	return h.poll(args, listIntents)
}

// poll is one of a poll's two reads. After both the writer withdraws its intent (it landed,
// or cannot) or goes on.
func (h *pailHarness) poll(args []refinements.RuntimeValue, kind reqKind) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	return h.then(h.release(w, kind, answered), func() error {
		if w.round.head > 0 && w.round.polled {
			w.combining = "Deciding"
			if w.holds(deleteIntent) {
				w.combining = "Withdrawing"
			}
		}
		return nil
	})
}

// Wait is the writer, not the oldest, polling again.
func (h *pailHarness) Wait(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	return h.then(nil, func() error {
		if !w.holds(readRef, listIntents) {
			return fmt.Errorf("%s does not wait: %s", w.name, w.describe())
		}
		w.newRound()
		return nil
	})
}

// Gather is the intents read and the round's commits stored.
func (h *pailHarness) Gather(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	if err := h.then(nil, func() error {
		if !w.holds(getIntent, putCommit) {
			return fmt.Errorf("%s does not combine: %s", w.name, w.describe())
		}
		return nil
	}); err != nil {
		return err
	}
	err := h.uploading(w, func() error { return h.drain(w, getIntent, putCommit) })
	return h.then(err, func() error {
		switch {
		case w.holds(swapBranch):
			w.combining = "BatchSwapping"
		case len(w.round.batch) > 0:
			// The swap was never sent: the lease check refused it, and the writer reads the ref.
			w.combining, w.rechecking = "BatchRechecking", true
		default:
			w.newRound()
		}
		return nil
	})
}

func (h *pailHarness) BatchSwap(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	return h.then(h.release(w, swapBranch, deliveryOf(args[1])), func() error {
		switch {
		case w.rechecking:
			w.combining = "BatchRechecking"
		case w.holds(deleteIntent):
			w.combining = "Cleaning"
		default:
			w.newRound()
		}
		return nil
	})
}

func (h *pailHarness) Cleanup(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	return h.then(h.drain(w, deleteIntent), w.returnedOrPolls)
}

func (h *pailHarness) BatchRecheck(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	return h.then(h.release(w, readRef, answered), w.returnedOrPolls)
}

func (h *pailHarness) Withdraw(args []refinements.RuntimeValue) error {
	if w := h.goStep(args); w != nil {
		return h.release(w, deleteIntent, answered)
	}
	return h.modelPlays(args)
}

// BeginBranch starts CreateBranch of the client's own branch at the branch's head.
func (h *pailHarness) BeginBranch(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	w.branching, w.base = true, idOf(at(h.state, "bucket", "refs", modelBranch, "body", "commit"))
	head := h.hashes[w.base]
	return h.start(w, func(ctx context.Context, r *Repo) (Hash, error) {
		return Hash{}, r.CreateBranch(ctx, w.name, head)
	})
}

func (h *pailHarness) CreateBranch(args []refinements.RuntimeValue) error {
	return h.release(h.goStep(args), createRef, deliveryOf(args[1]))
}

// Stack is the client's commit on its branch, which nothing else writes: a step the model
// takes whole.
func (h *pailHarness) Stack(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
	defer cancel()
	_, err := h.freeRepo(w.name).CommitChanges(ctx, w.name, h.hashes[w.base], editsOf(deltaOf(args[1])), modelFields(w.name))
	w.stacked = true
	return err
}

// Tick moves the clock on, and every refresher whose sleep ends sends its request.
func (h *pailHarness) Tick([]refinements.RuntimeValue) error {
	if err := h.refreshersSettle(); err != nil {
		return err
	}
	h.clock.tick()
	if err := h.refreshersSettle(); err != nil {
		return err
	}
	return h.modelActs("")
}

// RefreshLand is a refresher's put reaching the store, or not.
func (h *pailHarness) RefreshLand(args []refinements.RuntimeValue) error {
	w, how := h.goStep(args), deliveryOf(args[1])
	if w == nil {
		return h.modelPlays(args)
	}
	return h.then(h.releaseRefresh(w, refreshLease, how), func() error {
		if how == answered {
			w.timer.landed = true
		} else {
			w.timer = goTimer{done: h.clock.ticks(), checked: w.timer.checked}
		}
		return nil
	})
}

// RefreshAck is its reply, after which it sleeps again.
func (h *pailHarness) RefreshAck(args []refinements.RuntimeValue) error {
	w := h.goStep(args)
	if w == nil {
		return h.modelPlays(args)
	}
	return h.then(h.releaseRefresh(w, ackLease, answered), func() error {
		w.timer = goTimer{done: h.clock.ticks(), checked: w.timer.checked}
		return nil
	})
}

func (h *pailHarness) releaseRefresh(w *goWriter, kind reqKind, how delivery) error {
	h.mu.Lock()
	if len(w.refresh) != 1 || w.refresh[0].kind != kind {
		h.mu.Unlock()
		return fmt.Errorf("%s's refresher is not at its %s", w.name, kind)
	}
	h.send(w, w.refresh[0], how)
	h.mu.Unlock()
	if err := h.until(w.name+"'s "+string(kind)+" is answered", func() bool { return w.awaiting == 0 }); err != nil {
		return err
	}
	return h.refreshersSettle()
}

// GraceElapses makes every object old.
func (h *pailHarness) GraceElapses([]refinements.RuntimeValue) error {
	h.book.epoch++
	return h.modelActs("")
}

// What Go has no code for, the model plays.

func (h *pailHarness) BeginSoft(args []refinements.RuntimeValue) error    { return h.modelPlays(args) }
func (h *pailHarness) BeginKnown(args []refinements.RuntimeValue) error   { return h.modelPlays(args) }
func (h *pailHarness) BeginRewrite(args []refinements.RuntimeValue) error { return h.modelPlays(args) }
func (h *pailHarness) BeginRebase(args []refinements.RuntimeValue) error  { return h.modelPlays(args) }
func (h *pailHarness) BeginUndo(args []refinements.RuntimeValue) error    { return h.modelPlays(args) }
func (h *pailHarness) BeginReset(args []refinements.RuntimeValue) error   { return h.modelPlays(args) }
func (h *pailHarness) RwStore(args []refinements.RuntimeValue) error      { return h.modelPlays(args) }
func (h *pailHarness) RwRead(args []refinements.RuntimeValue) error       { return h.modelPlays(args) }
func (h *pailHarness) RwSwap(args []refinements.RuntimeValue) error       { return h.modelPlays(args) }
func (h *pailHarness) RwRecheck(args []refinements.RuntimeValue) error    { return h.modelPlays(args) }
func (h *pailHarness) BeginLand(args []refinements.RuntimeValue) error    { return h.modelPlays(args) }
func (h *pailHarness) LdRead(args []refinements.RuntimeValue) error       { return h.modelPlays(args) }
func (h *pailHarness) LdSwap(args []refinements.RuntimeValue) error       { return h.modelPlays(args) }
func (h *pailHarness) LdRecheck(args []refinements.RuntimeValue) error    { return h.modelPlays(args) }
func (h *pailHarness) Locate(args []refinements.RuntimeValue) error       { return h.modelPlays(args) }

func (h *pailHarness) GcLease([]refinements.RuntimeValue) error        { return h.modelActs(gcName) }
func (h *pailHarness) GcCheckLeases([]refinements.RuntimeValue) error  { return h.modelActs(gcName) }
func (h *pailHarness) GcMark([]refinements.RuntimeValue) error         { return h.modelActs(gcName) }
func (h *pailHarness) GcListCommits([]refinements.RuntimeValue) error  { return h.modelActs(gcName) }
func (h *pailHarness) GcDeleteCommit([]refinements.RuntimeValue) error { return h.modelActs(gcName) }
func (h *pailHarness) GcListPages([]refinements.RuntimeValue) error    { return h.modelActs(gcName) }
func (h *pailHarness) GcDeletePage([]refinements.RuntimeValue) error   { return h.modelActs(gcName) }
func (h *pailHarness) GcListPacks([]refinements.RuntimeValue) error    { return h.modelActs(gcName) }
func (h *pailHarness) GcDeletePack([]refinements.RuntimeValue) error   { return h.modelActs(gcName) }
func (h *pailHarness) GcListChunks([]refinements.RuntimeValue) error   { return h.modelActs(gcName) }
func (h *pailHarness) GcDeleteChunk([]refinements.RuntimeValue) error  { return h.modelActs(gcName) }
func (h *pailHarness) GcDone([]refinements.RuntimeValue) error         { return h.modelActs(gcName) }

// ---------- for a failure's report ----------

func (w *goWriter) describe() string {
	var at []string
	for _, q := range slices.Concat(w.held, w.refresh) {
		at = append(at, string(q.kind)+" "+q.key)
	}
	switch {
	case w.outcome != "":
		return fmt.Sprintf("%s returned %s (%v)", w.name, w.outcome, w.err)
	case len(at) == 0:
		return w.name + " is at no request"
	}
	return fmt.Sprintf("%s waits at %s", w.name, strings.Join(at, ", "))
}

func (h *pailHarness) describe() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, name := range slices.Sorted(maps.Keys(h.writers)) {
		if h.standIns[name] {
			out = append(out, "  "+name+" is played by the model")
		} else {
			out = append(out, "  "+h.writers[name].describe())
		}
	}
	return strings.Join(out, "\n")
}

package pail

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ArchAstro/pail/go/internal/serde"
	"github.com/ArchAstro/pail/go/store"
)

// Landing under contention (src/repo.rs commit_combining, verify/combine.qnt). A writer that
// lost its direct swaps publishes an intent, its change under intents/<branch>/<id>.json.
// Each round reads the ref and the pending intents, builds one commit per intent on the
// head, oldest first, stores them all and lands the batch with one swap that also records
// them in the ref's recent list. So whoever wins lands everyone's work, and a lost race
// usually means that someone landed yours. The oldest intent's writer combines; the others
// watch the ref, and take over if it stands still.

const (
	// combinerTakeover is how long the ref may stand still before the writers waiting for
	// the oldest intent's combine themselves.
	combinerTakeover = 1500 * time.Millisecond
	// recentMax is how many landed intents a ref remembers, and batchMax how many a round
	// lands. A writer finds its landed intent in recent or takes it for a conflict, so a batch
	// must fit there, and stay there for a round after its own.
	recentMax = 512
	batchMax  = recentMax / 2
	// intentMaxAge is how old an intent may be: its writer gave up long before.
	intentMaxAge = 600 * time.Second
)

func intentPrefix(branch string) string  { return "intents/" + branch + "/" }
func intentKey(branch, id string) string { return intentPrefix(branch) + id + ".json" }

// intent is a commit waiting for whichever writer wins next (src/repo.rs Intent).
type intent struct {
	// id sorts by creation time: "<nanoseconds since the epoch, 20 digits>-<random>".
	id string
	// base is the commit the change was made on; zero for none.
	base   Hash
	delta  map[string]*Entry
	relocs []reloc
	fields Commit
}

// reloc is a soft relocation: the base's entry, and the same content elsewhere. It lands
// only where the head still has the path as from, and never decides whether the intent does.
// Go writes none, but honors a Rust writer's.
type reloc struct{ from, to Entry }

// encode is the intent as serde_json writes it.
func (in *intent) encode() ([]byte, error) {
	var puts []Entry
	var deletes []string
	for _, p := range sortedKeys(in.delta) {
		if e := in.delta[p]; e != nil {
			puts = append(puts, *e)
		} else {
			deletes = append(deletes, p)
		}
	}
	page, err := EncodePage(&Page{Entries: puts})
	if err != nil {
		return nil, err
	}
	var j jsonw
	j.open('{')
	j.key("id")
	j.str(in.id)
	j.key("base")
	if in.base != (Hash{}) {
		j.hash(in.base)
	} else {
		j.null()
	}
	j.key("puts")
	j.str(hex.EncodeToString(page))
	j.key("deletes")
	j.open('[')
	for _, p := range deletes {
		j.elem()
		j.str(p)
	}
	j.close(']')
	j.key("fields")
	j.open('{')
	for _, f := range [][2]string{
		{"author", in.fields.Author}, {"author_date", in.fields.AuthorDate},
		{"committer", in.fields.Committer}, {"committer_date", in.fields.CommitterDate},
		{"message", in.fields.Message},
	} {
		j.key(f[0])
		j.str(f[1])
	}
	j.key("meta")
	j.open('{')
	for _, k := range sortedKeys(in.fields.Meta) {
		j.key(k)
		j.str(in.fields.Meta[k])
	}
	j.close('}')
	j.close('}')
	j.close('}')
	return j.buf, j.err
}

// decodeIntent reads the intent stored under id.
func decodeIntent(id string, data []byte) (*intent, error) {
	if err := checkFormat("intent "+id, data); err != nil {
		return nil, err
	}
	var w struct {
		ID        string   `json:"id"`
		Base      *Hash    `json:"base"`
		Puts      string   `json:"puts"`
		Deletes   []string `json:"deletes"`
		RelocFrom string   `json:"reloc_from,omitempty"`
		RelocTo   string   `json:"reloc_to,omitempty"`
		Fields    struct {
			Author        string            `json:"author"`
			AuthorDate    string            `json:"author_date"`
			Committer     string            `json:"committer"`
			CommitterDate string            `json:"committer_date"`
			Message       string            `json:"message"`
			Meta          map[string]string `json:"meta"`
		} `json:"fields"`
	}
	bad := func(err error) (*intent, error) {
		return nil, fmt.Errorf("%w: intent %s: %w", ErrCorrupt, id, err)
	}
	if err := serde.Unmarshal(data, &w); err != nil {
		return bad(err)
	}
	if w.ID != id {
		return bad(fmt.Errorf("it names itself %q", w.ID))
	}
	f := w.Fields
	in := &intent{id: id, delta: map[string]*Entry{}, fields: Commit{
		Author: f.Author, AuthorDate: f.AuthorDate, Committer: f.Committer, CommitterDate: f.CommitterDate,
		Message: f.Message, Meta: f.Meta,
	}}
	if w.Base != nil {
		in.base = *w.Base
	}
	puts, err := leafEntries(w.Puts)
	if err != nil {
		return bad(err)
	}
	for i := range puts {
		in.delta[puts[i].Path] = &puts[i]
	}
	for _, p := range w.Deletes {
		in.delta[p] = nil
	}
	if w.RelocTo == "" {
		return in, nil
	}
	from, err := leafEntries(w.RelocFrom)
	if err != nil {
		return bad(err)
	}
	to, err := leafEntries(w.RelocTo)
	if err != nil {
		return bad(err)
	}
	if len(from) != len(to) {
		return bad(errors.New("mismatched relocations"))
	}
	for i := range from {
		in.relocs = append(in.relocs, reloc{from: from[i], to: to[i]})
	}
	return in, nil
}

// leafEntries reads entries from a leaf page in hex.
func leafEntries(h string) ([]Entry, error) {
	raw, err := hex.DecodeString(h)
	if err != nil {
		return nil, err
	}
	p, err := DecodePage(raw)
	if err != nil {
		return nil, err
	}
	if p.Level != 0 {
		return nil, errors.New("not an entry list")
	}
	return p.Entries, nil
}

// sameEntry reports whether two entries are the same content in the same place.
func sameEntry(a, b Entry) bool {
	return a.Path == b.Path && a.SameContent(b) && a.Loc.Kind == b.Loc.Kind &&
		bytes.Equal(a.Loc.Data, b.Loc.Data) &&
		a.Loc.Pack == b.Loc.Pack && a.Loc.Off == b.Loc.Off && a.Loc.Len == b.Loc.Len &&
		slices.Equal(a.Loc.Chunks, b.Loc.Chunks)
}

// listIntents lists the ids of the intents stored for branch. The listing also has those of
// branches below its name, <branch>/<more>, as more/<id>, which is no intent's id.
func (r *Repo) listIntents(ctx context.Context, branch string) ([]string, error) {
	prefix := intentPrefix(branch)
	objs, err := r.Store.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, o := range objs {
		if id, ok := strings.CutSuffix(strings.TrimPrefix(o.Key, prefix), ".json"); ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// pendingIntents are the listed intents that are neither landed nor abandoned, oldest first.
func (r *Repo) pendingIntents(recent []Landed, listed []string) []string {
	landed := map[string]bool{}
	for _, l := range recent {
		landed[l.Intent] = true
	}
	now := r.clock.Now().UnixNano()
	var out []string
	for _, id := range listed {
		stamp, _, _ := strings.Cut(id, "-")
		at, err := strconv.ParseInt(stamp, 10, 64)
		if err == nil && !landed[id] && now-at < int64(intentMaxAge) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// combine publishes the writer's change as an intent and returns the commit it lands as,
// whoever lands it. Its objects are stored already.
func (w *commitWriter) combine(ctx context.Context) (Hash, error) {
	r := w.r
	mine := &intent{
		id:   fmt.Sprintf("%020d-%08x", r.clock.Now().UnixNano(), rand.Uint32()),
		base: w.expected, delta: w.delta, fields: w.fields,
	}
	data, err := mine.encode()
	if err != nil {
		return Hash{}, err
	}
	key := intentKey(w.branch, mine.id)
	if err = r.Store.Put(ctx, key, data); err == nil {
		var id Hash
		var swapped bool
		if id, swapped, err = w.awaitLanding(ctx, mine); swapped {
			return id, nil
		} else if err == nil {
			_ = deleteDetached(ctx, r.Store, key)
			return id, nil
		}
	}
	// Withdraw before the lease goes: only this writer's lease keeps the objects the intent
	// names from gc, and a caller told of a failure should not see the commit land later.
	if derr := deleteDetached(ctx, r.Store, key); derr != nil {
		err = fmt.Errorf("%w (its intent %s could not be withdrawn and may still land: %w)", err, mine.id, derr)
	}
	return Hash{}, err
}

// awaitLanding polls the branch, combining when it is this writer's turn, until mine has
// landed or cannot. swapped: by this writer's own swap, which also tidied up.
func (w *commitWriter) awaitLanding(ctx context.Context, mine *intent) (id Hash, swapped bool, err error) {
	r := w.r
	var last Hash // the head as last seen, and since when
	var since time.Duration
	c := &combiner{w: w, mine: mine, stored: map[string]bool{}, trees: map[Hash][]Entry{}}
	for {
		var head *RefValue
		var version store.Version
		var exists bool
		var listed []string
		if err := together(ctx,
			func(ctx context.Context) (err error) {
				head, version, exists, err = r.ReadRef(ctx, w.branch)
				return err
			},
			func(ctx context.Context) (err error) {
				listed, err = r.listIntents(ctx, w.branch)
				return err
			},
		); err != nil {
			return Hash{}, false, err
		}
		if !exists {
			return Hash{}, false, fmt.Errorf("%w: branch %s", ErrNotFound, w.branch)
		}
		if id, ok := landedAs(head.Recent, mine.id); ok {
			return id, false, nil
		}
		now := r.clock.Mono()
		if last != head.Commit {
			last, since = head.Commit, now
			_, root, _, err := r.headOf(ctx, head)
			if err != nil {
				return Hash{}, false, err
			}
			if err := r.checkDisjoint(ctx, w.branch, head.Commit, w.baseRoot, root, w.delta); err != nil {
				return Hash{}, false, err
			}
		}
		if c.refused != nil {
			return Hash{}, false, c.refused // a stale lease stays stale
		}
		if now-w.started >= r.commitDeadline {
			return Hash{}, false, fmt.Errorf("gave up after %s: %s is %w", (now - w.started).Round(time.Second), w.branch, errContended)
		}
		pending := r.pendingIntents(head.Recent, listed)
		if !slices.Contains(pending, mine.id) {
			pending = append(pending, mine.id)
			slices.Sort(pending)
		}
		interval := r.swapInterval()
		designated := pending[0] == mine.id
		still := now - since
		if !designated && still < r.takeover+interval {
			if err := r.clock.Sleep(ctx, 20*time.Millisecond+jitter(30*time.Millisecond)); err != nil {
				return Hash{}, false, err
			}
			continue
		}
		// Swap no sooner than the store's interval after the ref last moved. The intents that
		// arrive meanwhile join the batch, so it grows with the load instead of the swap rate.
		if designated && still < interval {
			if err := r.clock.Sleep(ctx, interval-still); err != nil {
				return Hash{}, false, err
			}
			continue
		}
		landed, won, err := c.round(ctx, head, version, pending)
		if err != nil {
			return Hash{}, false, err
		}
		if won {
			if id, ok := landedAs(landed, mine.id); ok {
				return id, true, nil
			}
		} else if err := r.clock.Sleep(ctx, jitter(15*time.Millisecond)); err != nil {
			return Hash{}, false, err
		}
	}
}

func landedAs(recent []Landed, intent string) (Hash, bool) {
	for _, l := range recent {
		if l.Intent == intent {
			return l.Commit, true
		}
	}
	return Hash{}, false
}

// combiner runs a writer's combining rounds.
type combiner struct {
	w    *commitWriter
	mine *intent
	// stored are the objects of others' intents found in the store, and trees the files of
	// their bases by root. Both stay true while this writer's lease is held.
	stored map[string]bool
	trees  map[Hash][]Entry
	// refused is why a swap was not sent: the lease went stale.
	refused error
}

// round lands every pending intent on head in one swap. won reports that the swap did, and
// landed is the ref's recent list then; otherwise another writer moved the ref first, or
// nothing could land.
func (c *combiner) round(ctx context.Context, head *RefValue, version store.Version, pending []string) (landed []Landed, won bool, err error) {
	r, branch := c.w.r, c.w.branch
	// mine is in hand. One of the others that is gone was withdrawn; one that does not decode
	// is its writer's to report.
	intents := make([]*intent, len(pending))
	steps := make([]func(context.Context) error, 0, len(pending))
	for i, id := range pending {
		if id == c.mine.id {
			intents[i] = c.mine
			continue
		}
		steps = append(steps, func(ctx context.Context) error {
			data, _, ok, err := r.getOpt(ctx, intentKey(branch, id))
			if errors.Is(err, ErrLimit) {
				return nil
			}
			if err != nil || !ok {
				return err
			}
			if in, err := decodeIntent(id, data); err == nil {
				intents[i] = in
			}
			return nil
		})
	}
	if err := together(ctx, steps...); err != nil {
		return nil, false, err
	}
	t, err := r.treeAt(ctx, head)
	if err != nil {
		return nil, false, err
	}
	var commits []*newCommit
	var batch []Landed
	for _, in := range intents {
		if len(batch) == batchMax {
			break // the rest land in the next round
		}
		if in == nil {
			continue
		}
		base, ok, err := c.baseOf(ctx, in)
		if err != nil {
			return nil, false, err
		}
		// One whose paths changed since its base is skipped: its writer sees the conflict.
		if !ok || !disjoint(in.delta, base, t.entries) {
			continue
		}
		if _, bad := badPut(in.delta, base); bad && in != c.mine {
			continue // from a client that does not check its paths
		}
		fields := in.fields
		fields.Meta = map[string]string{"pail.intent": in.id}
		for k, v := range in.fields.Meta {
			if k != "pail.intent" {
				fields.Meta[k] = v
			}
		}
		made, err := t.commit(fields, withRelocs(in, t.entries))
		if err != nil {
			return nil, false, err
		}
		commits = append(commits, made)
		batch = append(batch, Landed{Intent: in.id, Commit: made.id})
	}
	if len(commits) == 0 {
		return nil, false, nil
	}
	if err := together(ctx, r.storing(commits, nil)...); err != nil {
		return nil, false, err
	}
	tip := commits[len(commits)-1]
	next := RefValue{
		Commit: tip.id, Root: &tip.root, Generation: &tip.generation,
		Recent: slices.Concat(head.Recent, batch), Lineage: head.Lineage,
	}
	if n := len(next.Recent); n > recentMax {
		next.Recent = next.Recent[n-recentMax:]
	}
	swapped, err := r.swapRef(ctx, c.w.lease, branch, &next, &version)
	if err != nil {
		if errors.Is(err, errLeaseStale) {
			c.refused = err
		}
		// Unanswered: at the batch's tip the swap won. One that others built on shows in
		// recent at the next poll.
		now, _, ok, rerr := r.ReadRef(ctx, branch)
		if rerr != nil {
			return nil, false, errors.Join(err, rerr)
		}
		if !ok {
			return nil, false, err
		}
		return now.Recent, now.Commit == tip.id, nil
	}
	if !swapped {
		return nil, false, nil
	}
	// Their intents are done. One left behind does no harm: recent names it.
	done := make([]func(context.Context) error, len(batch))
	for i, l := range batch {
		done[i] = func(ctx context.Context) error {
			_ = deleteDetached(ctx, r.Store, intentKey(branch, l.Intent))
			return nil
		}
	}
	_ = together(context.WithoutCancel(ctx), done...)
	return next.Recent, true, nil
}

// baseOf is the files of in's base. ok is false if the base, or an object the intent names,
// is gone: the intent outlived its writer's lease, which kept them from gc, so its writer is
// dead. Landing it would name objects that do not exist. It is false too if this client cannot
// read another's base, corrupt or over its MaxObject: that must not stop its own change.
func (c *combiner) baseOf(ctx context.Context, in *intent) (base []Entry, ok bool, err error) {
	r := c.w.r
	skip := func(err error) bool {
		return in != c.mine && (errors.Is(err, ErrNotFound) || errors.Is(err, ErrCorrupt) || errors.Is(err, ErrLimit))
	}
	root := EmptyRoot
	if in == c.mine {
		root = c.w.baseRoot
	} else {
		named := make([]Entry, 0, len(in.delta)+len(in.relocs))
		for _, e := range in.delta {
			if e != nil {
				named = append(named, *e)
			}
		}
		for _, rl := range in.relocs {
			named = append(named, rl.to)
		}
		if ok, err := r.areStored(ctx, named, c.stored); err != nil || !ok {
			return nil, false, err
		}
		if in.base != (Hash{}) {
			b, err := r.Commit(ctx, in.base)
			if skip(err) {
				return nil, false, nil
			}
			if err != nil {
				return nil, false, err
			}
			root = b.Root
		}
	}
	if base, ok = c.trees[root]; ok {
		return base, true, nil
	}
	if base, err = r.Entries(ctx, root); err != nil {
		if skip(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	c.trees[root] = base
	return base, true, nil
}

// disjoint reports whether no path of delta changed between two trees' files, and none is a
// file where the head has a directory or the other way round.
func disjoint(delta map[string]*Entry, base, head []Entry) bool {
	for path := range delta {
		a, b := find(base, path), find(head, path)
		if (a == nil) != (b == nil) || a != nil && !a.SameContent(*b) {
			return false
		}
	}
	_, dir := clash(delta, head)
	return dir == ""
}

// withRelocs is in's delta with its relocations that still apply on a tree's files: the
// delta does not write the path, and the tree has it exactly as the intent's base did.
func withRelocs(in *intent, head []Entry) map[string]*Entry {
	if len(in.relocs) == 0 {
		return in.delta
	}
	out := map[string]*Entry{}
	for _, rl := range in.relocs {
		if e := find(head, rl.to.Path); e != nil && sameEntry(*e, rl.from) {
			out[rl.to.Path] = &rl.to
		}
	}
	for p, e := range in.delta {
		out[p] = e
	}
	return out
}

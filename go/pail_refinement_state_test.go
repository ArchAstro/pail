package pail

// The refinement map of the harness (pail_refinement_test.go): the bucket's objects and the
// Go clients as the model's state (verify/world.qnt, verify/bucket.qnt). Every field of
// every record is given: the comparison takes one that is not from the model.

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	refinements "github.com/ArchAstro/quint-refinements/bindings/go"
)

// ---------- the model's values ----------

// commitID is a model commit's or pack's name (CommitId in bucket.qnt): the writers of its
// history, each after a "/".
type commitID string

func commitIDOf(names ...string) commitID { return commitID("/" + strings.Join(names, "/")) }

func (id commitID) with(name string) commitID { return id + commitID("/"+name) }
func (id commitID) parts() []string           { return strings.Split(string(id), "/")[1:] }
func (id commitID) last() string              { return id.parts()[len(id.parts())-1] }

var rootID = commitIDOf("root")

func idValue(id commitID) refinements.RuntimeValue {
	var out refinements.List
	for _, p := range id.parts() {
		out = append(out, refinements.Text(p))
	}
	return out
}

func idOf(v refinements.RuntimeValue) commitID {
	var id commitID
	for _, p := range v.(refinements.List) {
		id = id.with(textOf(p))
	}
	return id
}

func textOf(v refinements.RuntimeValue) string { return string(v.(refinements.Text)) }
func intOf(v refinements.RuntimeValue) int64   { return int64(v.(refinements.Int)) }

func deliveryOf(v refinements.RuntimeValue) delivery {
	if v, ok := v.(refinements.Variant); ok {
		return delivery(v.Tag)
	}
	return delivery(textOf(v))
}

func entries(v refinements.RuntimeValue) []refinements.MapEntry { return v.(refinements.Map).Entries() }
func members(v refinements.RuntimeValue) []refinements.RuntimeValue {
	return v.(refinements.Set).Members()
}

// lookup is a map's value at a path, name or commit.
func lookup(m refinements.RuntimeValue, key any) (refinements.RuntimeValue, bool) {
	k, ok := key.(refinements.RuntimeValue)
	switch key := key.(type) {
	case string:
		k = refinements.Text(key)
	case commitID:
		k = idValue(key)
	default:
		if !ok {
			panic(fmt.Sprintf("no key of the model: %v", key))
		}
	}
	return m.(refinements.Map).Get(k)
}

// at follows record fields and map keys into a value. What is not there is a fault of the
// harness.
func at(v refinements.RuntimeValue, keys ...any) refinements.RuntimeValue {
	for _, key := range keys {
		ok := false
		if r, isRecord := v.(refinements.Record); isRecord {
			v, ok = r[key.(string)]
		} else {
			v, ok = lookup(v, key)
		}
		if !ok {
			panic(fmt.Sprintf("the model has nothing at %v", key))
		}
	}
	return v
}

// deltaOf is a model Tree or Delta: each path's content.
func deltaOf(v refinements.RuntimeValue) map[string]string {
	out := map[string]string{}
	for _, e := range entries(v) {
		out[textOf(e.Key)] = textOf(e.Value)
	}
	return out
}

// newestOf is the parent among a commit's ancestors (newest in bucket.qnt).
func newestOf(ancestors refinements.RuntimeValue) commitID {
	var id commitID
	for _, a := range members(ancestors) {
		if a := idOf(a); len(a.parts()) > len(id.parts()) || id == "" {
			id = a
		}
	}
	return id
}

func textMap(m map[string]string) refinements.RuntimeValue {
	var out []refinements.MapEntry
	for k, v := range m {
		out = append(out, refinements.MapEntry{Key: refinements.Text(k), Value: refinements.Text(v)})
	}
	return refinements.NewMap(out...)
}

func idMap(m map[string]commitID) refinements.RuntimeValue {
	var out []refinements.MapEntry
	for k, id := range m {
		out = append(out, refinements.MapEntry{Key: refinements.Text(k), Value: idValue(id)})
	}
	return refinements.NewMap(out...)
}

// ---------- file contents ----------

// modelChunks are the chunks a huge content splits into (CHUNKS in bucket.qnt), in order.
var modelChunks = map[string][]string{"h1": {"k1", "k2"}, "h2": {"k1", "k3"}}

// isBig: the model stores the content in a pack (BIG).
func isBig(content string) bool { return slices.Contains([]string{"p1", "p2", "p3"}, content) }

// isHuge: the model stores the content in chunks (HUGE).
func isHuge(content string) bool { return modelChunks[content] != nil }

// modelChunkBytes are the chunks. The chunker never cuts constant bytes before its maximum,
// so k1 is a whole chunk and the others the rest of a file (checkModelContents).
var modelChunkBytes = sync.OnceValue(func() map[string][]byte {
	return map[string][]byte{
		"k1": bytes.Repeat([]byte{0x11}, chunkMax),
		"k2": bytes.Repeat([]byte{0x22}, 1<<20),
		"k3": bytes.Repeat([]byte{0x33}, 1<<20),
	}
})

func modelChunk(name string) []byte { return modelChunkBytes()[name] }

// modelBytes is a model content as a file's bytes: a big one is longer than a manifest
// entry holds, and a huge one its chunks.
func modelBytes(content string) []byte {
	switch {
	case isHuge(content):
		var out []byte
		for _, k := range modelChunks[content] {
			out = append(out, modelChunk(k)...)
		}
		return out
	case isBig(content):
		return []byte(content + "\n" + strings.Repeat(".", InlineMax))
	}
	return []byte(content)
}

// storedNames are the contents not stored inline, and the chunks, by their hashes.
var storedNames = sync.OnceValue(func() map[Hash]string {
	out := map[Hash]string{}
	for _, content := range []string{"p1", "p2", "p3", "h1", "h2"} {
		out[HashOf(modelBytes(content))] = content
	}
	for name, data := range modelChunkBytes() {
		out[HashOf(data)] = name
	}
	return out
})

// checkModelContents checks that the real chunker cuts huge contents as the model says.
var checkModelContents = sync.OnceValue(func() error {
	for content, chunks := range modelChunks {
		data := modelBytes(content)
		spans := ChunkSpans(data)
		ok := len(spans) == len(chunks)
		for i := 0; ok && i < len(spans); i++ {
			ok = bytes.Equal(data[spans[i][0]:spans[i][0]+spans[i][1]], modelChunk(chunks[i]))
		}
		if !ok {
			return fmt.Errorf("%s is cut at %v, not into %v", content, spans, chunks)
		}
	}
	return nil
})

// decoyPrefix starts the blob that tells a stand-in's pack from others of the same contents.
const decoyPrefix = "stand-in:"

func editsOf(files map[string]string) map[string]FileEdit {
	out := map[string]FileEdit{}
	for path, content := range files {
		out[path] = FileEdit{Data: modelBytes(content)}
	}
	return out
}

// modelFields are a client's commit's. They are always the same: a retry on the same parent
// makes the same commit, as in the model.
func modelFields(who string) CommitFields {
	s := Signature{Name: who, Email: who + "@example.com", When: modelEpoch.UTC()}
	return CommitFields{Message: who, Author: s, Committer: s}
}

// modelCommit are the same fields as they are stored.
func modelCommit(who string) Commit {
	f := modelFields(who)
	return Commit{
		Author: f.Author.ident(), AuthorDate: f.Author.date(),
		Committer: f.Committer.ident(), CommitterDate: f.Committer.date(), Message: f.Message,
	}
}

// ---------- the state ----------

// Snapshot is the bucket and the clients as the model's State.
func (h *pailHarness) Snapshot() refinements.Evidence {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err == nil {
		if state, err := h.snapshot(); err != nil {
			h.fail("the state is none of the model's: %v", err)
		} else {
			h.state = state
		}
	}
	return refinements.StateEvidence{State: h.state}
}

func (h *pailHarness) snapshot() (refinements.Record, error) {
	bucket, err := h.bucketValue()
	if err != nil {
		return nil, err
	}
	var history refinements.List
	for _, ref := range h.book.refs {
		id, err := h.name(ref.Commit)
		if err != nil {
			return nil, err
		}
		history = append(history, idValue(id))
	}
	var clients, timing []refinements.MapEntry
	for _, e := range entries(at(h.state, "timing")) {
		if !h.standIns[textOf(e.Key)] {
			e.Value = h.timingValue(h.writers[textOf(e.Key)])
		}
		timing = append(timing, e)
	}
	for _, e := range entries(at(h.state, "clients")) {
		if name := textOf(e.Key); !h.standIns[name] {
			if e.Value, err = h.clientValue(h.writers[name]); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		clients = append(clients, e)
	}
	return refinements.Record{
		"bucket": bucket, "history": history, "now": refinements.Int(h.clock.ticks()),
		"clients": refinements.NewMap(clients...), "timing": refinements.NewMap(timing...),
		"collector": at(h.state, "collector"),
	}, nil
}

// name is a commit's model name: its parent's, and whose change it is.
func (h *pailHarness) name(id Hash) (commitID, error) {
	if name, ok := h.names[id]; ok {
		return name, nil
	}
	c, err := h.observer.Commit(h.ctx, id)
	if err != nil {
		return "", err
	}
	if c.Parent == nil {
		return "", fmt.Errorf("%s is a second root commit", id.Short())
	}
	parent, err := h.name(*c.Parent)
	if err != nil {
		return "", err
	}
	// Only the fields that Go copied from its caller, and the intent it landed, tell.
	tag := c.Message
	if landed, ok := c.Meta["pail.intent"]; ok {
		tag = h.intentWriter(landed) + "+"
		if tag != c.Message+"+" {
			return "", fmt.Errorf("%s lands %s's intent with %s's fields", id.Short(), tag, c.Message)
		}
	}
	name := parent.with(tag)
	if other, ok := h.hashes[name]; ok {
		return "", fmt.Errorf("%s and %s are both the model's commit %s", other.Short(), id.Short(), name)
	}
	h.names[id], h.hashes[name] = name, id
	return name, nil
}

// objects are the objects ever written under prefix as the model's space of them, a deleted
// one as it last was. value is called for a live one.
func (h *pailHarness) objects(prefix string, value func(name string, data []byte) (key, body refinements.RuntimeValue, err error)) (refinements.RuntimeValue, error) {
	var out []refinements.MapEntry
	for key, version := range h.book.versions {
		name, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		data, _, err := h.bucket.Get(h.ctx, key, 1<<30)
		live := err == nil
		if err != nil && !errors.Is(notFound(err), ErrNotFound) {
			return nil, err
		}
		seen, ok := h.tombs[key]
		// Only refs and intents ever change: what is named by its content was checked when it
		// was written (put), and a record is written once.
		if live && (!ok || prefix == "refs/" || strings.HasPrefix(prefix, "intents/")) {
			if seen.Key, seen.Value, err = value(name, data); err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			h.tombs[key] = seen
		} else if !ok {
			return nil, fmt.Errorf("%s was written and deleted in one step", key)
		}
		for _, o := range out {
			if refinements.Equal(o.Key, seen.Key) {
				return nil, fmt.Errorf("%s is the model's %s, as another object is", key, seen.Key)
			}
		}
		out = append(out, refinements.MapEntry{Key: seen.Key, Value: versioned(seen.Value, version, live)})
	}
	return refinements.NewMap(out...), nil
}

func versioned(body refinements.RuntimeValue, version int64, live bool) refinements.RuntimeValue {
	return refinements.Record{"body": body, "version": refinements.Int(version), "live": refinements.Bool(live)}
}

func (h *pailHarness) bucketValue() (refinements.RuntimeValue, error) {
	out := refinements.Record{"locks": h.locksValue()}
	for _, space := range []struct {
		name, prefix string
		value        func(name string, data []byte) (key, body refinements.RuntimeValue, err error)
	}{
		{"packs", "packs/", h.packValue},
		{"chunks", "chunks/", func(name string, _ []byte) (key, body refinements.RuntimeValue, err error) {
			id, err := ParseHash(name)
			content, ok := storedNames()[id]
			if err == nil && !ok {
				err = errors.New("no chunk of the model")
			}
			return refinements.Text(content), refinements.Text(content), err
		}},
		{"pages", "pages/", func(name string, _ []byte) (key, body refinements.RuntimeValue, err error) {
			root, err := ParseHash(name)
			if err != nil {
				return nil, nil, err
			}
			tree, locs, err := h.treeValue(root)
			return refinements.Record{"tree": tree, "locs": locs}, refinements.Bool(true), err
		}},
		{"commits", "commits/", h.commitValue},
		{"refs", "refs/", func(name string, data []byte) (key, body refinements.RuntimeValue, err error) {
			ref, err := DecodeRef(data)
			if err != nil {
				return nil, nil, err
			}
			body, err = h.refValue(ref)
			return refinements.Text(name), body, err
		}},
		{"intents", intentPrefix(modelBranch), h.intentValue},
		{"reflog", ReflogKey(modelBranch, ""), h.recordValue},
	} {
		v, err := h.objects(space.prefix, space.value)
		if err != nil {
			return nil, err
		}
		out[space.name] = v
	}
	young := refinements.Record{}
	for _, space := range []string{"pages", "commits", "packs", "chunks"} {
		var in []refinements.RuntimeValue
		for key, epoch := range h.book.written {
			if strings.HasPrefix(key, space+"/") && epoch == h.book.epoch {
				in = append(in, h.tombs[key].Key)
			}
		}
		young[space] = refinements.NewSet(in...)
	}
	out["young"] = young
	return out, nil
}

// locksValue are the leases by holder. The model's holder has one object, which a client
// writes once for each lease it takes or refreshes and deletes when it releases it.
func (h *pailHarness) locksValue() refinements.RuntimeValue {
	var out []refinements.MapEntry
	byHolder := map[string][]string{}
	for key, holder := range h.book.holders {
		byHolder[holder] = append(byHolder[holder], key)
	}
	for holder, keys := range byHolder {
		version, latest, live, kind := int64(0), int64(0), 0, refinements.Text("Shared")
		for _, key := range keys {
			version += h.book.versions[key]
			latest = max(latest, h.book.leasedAt[key])
			if strings.HasPrefix(key, locksPrefix+"exclusive-") {
				kind = "Exclusive"
			}
			if _, err := h.bucket.Head(h.ctx, key); err == nil {
				live++
			}
		}
		if live > 1 {
			h.fail("%s holds %d leases", holder, live)
		}
		out = append(out, refinements.MapEntry{Key: refinements.Text(holder), Value: versioned(
			refinements.Record{"kind": kind, "at": refinements.Int(latest)}, version, live > 0)})
	}
	return refinements.NewMap(out...)
}

// placed is an entry's content, and the pack that has it (nil: it is in none). The place
// must be one in that pack with the content.
func (h *pailHarness) placed(e Entry) (content string, pack *commitID, err error) {
	if e.Loc.Kind == Inline {
		if HashOf(e.Loc.Data) != e.Hash || e.Size != uint64(len(e.Loc.Data)) {
			return "", nil, fmt.Errorf("%s is not what its entry says", e.Path)
		}
		return string(e.Loc.Data), nil, nil
	}
	content = storedNames()[e.Hash]
	if content == "" || e.Size != uint64(len(modelBytes(content))) {
		return "", nil, fmt.Errorf("%s is no content of the model", e.Path)
	}
	if e.Loc.Kind == Chunked {
		var names []string
		for _, c := range e.Loc.Chunks {
			names = append(names, storedNames()[c.Hash])
		}
		if !slices.Equal(names, modelChunks[content]) {
			return "", nil, fmt.Errorf("%s is %s in the chunks %v", e.Path, content, names)
		}
		return content, nil, nil
	}
	if !slices.Contains(h.book.packs[e.Loc.Pack], PackBlob{Hash: e.Hash, Off: e.Loc.Off, Len: e.Loc.Len, RawLen: e.Size}) {
		return "", nil, fmt.Errorf("%s is not at its place in pack %s", e.Path, e.Loc.Pack.Short())
	}
	name := h.packNames[e.Loc.Pack]
	return content, &name, nil
}

// contents are entries as the model's tree, and the pack of each file that is in one.
func (h *pailHarness) contents(files []Entry) (tree, locs refinements.RuntimeValue, err error) {
	contents, packs := map[string]string{}, map[string]commitID{}
	for _, e := range files {
		content, pack, err := h.placed(e)
		if err != nil {
			return nil, nil, err
		}
		contents[e.Path] = content
		if pack != nil {
			packs[e.Path] = *pack
		}
	}
	return textMap(contents), idMap(packs), nil
}

func (h *pailHarness) treeValue(root Hash) (tree, locs refinements.RuntimeValue, err error) {
	files, err := h.observer.Entries(h.ctx, root)
	if err != nil {
		return nil, nil, err
	}
	return h.contents(files)
}

func (h *pailHarness) packValue(name string, _ []byte) (key, body refinements.RuntimeValue, err error) {
	id, err := ParseHash(strings.TrimSuffix(name, ".pack"))
	if err != nil {
		return nil, nil, err
	}
	var contents []string
	for _, b := range h.book.packs[id] {
		if content, ok := storedNames()[b.Hash]; ok {
			contents = append(contents, content)
		} else if decoy := decoyPrefix + string(h.packNames[id]); b.Hash != HashOf([]byte(decoy)) {
			return nil, nil, fmt.Errorf("it holds %s, no content of the model", b.Hash.Short())
		}
	}
	return idValue(h.packNames[id]), refinements.TextSet(contents...), nil
}

func (h *pailHarness) commitValue(hash string, _ []byte) (key, body refinements.RuntimeValue, err error) {
	id, err := ParseHash(hash)
	if err != nil {
		return nil, nil, err
	}
	name, err := h.name(id)
	if err != nil {
		return nil, nil, err
	}
	c, err := h.observer.Commit(h.ctx, id)
	if err != nil {
		return nil, nil, err
	}
	var ancestors []refinements.RuntimeValue
	for p := c.Parent; p != nil; {
		above, err := h.name(*p)
		if err != nil {
			return nil, nil, err
		}
		ancestors = append(ancestors, idValue(above))
		pc, err := h.observer.Commit(h.ctx, *p)
		if err != nil {
			return nil, nil, err
		}
		p = pc.Parent
	}
	if c.Generation != uint64(len(ancestors)) {
		return nil, nil, fmt.Errorf("its generation is %d, with %d commits below it", c.Generation, len(ancestors))
	}
	tree, locs, err := h.treeValue(c.Root)
	return idValue(name), refinements.Record{"tree": tree, "locs": locs, "ancestors": refinements.NewSet(ancestors...)}, err
}

func (h *pailHarness) refValue(ref *RefValue) (refinements.RuntimeValue, error) {
	name, err := h.name(ref.Commit)
	if err != nil {
		return nil, err
	}
	c, err := h.observer.Commit(h.ctx, ref.Commit)
	if err != nil {
		return nil, err
	}
	if ref.Root == nil || *ref.Root != c.Root || ref.Generation == nil || *ref.Generation != c.Generation {
		return nil, fmt.Errorf("the ref's root and generation are not those of its commit %s", name)
	}
	recent, err := h.recentValue(ref)
	if err != nil {
		return nil, err
	}
	return refinements.Record{"commit": idValue(name), "recent": recent, "lineage": h.lineageValue(ref.Lineage)}, nil
}

func (h *pailHarness) recentValue(ref *RefValue) (refinements.RuntimeValue, error) {
	out := map[string]commitID{}
	for _, l := range ref.Recent {
		id, err := h.name(l.Commit)
		if err != nil {
			return nil, err
		}
		out[h.intentWriter(l.Intent)] = id
	}
	if len(out) != len(ref.Recent) {
		return nil, errors.New("the ref has an intent landed twice")
	}
	return idMap(out), nil
}

func (h *pailHarness) lineageValue(l Lineage) refinements.RuntimeValue {
	return refinements.Record{"epoch": refinements.Int(l.Epoch), "rewrite": refinements.Int(h.recordNo(l.Rewrite))}
}

func (h *pailHarness) recordNo(id *string) int64 {
	if id == nil {
		return 0
	}
	if h.recordNos[*id] == 0 {
		h.fail("%s is no record of a rewrite", *id)
	}
	return h.recordNos[*id]
}

func (h *pailHarness) recordValue(id string, data []byte) (key, body refinements.RuntimeValue, err error) {
	var r Rewrite
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, nil, err
	}
	var successors []refinements.MapEntry
	var dropped []refinements.RuntimeValue
	for from, to := range r.Map {
		old, err := h.name(from)
		if err != nil {
			return nil, nil, err
		}
		if to == nil {
			dropped = append(dropped, idValue(old))
			continue
		}
		nw, err := h.name(*to)
		if err != nil {
			return nil, nil, err
		}
		successors = append(successors, refinements.MapEntry{Key: idValue(old), Value: idValue(nw)})
	}
	from, err := h.name(r.Old)
	if err != nil {
		return nil, nil, err
	}
	to, err := h.name(r.New)
	return refinements.Int(h.recordNo(&id)), refinements.Record{
		"op": refinements.Text(r.Op), "old": idValue(from), "new": idValue(to),
		"epoch": refinements.Int(r.Epoch), "prev": refinements.Int(h.recordNo(r.Prev)), "by": refinements.Text(r.By),
		"successors": refinements.NewMap(successors...), "dropped": refinements.NewSet(dropped...),
	}, err
}

// intentValue is an intent, read as JSON and a page: not by the decoder under test.
func (h *pailHarness) intentValue(name string, data []byte) (key, body refinements.RuntimeValue, err error) {
	writer := h.intentWriter(strings.TrimSuffix(name, ".json"))
	if writer == "" {
		return nil, nil, errors.New("no client's")
	}
	var in struct {
		ID      string   `json:"id"`
		Base    Hash     `json:"base"`
		Puts    string   `json:"puts"`
		Deletes []string `json:"deletes"`
		RelocTo string   `json:"reloc_to"`
	}
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, nil, err
	}
	if in.ID+".json" != name || len(in.Deletes) > 0 {
		return nil, nil, fmt.Errorf("it is %s and deletes %v", in.ID, in.Deletes)
	}
	base, err := h.name(in.Base)
	if err != nil {
		return nil, nil, err
	}
	moved := func(encoded string) (tree, locs refinements.RuntimeValue, err error) {
		if encoded == "" {
			return h.contents(nil)
		}
		raw, err := hex.DecodeString(encoded)
		if err != nil {
			return nil, nil, err
		}
		page, err := DecodePage(raw)
		if err != nil {
			return nil, nil, err
		}
		return h.contents(page.Entries)
	}
	delta, locs, err := moved(in.Puts)
	if err != nil {
		return nil, nil, err
	}
	reloc, _, err := moved(in.RelocTo)
	if err != nil {
		return nil, nil, err
	}
	// The model has no places in an intent: a big file is in its writer's pack, unless reused.
	reuse := h.reuseBy(writer)
	for _, e := range entries(locs) {
		want, ok := reuse[textOf(e.Key)]
		if !ok {
			want = commitIDOf(writer)
		}
		if idOf(e.Value) != want {
			return nil, nil, fmt.Errorf("it has %s in pack %s, not %s", e.Key, e.Value, want)
		}
	}
	return refinements.Text(writer), refinements.Record{
		"base": idValue(base), "delta": delta, "reloc": reloc, "reuse": idMap(reuse),
		"at": refinements.Int(h.writers[writer].intentAt),
	}, nil
}

// reuseBy is what a client's change reuses.
func (h *pailHarness) reuseBy(writer string) map[string]commitID {
	if !h.standIns[writer] {
		return h.writers[writer].reuse
	}
	out := map[string]commitID{}
	for _, e := range entries(at(h.state, "clients", writer, "reuse")) {
		out[textOf(e.Key)] = idOf(e.Value)
	}
	return out
}

// ---------- the clients ----------

// timingValue is a client's Timing: its lease's age from the lease, the rest from its
// refresher's requests.
func (h *pailHarness) timingValue(w *goWriter) refinements.RuntimeValue {
	h.noteLease(w)
	refreshed, running := w.refreshed()
	sent := w.timer.sent
	if !running {
		sent = w.leaseSent
	}
	return refinements.Record{
		"running": refinements.Bool(running), "refreshed": refinements.Int(refreshed),
		"done": refinements.Int(w.timer.done), "inflight": refinements.Bool(w.timer.inflight),
		"sent": refinements.Int(sent), "landed": refinements.Bool(w.timer.landed),
		"checked": refinements.Int(w.timer.checked),
	}
}

// refAt is the branch's ref at a version, the empty one at 0.
func (h *pailHarness) refAt(version int64) *RefValue {
	if version == 0 {
		return &RefValue{}
	}
	return h.book.refs[version-1]
}

// seenRef is a read of the ref as the model keeps it: the ref, its landed intents and its
// lineage. Without one, the commit is fallback.
func (h *pailHarness) seenRef(version int64, fallback commitID) (head, recent, lineage refinements.RuntimeValue, err error) {
	ref, name := h.refAt(version), fallback
	if version > 0 {
		if name, err = h.name(ref.Commit); err != nil {
			return nil, nil, nil, err
		}
	}
	recent, err = h.recentValue(ref)
	head = refinements.Record{"commit": idValue(name), "version": refinements.Int(version)}
	return head, recent, h.lineageValue(ref.Lineage), err
}

func (w *goWriter) phase() (string, error) {
	one := func(phases map[reqKind]string) (string, error) {
		for kind, phase := range phases {
			if w.holds(kind) {
				return phase, nil
			}
		}
		return "", fmt.Errorf("at no step of the model: %s", w.describe())
	}
	leasing := map[reqKind]string{putLease: "Leasing", listLeases: "CheckingLeases"}
	switch {
	case w.base == "":
		return "Idle", nil
	case w.outcome == "Branched" && w.stacked:
		return "Stacked", nil
	case w.outcome == "Branched":
		return "Branched", nil
	case w.outcome != "":
		return "Done", nil
	case w.combining != "":
		return w.combining, nil
	case w.branching:
		leasing[createRef] = "Branching"
		return one(leasing)
	}
	leasing[readRef] = "Reading"
	if w.rechecking {
		leasing[readRef] = "Rechecking"
	}
	leasing[putCommit], leasing[listIntents], leasing[swapBranch] = "Uploading", "Uploading", "Swapping"
	return one(leasing)
}

func (h *pailHarness) clientValue(w *goWriter) (refinements.RuntimeValue, error) {
	phase, err := w.phase()
	if err != nil {
		return nil, err
	}
	base, outcome := w.base, w.outcome
	if base == "" {
		base = rootID
	}
	if outcome == "" || outcome == "Branched" {
		outcome = "Pending"
	}
	seen, recent, lineage, err := h.seenRef(w.seen, base)
	if err != nil {
		return nil, err
	}
	comb, err := h.combValue(w)
	if err != nil {
		return nil, err
	}
	known, err := h.knownValue(w)
	if err != nil {
		return nil, err
	}
	none := h.lineageValue(Lineage{})
	nothing, noIDs, root := refinements.NewMap(), refinements.NewSet(), idValue(rootID)
	return refinements.Record{
		"base": idValue(base), "delta": textMap(w.delta), "reloc": nothing,
		"phase": refinements.Text(phase), "outcome": refinements.Text(outcome),
		"seen": seen, "seenRecent": recent, "seenLineage": lineage,
		"attempt": refinements.Int(max(w.attempts, 1)), "comb": comb, "known": known,
		"branching": refinements.Bool(w.branching && w.outcome == ""), "reuse": idMap(w.reuse),
		// What only a stand-in does: rewriting, landing a stack, locating.
		"rw": refinements.Record{
			"op": refinements.Text(""), "plan": refinements.Text(""), "expected": root, "new": root,
			"successors": nothing, "dropped": noIDs, "made": noIDs, "since": none,
			"version": refinements.Int(0), "tip": root, "id": refinements.Int(0),
		},
		"ld":      refinements.Record{"calls": refinements.Int(0), "tip": root, "version": refinements.Int(0), "lineage": none},
		"located": refinements.Bool(false), "found": root, "foundAt": none,
	}, nil
}

// knownValue is the head a publish leaves (knownOf in world.qnt). Go returns the commit
// alone; the rest is the ref as the writer last read or wrote it, if at that commit. The
// commit returned must be the writer's change.
func (h *pailHarness) knownValue(w *goWriter) (refinements.RuntimeValue, error) {
	version := int64(0)
	if w.outcome == "Published" {
		name, err := h.name(w.returned)
		if err != nil {
			return nil, err
		}
		if strings.TrimSuffix(name.last(), "+") != w.name {
			return nil, fmt.Errorf("it returned %s", name)
		}
		if h.refAt(w.latest).Commit == w.returned {
			version = w.latest
		}
	}
	head, recent, lineage, err := h.seenRef(version, rootID)
	return refinements.Record{
		"has": refinements.Bool(version > 0), "head": head, "recent": recent, "lineage": lineage,
	}, err
}

// combValue is a combining writer's round as the model's Comb.
func (h *pailHarness) combValue(w *goWriter) (refinements.RuntimeValue, error) {
	r := &w.round
	head, recent, lineage, err := h.seenRef(r.head, rootID)
	if err != nil {
		return nil, err
	}
	tip, then := rootID, "Pending"
	var batch []refinements.RuntimeValue
	for _, id := range r.batch {
		e, name, err := h.batchEntry(id)
		if err != nil {
			return nil, err
		}
		if len(name.parts()) > len(tip.parts()) {
			tip = name
		}
		batch = append(batch, e)
	}
	if w.combining == "Withdrawing" {
		then = "Conflicted"
		if _, landed := lookup(recent, w.name); landed {
			then = "Published"
		}
	}
	return refinements.Record{
		"polledRef": refinements.Bool(r.head > 0), "head": head, "recent": recent, "lineage": lineage,
		"polledList": refinements.Bool(r.polled), "listed": refinements.TextSet(r.listed...),
		"batch": refinements.NewSet(batch...), "tip": idValue(tip), "then": refinements.Text(then),
	}, nil
}

// batchEntry is a commit of a round as the model's Entry.
func (h *pailHarness) batchEntry(id Hash) (refinements.RuntimeValue, commitID, error) {
	name, err := h.name(id)
	if err != nil {
		return nil, "", err
	}
	_, c, err := h.commitValue(id.Hex(), nil)
	if err != nil {
		return nil, "", err
	}
	_, parent, err := h.commitValue(h.hashes[newestOf(at(c, "ancestors"))].Hex(), nil)
	if err != nil {
		return nil, "", err
	}
	writer := strings.TrimSuffix(name.last(), "+")
	reuse := h.reuseBy(writer)
	// The big files it put in another pack than its parent has them in, or that it reused
	// (those may be where the parent has them).
	var wrote []string
	for _, e := range entries(at(c, "locs")) {
		path := textOf(e.Key)
		was, ok := lookup(at(parent, "locs"), path)
		if _, reused := reuse[path]; reused || !ok || !refinements.Equal(was, e.Value) {
			wrote = append(wrote, path)
		}
	}
	return refinements.Record{
		"intent": refinements.Text(writer), "commit": idValue(name), "tree": at(c, "tree"),
		"ancestors": at(c, "ancestors"), "wrote": refinements.TextSet(wrote...), "reuse": idMap(reuse),
	}, name, nil
}

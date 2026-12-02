package pail

// What the model plays in the refinement harness (pail_refinement_test.go): the clients Go
// does not implement, and gc. A step of theirs is the model's own next state, evaluated from
// the generated artifact; here its writes are made to the real bucket, as objects in pail's
// formats, which the Go clients then read. The harness reads them back like any other
// object, so a stand-in's write that says something else than the model fails its step.

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	refinements "github.com/ArchAstro/quint-refinements/bindings/go"

	"github.com/ArchAstro/pail/go/store"
)

// modelPlays takes a client's step, and the rest of that client's, by the model.
func (h *pailHarness) modelPlays(args []refinements.RuntimeValue) error {
	h.standIns[textOf(args[0])] = true
	return h.modelActs(textOf(args[0]))
}

// modelActs makes the state the model's after the step, and the bucket's objects too. The
// step is the stand-in actor's, or "" for the world's, which writes nothing.
func (h *pailHarness) modelActs(actor string) error {
	h.actor = actor
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.follow(actor); err != nil {
		return fmt.Errorf("playing the step: %w", err)
	}
	h.state = h.next
	return nil
}

// modelNext is the model's state after a step: what its action assigns.
func (h *pailHarness) modelNext(step *refinements.ArtifactStep) (refinements.Record, error) {
	for _, next := range step.Next {
		call, _ := next.Expression.(map[string]any)
		args, _ := call["arguments"].([]any)
		if call["operator"] != "assign" || len(args) != 2 {
			continue
		}
		// The binding evaluates an action's arguments: the assigned value is given as one.
		values, err := refinements.EvaluateActionArguments(
			refinements.ArtifactStep{Kind: refinements.StepAction, Action: step.Action, Arguments: args[1:]},
			refinements.BindEvidence(h.fixtures, refinements.StateEvidence{State: h.state}))
		if err != nil {
			return nil, err
		}
		if state, ok := values[0].(refinements.Record); ok {
			return state, nil
		}
	}
	return nil, fmt.Errorf("%s assigns no state", step.Action)
}

// change is an object of the model that a step wrote (live) or deleted.
type change struct {
	key, body refinements.RuntimeValue
	live      bool
}

// changes are the objects of a space that differ after the step, deletes first.
func (h *pailHarness) changes(space string) []change {
	before, _ := at(h.state, "bucket", space).(refinements.Map)
	var out []change
	for _, e := range entries(at(h.next, "bucket", space)) {
		if old, ok := before.Get(e.Key); !ok || !refinements.Equal(old, e.Value) {
			out = append(out, change{e.Key, at(e.Value, "body"), bool(at(e.Value, "live").(refinements.Bool))})
		}
	}
	return out
}

// follow makes the writes and deletes that lead from h.state's bucket to h.next's, as
// actor's. h.mu is held.
func (h *pailHarness) follow(actor string) error {
	put := func(key string, data []byte) error {
		_, err := h.put(actor, key, data, store.Cond{})
		return err
	}
	for _, c := range h.changes("packs") {
		id := idOf(c.key)
		if !c.live {
			if err := h.remove(PackKey(h.packOf[id])); err != nil {
				return err
			}
			continue
		}
		if _, ok := h.packOf[id]; !ok {
			// The decoy makes it another pack than one of the same contents by another writer.
			b := &PackBuilder{}
			decoy := []byte(decoyPrefix + string(id))
			b.Add(HashOf(decoy), decoy)
			for _, content := range members(c.body) {
				data := modelBytes(textOf(content))
				b.Add(HashOf(data), data)
			}
			pack, data := b.Finish()
			h.packOf[id], h.packNames[pack], h.packData[id] = pack, id, data
		}
		if err := put(PackKey(h.packOf[id]), h.packData[id]); err != nil {
			return err
		}
	}
	for _, c := range h.changes("chunks") {
		data := modelChunk(textOf(c.key))
		key := ChunkKey(HashOf(data))
		if !c.live {
			if err := h.remove(key); err != nil {
				return err
			}
		} else if err := put(key, EncodeBlob(data)); err != nil {
			return err
		}
	}
	for _, c := range h.changes("pages") {
		files, err := h.entriesOf(at(c.key, "tree"), at(c.key, "locs"))
		if err != nil {
			return err
		}
		root, pages, err := BuildTree(files)
		if err != nil {
			return err
		}
		if len(pages) != 1 {
			return fmt.Errorf("a tree of %d pages, where the model has one", len(pages))
		}
		if !c.live {
			if err := h.remove(PageKey(root)); err != nil {
				return err
			}
		} else if err := put(PageKey(root), pages[0].Data); err != nil {
			return err
		}
	}
	commits := h.changes("commits")
	slices.SortFunc(commits, func(a, b change) int { // parents first
		return cmp.Compare(len(members(at(a.body, "ancestors"))), len(members(at(b.body, "ancestors"))))
	})
	for _, c := range commits {
		if !c.live {
			if err := h.remove(CommitKey(h.hashes[idOf(c.key)])); err != nil {
				return err
			}
			continue
		}
		made, err := h.standInCommit(idOf(c.key), c.body)
		if err != nil {
			return err
		}
		if err := put(CommitKey(made.id), made.data); err != nil {
			return err
		}
	}
	for _, c := range h.changes("reflog") {
		if err := h.standInRecord(put, intOf(c.key), c.body); err != nil {
			return err
		}
	}
	for _, c := range h.changes("refs") {
		ref, err := h.standInRef(textOf(c.key), c.body)
		if err != nil {
			return err
		}
		if err := put(RefKey(textOf(c.key)), ref.Encode()); err != nil {
			return err
		}
	}
	for _, c := range h.changes("intents") {
		w := h.writers[textOf(c.key)]
		if !c.live {
			if err := h.remove(intentKey(modelBranch, w.intent)); err != nil {
				return err
			}
			continue
		}
		w.intentAt = intOf(at(c.body, "at"))
		w.intent = fmt.Sprintf("%020d-%08x", h.clock.Now().UnixNano(), w.intentAt)
		data, err := h.standInIntent(w, c.body)
		if err != nil {
			return err
		}
		if err := put(intentKey(modelBranch, w.intent), data); err != nil {
			return err
		}
		if err := h.intentsInOrder(w); err != nil {
			return err
		}
	}
	for _, c := range h.changes("locks") {
		holder := textOf(c.key)
		kind := strings.ToLower(textOf(at(c.body, "kind")))
		key := fmt.Sprintf("%s%s-%020d-%s", locksPrefix, kind, modelEpoch.UnixNano(), holder)
		if !c.live {
			// A stand-in deletes only its own; its stack's, if Go made that, is gone already.
			if err := h.remove(key); err != nil {
				return err
			}
		} else if err := put(key, fmt.Appendf(nil, `{"kind":%q,"pid":1}`, kind)); err != nil {
			return err
		}
	}
	return nil
}

// entriesOf are the manifest entries of a model tree whose big files are in the packs locs
// names.
func (h *pailHarness) entriesOf(tree, locs refinements.RuntimeValue) ([]Entry, error) {
	var out []Entry
	for _, f := range entries(tree) {
		path, content := textOf(f.Key), textOf(f.Value)
		data := modelBytes(content)
		e := Entry{Path: path, Size: uint64(len(data)), Hash: HashOf(data)}
		switch {
		case isHuge(content):
			e.Loc.Kind = Chunked
			for _, k := range modelChunks[content] {
				piece := modelChunk(k)
				e.Loc.Chunks = append(e.Loc.Chunks, ChunkRef{HashOf(piece), uint64(len(piece))})
			}
		case isBig(content):
			pack := h.packOf[idOf(at(locs, path))]
			i := slices.IndexFunc(h.book.packs[pack], func(b PackBlob) bool { return b.Hash == e.Hash })
			if i < 0 {
				return nil, fmt.Errorf("%s is in pack %s, which does not hold %s", path, at(locs, path), content)
			}
			b := h.book.packs[pack][i]
			e.Loc = Loc{Kind: Packed, Pack: pack, Off: b.Off, Len: b.Len}
		default:
			e.Loc = Loc{Kind: Inline, Data: data}
		}
		out = append(out, e)
	}
	return out, nil
}

// standInCommit is the model's commit id as an object. One that lands an intent is what a Go
// writer landing it would make, byte for byte.
func (h *pailHarness) standInCommit(id commitID, body refinements.RuntimeValue) (*newCommit, error) {
	files, err := h.entriesOf(at(body, "tree"), at(body, "locs"))
	if err != nil {
		return nil, err
	}
	parent := newestOf(at(body, "ancestors"))
	t, err := h.observer.treeAt(h.ctx, &RefValue{Commit: h.hashes[parent]})
	if err != nil {
		return nil, err
	}
	delta := map[string]*Entry{}
	for i := range files {
		delta[files[i].Path] = &files[i]
	}
	last := id.last()
	who, landed := strings.CutSuffix(last, "+")
	fields := modelCommit(who)
	switch {
	case landed:
		fields.Meta = map[string]string{"pail.intent": h.writers[who].intent}
	case strings.HasPrefix(last, "~"):
		fields.Message, fields.Meta = "rewritten", map[string]string{"rewritten.as": string(id)}
	}
	made, err := t.commit(fields, delta)
	if err != nil {
		return nil, err
	}
	if was, ok := h.hashes[id]; ok && was != made.id {
		return nil, fmt.Errorf("commit %s is %s, and was %s", id, made.id.Short(), was.Short())
	}
	h.names[made.id], h.hashes[id] = id, made.id
	return made, nil
}

func (h *pailHarness) standInRecord(put func(string, []byte) error, n int64, body refinements.RuntimeValue) error {
	r := Rewrite{
		Old: h.hashes[idOf(at(body, "old"))], New: h.hashes[idOf(at(body, "new"))],
		Epoch: uint64(intOf(at(body, "epoch"))), Prev: h.recordID(intOf(at(body, "prev"))),
		Op: textOf(at(body, "op")), By: textOf(at(body, "by")), Map: map[Hash]*Hash{},
	}
	for _, e := range entries(at(body, "successors")) {
		to := h.hashes[idOf(e.Value)]
		r.Map[h.hashes[idOf(e.Key)]] = &to
	}
	for _, id := range members(at(body, "dropped")) {
		r.Map[h.hashes[idOf(id)]] = nil
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	id := fmt.Sprintf("%020d-%08x", modelEpoch.UnixNano()+n, n)
	h.records[n], h.recordNos[id] = id, n
	return put(ReflogKey(modelBranch, id), data)
}

// recordID is the object of the model's record n, nil for 0.
func (h *pailHarness) recordID(n int64) *string {
	if n == 0 {
		return nil
	}
	id := h.records[n]
	return &id
}

func (h *pailHarness) standInRef(branch string, body refinements.RuntimeValue) (*RefValue, error) {
	id := h.hashes[idOf(at(body, "commit"))]
	c, err := h.observer.Commit(h.ctx, id)
	if err != nil {
		return nil, err
	}
	ref := &RefValue{Commit: id, Root: &c.Root, Generation: &c.Generation, Lineage: Lineage{
		Epoch:   uint64(intOf(at(body, "lineage", "epoch"))),
		Rewrite: h.recordID(intOf(at(body, "lineage", "rewrite"))),
	}}
	for _, e := range entries(at(body, "recent")) {
		ref.Recent = append(ref.Recent, Landed{h.writers[textOf(e.Key)].intent, h.hashes[idOf(e.Value)]})
	}
	// The model's is a map. A ref lists them as they landed: the order the branch had them
	// in, then a batch's by the intents' ids.
	known := func(l Landed) int {
		var was []Landed
		if branch == modelBranch {
			was = h.refAt(int64(len(h.book.refs))).Recent
		}
		if i := slices.Index(was, l); i >= 0 {
			return i
		}
		return len(was)
	}
	slices.SortFunc(ref.Recent, func(a, b Landed) int {
		return cmp.Or(cmp.Compare(known(a), known(b)), strings.Compare(a.Intent, b.Intent))
	})
	return ref, nil
}

// standInIntent is a stand-in's change as an intent, with the relocations that a Rust
// writer's may carry and a Go writer's never does.
func (h *pailHarness) standInIntent(w *goWriter, body refinements.RuntimeValue) ([]byte, error) {
	base := idOf(at(body, "base"))
	// Where a path is: in the writer's pack, or where the reused content was.
	placed := func(delta refinements.RuntimeValue) ([]Entry, error) {
		var locs []refinements.MapEntry
		for _, e := range entries(delta) {
			if loc, ok := lookup(at(body, "reuse"), textOf(e.Key)); ok {
				locs = append(locs, refinements.MapEntry{Key: e.Key, Value: loc})
			} else {
				locs = append(locs, refinements.MapEntry{Key: e.Key, Value: idValue(commitIDOf(w.name))})
			}
		}
		return h.entriesOf(delta, refinements.NewMap(locs...))
	}
	in := &intent{id: w.intent, base: h.hashes[base], delta: map[string]*Entry{}, fields: modelCommit(w.name)}
	files, err := placed(at(body, "delta"))
	if err != nil {
		return nil, err
	}
	for i := range files {
		in.delta[files[i].Path] = &files[i]
	}
	data, err := in.encode()
	if err != nil {
		return nil, err
	}
	to, err := placed(at(body, "reloc"))
	if err != nil || len(to) == 0 {
		return data, err
	}
	t, err := h.observer.treeAt(h.ctx, &RefValue{Commit: in.base})
	if err != nil {
		return nil, err
	}
	var from []Entry
	for _, e := range to {
		from = append(from, *find(t.entries, e.Path))
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for name, files := range map[string][]Entry{"reloc_from": from, "reloc_to": to} {
		page, err := EncodePage(&Page{Entries: files})
		if err != nil {
			return nil, err
		}
		fields[name] = fmt.Appendf(nil, "%q", hex.EncodeToString(page))
	}
	return json.Marshal(fields)
}

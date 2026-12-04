package pail

// Regression tests for trees and objects a hostile writer could store, and for limits a
// valid repository must not hit.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ArchAstro/pail/go/store"
)

func memRepo() *Repo { return NewRepo(store.New(store.NewMemory(), "", "memory://")) }

// putPage stores a page as it is, without EncodePage's checks.
func putPage(t *testing.T, r *Repo, p *Page) Hash {
	t.Helper()
	w := writer{buf: []byte(pageMagic)}
	w.u8(pageFormat)
	w.u8(p.Level)
	w.varint(uint64(len(p.Children)))
	prev := ""
	for _, c := range p.Children {
		shared := commonPrefix(prev, c.Key)
		w.varint(uint64(shared))
		w.bytes([]byte(c.Key[shared:]))
		w.hash(c.Hash)
		w.varint(c.Files)
		w.varint(c.Bytes)
		prev = c.Key
	}
	h := HashOf(w.buf)
	if _, err := r.Store.PutNew(context.Background(), PageKey(h), zstdEncoder.EncodeAll(w.buf, nil)); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestAWalkOfARealTreeReadsEveryEntry(t *testing.T) {
	ctx := context.Background()
	r := memRepo()
	var entries []Entry
	for i := range 200_000 { // about 390 leaves: three levels
		p := fmt.Sprintf("d%02d/f%06d", i/10_000, i)
		entries = append(entries, Entry{Path: p, Size: 1, Hash: HashOf([]byte(p)), Loc: Loc{Kind: Inline, Data: []byte{1}}})
	}
	root, pages, err := BuildTree(entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pages {
		r.Store.PutNew(ctx, PageKey(p.Hash), p.Data)
	}
	if top, _ := r.Page(ctx, root); top.Level < 2 {
		t.Fatalf("want a tree of at least three levels, root is level %d", top.Level)
	}
	got, err := r.Entries(ctx, root)
	if err != nil || len(got) != len(entries) {
		t.Fatalf("%d entries, %v", len(got), err)
	}
	for _, i := range []int{0, 12345, 199_999} {
		e, ok, err := r.Entry(ctx, root, entries[i].Path)
		if err != nil || !ok || e.Hash != entries[i].Hash {
			t.Fatalf("lookup %s: %v %v", entries[i].Path, ok, err)
		}
	}
	if _, ok, _ := r.Entry(ctx, root, "d00/zzz"); ok {
		t.Fatal("found a path that is not there")
	}
}

// Two tiny pages that name each other thousands of times would make a walk build millions
// of references; a level that names a page twice is refused instead.
func TestATreeThatRepeatsAPageIsRefused(t *testing.T) {
	ctx := context.Background()
	r := memRepo()
	leaf, _ := BuildPage(&Page{Entries: []Entry{{Path: "a", Hash: Hash{1}, Loc: Loc{Kind: Inline}}}})
	r.Store.PutNew(ctx, PageKey(leaf.Hash), leaf.Data)
	var mid []Child
	for i := range 3000 {
		mid = append(mid, Child{Key: fmt.Sprintf("k%05d", i), Hash: leaf.Hash, Files: 1})
	}
	l1 := putPage(t, r, &Page{Level: 1, Children: mid})
	var top []Child
	for i := range 3000 {
		top = append(top, Child{Key: fmt.Sprintf("k%05d", i), Hash: l1})
	}
	root := putPage(t, r, &Page{Level: 2, Children: top})
	if _, err := r.LeafRefs(ctx, root); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("want ErrCorrupt, got %v", err)
	}
	if _, err := r.LeafRefs(ctx, l1); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("a level-1 page naming one leaf twice: want ErrCorrupt, got %v", err)
	}
}

func TestANodeWithNoChildrenIsCorruptNotAPanic(t *testing.T) {
	r := memRepo()
	root := putPage(t, r, &Page{Level: 2})
	if _, err := r.Entries(context.Background(), root); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("want ErrCorrupt, got %v", err)
	}
}

// A leaf of a few hundred huge files is tens of megabytes: valid, and readable.
func TestALeafOfManyHugeFilesIsReadable(t *testing.T) {
	ctx := context.Background()
	r := memRepo()
	var es []Entry
	for i := range 480 {
		cs := make([]ChunkRef, 1024)
		for j := range cs {
			cs[j] = ChunkRef{Hash: HashOf(fmt.Appendf(nil, "%d/%d", i, j)), Len: 1 << 20}
		}
		es = append(es, Entry{Path: fmt.Sprintf("shard-%04d", i), Size: 1 << 30, Hash: Hash{byte(i)}, Loc: Loc{Kind: Chunked, Chunks: cs}})
	}
	b, err := BuildPage(&Page{Entries: es})
	if err != nil {
		t.Fatal(err)
	}
	r.Store.PutNew(ctx, PageKey(b.Hash), b.Data)
	p, err := r.Page(ctx, b.Hash)
	if err != nil || len(p.Entries) != 480 {
		t.Fatalf("%v", err)
	}
	// A host that caps objects gets ErrLimit, not ErrCorrupt.
	capped := NewRepo(r.Store)
	capped.MaxObject = 1 << 20
	if _, err := capped.Page(ctx, b.Hash); !errors.Is(err, ErrLimit) {
		t.Fatalf("want ErrLimit, got %v", err)
	}
}

func TestPagesRustCouldNotReadAreNotWritten(t *testing.T) {
	e := func(p string, k Kind) Entry { return Entry{Path: p, Kind: k, Loc: Loc{Kind: Inline}} }
	for name, p := range map[string]*Page{
		"not UTF-8":    {Entries: []Entry{e("bad\xff", File)}},
		"out of order": {Entries: []Entry{e("b", File), e("a", File)}},
		"duplicate":    {Entries: []Entry{e("a", File), e("a", File)}},
		"bad kind":     {Entries: []Entry{e("a", 7)}},
		"unresolved":   {Entries: []Entry{{Path: "a", Loc: Loc{Kind: Unresolved}}}},
	} {
		if _, err := BuildPage(p); err == nil {
			t.Errorf("%s: built", name)
		}
	}
}

func TestReadsStayWithinMaxObject(t *testing.T) {
	ctx := context.Background()
	r := memRepo()
	big := make([]byte, 2<<20)
	r.Store.Put(ctx, RefKey("main"), big)
	r.Store.Put(ctx, "HEAD", big)
	r.MaxObject = 1 << 20
	if _, _, _, err := r.ReadRef(ctx, "main"); !errors.Is(err, ErrLimit) {
		t.Fatalf("ref: %v", err)
	}
	if _, err := r.DefaultBranch(ctx); !errors.Is(err, ErrLimit) {
		t.Fatalf("HEAD: %v", err)
	}
}

func TestRefsAndCommitsNeedTheirFields(t *testing.T) {
	for _, doc := range []string{`{}`, `{"Commit":"` + Hash{}.Hex() + `"}`, `{"commit":null}`} {
		if _, err := DecodeRef([]byte(doc)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", doc, err)
		}
	}
	data := []byte(`{"parent":null,"generation":0,"files":0,"bytes":0,"author":"a","author_date":"0 +0000","committer":"a","committer_date":"0 +0000","message":"m"}`)
	if _, err := DecodeCommit(HashOf(data), data); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("commit without root: %v", err)
	}
	c := Commit{Root: EmptyRoot, Author: "a", Message: "m", Changes: []byte("null")}
	id, data, _ := c.Encode()
	back, err := DecodeCommit(id, data)
	if err != nil || back.Changes != nil {
		t.Fatalf("null changes: %v %s", err, back.Changes)
	}
}

// A document means to Go what it means to the Rust pail: the ref that Rust reads as one commit
// must not name another here, and what serde refuses is refused, not repaired or defaulted.
func TestDocumentsAreReadAsSerdeReadsThem(t *testing.T) {
	a, b := HashOf([]byte("a")), HashOf([]byte("b"))
	ref, err := DecodeRef(fmt.Appendf(nil, `{"commit":"%s","Commit":"%s"}`, a, b))
	if err != nil || ref.Commit != a {
		t.Errorf("ref with a commit and a Commit: %+v %v", ref, err)
	}
	for _, doc := range []string{
		fmt.Sprintf(`{"commit":"%s","commit":"%s"}`, a, b),
		fmt.Sprintf(`{"commit":"%s","epoch":null}`, a),
		fmt.Sprintf(`{"commit":"%s","recent":[{"commit":"%s"}]}`, a, b),
	} {
		if _, err := DecodeRef([]byte(doc)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("ref %s: %v", doc, err)
		}
	}
	good := fmt.Sprintf(`{"parent":null,"root":"%s","generation":0,"files":0,"bytes":0,"author":"a","author_date":"0 +0000","committer":"a","committer_date":"0 +0000","message":"m","meta":{"k":"v"}}`, a)
	for old, bad := range map[string]string{
		`"files":0,`: ``, `"author_date":"0 +0000",`: ``, `"bytes":0`: `"bytes":null`,
		`"m"`: "\"\xff\"", `"meta":{"k":"v"}`: "\"meta\":{},\"changes\":{\"\xff\":{}}", `"v"`: `null`, `"a","author_date"`: `"\ud800","author_date"`,
	} {
		doc := []byte(strings.Replace(good, old, bad, 1))
		if _, err := DecodeCommit(HashOf(doc), doc); !errors.Is(err, ErrCorrupt) {
			t.Errorf("commit with %q for %q: %v", bad, old, err)
		}
	}
	if _, err := DecodeCommit(HashOf([]byte(good)), []byte(good)); err != nil {
		t.Error(err)
	}
	state := `{"k":"f","s":1,"h":"` + a.Hex() + `","l":%s}`
	for _, loc := range []string{`{}`, `{"i":"00","c":[]}`, `{"i":"00","i":"01"}`, `[]`, `{"p":["` + b.Hex() + `",0,1,2]}`, `{"c":[["` + b.Hex() + `"]]}`, `{"I":"00"}`, `{"i":null}`} {
		if _, err := ParseChanges(fmt.Appendf(nil, `{"p":{"new":`+state+`}}`, loc)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("location %s: %v", loc, err)
		}
	}
}

// A rewrite recorded before branches had epochs says only what was replaced by what.
func TestRewriteRecordsWithoutAnEpoch(t *testing.T) {
	r := memRepo()
	a, b := HashOf([]byte("a")), HashOf([]byte("b"))
	if err := r.Store.Put(t.Context(), ReflogKey("main", "1"), fmt.Appendf(nil, `{"old":"%s","new":"%s"}`, a, b)); err != nil {
		t.Fatal(err)
	}
	rw, err := r.readRewrite(t.Context(), "main", "1")
	if err != nil || rw.Old != a || rw.New != b || rw.Epoch != 0 {
		t.Fatalf("%+v %v", rw, err)
	}
}

// Sizes in a page are claims: one no process could allocate is an error, not a crash.
func TestClaimedSizesAreNotAllocated(t *testing.T) {
	ctx := context.Background()
	r := memRepo()
	raw := bytes.Repeat([]byte("x"), 1000)
	stored := EncodeBlob(raw)
	if stored[0] != codecZstd {
		t.Fatal("want a compressed blob")
	}
	h := HashOf(raw)
	r.Store.PutNew(ctx, ChunkKey(h), stored)
	r.Store.PutNew(ctx, PackKey(h), stored)
	for _, size := range []uint64{1 << 40, 1 << 62, 1<<64 - 1} {
		for _, loc := range []Loc{
			{Kind: Packed, Pack: h, Len: uint64(len(stored))},
			{Kind: Chunked, Chunks: []ChunkRef{{h, size}}},
			{Kind: Chunked, Chunks: []ChunkRef{{h, 1000}, {h, size - 1000}}},
		} {
			if _, err := r.ReadFile(ctx, Entry{Path: "a", Size: size, Hash: h, Loc: loc}); !errors.Is(err, ErrCorrupt) {
				t.Errorf("size %d, %+v: %v", size, loc, err)
			}
		}
	}
	// A large blob still reads, and only at its length.
	big := bytes.Repeat(noise(1<<16, 3), 200)
	if got, err := DecodeBlob(EncodeBlob(big), uint64(len(big))); err != nil || !bytes.Equal(got, big) {
		t.Errorf("large blob: %v", err)
	}
	for _, n := range []int{len(big) - 1, len(big) + 1} {
		if _, err := DecodeBlob(EncodeBlob(big), uint64(n)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("large blob as %d bytes: %v", n, err)
		}
	}
}

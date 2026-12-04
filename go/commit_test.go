package pail

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ArchAstro/pail/go/store"
)

func newTestRepo(t *testing.T) *Repo {
	t.Helper()
	s, err := store.Open(t.Context(), "memory://commit", store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := Init(t.Context(), s, "main")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var testFields = CommitFields{
	Message:   "test",
	Author:    Signature{Name: "Ann", Email: "ann@example.com", When: time.Unix(1700000000, 0).UTC()},
	Committer: Signature{Name: "Ann", Email: "ann@example.com", When: time.Unix(1700000000, 0).UTC()},
}

func write(data string) FileEdit { return FileEdit{Kind: File, Data: []byte(data)} }

func mustCommit(t *testing.T, r *Repo, branch string, expected Hash, edits map[string]FileEdit) Hash {
	t.Helper()
	id, err := r.CommitChanges(t.Context(), branch, expected, edits, testFields)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// files reads every file of the commit at id.
func files(t *testing.T, r *Repo, id Hash) map[string]string {
	t.Helper()
	c, err := r.Commit(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := r.Entries(t.Context(), c.Root)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		data, err := r.ReadFile(t.Context(), e)
		if err != nil {
			t.Fatal(err)
		}
		out[e.Path] = string(data)
	}
	return out
}

func head(t *testing.T, r *Repo, branch string) Hash {
	t.Helper()
	ref, _, ok, err := r.ReadRef(t.Context(), branch)
	if err != nil || !ok {
		t.Fatalf("ref %s: ok=%v %v", branch, ok, err)
	}
	return ref.Commit
}

func TestCommitCreateUpdateDelete(t *testing.T) {
	r := newTestRepo(t)
	big := noise(2_500_000, 11)
	packed := strings.Repeat("packed text\n", 100)

	first := mustCommit(t, r, "main", Hash{}, map[string]FileEdit{
		"a.txt":       write("small"),
		"b.txt":       write(packed),
		"dir/big.bin": {Kind: File, Data: big},
		"run.sh":      {Kind: Exec, Data: []byte("#!/bin/sh\n")},
		"link":        {Kind: Symlink, Data: []byte("a.txt")},
	})
	second := mustCommit(t, r, "main", first, map[string]FileEdit{
		"a.txt":   write("changed"),
		"b.txt":   {Delete: true},
		"new.txt": write("new"),
	})

	if got := head(t, r, "main"); got != second {
		t.Fatalf("main is at %s, want %s", got.Short(), second.Short())
	}
	want := map[string]string{
		"a.txt": "changed", "dir/big.bin": string(big), "run.sh": "#!/bin/sh\n",
		"link": "a.txt", "new.txt": "new",
	}
	got := files(t, r, second)
	if len(got) != len(want) {
		t.Fatalf("files %v, want %v", keys(got), keys(want))
	}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s: %d bytes, want %d", p, len(got[p]), len(w))
		}
	}
	if files(t, r, first)["b.txt"] != packed {
		t.Error("the first commit lost b.txt")
	}

	c, err := r.Commit(t.Context(), second)
	if err != nil {
		t.Fatal(err)
	}
	if c.Parent == nil || *c.Parent != first || c.Generation != 1 || c.Files != 5 {
		t.Fatalf("commit: parent %v, generation %d, files %d", c.Parent, c.Generation, c.Files)
	}
	changes, err := c.ChangeList()
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, ch := range changes {
		list = append(list, fmt.Sprintf("%s:%v:%v", ch.Path, ch.Old != nil, ch.New != nil))
	}
	if got := strings.Join(list, " "); got != "a.txt:true:true b.txt:true:false new.txt:false:true" {
		t.Fatalf("change list: %s", got)
	}
	bigEntry, _, err := r.Entry(t.Context(), c.Root, "dir/big.bin")
	if err != nil || bigEntry.Loc.Kind != Chunked {
		t.Fatalf("big.bin is stored as %d (%v), want chunks", bigEntry.Loc.Kind, err)
	}
}

func TestCommitExpectingNoBranchConflictsWithExisting(t *testing.T) {
	r := newTestRepo(t)
	first := mustCommit(t, r, "main", Hash{}, map[string]FileEdit{"a.txt": write("a")})

	_, err := r.CommitChanges(t.Context(), "main", Hash{}, map[string]FileEdit{"b.txt": write("b")}, testFields)

	var conflict *ConflictError
	if !errors.As(err, &conflict) || conflict.Head != first {
		t.Fatalf("err %v, want a conflict at %s", err, first.Short())
	}
}

func TestCommitReplaysDisjointLostRace(t *testing.T) {
	r := newTestRepo(t)
	base := mustCommit(t, r, "main", Hash{}, map[string]FileEdit{"a.txt": write("a"), "b.txt": write("b")})
	theirs := mustCommit(t, r, "main", base, map[string]FileEdit{"a.txt": write("theirs")})

	mine := mustCommit(t, r, "main", base, map[string]FileEdit{"b.txt": write("mine")})

	c, err := r.Commit(t.Context(), mine)
	if err != nil {
		t.Fatal(err)
	}
	if c.Parent == nil || *c.Parent != theirs || head(t, r, "main") != mine {
		t.Fatalf("mine was not replayed on theirs: parent %v", c.Parent)
	}
	got := files(t, r, mine)
	if got["a.txt"] != "theirs" || got["b.txt"] != "mine" {
		t.Fatalf("files after replay: %v", got)
	}
}

func TestCommitOverlappingLostRaceConflicts(t *testing.T) {
	r := newTestRepo(t)
	base := mustCommit(t, r, "main", Hash{}, map[string]FileEdit{"a.txt": write("a"), "b.txt": write("b")})
	theirs := mustCommit(t, r, "main", base, map[string]FileEdit{"a.txt": write("theirs")})

	_, err := r.CommitChanges(t.Context(), "main", base, map[string]FileEdit{"a.txt": write("mine"), "b.txt": write("mine")}, testFields)

	var conflict *ConflictError
	if !errors.Is(err, ErrConflict) || !errors.As(err, &conflict) {
		t.Fatalf("err %v, want ErrConflict", err)
	}
	if conflict.Head != theirs || strings.Join(conflict.Paths, ",") != "a.txt" {
		t.Fatalf("conflict at %s on %v", conflict.Head.Short(), conflict.Paths)
	}
	if head(t, r, "main") != theirs {
		t.Fatal("main moved")
	}
}

func TestConcurrentCommitsLoseNothing(t *testing.T) {
	r := newTestRepo(t)
	root := mustCommit(t, r, "main", Hash{}, nil)
	const writers, each = 2, 50

	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				ref, _, _, err := r.ReadRef(t.Context(), "main")
				if err != nil {
					errs <- err
					return
				}
				path := fmt.Sprintf("w%d/%d.txt", w, i)
				if _, err := r.CommitChanges(t.Context(), "main", ref.Commit, map[string]FileEdit{path: write(path)}, testFields); err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	tip := head(t, r, "main")
	log, err := r.Log(t.Context(), tip, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != writers*each+1 || log[len(log)-1].ID != root {
		t.Fatalf("history has %d commits, want %d", len(log), writers*each+1)
	}
	got := files(t, r, tip)
	for w := range writers {
		for i := range each {
			path := fmt.Sprintf("w%d/%d.txt", w, i)
			if got[path] != path {
				t.Errorf("lost %s", path)
			}
		}
	}
}

func TestBranches(t *testing.T) {
	r := newTestRepo(t)
	first := mustCommit(t, r, "main", Hash{}, map[string]FileEdit{"a.txt": write("a")})
	second := mustCommit(t, r, "main", first, map[string]FileEdit{"a.txt": write("b")})

	if err := r.CreateBranch(t.Context(), "drafts/d1", first); err != nil {
		t.Fatal(err)
	}
	if err := r.CreateBranch(t.Context(), "drafts/d1", second); !errors.Is(err, ErrExists) {
		t.Fatalf("second create: %v, want ErrExists", err)
	}
	draft := mustCommit(t, r, "drafts/d1", first, map[string]FileEdit{"c.txt": write("c")})

	for _, tc := range []struct {
		a, b Hash
		want bool
	}{{first, second, true}, {second, second, true}, {second, first, false}, {first, draft, true}, {second, draft, false}} {
		got, err := r.IsAncestor(t.Context(), tc.a, tc.b)
		if err != nil || got != tc.want {
			t.Errorf("IsAncestor(%s, %s) = %v (%v), want %v", tc.a.Short(), tc.b.Short(), got, err, tc.want)
		}
	}

	var conflict *ConflictError
	if err := r.DeleteBranch(t.Context(), "drafts/d1", first); !errors.As(err, &conflict) || conflict.Head != draft {
		t.Fatalf("delete at a stale commit: %v", err)
	}
	if err := r.DeleteBranch(t.Context(), "drafts/d1", draft); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := r.ReadRef(t.Context(), "drafts/d1"); ok || err != nil {
		t.Fatalf("branch still there: ok=%v %v", ok, err)
	}
	if err := r.DeleteBranch(t.Context(), "drafts/d1", draft); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v, want ErrNotFound", err)
	}
}

func TestPailReadsCommitChanges(t *testing.T) {
	pailBin(t)
	dir := t.TempDir()
	url := "file://" + filepath.Join(dir, "bucket")
	pail(t, dir, "init", url)
	s, err := store.Open(t.Context(), url, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRepo(s)
	branch, err := r.DefaultBranch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string][]byte{
		"a.txt":     []byte("inline\n"),
		"b.txt":     bytes.Repeat([]byte("packed and compressed\n"), 50),
		"c.bin":     noise(5000, 5),
		"big/x.bin": noise(3_000_000, 3),
	}
	edits := map[string]FileEdit{}
	for p, data := range contents {
		edits[p] = FileEdit{Kind: File, Data: data}
	}
	fields := testFields
	fields.Message = "from go <&> \u2028"
	fields.Meta = map[string]string{"source": "go"}

	id, err := r.CommitChanges(t.Context(), branch, head(t, r, branch), edits, fields)
	if err != nil {
		t.Fatal(err)
	}

	for p, want := range contents {
		if got := pail(t, dir, "--store", url, "cat", branch+":"+p); got != string(want) {
			t.Fatalf("pail cat %s: %d bytes, want %d", p, len(got), len(want))
		}
	}
	if out := pail(t, dir, "--store", url, "log", "--format=%H %s", branch); !strings.HasPrefix(out, id.Hex()+" from go <&>") {
		t.Fatalf("pail log: %s", out)
	}
	stat := pail(t, dir, "--store", url, "show", "--name-status", "--format=", branch)
	for p := range contents {
		if !strings.Contains(stat, "A\t"+p) {
			t.Fatalf("pail show is missing %s:\n%s", p, stat)
		}
	}
	pail(t, dir, "clone", url, "wc")
}

func keys(m map[string]string) []string { return sortedKeys(m) }

// A released pail gc does not see a branch with .tmp in its name, so none is created. One that
// exists is listed, read and committed to like any other, in every kind of store.
func TestBranchesNamedLikeTemporaryFiles(t *testing.T) {
	for _, url := range []string{"memory://", "file://" + t.TempDir()} {
		s, err := store.Open(t.Context(), url, store.Options{})
		if err != nil {
			t.Fatal(err)
		}
		r, err := Init(t.Context(), s, "main")
		if err != nil {
			t.Fatal(err)
		}
		base := mustCommit(t, r, "main", Hash{}, edit("a", "x"))
		for _, name := range []string{"v1.tmpl", "a.tmp/b"} {
			if err := r.CreateBranch(t.Context(), name, base); err == nil {
				t.Errorf("created %s", name)
			}
			if _, err := r.CommitChanges(t.Context(), name, Hash{}, edit("a", "x"), testFields); err == nil {
				t.Errorf("started %s", name)
			}
			if _, ok, err := s.Cas(t.Context(), RefKey(name), (&RefValue{Commit: base}).Encode(), nil); !ok || err != nil {
				t.Fatal(ok, err)
			}
			id := mustCommit(t, r, name, base, edit("b", "y"))
			refs, err := r.ListRefs(t.Context())
			if err != nil || !slices.Contains(refs, Ref{Name: name, Commit: id}) {
				t.Errorf("%s: listed %v %v", url, refs, err)
			}
		}
	}
}

// A caller may edit the bytes ReadFile gave it. They were the cached page's own, so the next
// commit stored that page with the edited bytes under the file's old hash, unreadable for good.
func TestEditingWhatReadFileReturnedChangesNoFile(t *testing.T) {
	r := newTestRepo(t)
	base := mustCommit(t, r, "main", Hash{}, map[string]FileEdit{"a": write("hello"), "b": write("b")})
	c, err := r.Commit(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	e, _, err := r.Entry(t.Context(), c.Root, "a")
	if err != nil {
		t.Fatal(err)
	}
	data, err := r.ReadFile(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	data[0] = 'X'
	id := mustCommit(t, r, "main", base, edit("b", "changed"))
	if got := files(t, NewRepo(r.Store), id); got["a"] != "hello" {
		t.Fatalf("a is now %q", got["a"])
	}
}

// A path cannot be a file and a directory: no working copy could hold the tree, and a clone
// of one showed the file as deleted.
func TestAFileAndADirectoryOfOneNameConflict(t *testing.T) {
	for name, tc := range map[string]struct{ theirs, mine string }{
		"their file":      {"a", "a/b/c"},
		"their directory": {"a/b/c", "a"},
		"in between":      {"a/b", "a/b/c"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRepo(t)
			base := mustCommit(t, r, "main", Hash{}, edit("a.txt", "x"))
			theirs := mustCommit(t, r, "main", base, edit(tc.theirs, "x"))
			_, err := r.CommitChanges(t.Context(), "main", base, edit(tc.mine, "y"), testFields)
			var c *ConflictError
			if !errors.As(err, &c) || c.Head != theirs || len(c.Paths) != 1 || c.Paths[0] != tc.theirs {
				t.Fatalf("on a base before theirs: %v", err)
			}
			if _, err := r.CommitChanges(t.Context(), "main", theirs, edit(tc.mine, "y"), testFields); err == nil || errors.Is(err, ErrConflict) {
				t.Fatalf("on theirs: %v, want an error that is no conflict", err)
			}
			both := edit(tc.mine, "y")
			both[tc.theirs] = write("x")
			if _, err := r.CommitChanges(t.Context(), "main", base, both, testFields); err == nil {
				t.Fatal("both in one change were committed")
			}
			both[tc.theirs] = FileEdit{Delete: true}
			id := mustCommit(t, r, "main", theirs, both)
			if got := files(t, r, id); len(got) != 2 || got[tc.mine] != "y" {
				t.Fatalf("after replacing one with the other: %v", keys(got))
			}
		})
	}
}

// In a directory a branch a/b keeps a directory a, which is no branch, and does not keep one
// from being created once a/b is gone.
func TestFileStoreBranchesUnderBranches(t *testing.T) {
	s, err := store.Open(t.Context(), "file://"+t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := Init(t.Context(), s, "main")
	if err != nil {
		t.Fatal(err)
	}
	base := mustCommit(t, r, "main", Hash{}, edit("a", "x"))
	if err := r.CreateBranch(t.Context(), "a/b/c", base); err != nil {
		t.Fatal(err)
	}
	absent := func(name string) {
		t.Helper()
		if _, _, ok, err := r.ReadRef(t.Context(), name); ok || err != nil {
			t.Errorf("read %s: %v %v", name, ok, err)
		}
		if _, ok, err := s.Stat(t.Context(), RefKey(name)); ok || err != nil {
			t.Errorf("stat %s: %v %v", name, ok, err)
		}
	}
	absent("a")
	absent("main/x")
	if err := r.CreateBranch(t.Context(), "a", base); err == nil || errors.Is(err, ErrExists) {
		t.Errorf("created a beside a/b/c: %v", err)
	}
	if err := r.DeleteBranch(t.Context(), "a/b/c", base); err != nil {
		t.Fatal(err)
	}
	absent("a")
	if err := r.CreateBranch(t.Context(), "a", base); err != nil {
		t.Errorf("create a: %v", err)
	}
	if got := head(t, r, "a"); got != base {
		t.Errorf("a is at %s", got.Short())
	}
}

// No change adds a path that the Rust pail's checkout refuses, but one that a tree has from
// before can be changed and deleted.
func TestPathsNoCheckoutWritesAreRefused(t *testing.T) {
	ctx := t.Context()
	for _, path := range []string{"", "/a", "a//b", "a/", "./a", "a/../b", "..", "a\x00b", ".git/config", "a/.GIT/x", ".pail", "a/.Pail/hooks/x"} {
		r := memRepo()
		if _, err := r.CommitChanges(ctx, "main", Hash{}, map[string]FileEdit{path: {Data: []byte("x")}}, CommitFields{}); err == nil {
			t.Errorf("%q was committed", path)
		}
	}
	r := memRepo()
	base, err := r.CommitChanges(ctx, "main", Hash{}, map[string]FileEdit{".gitignore": {Data: []byte("x")}, "a.git/x": {Data: []byte("x")}, "pail": {Data: []byte("x")}}, CommitFields{})
	if err != nil {
		t.Fatal(err)
	}
	// As an older client wrote it.
	tr, err := r.treeAt(ctx, &RefValue{Commit: base})
	if err != nil {
		t.Fatal(err)
	}
	e := *find(tr.entries, "pail")
	e.Path = ".git/x"
	c, err := tr.commit(Commit{Message: "old"}, map[string]*Entry{e.Path: &e})
	if err != nil {
		t.Fatal(err)
	}
	if err := together(ctx, r.storing([]*newCommit{c}, nil)...); err != nil {
		t.Fatal(err)
	}
	if err := r.CreateBranch(ctx, "old", c.id); err != nil {
		t.Fatal(err)
	}
	at := c.id
	for _, edit := range []FileEdit{{Data: []byte("y")}, {Delete: true}} {
		if at, err = r.CommitChanges(ctx, "old", at, map[string]FileEdit{".git/x": edit}, CommitFields{}); err != nil {
			t.Fatalf("%+v: %v", edit, err)
		}
	}
}

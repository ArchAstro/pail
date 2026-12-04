package pail

// The Go library and the Rust pail share one bucket. PAIL_BIN names a pail binary
// (cargo build --release --bin pail); without it these tests skip.
//
// Rust writes, Go reads: the pail CLI commits files of every kind (inline, packed,
// chunked, executable, symlink, deleted) and Go reads each back, byte for byte, and
// re-encodes every page and commit to the same hashes, so what Go writes is what pail writes.
//
// Go writes, Go's own commit is read by the pail CLI: Go builds a tree, packs, chunks and a
// commit with the library's encoders, swaps a ref, and `pail cat` and `pail log` read them.

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ArchAstro/pail/go/store"
)

func pailBin(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("PAIL_BIN")
	if bin == "" {
		skipOrFail(t, "PAIL_BIN is not set: build pail (cargo build --release --bin pail) and point PAIL_BIN at it")
	}
	return bin
}

// pail runs the CLI in dir with a private config.
func pail(t *testing.T, dir string, args ...string) string {
	t.Helper()
	pailBin(t)
	out, err := tryPail(dir, args...)
	if err != nil {
		t.Fatalf("pail %v: %v\n%s", args, err, out)
	}
	return out
}

func tryPail(dir string, args ...string) (string, error) {
	out, err := pailCmd(dir, args...).CombinedOutput()
	return string(out), err
}

func pailCmd(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Getenv("PAIL_BIN"), args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"PAIL_AUTHOR=Tester <t@example.com>",
		"PAIL_CONFIG_GLOBAL="+filepath.Join(dir, ".global-config"),
		"PAIL_DATE=1700000000 +0000",
	)
	return cmd
}

// noise is n bytes that do not compress, so a large file is chunked and a mid-sized one is
// packed raw.
func noise(n int, seed uint64) []byte {
	out := make([]byte, n)
	x := seed | 1
	for i := range out {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		out[i] = byte(x)
	}
	return out
}

func TestGoReadsWhatPailWrote(t *testing.T) {
	pailBin(t)
	ctx := context.Background()
	dir := t.TempDir()
	url := "file://" + filepath.Join(dir, "bucket")
	pail(t, dir, "init", url)
	pail(t, dir, "clone", url, "wc")
	wc := filepath.Join(dir, "wc")

	files := map[string][]byte{
		"tiny.txt":           []byte("hi\n"),
		"mid.txt":            bytes.Repeat([]byte("compressible line of text\n"), 400),
		"noise.bin":          noise(200_000, 7),
		"big.bin":            noise(5_000_000, 9),
		"dir/ünïcödé ✓.md":   []byte("# unicode path\n"),
		"tools/run.sh":       []byte("#!/bin/sh\necho run\n"),
		"gone.txt":           []byte("deleted in the second commit\n"),
		"deep/a/b/c/d/e.txt": []byte(strings.Repeat("e", 70)),
	}
	for p, data := range files {
		full := filepath.Join(wc, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(wc, "tools/run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("tiny.txt", filepath.Join(wc, "link")); err != nil {
		t.Fatal(err)
	}
	pail(t, wc, "add", "-A")
	pail(t, wc, "commit", "-m", "first <commit> & \"quotes\"\n\nbody\twith\u2028separators \x01")
	os.Remove(filepath.Join(wc, "gone.txt"))
	files["tiny.txt"] = []byte("changed\n")
	os.WriteFile(filepath.Join(wc, "tiny.txt"), files["tiny.txt"], 0o644)
	delete(files, "gone.txt")
	pail(t, wc, "commit", "-a", "-m", "second")

	repo, err := Open(ctx, url, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	branch, err := repo.DefaultBranch(ctx)
	if err != nil || branch == "" {
		t.Fatalf("default branch %q: %v", branch, err)
	}
	ref, _, ok, err := repo.ReadRef(ctx, branch)
	if err != nil || !ok {
		t.Fatalf("ref %s: ok=%v %v", branch, ok, err)
	}

	// History: init's commit, then ours; the last one's change list names what changed.
	log, err := repo.Log(ctx, ref.Commit, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != 3 || log[0].Commit.Subject() != "second" || !strings.HasPrefix(log[1].Commit.Subject(), "first") || log[2].Commit.Parent != nil {
		t.Fatalf("log: %+v", log)
	}
	changes, err := log[0].Commit.ChangeList()
	if err != nil {
		t.Fatal(err)
	}
	var changed []string
	for _, c := range changes {
		changed = append(changed, fmt.Sprintf("%s:%v:%v", c.Path, c.Old != nil, c.New != nil))
	}
	if got := strings.Join(changed, " "); got != "gone.txt:true:false tiny.txt:true:true" {
		t.Fatalf("change list: %s", got)
	}

	// Every commit re-encodes to its id, every page to its hash.
	for _, l := range log {
		id, _, err := l.Commit.Encode()
		if err != nil || id != l.ID {
			t.Fatalf("commit %s re-encodes to %s (%v)", l.ID.Short(), id.Short(), err)
		}
	}
	root := log[0].Commit.Root
	entries, err := repo.Entries(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, _, err := BuildTree(entries)
	if err != nil || rebuilt != root {
		t.Fatalf("tree rebuilds to %s, pail wrote %s (%v)", rebuilt.Short(), root.Short(), err)
	}

	// Every file reads back byte for byte, with its kind and storage.
	kinds := map[string]string{}
	for _, e := range entries {
		data, err := repo.ReadFile(ctx, e)
		if err != nil {
			t.Fatal(err)
		}
		kinds[e.Path] = fmt.Sprintf("%d/%d", e.Kind, e.Loc.Kind)
		if e.Path == "link" {
			if string(data) != "tiny.txt" || e.Kind != Symlink {
				t.Fatalf("link: kind %d, target %q", e.Kind, data)
			}
			continue
		}
		if !bytes.Equal(data, files[e.Path]) {
			t.Fatalf("%s: read %d bytes, wrote %d", e.Path, len(data), len(files[e.Path]))
		}
	}
	want := map[string]string{
		"tiny.txt": "0/0", "mid.txt": "0/1", "noise.bin": "0/1", "big.bin": "0/2",
		"tools/run.sh": "1/0", "link": "2/0",
	}
	for p, k := range want {
		if kinds[p] != k {
			t.Errorf("%s: kind/location %s, want %s", p, kinds[p], k)
		}
	}
	if len(entries) != len(files)+1 {
		t.Errorf("%d entries, want %d", len(entries), len(files)+1)
	}

	// Go cuts the large file where pail did.
	big, _, _ := repo.Entry(ctx, root, "big.bin")
	spans := ChunkSpans(files["big.bin"])
	if len(spans) != len(big.Loc.Chunks) {
		t.Fatalf("go cut %d chunks, pail %d", len(spans), len(big.Loc.Chunks))
	}
	for i, s := range spans {
		if HashOf(files["big.bin"][s[0]:s[0]+s[1]]) != big.Loc.Chunks[i].Hash {
			t.Fatalf("chunk %d differs", i)
		}
	}

	// A path lookup and a diff agree with the change list.
	if _, ok, _ := repo.Entry(ctx, root, "gone.txt"); ok {
		t.Fatal("gone.txt is still in the tree")
	}
	diff, err := repo.Diff(ctx, log[1].Commit.Root, root)
	if err != nil || len(diff) != 2 || diff[0].Path != "gone.txt" || diff[1].Path != "tiny.txt" {
		t.Fatalf("diff: %+v %v", diff, err)
	}
}

func TestPailReadsWhatGoWrote(t *testing.T) {
	pailBin(t)
	ctx := context.Background()
	dir := t.TempDir()
	url := "file://" + filepath.Join(dir, "bucket")
	pail(t, dir, "init", url)
	repo, err := Open(ctx, url, store.Options{})
	if err != nil {
		t.Fatal(err)
	}

	// Go stores the files: one inline, two in a pack, one in chunks.
	big := noise(3_000_000, 3)
	contents := map[string][]byte{
		"a.txt":     []byte("inline\n"),
		"b.txt":     bytes.Repeat([]byte("packed and compressed\n"), 50),
		"c.bin":     noise(5000, 5),
		"big/x.bin": big,
	}
	var pack PackBuilder
	var entries []Entry
	for _, p := range []string{"a.txt", "b.txt", "big/x.bin", "c.bin"} {
		data := contents[p]
		e := Entry{Path: p, Kind: File, Size: uint64(len(data)), Hash: HashOf(data)}
		switch {
		case len(data) <= InlineMax:
			e.Loc = Loc{Kind: Inline, Data: data}
		case len(data) >= ChunkThreshold:
			e.Loc = Loc{Kind: Chunked}
			for _, s := range ChunkSpans(data) {
				part := data[s[0] : s[0]+s[1]]
				h := HashOf(part)
				if _, err := repo.Store.PutNew(ctx, ChunkKey(h), EncodeBlob(part)); err != nil {
					t.Fatal(err)
				}
				e.Loc.Chunks = append(e.Loc.Chunks, ChunkRef{Hash: h, Len: uint64(len(part))})
			}
		default:
			off, n := pack.Add(e.Hash, data)
			e.Loc = Loc{Kind: Packed, Off: off, Len: n}
		}
		entries = append(entries, e)
	}
	packID, packData := pack.Finish()
	for i := range entries {
		if entries[i].Loc.Kind == Packed {
			entries[i].Loc.Pack = packID
		}
	}
	if _, err := repo.Store.PutNew(ctx, PackKey(packID), packData); err != nil {
		t.Fatal(err)
	}
	if idx, err := PackIndex(packData); err != nil || len(idx) != 2 {
		t.Fatalf("pack index: %v %v", idx, err)
	}

	// Then the tree, the commit with its change list, and the ref.
	root, pages, err := BuildTree(entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pages {
		if _, err := repo.Store.PutNew(ctx, PageKey(p.Hash), p.Data); err != nil {
			t.Fatal(err)
		}
	}
	list := map[string]FileChange{}
	var total uint64
	for _, e := range entries {
		s := StateOf(e, true)
		list[e.Path] = FileChange{New: &s}
		total += e.Size
	}
	changes, err := EncodeChanges(list)
	if err != nil {
		t.Fatal(err)
	}
	c := Commit{Root: root, Files: uint64(len(entries)), Bytes: total,
		Author: "Go <go@example.com>", AuthorDate: "1700000000 +0000",
		Committer: "Go <go@example.com>", CommitterDate: "1700000000 +0000",
		Message: "from go <&> \u2028", Meta: map[string]string{"source": "go"}, Changes: changes}
	id, data, err := c.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Store.PutNew(ctx, CommitKey(id), data); err != nil {
		t.Fatal(err)
	}
	gen := uint64(0)
	ref := RefValue{Commit: id, Root: &root, Generation: &gen}
	if _, ok, err := repo.Store.Cas(ctx, RefKey("go"), ref.Encode(), nil); err != nil || !ok {
		t.Fatalf("create ref: %v %v", ok, err)
	}

	// pail reads the commit, its files and its change list.
	for p, want := range contents {
		got := pail(t, dir, "--store", url, "cat", "go:"+p)
		if got != string(want) {
			t.Fatalf("pail cat go:%s: %d bytes, want %d", p, len(got), len(want))
		}
	}
	out := pail(t, dir, "--store", url, "log", "--format=%H %s", "go")
	if !strings.Contains(out, "from go <&>") {
		t.Fatalf("pail log: %s", out)
	}
	stat := pail(t, dir, "--store", url, "show", "--name-status", "--format=", "go")
	for p := range contents {
		if !strings.Contains(stat, "A\t"+p) {
			t.Fatalf("pail show is missing %s:\n%s", p, stat)
		}
	}
}

// The same edits on the same base make the same tree, whoever commits them: Rust rebuilds the
// leaves an edit touches, Go all of them. (Packed files are left out: packs of two zstd
// encoders differ.) And each side's commits show the other what changed.
func TestBothCommitTheSameTree(t *testing.T) {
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
	if err := r.CreateBranch(t.Context(), "go", head(t, r, "main")); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	segs := []string{"a", "b", "é", " ", "￿", "\U0001f600", "q\"\\", "sp ace", "\x01", "<&>", "nl\n"}
	name := func() string {
		return fmt.Sprintf("%s.d/%s.d/%s%d", segs[rng.IntN(len(segs))], segs[rng.IntN(len(segs))], segs[rng.IntN(len(segs))], rng.IntN(500))
	}
	tree := map[string]string{}
	for round := range 6 {
		edits := map[string]FileEdit{}
		for range []int{4000, 1, 30, 1500, 10, 0}[round] {
			data := strings.Repeat("x", rng.IntN(InlineMax+1))
			if rng.IntN(1000) == 0 {
				data = string(noise(ChunkThreshold+rng.IntN(1<<20), rng.Uint64()))
			}
			edits[name()] = write(data)
		}
		for _, p := range keys(tree) {
			if _, ok := edits[p]; !ok && (round == 5 || round > 0 && rng.IntN(20) == 0) {
				edits[p] = FileEdit{Delete: true}
			}
		}
		for p, e := range edits {
			at := filepath.Join(wc, p)
			if e.Delete {
				delete(tree, p)
				err = os.Remove(at)
			} else {
				tree[p] = string(e.Data)
				if err = os.MkdirAll(filepath.Dir(at), 0o755); err == nil {
					err = os.WriteFile(at, e.Data, 0o644)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		pail(t, wc, "add", "-A")
		pail(t, wc, "commit", "-m", "rust")
		mustCommit(t, r, "go", head(t, r, "go"), edits)
		var commits [2]*Commit
		for i, branch := range []string{"main", "go"} {
			if commits[i], err = r.Commit(t.Context(), head(t, r, branch)); err != nil {
				t.Fatal(err)
			}
		}
		rust, mine := commits[0], commits[1]
		if rust.Root != mine.Root || rust.Files != mine.Files || rust.Bytes != mine.Bytes || rust.Generation != mine.Generation {
			t.Fatalf("round %d: Rust's tree %s, %d files, %d bytes, generation %d; Go's %s, %d, %d, %d", round,
				rust.Root.Short(), rust.Files, rust.Bytes, rust.Generation, mine.Root.Short(), mine.Files, mine.Bytes, mine.Generation)
		}
		if !bytes.Equal(rust.Changes, mine.Changes) {
			t.Fatalf("round %d: the change lists differ:\n%.300s\n%.300s", round, rust.Changes, mine.Changes)
		}
	}
}

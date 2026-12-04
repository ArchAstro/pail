package pail

// Format 1, pinned: format/v1/bucket is a small bucket the Rust pail wrote, kept as it was
// (docs/format.md, tests/format.rs). This library reads all of it and writes the same bytes for
// the same content. If a test here fails, the stored format changed: that needs a new format.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ArchAstro/pail/go/store"
)

const goldenDir = "../format/v1"

// goldenCopy is a repository on a copy of the golden bucket.
func goldenCopy(t *testing.T) (*Repo, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(goldenDir, "bucket"))); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(context.Background(), "file://"+dir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return NewRepo(s), dir
}

func TestGoldenObjectsKeepTheirBytes(t *testing.T) {
	root := filepath.Join(goldenDir, "bucket")
	seen := map[string]int{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		key := filepath.ToSlash(rel)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		kind, name, _ := strings.Cut(key, "/")
		seen[kind]++
		var same []byte
		switch kind {
		case "refs":
			r, err := DecodeRef(data)
			if err != nil {
				return err
			}
			same = r.Encode()
		case "commits":
			id, err := ParseHash(name)
			if err != nil {
				return err
			}
			c, err := DecodeCommit(id, data)
			if err != nil {
				return err
			}
			if c.Changes != nil {
				m, err := ParseChanges(c.Changes)
				if err != nil {
					return err
				}
				if c.Changes, err = EncodeChanges(m); err != nil {
					return err
				}
			}
			again, b, err := c.Encode()
			if err != nil {
				return err
			}
			if again != id {
				t.Errorf("%s: encodes as %s", key, again)
			}
			same = b
		case "pages":
			id, err := ParseHash(name)
			if err != nil {
				return err
			}
			p, err := DecodeStoredPage(id, data)
			if err != nil {
				return err
			}
			if b, err := BuildPage(p); err != nil || b.Hash != id {
				t.Errorf("%s: encodes as %s, %v", key, b.Hash, err)
			}
			return nil
		default:
			return nil
		}
		if !bytes.Equal(same, data) {
			t.Errorf("%s:\n got %s\nwant %s", key, same, data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"HEAD", "refs", "commits", "pages", "packs", "chunks", "reflog"} {
		if seen[kind] == 0 {
			t.Errorf("no %s in the golden bucket", kind)
		}
	}
}

func TestGoldenFilesMakeTheSameTree(t *testing.T) {
	ctx := context.Background()
	r, _ := goldenCopy(t)
	if b, err := r.DefaultBranch(ctx); b != "main" || err != nil {
		t.Fatalf("default branch %q, %v", b, err)
	}
	ref, _, ok, err := r.ReadRef(ctx, "main")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := r.readRewrite(ctx, "main", *ref.Rewrite); err != nil {
		t.Fatal(err)
	}
	c, err := r.Commit(ctx, ref.Commit)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := r.Entries(ctx, c.Root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(goldenDir, "files.json"))
	if err != nil {
		t.Fatal(err)
	}
	var held map[string][3]json.RawMessage
	if err := json.Unmarshal(data, &held); err != nil {
		t.Fatal(err)
	}
	if len(held) != len(entries) {
		t.Fatalf("%d files, want %d", len(entries), len(held))
	}
	for _, e := range entries {
		want, ok := held[e.Path]
		var kind, size uint64
		var hash Hash
		if !ok || unmarshalAll(want[:], &kind, &size, &hash) != nil || uint64(e.Kind) != kind || e.Size != size || e.Hash != hash {
			t.Fatalf("%s: got %v %d %s, want %s", e.Path, e.Kind, e.Size, e.Hash, want)
		}
		content, err := r.ReadFile(ctx, e)
		if err != nil {
			t.Fatal(err)
		}
		if e.Loc.Kind != Chunked {
			continue
		}
		// The chunks this library would cut are the ones stored.
		out, _, _ := prepareFiles(map[string]FileEdit{e.Path: {Data: content}}, nil)
		got := out[e.Path].Loc.Chunks
		if len(got) < 2 || len(got) != len(e.Loc.Chunks) {
			t.Fatalf("%d chunks, want %d", len(got), len(e.Loc.Chunks))
		}
		for i := range got {
			if got[i] != e.Loc.Chunks[i] {
				t.Fatalf("chunk %d: %v, want %v", i, got[i], e.Loc.Chunks[i])
			}
		}
	}
	root, _, err := BuildTree(entries)
	if err != nil || root != c.Root {
		t.Fatalf("root %s, want %s (%v)", root, c.Root, err)
	}
}

// A bucket marked as a later format is not written to, and the attempt leaves no lease.
func TestNewerBucketIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	r, _ := goldenCopy(t)
	ref, _, _, err := r.ReadRef(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Store.Put(ctx, "locks/format-2", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := r.CreateBranch(ctx, "b", ref.Commit); !errors.Is(err, ErrFormat) {
		t.Fatalf("got %v, want ErrFormat", err)
	}
	locks, err := r.Store.List(ctx, "locks/")
	if err != nil || len(locks) != 1 {
		t.Fatalf("locks left: %v, %v", locks, err)
	}
	if _, _, ok, err := r.ReadRef(ctx, "b"); ok || err != nil {
		t.Fatal("the branch was created", err)
	}
}

func TestNewerObjectsAreRefused(t *testing.T) {
	for _, s := range []string{`{"format":2}`, `{"commit":7,"format":"x"}`, `{"format":0}`} {
		data := []byte(s)
		if _, err := DecodeRef(data); !errors.Is(err, ErrFormat) || errors.Is(err, ErrCorrupt) {
			t.Errorf("ref %s: %v", s, err)
		}
		if _, err := DecodeCommit(HashOf(data), data); !errors.Is(err, ErrFormat) {
			t.Errorf("commit %s: %v", s, err)
		}
		if _, err := decodeIntent("i", data); !errors.Is(err, ErrFormat) {
			t.Errorf("intent %s: %v", s, err)
		}
	}
	if _, err := DecodePage([]byte("PG\x02\x00")); !errors.Is(err, ErrFormat) || errors.Is(err, ErrCorrupt) {
		t.Errorf("page: %v", err)
	}
	for _, s := range []string{"", `,"format":1`, `,"format":null`, `,"later":{}`} {
		if _, err := DecodeRef([]byte(`{"commit":"` + Hash{}.Hex() + `"` + s + `}`)); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for key, ok := range map[string]bool{"locks/format-1": true, "locks/shared-1": true, "locks/format-2": false, "locks/format-x": false} {
		if err := checkMarker(key); (err == nil) != ok {
			t.Errorf("%s: %v", key, err)
		}
	}
}

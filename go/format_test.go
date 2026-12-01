package pail

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestVarintsRoundTrip(t *testing.T) {
	for _, v := range []uint64{0, 1, 127, 128, 300, 1<<32 - 1, 1<<64 - 1} {
		var w writer
		w.varint(v)
		r := &reader{buf: w.buf}
		if got := r.varint(); got != v || r.err != nil {
			t.Fatalf("%d: got %d %v", v, got, r.err)
		}
	}
}

func TestBlobsRoundTrip(t *testing.T) {
	for _, raw := range [][]byte{{}, []byte("hello"), bytes.Repeat([]byte{7}, 10_000), noise(4096, 1)} {
		stored := EncodeBlob(raw)
		got, err := DecodeBlob(stored, uint64(len(raw)))
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("%d bytes: %v", len(raw), err)
		}
	}
	if EncodeBlob(bytes.Repeat([]byte{7}, 10_000))[0] != codecZstd || EncodeBlob(noise(4096, 1))[0] != codecRaw {
		t.Fatal("compressible data should be zstd and noise raw")
	}
	if _, err := DecodeBlob([]byte{1, 0xff}, 5); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bad zstd: %v", err)
	}
}

func TestPagesRoundTripAndRejectCorruption(t *testing.T) {
	p := &Page{Entries: []Entry{
		{Path: "a/b", Size: 1, Hash: Hash{1}, Loc: Loc{Kind: Inline, Data: []byte{1}}},
		{Path: "a/c", Kind: Exec, Size: 9, Hash: Hash{2}, Loc: Loc{Kind: Packed, Pack: Hash{9}, Off: 5, Len: 10}},
		{Path: "z", Kind: Symlink, Size: 7, Hash: Hash{3}, Loc: Loc{Kind: Chunked, Chunks: []ChunkRef{{Hash{4}, 7}}}},
	}}
	b, err := BuildPage(p)
	if err != nil {
		t.Fatal(err)
	}
	back, err := DecodeStoredPage(b.Hash, b.Data)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := BuildPage(back)
	if again.Hash != b.Hash {
		t.Fatal("decoded page re-encodes differently")
	}
	if _, err := DecodeStoredPage(Hash{0xee}, b.Data); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("wrong hash: %v", err)
	}
	raw, _ := EncodePage(p)
	for _, bad := range [][]byte{raw[:len(raw)-1], append(append([]byte{}, raw...), 0), []byte("XX\x01\x00")} {
		if _, err := DecodePage(bad); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("corrupt page decoded: %v", err)
		}
	}
	// Entries out of order are refused, not trusted.
	swapped := &Page{Entries: []Entry{p.Entries[1], p.Entries[0]}}
	raw, _ = EncodePage(swapped)
	if _, err := DecodePage(raw); err == nil {
		t.Fatal("unsorted page decoded")
	}
}

func TestTreesAreCanonical(t *testing.T) {
	var entries []Entry
	for i := range 20000 {
		entries = append(entries, Entry{Path: "f/" + strings.Repeat("0", 6-len(itoa(i))) + itoa(i), Size: 1,
			Hash: Hash{byte(i)}, Loc: Loc{Kind: Inline, Data: []byte{byte(i)}}})
	}
	r1, pages, err := BuildTree(entries)
	if err != nil || len(pages) < 10 {
		t.Fatalf("%d pages, %v", len(pages), err)
	}
	r2, _, _ := BuildTree(append([]Entry(nil), entries...))
	if r1 != r2 {
		t.Fatal("the same entries built two roots")
	}
	if root, pages, _ := BuildTree(nil); root != EmptyRoot || len(pages) != 0 {
		t.Fatal("the empty tree is EmptyRoot and stores nothing")
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

func TestChunksCoverTheInput(t *testing.T) {
	data := noise(5_000_000, 11)
	spans := ChunkSpans(data)
	total := 0
	for i, s := range spans {
		if s[0] != total || (s[1] < chunkMin && i != len(spans)-1) || s[1] > chunkMax {
			t.Fatalf("chunk %d: %v", i, s)
		}
		total += s[1]
	}
	if total != len(data) || len(spans) < 2 {
		t.Fatalf("%d chunks cover %d of %d bytes", len(spans), total, len(data))
	}
}

func TestCommitJSONEscapesAsSerdeDoes(t *testing.T) {
	c := Commit{Message: "a\"b\\c\n\t\x01<&> é", Author: "A", AuthorDate: "0 +0000", Committer: "A", CommitterDate: "0 +0000"}
	_, data, err := c.Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := `"message":"a\"b\\c\n\t\u0001<&>` + " é" + `"`
	if !strings.Contains(string(data), want) || !strings.HasPrefix(string(data), `{"parent":null,"root":"`) {
		t.Fatalf("%s", data)
	}
	if _, _, err := (&Commit{Message: "\xff"}).Encode(); err == nil {
		t.Fatal("invalid UTF-8 encoded")
	}
}

func TestBranchNames(t *testing.T) {
	for _, ok := range []string{"main", "alice/notes", "release-1.2_x"} {
		if ValidateBranch(ok) != nil {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "/a", "a/", "a//b", "a/../b", ".", "ü", "a b"} {
		if ValidateBranch(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

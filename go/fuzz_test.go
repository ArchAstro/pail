package pail

import (
	"bytes"
	"reflect"
	"testing"
)

// Whatever bytes a bucket holds, the decoders return: without a panic, and with an object that
// encodes and decodes to itself, so that a copy of it is as good.

func FuzzDecodePage(f *testing.F) {
	for _, p := range []Page{
		{},
		{Entries: []Entry{
			{Path: "a", Size: 1, Loc: Loc{Data: []byte("x")}},
			{Path: "ab", Kind: Exec, Size: 9, Loc: Loc{Kind: Packed, Pack: HashOf([]byte("p")), Off: 8, Len: 1 << 40}},
			{Path: "b", Size: 1 << 63, Loc: Loc{Kind: Chunked, Chunks: []ChunkRef{{HashOf(nil), 1 << 20}}}},
		}},
		{Level: 1, Children: []Child{{Key: "a", Files: 1, Bytes: 2}, {Key: "b", Files: 1 << 63}}},
	} {
		raw, err := EncodePage(&p)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		p, err := DecodePage(raw)
		if err != nil {
			return
		}
		again, err := EncodePage(p)
		if err != nil {
			t.Fatalf("decoded, but does not encode: %v", err)
		}
		q, err := DecodePage(again)
		if err != nil || !reflect.DeepEqual(p, q) {
			t.Fatalf("%+v became %+v (%v)", p, q, err)
		}
	})
}

func FuzzDecodeDocuments(f *testing.F) {
	h := HashOf(nil)
	in := intent{base: h, delta: map[string]*Entry{"a": {Path: "a", Loc: Loc{Data: []byte("x")}}, "b": nil}}
	data, err := in.encode()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(data)
	f.Add((&RefValue{Commit: h, Root: &h, Recent: []Landed{{"i", h}}}).Encode())
	_, data, err = (&Commit{Parent: &h, Message: "m ", Meta: map[string]string{"k": "v"}, Changes: []byte(`{"a":{"old":null}}`)}).Encode()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(data)
	f.Fuzz(func(t *testing.T, data []byte) {
		if c, err := DecodeCommit(HashOf(data), data); err == nil {
			id, again, err := c.Encode()
			if err != nil {
				t.Fatalf("commit decoded, but does not encode: %v", err)
			}
			if _, err := DecodeCommit(id, again); err != nil {
				t.Fatalf("commit %s: %v", again, err)
			}
			_, _ = ParseChanges(c.Changes)
		}
		if v, err := DecodeRef(data); err == nil {
			if w, err := DecodeRef(v.Encode()); err != nil || !bytes.Equal(v.Encode(), w.Encode()) {
				t.Fatalf("ref %s: %v", v.Encode(), err)
			}
		}
		if in, err := decodeIntent("id", data); err == nil {
			again, err := in.encode()
			if err != nil {
				t.Fatalf("intent decoded, but does not encode: %v", err)
			}
			if _, err := decodeIntent("id", again); err != nil {
				t.Fatalf("intent %s: %v", again, err)
			}
		}
	})
}

func FuzzDecodeBlob(f *testing.F) {
	for _, s := range []string{"", "x", string(bytes.Repeat([]byte("ab"), 500))} {
		f.Add(EncodeBlob([]byte(s)), uint64(len(s)))
	}
	f.Fuzz(func(t *testing.T, data []byte, n uint64) {
		n %= 1 << 24
		if out, err := DecodeBlob(data, n); err == nil && uint64(len(out)) != n {
			t.Fatalf("%d bytes, want %d", len(out), n)
		}
	})
}

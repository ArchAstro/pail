package pail

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"

	"lukechampine.com/blake3"
)

// The manifest (src/manifest.rs): a commit's table of contents, path to entry, stored as a
// prolly tree. Leaves hold sorted entries; internal pages hold (last key, child, counts). A
// page ends after any key whose salted hash falls under its level's threshold, so the same
// set of paths always makes the same pages, and the root hash is canonical. A page's hash is
// BLAKE3 of its uncompressed encoding; the stored object is that encoding in zstd.

const (
	leafTarget = 512
	nodeTarget = 256
	pageMagic  = "PG"
	pageFormat = 1
	// maxPage bounds a decoded page. Pages average about 40KB, but a leaf of a few hundred
	// huge chunked files holds tens of megabytes of chunk lists; Rust sets no limit.
	maxPage = 1 << 30
	// maxDepth bounds a tree walk; a real tree of a billion files is about 5 levels.
	maxDepth = 40
)

// Kind is a file's kind.
type Kind uint8

const (
	File    Kind = 0
	Exec    Kind = 1
	Symlink Kind = 2
)

// LocKind says where a file's bytes live.
type LocKind uint8

const (
	// Inline: in the entry itself (files of InlineMax bytes or fewer, and symlinks).
	Inline LocKind = 0
	// Packed: a range of a pack object.
	Packed LocKind = 1
	// Chunked: content-defined chunks, each its own object.
	Chunked LocKind = 2
	// Unresolved: an old version named by a change list; never stored in a page.
	Unresolved LocKind = 3
)

// ChunkRef is one chunk of a large file.
type ChunkRef struct {
	Hash Hash
	Len  uint64
}

// Loc is where a file's bytes live.
type Loc struct {
	Kind LocKind
	// Inline bytes.
	Data []byte
	// A pack, and the range of it holding the stored blob (codec byte included).
	Pack     Hash
	Off, Len uint64
	// Chunks, in order.
	Chunks []ChunkRef
}

// Entry is one file in a manifest.
type Entry struct {
	Path string
	Kind Kind
	Size uint64
	Hash Hash
	Loc  Loc
}

// SameContent reports whether two entries are the same file to a user: kind and content.
func (e Entry) SameContent(o Entry) bool {
	return e.Kind == o.Kind && e.Hash == o.Hash && e.Size == o.Size
}

// Child is an internal page's reference to a child page.
type Child struct {
	// Key is the largest path in the child's subtree.
	Key   string
	Hash  Hash
	Files uint64
	Bytes uint64
}

// Page is a decoded manifest page: a leaf (Level 0) of entries or a node of children.
type Page struct {
	Level    uint8
	Entries  []Entry
	Children []Child
}

func commonPrefix(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// EncodePage is a page's canonical encoding, the bytes its hash covers. It refuses what the
// Rust pail could not read back: keys that are not UTF-8 or not in order, unknown kinds.
func EncodePage(p *Page) ([]byte, error) {
	if err := checkPage(p); err != nil {
		return nil, err
	}
	w := writer{buf: []byte(pageMagic)}
	w.u8(pageFormat)
	w.u8(p.Level)
	prev := ""
	if p.Level == 0 {
		// Each pack is written once per page and referenced by index.
		var packs []Hash
		idx := map[Hash]int{}
		for _, e := range p.Entries {
			if e.Loc.Kind == Packed {
				if _, ok := idx[e.Loc.Pack]; !ok {
					idx[e.Loc.Pack] = len(packs)
					packs = append(packs, e.Loc.Pack)
				}
			}
		}
		w.varint(uint64(len(packs)))
		for _, h := range packs {
			w.hash(h)
		}
		w.varint(uint64(len(p.Entries)))
		for _, e := range p.Entries {
			shared := commonPrefix(prev, e.Path)
			w.varint(uint64(shared))
			w.bytes([]byte(e.Path[shared:]))
			w.u8(byte(e.Kind))
			w.varint(e.Size)
			w.hash(e.Hash)
			switch e.Loc.Kind {
			case Inline:
				w.u8(0)
				w.bytes(e.Loc.Data)
			case Packed:
				w.u8(1)
				w.varint(uint64(idx[e.Loc.Pack]))
				w.varint(e.Loc.Off)
				w.varint(e.Loc.Len)
			case Chunked:
				w.u8(2)
				w.varint(uint64(len(e.Loc.Chunks)))
				for _, c := range e.Loc.Chunks {
					w.hash(c.Hash)
					w.varint(c.Len)
				}
			default:
				return nil, fmt.Errorf("unresolved location for %s in a manifest page", e.Path)
			}
			prev = e.Path
		}
	} else {
		w.varint(uint64(len(p.Children)))
		for _, c := range p.Children {
			shared := commonPrefix(prev, c.Key)
			w.varint(uint64(shared))
			w.bytes([]byte(c.Key[shared:]))
			w.hash(c.Hash)
			w.varint(c.Files)
			w.varint(c.Bytes)
			prev = c.Key
		}
	}
	return w.buf, nil
}

func checkPage(p *Page) error {
	key := func(i int, k, prev string) error {
		if !utf8.ValidString(k) {
			return fmt.Errorf("path %q is not UTF-8", k)
		}
		if i > 0 && k <= prev {
			return fmt.Errorf("paths out of order: %q after %q", k, prev)
		}
		return nil
	}
	if p.Level == 0 {
		if len(p.Children) > 0 {
			return errors.New("a leaf page has children")
		}
		for i, e := range p.Entries {
			prev := ""
			if i > 0 {
				prev = p.Entries[i-1].Path
			}
			if err := key(i, e.Path, prev); err != nil {
				return err
			}
			if e.Kind > Symlink {
				return fmt.Errorf("%s: bad kind %d", e.Path, e.Kind)
			}
		}
		return nil
	}
	if len(p.Entries) > 0 {
		return errors.New("a node page has entries")
	}
	for i, c := range p.Children {
		prev := ""
		if i > 0 {
			prev = p.Children[i-1].Key
		}
		if err := key(i, c.Key, prev); err != nil {
			return err
		}
	}
	return nil
}

func (r *reader) key(prev string) string {
	shared := r.varint()
	suffix := r.bytes()
	if r.err == nil && shared > uint64(len(prev)) {
		r.fail(errors.New("corrupt key prefix"))
	}
	if r.err != nil {
		return ""
	}
	k := prev[:shared] + string(suffix)
	if !utf8.ValidString(k) {
		r.fail(errors.New("key is not UTF-8"))
		return ""
	}
	return k
}

// DecodePage reads EncodePage's output. It checks what a hostile page could abuse: counts
// against the bytes left, sorted keys, pack indexes, and no trailing bytes.
func DecodePage(raw []byte) (*Page, error) {
	p, err := decodePage(raw)
	if errors.Is(err, ErrFormat) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("%w: page: %w", ErrCorrupt, err)
	}
	return p, nil
}

func decodePage(raw []byte) (*Page, error) {
	r := &reader{buf: raw}
	if string(r.take(2)) != pageMagic || r.err != nil {
		return nil, errors.New("not a page")
	}
	if v := r.u8(); r.err == nil && v != pageFormat {
		return nil, unsupported("a manifest page", strconv.Itoa(int(v)))
	}
	p := &Page{Level: r.u8()}
	prev := ""
	if p.Level == 0 {
		packs := make([]Hash, r.count(32))
		for i := range packs {
			packs[i] = r.hash()
		}
		n := r.count(37) // prefix, suffix length, kind, size, hash, loc tag
		p.Entries = make([]Entry, 0, n)
		for i := 0; i < n && r.err == nil; i++ {
			e := Entry{Path: r.key(prev)}
			if i > 0 && r.err == nil && e.Path <= prev {
				r.fail(errors.New("unsorted entries"))
			}
			prev = e.Path
			e.Kind = Kind(r.u8())
			if r.err == nil && e.Kind > Symlink {
				r.fail(fmt.Errorf("bad kind %d", e.Kind))
			}
			e.Size = r.varint()
			e.Hash = r.hash()
			switch tag := r.u8(); tag {
			case 0:
				e.Loc = Loc{Kind: Inline, Data: append([]byte(nil), r.bytes()...)}
			case 1:
				i := r.varint()
				if r.err == nil && i >= uint64(len(packs)) {
					r.fail(errors.New("bad pack index"))
				}
				if r.err == nil {
					e.Loc = Loc{Kind: Packed, Pack: packs[i]}
				}
				e.Loc.Off, e.Loc.Len = r.varint(), r.varint()
			case 2:
				cs := make([]ChunkRef, r.count(33))
				for j := range cs {
					cs[j] = ChunkRef{Hash: r.hash(), Len: r.varint()}
				}
				e.Loc = Loc{Kind: Chunked, Chunks: cs}
			default:
				if r.err == nil {
					r.fail(fmt.Errorf("bad loc tag %d", tag))
				}
			}
			p.Entries = append(p.Entries, e)
		}
	} else {
		n := r.count(36)
		p.Children = make([]Child, 0, n)
		for i := 0; i < n && r.err == nil; i++ {
			c := Child{Key: r.key(prev)}
			if i > 0 && r.err == nil && c.Key <= prev {
				r.fail(errors.New("unsorted children"))
			}
			prev = c.Key
			c.Hash = r.hash()
			c.Files, c.Bytes = r.varint(), r.varint()
			p.Children = append(p.Children, c)
		}
	}
	if r.err == nil && r.pos != len(raw) {
		r.fail(errors.New("trailing bytes"))
	}
	if r.err != nil {
		return nil, r.err
	}
	return p, nil
}

// BuiltPage is a page ready to upload.
type BuiltPage struct {
	Hash Hash
	// Data is the zstd-compressed encoding, as stored at pages/<hash>.
	Data []byte
	Page *Page
}

// BuildPage encodes and compresses a page.
func BuildPage(p *Page) (BuiltPage, error) {
	raw, err := EncodePage(p)
	if err != nil {
		return BuiltPage{}, err
	}
	return BuiltPage{Hash: HashOf(raw), Data: zstdEncoder.EncodeAll(raw, nil), Page: p}, nil
}

// EmptyRoot is the root of the empty tree: a leaf with no entries. It is never stored.
var EmptyRoot = func() Hash {
	b, _ := BuildPage(&Page{})
	return b.Hash
}()

// DecodeStoredPage decompresses a stored page, checks it against its hash and decodes it.
func DecodeStoredPage(want Hash, stored []byte) (*Page, error) {
	p, _, err := decodeStoredPage(want, stored, maxPage)
	return p, err
}

// decodeStoredPage is DecodeStoredPage refusing a page that decodes to more than limit
// bytes (ErrLimit), and returning the decoded size.
func decodeStoredPage(want Hash, stored []byte, limit int64) (*Page, int, error) {
	raw, err := readZstd(stored, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("page %s: %w", want.Short(), err)
	}
	if got := HashOf(raw); got != want {
		return nil, 0, fmt.Errorf("%w: page hash mismatch: expected %s, got %s", ErrCorrupt, want, got)
	}
	p, err := DecodePage(raw)
	return p, len(raw), err
}

func isBoundary(level uint8, key string) bool {
	target := uint32(nodeTarget)
	if level == 0 {
		target = leafTarget
	}
	h := blake3.New(32, nil)
	h.Write([]byte{level})
	h.Write([]byte(key))
	v := binary.LittleEndian.Uint32(h.Sum(nil)[:4])
	return v < ^uint32(0)/target
}

// splitRuns groups a sorted run so each group but the last ends on a boundary key.
func splitRuns[T any](items []T, level uint8, key func(T) string) [][]T {
	var groups [][]T
	var cur []T
	for _, it := range items {
		cur = append(cur, it)
		if isBoundary(level, key(it)) {
			groups = append(groups, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		groups = append(groups, cur)
	}
	return groups
}

// ChildOf is the reference a parent page holds to b.
func ChildOf(b BuiltPage) Child {
	c := Child{Hash: b.Hash}
	if b.Page.Level == 0 {
		if n := len(b.Page.Entries); n > 0 {
			c.Key = b.Page.Entries[n-1].Path
		}
		c.Files = uint64(len(b.Page.Entries))
		for _, e := range b.Page.Entries {
			c.Bytes += e.Size
		}
		return c
	}
	if n := len(b.Page.Children); n > 0 {
		c.Key = b.Page.Children[n-1].Key
	}
	for _, ch := range b.Page.Children {
		c.Files += ch.Files
		c.Bytes += ch.Bytes
	}
	return c
}

// BuildLeaves builds the leaf pages of a sorted run of entries that starts on a boundary.
func BuildLeaves(entries []Entry) ([]BuiltPage, error) {
	var out []BuiltPage
	for _, g := range splitRuns(entries, 0, func(e Entry) string { return e.Path }) {
		b, err := BuildPage(&Page{Entries: g})
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// BuildUpper builds the internal levels above an ordered, complete list of leaves and
// returns the root with every internal page built.
func BuildUpper(children []Child) (Hash, []BuiltPage, error) {
	if len(children) == 0 {
		b, err := BuildPage(&Page{})
		return b.Hash, []BuiltPage{b}, err
	}
	var out []BuiltPage
	for level := uint8(1); len(children) > 1; level++ {
		groups := splitRuns(children, level, func(c Child) string { return c.Key })
		if level >= 32 { // a level that fails to reduce collapses into one page
			var all []Child
			for _, g := range groups {
				all = append(all, g...)
			}
			groups = [][]Child{all}
		}
		next := make([]Child, 0, len(groups))
		for _, g := range groups {
			b, err := BuildPage(&Page{Level: level, Children: g})
			if err != nil {
				return Hash{}, nil, err
			}
			out = append(out, b)
			next = append(next, ChildOf(b))
		}
		children = next
	}
	return children[0].Hash, out, nil
}

// BuildTree builds every page of a tree holding entries, sorted by path, and returns its root.
func BuildTree(entries []Entry) (Hash, []BuiltPage, error) {
	leaves, err := BuildLeaves(entries)
	if err != nil {
		return Hash{}, nil, err
	}
	children := make([]Child, len(leaves))
	for i, l := range leaves {
		children[i] = ChildOf(l)
	}
	root, upper, err := BuildUpper(children)
	if err != nil {
		return Hash{}, nil, err
	}
	if len(entries) == 0 {
		return root, nil, nil // the empty tree is never stored
	}
	return root, append(leaves, upper...), nil
}

// Change is one path's change between two trees.
type Change struct {
	Path     string
	Old, New *Entry
}

// DiffSorted merge-joins two sorted entry lists into the changes from a to b.
func DiffSorted(a, b []Entry) []Change {
	var out []Change
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case j >= len(b) || (i < len(a) && a[i].Path < b[j].Path):
			out = append(out, Change{Path: a[i].Path, Old: &a[i]})
			i++
		case i >= len(a) || b[j].Path < a[i].Path:
			out = append(out, Change{Path: b[j].Path, New: &b[j]})
			j++
		default:
			if !a[i].SameContent(b[j]) {
				out = append(out, Change{Path: a[i].Path, Old: &a[i], New: &b[j]})
			}
			i++
			j++
		}
	}
	return out
}

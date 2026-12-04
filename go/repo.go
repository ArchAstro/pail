package pail

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ArchAstro/pail/go/internal/serde"
	"github.com/ArchAstro/pail/go/store"
)

// Repo is a pail repository in a store (src/repo.rs). Immutable objects it reads are checked
// against their hashes and cached in memory: the commits, pages and entries it returns are the
// cache's, not to be written to. It is safe for concurrent use; writes running at once share
// one lease.
type Repo struct {
	Store *store.Store
	// MaxObject, when positive, bounds every object the repository reads (a commit, a page,
	// a pack range, a chunk), for a host that reads repositories it does not trust.
	MaxObject int64
	// LeaseWait is how long a write waits for a running `pail gc` before it fails with
	// ErrGCRunning. NewRepo sets 10 minutes; zero does not wait.
	LeaseWait time.Duration

	// The write protocol's time, and its patience; tests replace them.
	clock          clock
	commitDeadline time.Duration
	takeover       time.Duration
	leases         writeLeases

	mu        sync.Mutex
	pages     map[Hash]*Page
	pageBytes int
	commits   map[Hash]*Commit
}

const (
	// cacheLimit bounds the commit cache's entries; a full cache starts over.
	cacheLimit = 4096
	// pageCacheBytes bounds the page cache by the pages' decoded size; a full cache starts over.
	pageCacheBytes = 64 << 20
)

// NewRepo is a repository in s.
func NewRepo(s *store.Store) *Repo {
	return &Repo{
		Store: s, LeaseWait: 10 * time.Minute,
		clock: systemClock{}, commitDeadline: commitDeadline, takeover: combinerTakeover,
		leases: writeLeases{taking: make(chan struct{}, 1)},
		pages:  map[Hash]*Page{}, commits: map[Hash]*Commit{},
	}
}

// Open opens the repository at a store URL (see store.Open).
func Open(ctx context.Context, url string, opts store.Options) (*Repo, error) {
	s, err := store.Open(ctx, url, opts)
	if err != nil {
		return nil, err
	}
	return NewRepo(s), nil
}

// max is the largest object a read may fetch, -1 for any.
func (r *Repo) max() int64 {
	if r.MaxObject > 0 {
		return r.MaxObject
	}
	return -1
}

// getOpt reads a mutable object with its version, within MaxObject.
func (r *Repo) getOpt(ctx context.Context, key string) ([]byte, store.Version, bool, error) {
	data, v, ok, err := r.Store.GetOptMax(ctx, key, r.max())
	if errors.Is(err, store.ErrTooLarge) {
		err = fmt.Errorf("%w: %w", ErrLimit, err)
	}
	return data, v, ok, err
}

// read reads a whole object that must exist, within MaxObject.
func (r *Repo) read(ctx context.Context, key string) ([]byte, error) {
	data, _, ok, err := r.getOpt(ctx, key)
	if err == nil && !ok {
		err = fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return data, err
}

// readRange reads length bytes at off (length < 0: to the end), within MaxObject.
func (r *Repo) readRange(ctx context.Context, key string, off, length int64) ([]byte, error) {
	want := length
	if r.MaxObject > 0 {
		if length > r.MaxObject {
			return nil, fmt.Errorf("%w: %s: %d bytes is more than %d", ErrLimit, key, length, r.MaxObject)
		}
		if length < 0 {
			want = r.MaxObject + 1
		}
	}
	data, err := r.Store.GetRange(ctx, key, off, want)
	if err != nil {
		return nil, notFound(err)
	}
	if r.MaxObject > 0 && int64(len(data)) > r.MaxObject {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrLimit, key, r.MaxObject)
	}
	if length >= 0 && int64(len(data)) != length {
		return nil, fmt.Errorf("%w: short read of %s", ErrCorrupt, key)
	}
	return data, nil
}

func notFound(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

// ---------- refs ----------

// Ref is a branch and the commit it names.
type Ref struct {
	Name   string
	Commit Hash
}

// ReadRef reads a branch's ref and its version; ok is false if the branch does not exist.
func (r *Repo) ReadRef(ctx context.Context, branch string) (ref *RefValue, v store.Version, ok bool, err error) {
	data, v, ok, err := r.getOpt(ctx, RefKey(branch))
	if err != nil || !ok {
		return nil, store.Version{}, false, err
	}
	ref, err = DecodeRef(data)
	if err != nil {
		return nil, store.Version{}, false, fmt.Errorf("ref %s: %w", branch, err)
	}
	return ref, v, true, nil
}

// ListRefs lists every branch, by name.
func (r *Repo) ListRefs(ctx context.Context) ([]Ref, error) {
	objs, err := r.Store.List(ctx, "refs/")
	if err != nil {
		return nil, err
	}
	var out []Ref
	for _, o := range objs {
		name := strings.TrimPrefix(o.Key, "refs/")
		ref, _, ok, err := r.ReadRef(ctx, name)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, Ref{Name: name, Commit: ref.Commit})
		}
	}
	return out, nil
}

// DefaultBranch is the branch the store's HEAD names, or "" if it names none.
func (r *Repo) DefaultBranch(ctx context.Context) (string, error) {
	data, _, ok, err := r.getOpt(ctx, "HEAD")
	if err != nil || !ok {
		return "", err
	}
	if err := checkFormat("HEAD", data); err != nil {
		return "", err
	}
	var head struct {
		Branch string `json:"branch"`
	}
	if err := serde.Unmarshal(data, &head); err != nil {
		return "", fmt.Errorf("%w: HEAD: %w", ErrCorrupt, err)
	}
	return head.Branch, nil
}

// ---------- commits ----------

// Commit reads a commit by id.
func (r *Repo) Commit(ctx context.Context, id Hash) (*Commit, error) {
	r.mu.Lock()
	c, ok := r.commits[id]
	r.mu.Unlock()
	if ok {
		return c, nil
	}
	return r.fetchCommit(ctx, id)
}

// fetchCommit reads a commit from the store, whatever the cache has.
func (r *Repo) fetchCommit(ctx context.Context, id Hash) (*Commit, error) {
	data, err := r.read(ctx, CommitKey(id))
	if err != nil {
		return nil, fmt.Errorf("commit %s: %w", id.Short(), err)
	}
	c, err := DecodeCommit(id, data)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if len(r.commits) >= cacheLimit {
		r.commits = map[Hash]*Commit{}
	}
	r.commits[id] = c
	r.mu.Unlock()
	return c, nil
}

// LogEntry is one commit of a history.
type LogEntry struct {
	ID     Hash
	Commit *Commit
}

// Log is up to n commits of history from start, newest first.
func (r *Repo) Log(ctx context.Context, start Hash, n int) ([]LogEntry, error) {
	var out []LogEntry
	for cur := &start; cur != nil && len(out) < n; {
		c, err := r.Commit(ctx, *cur)
		if err != nil {
			return nil, err
		}
		out = append(out, LogEntry{ID: *cur, Commit: c})
		cur = c.Parent
	}
	return out, nil
}

// ---------- trees ----------

// Page reads a manifest page.
func (r *Repo) Page(ctx context.Context, h Hash) (*Page, error) {
	if h == EmptyRoot {
		return &Page{}, nil
	}
	r.mu.Lock()
	p, ok := r.pages[h]
	r.mu.Unlock()
	if ok {
		return p, nil
	}
	data, err := r.read(ctx, PageKey(h))
	if err != nil {
		return nil, fmt.Errorf("page %s: %w", h.Short(), err)
	}
	limit := int64(maxPage)
	if r.MaxObject > 0 {
		limit = min(limit, r.MaxObject)
	}
	p, size, err := decodeStoredPage(h, data, limit)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.pageBytes+size > pageCacheBytes {
		r.pages, r.pageBytes = map[Hash]*Page{}, 0
	}
	if size <= pageCacheBytes {
		r.pages[h] = p
		r.pageBytes += size
	}
	r.mu.Unlock()
	return p, nil
}

// LeafRefs is the ordered list of leaves under root.
func (r *Repo) LeafRefs(ctx context.Context, root Hash) ([]Child, error) {
	top, err := r.Page(ctx, root)
	if err != nil {
		return nil, err
	}
	if top.Level == 0 {
		c := ChildOf(BuiltPage{Hash: root, Page: top})
		if c.Files == 0 {
			return nil, nil
		}
		return []Child{c}, nil
	}
	// A real tree never names a page twice in one level, and its keys rise across the level:
	// each page covers its own range of paths. Refusing anything else keeps a hostile tree of
	// a few tiny pages that name each other many times from making the walk allocate without
	// bound.
	level := []*Page{top}
	for depth := 0; depth < maxDepth; depth++ {
		var children []Child
		seen := map[Hash]bool{}
		for _, p := range level {
			if p.Level != level[0].Level || p.Level == 0 || len(p.Children) == 0 {
				return nil, fmt.Errorf("%w: malformed manifest node under %s", ErrCorrupt, root.Short())
			}
			for _, c := range p.Children {
				if seen[c.Hash] || (len(children) > 0 && c.Key <= children[len(children)-1].Key) {
					return nil, fmt.Errorf("%w: manifest pages repeat or overlap under %s", ErrCorrupt, root.Short())
				}
				seen[c.Hash] = true
				children = append(children, c)
			}
		}
		if level[0].Level == 1 {
			return children, nil
		}
		next := make([]*Page, len(children))
		for i, c := range children {
			if next[i], err = r.Page(ctx, c.Hash); err != nil {
				return nil, err
			}
			if next[i].Level != level[0].Level-1 {
				return nil, fmt.Errorf("%w: manifest page %s is at the wrong level", ErrCorrupt, c.Hash.Short())
			}
		}
		level = next
	}
	return nil, fmt.Errorf("%w: manifest tree too deep", ErrCorrupt)
}

// Entries is every file in the tree, in path order.
func (r *Repo) Entries(ctx context.Context, root Hash) ([]Entry, error) {
	refs, err := r.LeafRefs(ctx, root)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, c := range refs {
		p, err := r.leaf(ctx, c.Hash)
		if err != nil {
			return nil, err
		}
		out = append(out, p.Entries...)
	}
	return out, nil
}

func (r *Repo) leaf(ctx context.Context, h Hash) (*Page, error) {
	p, err := r.Page(ctx, h)
	if err == nil && p.Level != 0 {
		err = fmt.Errorf("%w: page %s should be a leaf", ErrCorrupt, h.Short())
	}
	return p, err
}

// Entry is the file at path in the tree; ok is false if there is none.
func (r *Repo) Entry(ctx context.Context, root Hash, path string) (Entry, bool, error) {
	refs, err := r.LeafRefs(ctx, root)
	if err != nil {
		return Entry{}, false, err
	}
	i := sort.Search(len(refs), func(i int) bool { return refs[i].Key >= path })
	if i == len(refs) {
		return Entry{}, false, nil
	}
	p, err := r.leaf(ctx, refs[i].Hash)
	if err != nil {
		return Entry{}, false, err
	}
	j := sort.Search(len(p.Entries), func(j int) bool { return p.Entries[j].Path >= path })
	if j < len(p.Entries) && p.Entries[j].Path == path {
		return p.Entries[j], true, nil
	}
	return Entry{}, false, nil
}

// Diff is the changes from tree a to tree b. Leaves the trees share are never read.
func (r *Repo) Diff(ctx context.Context, a, b Hash) ([]Change, error) {
	if a == b {
		return nil, nil
	}
	ra, err := r.LeafRefs(ctx, a)
	if err != nil {
		return nil, err
	}
	rb, err := r.LeafRefs(ctx, b)
	if err != nil {
		return nil, err
	}
	inA, inB := map[Hash]bool{}, map[Hash]bool{}
	for _, c := range ra {
		inA[c.Hash] = true
	}
	for _, c := range rb {
		inB[c.Hash] = true
	}
	flat := func(refs []Child, skip map[Hash]bool) ([]Entry, error) {
		var out []Entry
		for _, c := range refs {
			if skip[c.Hash] {
				continue
			}
			p, err := r.leaf(ctx, c.Hash)
			if err != nil {
				return nil, err
			}
			out = append(out, p.Entries...)
		}
		return out, nil
	}
	ea, err := flat(ra, inB)
	if err != nil {
		return nil, err
	}
	eb, err := flat(rb, inA)
	if err != nil {
		return nil, err
	}
	return DiffSorted(ea, eb), nil
}

// ---------- file contents ----------

// ReadFile reads a file's bytes and checks them against its content hash.
func (r *Repo) ReadFile(ctx context.Context, e Entry) ([]byte, error) {
	if r.MaxObject > 0 && e.Size > uint64(r.MaxObject) {
		return nil, fmt.Errorf("%w: %s is %d bytes, more than %d", ErrLimit, e.Path, e.Size, r.MaxObject)
	}
	var data []byte
	switch e.Loc.Kind {
	case Inline:
		// A copy: the caller may write to what it gets, and the entry's bytes are the cached
		// page's, which the next commit stores again.
		data = slices.Clone(e.Loc.Data)
	case Packed:
		if e.Loc.Len == 0 || e.Loc.Len > 1<<40 || e.Loc.Off > 1<<50 {
			return nil, fmt.Errorf("%w: %s: implausible pack range", ErrCorrupt, e.Path)
		}
		stored, err := r.readRange(ctx, PackKey(e.Loc.Pack), int64(e.Loc.Off), int64(e.Loc.Len))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Path, err)
		}
		if data, err = DecodeBlob(stored, e.Size); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Path, err)
		}
	case Chunked:
		var total uint64
		for _, c := range e.Loc.Chunks {
			total += c.Len
		}
		if total != e.Size {
			return nil, fmt.Errorf("%w: %s: chunks hold %d bytes, the file %d", ErrCorrupt, e.Path, total, e.Size)
		}
		// It grows with what is read: the sizes are the page's claims.
		data = make([]byte, 0, min(e.Size, 64<<20))
		for _, c := range e.Loc.Chunks {
			stored, err := r.read(ctx, ChunkKey(c.Hash))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", e.Path, err)
			}
			raw, err := DecodeBlob(stored, c.Len)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", e.Path, err)
			}
			if HashOf(raw) != c.Hash {
				return nil, fmt.Errorf("%w: %s: chunk %s does not match its hash", ErrCorrupt, e.Path, c.Hash.Short())
			}
			data = append(data, raw...)
		}
	default:
		return nil, fmt.Errorf("%s: no location to read it from", e.Path)
	}
	if uint64(len(data)) != e.Size || HashOf(data) != e.Hash {
		return nil, fmt.Errorf("%w: %s does not match its hash", ErrCorrupt, e.Path)
	}
	return data, nil
}

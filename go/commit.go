package pail

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ArchAstro/pail/go/store"
)

// The write path (src/repo.rs commit_opts, prepare_files, prepare_commit): store a change
// set's files, pages and commit, then compare-and-swap the branch's ref. A lost swap whose
// paths do not overlap the commits in between is replayed on the new head.

// ErrConflict: the branch moved and a commit in between changed a path this one changes,
// or the branch was expected not to exist. errors.As finds the *ConflictError.
var ErrConflict = errors.New("pail: conflict")

// ConflictError is ErrConflict with the branch's head, to rebase on and retry.
type ConflictError struct {
	Branch string
	Head   Hash
	// Paths changed on the branch since the expected commit and in this change set.
	Paths []string
}

func (e *ConflictError) Error() string {
	if len(e.Paths) == 0 {
		return fmt.Sprintf("pail: conflict: %s is at %s", e.Branch, e.Head.Short())
	}
	return fmt.Sprintf("pail: conflict: %d path(s) changed on %s since your base: %s",
		len(e.Paths), e.Branch, strings.Join(e.Paths[:min(5, len(e.Paths))], ", "))
}

func (e *ConflictError) Is(target error) bool { return target == ErrConflict }

// FileEdit is one path's change: Delete removes it, otherwise the file becomes Data of Kind.
type FileEdit struct {
	Delete bool
	Kind   Kind
	Data   []byte
}

// Signature is who made a commit and when; a zero When is now (or PAIL_DATE).
type Signature struct {
	Name, Email string
	When        time.Time
}

func (s Signature) ident() string { return s.Name + " <" + s.Email + ">" }

func (s Signature) date() string {
	if s.When.IsZero() {
		return NowDate()
	}
	return strconv.FormatInt(s.When.Unix(), 10) + " " + s.When.Format("-0700")
}

// CommitFields are a commit's descriptive fields.
type CommitFields struct {
	Message           string
	Author, Committer Signature
	Meta              map[string]string
}

// maxCommitAttempts bounds the swaps a contended commit tries before giving up.
const maxCommitAttempts = 64

// CommitChanges commits edits to branch on top of expected (zero: the branch must not
// exist) and returns the new commit. If the branch moved and none of the commits since
// expected changed an edited path, the edits are replayed on the new head; otherwise it
// returns a *ConflictError carrying the head.
func (r *Repo) CommitChanges(ctx context.Context, branch string, expected Hash, edits map[string]FileEdit, f CommitFields) (Hash, error) {
	if err := ValidateBranch(branch); err != nil {
		return Hash{}, err
	}
	for path, e := range edits {
		if err := validatePath(path); err != nil {
			return Hash{}, err
		}
		if !e.Delete && e.Kind > Symlink {
			return Hash{}, fmt.Errorf("%s: bad kind %d", path, e.Kind)
		}
	}
	fields := Commit{
		Author: f.Author.ident(), AuthorDate: f.Author.date(),
		Committer: f.Committer.ident(), CommitterDate: f.Committer.date(),
		Message: f.Message, Meta: f.Meta,
	}
	baseRoot := EmptyRoot
	if expected != (Hash{}) {
		c, err := r.Commit(ctx, expected)
		if err != nil {
			return Hash{}, err
		}
		baseRoot = c.Root
	}
	base, err := r.Entries(ctx, baseRoot)
	if err != nil {
		return Hash{}, err
	}
	delta, err := r.storeFiles(ctx, edits, reusable(base))
	if err != nil {
		return Hash{}, err
	}

	for attempt := 1; ; attempt++ {
		ref, version, ok, err := r.ReadRef(ctx, branch)
		if err != nil {
			return Hash{}, err
		}
		switch {
		case !ok && expected != (Hash{}):
			return Hash{}, fmt.Errorf("%w: branch %s", ErrNotFound, branch)
		case ok && expected == (Hash{}):
			return Hash{}, &ConflictError{Branch: branch, Head: ref.Commit}
		}
		var parent *Hash
		var expectedVersion *store.Version
		parentRoot, generation := EmptyRoot, uint64(0)
		if ok {
			head := ref.Commit
			parent, expectedVersion = &head, &version
			if parentRoot, generation, err = r.headOf(ctx, ref); err != nil {
				return Hash{}, err
			}
			generation++
			if head != expected {
				if err := r.checkDisjoint(ctx, branch, head, baseRoot, parentRoot, delta); err != nil {
					return Hash{}, err
				}
			}
		}
		c := fields
		c.Parent, c.Generation = parent, generation
		id, err := r.writeCommit(ctx, &c, parentRoot, delta)
		if err != nil {
			return Hash{}, err
		}
		next := RefValue{Commit: id, Root: &c.Root, Generation: &c.Generation}
		if ok {
			next.Recent, next.Lineage = ref.Recent, ref.Lineage
		}
		_, swapped, err := r.Store.Cas(ctx, RefKey(branch), next.Encode(), expectedVersion)
		if err != nil {
			// The outcome is unknown: the ref says whether the commit landed.
			if now, _, found, rerr := r.ReadRef(ctx, branch); rerr == nil && found {
				if landed, aerr := r.IsAncestor(ctx, id, now.Commit); aerr == nil && landed {
					return id, nil
				}
			}
		}
		if swapped {
			return id, nil
		}
		if attempt == maxCommitAttempts {
			if err != nil {
				return Hash{}, err
			}
			return Hash{}, fmt.Errorf("gave up after %d attempts: %s is too contended", attempt, branch)
		}
		if err := backoff(ctx, attempt); err != nil {
			return Hash{}, err
		}
	}
}

// headOf is the root and generation of the commit a ref names.
func (r *Repo) headOf(ctx context.Context, ref *RefValue) (Hash, uint64, error) {
	if ref.Root != nil && ref.Generation != nil {
		return *ref.Root, *ref.Generation, nil
	}
	c, err := r.Commit(ctx, ref.Commit)
	if err != nil {
		return Hash{}, 0, err
	}
	return c.Root, c.Generation, nil
}

// checkDisjoint fails with a *ConflictError if delta touches a path that changed between
// the trees baseRoot and headRoot.
func (r *Repo) checkDisjoint(ctx context.Context, branch string, head, baseRoot, headRoot Hash, delta map[string]*Entry) error {
	theirs, err := r.Diff(ctx, baseRoot, headRoot)
	if err != nil {
		return err
	}
	var overlap []string
	for _, c := range theirs {
		if _, ok := delta[c.Path]; ok {
			overlap = append(overlap, c.Path)
		}
	}
	if len(overlap) > 0 {
		return &ConflictError{Branch: branch, Head: head, Paths: overlap}
	}
	return nil
}

// writeCommit applies delta (nil entry: delete) to the tree parentRoot, fills in c's tree
// and change list, and stores the new pages and the commit.
func (r *Repo) writeCommit(ctx context.Context, c *Commit, parentRoot Hash, delta map[string]*Entry) (Hash, error) {
	leaves, err := r.LeafRefs(ctx, parentRoot)
	if err != nil {
		return Hash{}, err
	}
	known := make(map[Hash]struct{}, len(leaves))
	current := map[string]Entry{}
	for _, l := range leaves {
		known[l.Hash] = struct{}{}
		p, err := r.leaf(ctx, l.Hash)
		if err != nil {
			return Hash{}, err
		}
		for _, e := range p.Entries {
			current[e.Path] = e
		}
	}
	changes := map[string]FileChange{}
	for path, nw := range delta {
		old, had := current[path]
		switch {
		case nw == nil && !had, nw != nil && had && old.SameContent(*nw):
			continue
		}
		var ch FileChange
		if had {
			s := StateOf(old, false)
			ch.Old = &s
			delete(current, path)
		}
		if nw != nil {
			s := StateOf(*nw, true)
			ch.New = &s
			current[path] = *nw
		}
		changes[path] = ch
	}
	entries := make([]Entry, 0, len(current))
	for _, p := range sortedKeys(current) {
		e := current[p]
		entries = append(entries, e)
		c.Bytes += e.Size
	}
	c.Files = uint64(len(entries))
	root, pages, err := BuildTree(entries)
	if err != nil {
		return Hash{}, err
	}
	c.Root = root
	if c.Changes, err = EncodeChanges(changes); err != nil {
		return Hash{}, err
	}
	id, data, err := c.Encode()
	if err != nil {
		return Hash{}, err
	}
	for _, p := range pages {
		if _, ok := known[p.Hash]; ok {
			continue
		}
		if _, err := r.Store.PutNew(ctx, PageKey(p.Hash), p.Data); err != nil {
			return Hash{}, err
		}
	}
	if _, err := r.Store.PutNew(ctx, CommitKey(id), data); err != nil {
		return Hash{}, err
	}
	return id, nil
}

// reusable maps the content hashes of stored files to where their bytes live.
func reusable(entries []Entry) map[Hash]Loc {
	out := map[Hash]Loc{}
	for _, e := range entries {
		if e.Loc.Kind == Packed || e.Loc.Kind == Chunked {
			out[e.Hash] = e.Loc
		}
	}
	return out
}

// storeFiles stores the edited files' bytes as the Rust pail does (prepare_files): symlinks
// and small files inline, content already stored reused, large files in chunks, the rest in
// packs in path order. It returns each path's new entry, nil for a delete.
func (r *Repo) storeFiles(ctx context.Context, edits map[string]FileEdit, reuse map[Hash]Loc) (map[string]*Entry, error) {
	type inPack struct {
		pack     int
		off, len uint64
	}
	packs := []*PackBuilder{{}}
	pushed := map[Hash]inPack{}
	pending := map[string]inPack{}
	chunkSeen := map[Hash]struct{}{}
	var chunks []ChunkRef
	var chunkData [][]byte
	out := make(map[string]*Entry, len(edits))
	for _, path := range sortedKeys(edits) {
		f := edits[path]
		if f.Delete {
			out[path] = nil
			continue
		}
		h := HashOf(f.Data)
		e := &Entry{Path: path, Kind: f.Kind, Size: uint64(len(f.Data)), Hash: h}
		out[path] = e
		loc, reused := reuse[h]
		switch {
		case f.Kind == Symlink || len(f.Data) <= InlineMax:
			e.Loc = Loc{Kind: Inline, Data: slices.Clone(f.Data)}
		case reused:
			e.Loc = loc
		case len(f.Data) >= ChunkThreshold:
			e.Loc = Loc{Kind: Chunked}
			for _, s := range ChunkSpans(f.Data) {
				piece := f.Data[s[0] : s[0]+s[1]]
				ch := HashOf(piece)
				if _, ok := chunkSeen[ch]; !ok {
					chunkSeen[ch] = struct{}{}
					chunks = append(chunks, ChunkRef{Hash: ch, Len: uint64(len(piece))})
					chunkData = append(chunkData, piece)
				}
				e.Loc.Chunks = append(e.Loc.Chunks, ChunkRef{Hash: ch, Len: uint64(len(piece))})
			}
		default:
			p, ok := pushed[h]
			if !ok {
				if packs[len(packs)-1].Len() >= PackMax {
					packs = append(packs, &PackBuilder{})
				}
				p.pack = len(packs) - 1
				p.off, p.len = packs[p.pack].Add(h, f.Data)
				pushed[h] = p
			}
			pending[path] = p
		}
	}
	ids := make([]Hash, len(packs))
	for i, p := range packs {
		if p.Empty() {
			continue
		}
		id, data := p.Finish()
		ids[i] = id
		if _, err := r.Store.PutNew(ctx, PackKey(id), data); err != nil {
			return nil, err
		}
	}
	for path, p := range pending {
		out[path].Loc = Loc{Kind: Packed, Pack: ids[p.pack], Off: p.off, Len: p.len}
	}
	for i, c := range chunks {
		key := ChunkKey(c.Hash)
		if _, ok, err := r.Store.Stat(ctx, key); err != nil {
			return nil, err
		} else if ok {
			continue
		}
		if _, err := r.Store.PutNew(ctx, key, EncodeBlob(chunkData[i])); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// validatePath checks a file path as pail does (src/draft.rs validate_path).
func validatePath(path string) error {
	if path == "" {
		return fmt.Errorf("invalid path %q", path)
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid path %q", path)
		}
	}
	return nil
}

func backoff(ctx context.Context, attempt int) error {
	ms := 1 + rand.IntN(1<<min(attempt, 6))
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(ms) * time.Millisecond):
		return nil
	}
}

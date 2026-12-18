package pail

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ArchAstro/pail/go/store"
)

// The write path (src/repo.rs commit_opts, prepare_files, prepare_commit; verify/publish.qnt):
// under a write lease (lease.go), store a change set's files, pages and commit, then
// compare-and-swap the branch's ref. A lost swap whose paths do not overlap the commits in
// between is replayed on the new head; a writer that loses twice combines (combine.go).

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

const (
	// directAttempts is how often a commit swaps the ref itself before it publishes an
	// intent and combines (combine.go).
	directAttempts = 2
	// commitDeadline is how long a contended commit keeps trying.
	commitDeadline = 60 * time.Second
	// swapTimeout bounds a ref swap's request. The check of the lease before it allows a
	// swap that lands soon after (verify/clock.qnt LATENCY, 100 s).
	swapTimeout = 30 * time.Second
	// parallelism is how many requests one step makes at once.
	parallelism = 64
)

// errContended: the branch took no commit within commitDeadline.
var errContended = errors.New("too contended")

// CommitChanges commits edits to branch on top of expected (zero: the branch must not
// exist) and returns the new commit. If the branch moved and none of the commits since
// expected changed an edited path, the edits are replayed on the new head; otherwise it
// returns a *ConflictError carrying the head.
//
// It holds the Repo's write lease throughout, so a concurrent `pail gc` deletes nothing it
// uses, and waits up to LeaseWait for a gc already running (ErrGCRunning). After losing the
// race for the branch, or when other writers have, it lands together with them: whoever
// wins the next swap commits for all.
//
// After an error from the store or a cancelled context the commit may have landed: the reply
// can be lost. Either way the call withdraws its intent and releases its lease first.
func (r *Repo) CommitChanges(ctx context.Context, branch string, expected Hash, edits map[string]FileEdit, f CommitFields) (Hash, error) {
	validate := ValidateBranch
	if expected == (Hash{}) {
		validate = validateNewBranch
	}
	if err := validate(branch); err != nil {
		return Hash{}, err
	}
	for path, e := range edits {
		if !e.Delete && e.Kind > Symlink {
			return Hash{}, fmt.Errorf("%s: bad kind %d", path, e.Kind)
		}
	}
	w := &commitWriter{
		r: r, branch: branch, expected: expected, baseRoot: EmptyRoot,
		fields: Commit{
			Author: f.Author.ident(), AuthorDate: f.Author.date(),
			Committer: f.Committer.ident(), CommitterDate: f.Committer.date(),
			Message: f.Message, Meta: f.Meta,
		},
	}
	var id Hash
	err := r.leased(ctx, func(l *lease) (err error) {
		w.lease = l
		id, err = w.run(ctx, edits)
		if errors.Is(err, ErrConflict) {
			// What is in the way may be this very change: a swap that went unanswered can reach
			// the store after the look at the branch that followed it.
			for _, s := range w.unanswered {
				if landed, lerr := r.landedSince(ctx, branch, s.Commit, s.Lineage); lerr != nil {
					return errors.Join(lerr, errors.New("a swap of "+branch+" went unanswered and may have landed"))
				} else if landed {
					id, err = s.Commit, nil
					break
				}
			}
		}
		return err
	})
	if err != nil {
		return Hash{}, err
	}
	return id, nil
}

// commitWriter is one CommitChanges call under its lease.
type commitWriter struct {
	r        *Repo
	lease    *lease
	branch   string
	expected Hash
	baseRoot Hash
	delta    map[string]*Entry
	fields   Commit
	// started is when the deadline counts from.
	started time.Duration
	// unanswered are the direct swaps sent whose outcome the branch did not show.
	unanswered []RefValue
}

func (w *commitWriter) run(ctx context.Context, edits map[string]FileEdit) (Hash, error) {
	r := w.r
	w.started = r.clock.Mono()
	if w.expected != (Hash{}) {
		c, err := r.Commit(ctx, w.expected)
		if err != nil {
			return Hash{}, err
		}
		w.baseRoot = c.Root
	}
	base, err := r.Entries(ctx, w.baseRoot)
	if err != nil {
		return Hash{}, err
	}
	var uploads []upload
	var reused []Entry
	w.delta, uploads, reused = prepareFiles(edits, reusable(base))
	if path, bad := badPut(w.delta, base); bad {
		return Hash{}, fmt.Errorf("invalid path %q: no checkout writes it", path)
	}
	if path, dir := clash(w.delta, base); dir != "" {
		return Hash{}, fmt.Errorf("%s would be a directory with %s in it, and a file", dir, path)
	}

	for attempt := 1; ; attempt++ {
		ref, version, ok, err := r.ReadRef(ctx, w.branch)
		if err != nil {
			return Hash{}, err
		}
		switch {
		case !ok && w.expected != (Hash{}):
			return Hash{}, fmt.Errorf("%w: branch %s", ErrNotFound, w.branch)
		case ok && w.expected == (Hash{}):
			return Hash{}, &ConflictError{Branch: w.branch, Head: ref.Commit}
		}
		var expectedVersion *store.Version
		next := RefValue{}
		if ok {
			expectedVersion = &version
			next.Recent, next.Lineage = ref.Recent, ref.Lineage
			if ref.Commit != w.expected {
				_, root, _, err := r.headOf(ctx, ref)
				if err != nil {
					return Hash{}, err
				}
				if err := r.checkDisjoint(ctx, w.branch, ref.Commit, w.baseRoot, root, w.delta); err != nil {
					return Hash{}, err
				}
				// The base may be off every branch by now, its history collected before this
				// lease was taken and known only from the cache: store again what is gone.
				if len(reused) > 0 {
					stored, err := r.areStored(ctx, reused, nil)
					if err != nil {
						return Hash{}, err
					}
					if !stored {
						w.delta, uploads, reused = prepareFiles(edits, nil)
					}
				}
			}
		}
		t, err := r.treeAt(ctx, ref)
		if err != nil {
			return Hash{}, err
		}
		c, err := t.commit(w.fields, w.delta)
		if err != nil {
			return Hash{}, err
		}
		// Look for writers already combining while the objects upload: swapping past their
		// intents would starve them, so join them. (Intents of a branch that does not exist
		// are a deleted one's; nobody can land them.)
		var intents []string
		steps := r.storing([]*newCommit{c}, uploads)
		if ok {
			steps = append(steps, func(ctx context.Context) (err error) {
				intents, err = r.listIntents(ctx, w.branch)
				return err
			})
		}
		if err := together(ctx, steps...); err != nil {
			return Hash{}, err
		}
		uploads = nil
		if ok && len(r.pendingIntents(ref.Recent, intents)) > 0 {
			return w.combine(ctx)
		}
		next.Commit, next.Root, next.Generation = c.id, &c.root, &c.generation
		swapped, err := r.swapRef(ctx, w.lease, w.branch, &next, expectedVersion)
		switch {
		case swapped:
			return c.id, nil
		case err != nil:
			// The outcome is unknown, unless the swap was never sent: the branch says whether
			// the commit landed. Retrying one that did would find its own change in the way.
			landed, rerr := r.landedSince(ctx, w.branch, c.id, next.Lineage)
			if rerr != nil {
				return Hash{}, errors.Join(err, rerr)
			}
			if landed {
				return c.id, nil
			}
			w.unanswered = append(w.unanswered, next)
			if attempt >= directAttempts {
				return Hash{}, err
			}
			if err := r.pause(ctx, r.swapInterval()); err != nil {
				return Hash{}, err
			}
		case !ok:
			// Someone created the branch first (the next read says who), or created and
			// deleted it.
			if r.clock.Mono()-w.started >= r.commitDeadline {
				return Hash{}, fmt.Errorf("%s: %w", w.branch, errContended)
			}
			if err := r.pause(ctx, jitter(15*time.Millisecond)); err != nil {
				return Hash{}, err
			}
		case attempt >= directAttempts || r.swapInterval() > 0:
			// Where writes to one object are rate-limited, racing again only adds to the load.
			return w.combine(ctx)
		}
	}
}

// swapRef swaps branch's ref from expected (nil: create it) to next, if the lease is still
// certainly held. After an error the swap may have landed.
func (r *Repo) swapRef(ctx context.Context, l *lease, branch string, next *RefValue, expected *store.Version) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := l.check(); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, swapTimeout)
	defer cancel()
	_, swapped, err := r.Store.Cas(ctx, RefKey(branch), next.Encode(), expected)
	return swapped, err
}

// swapInterval is the shortest sustainable interval between writes to one object: GCS takes
// about one a second, S3 and local stores have no limit (src/store.rs swap_interval).
func (r *Repo) swapInterval() time.Duration {
	if ms, err := strconv.ParseUint(os.Getenv("PAIL_SWAP_INTERVAL_MS"), 10, 32); err == nil {
		return time.Duration(ms) * time.Millisecond
	}
	if strings.HasPrefix(r.Store.URL, "gs://") {
		return time.Second
	}
	return 0
}

func (r *Repo) pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	return r.clock.Sleep(ctx, d)
}

// headOf is the commit a ref names (zero for no ref), its root and its generation.
func (r *Repo) headOf(ctx context.Context, ref *RefValue) (Hash, Hash, uint64, error) {
	switch {
	case ref == nil:
		return Hash{}, EmptyRoot, 0, nil
	case ref.Root != nil && ref.Generation != nil:
		return ref.Commit, *ref.Root, *ref.Generation, nil
	}
	c, err := r.Commit(ctx, ref.Commit)
	if err != nil {
		return Hash{}, Hash{}, 0, err
	}
	return ref.Commit, c.Root, c.Generation, nil
}

// checkDisjoint fails with a *ConflictError if delta touches a path that changed between
// the trees baseRoot and headRoot, or one of them has a file where the other has a directory.
func (r *Repo) checkDisjoint(ctx context.Context, branch string, head, baseRoot, headRoot Hash, delta map[string]*Entry) error {
	theirs, err := r.Diff(ctx, baseRoot, headRoot)
	if err != nil {
		return err
	}
	dirs := map[string]bool{}
	for path, e := range delta {
		if e != nil {
			for dir := range parents(path) {
				dirs[dir] = true
			}
		}
	}
	var overlap []string
	for _, c := range theirs {
		_, hit := delta[c.Path]
		if c.New != nil {
			hit = hit || dirs[c.Path]
			for dir := range parents(c.Path) {
				hit = hit || delta[dir] != nil
			}
		}
		if hit {
			overlap = append(overlap, c.Path)
		}
	}
	if len(overlap) > 0 {
		return &ConflictError{Branch: branch, Head: head, Paths: overlap}
	}
	return nil
}

// parents is every directory above path.
func parents(path string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for i := range len(path) {
			if path[i] == '/' && !yield(path[:i]) {
				return
			}
		}
	}
}

// clash is a file that delta, applied to entries, puts beside a file of the name of one of
// its directories, and that directory. No working copy can have both. Both are "" if delta
// makes no such file.
func clash(delta map[string]*Entry, entries []Entry) (path, dir string) {
	for path, e := range delta {
		if e == nil {
			continue
		}
		for dir := range parents(path) {
			e, edited := delta[dir]
			if e != nil || !edited && find(entries, dir) != nil {
				return path, dir
			}
		}
		i, _ := search(entries, path+"/")
		for ; i < len(entries) && strings.HasPrefix(entries[i].Path, path+"/"); i++ {
			if _, edited := delta[entries[i].Path]; !edited {
				return entries[i].Path, path
			}
		}
	}
	return "", ""
}

// tree is a head that commits are built on, in memory: a combining round builds several on
// each other before it stores any.
type tree struct {
	// head is the commit the tree is of; zero for none.
	head       Hash
	generation uint64
	entries    []Entry
	// known are the pages already stored, or built for an earlier commit on this tree.
	known map[Hash]struct{}
}

// treeAt loads the tree of the commit ref names; nil is the empty tree.
func (r *Repo) treeAt(ctx context.Context, ref *RefValue) (*tree, error) {
	head, root, generation, err := r.headOf(ctx, ref)
	if err != nil {
		return nil, err
	}
	leaves, err := r.LeafRefs(ctx, root)
	if err != nil {
		return nil, err
	}
	t := &tree{head: head, generation: generation, known: make(map[Hash]struct{}, len(leaves))}
	for _, l := range leaves {
		t.known[l.Hash] = struct{}{}
		p, err := r.leaf(ctx, l.Hash)
		if err != nil {
			return nil, err
		}
		t.entries = append(t.entries, p.Entries...)
	}
	return t, nil
}

// newCommit is a commit and its new pages, not yet stored.
type newCommit struct {
	id         Hash
	data       []byte
	root       Hash
	generation uint64
	pages      []BuiltPage
}

// commit makes the commit of delta (nil entry: delete) on t, with the descriptive fields
// given, and moves t to it. Nothing is stored.
func (t *tree) commit(fields Commit, delta map[string]*Entry) (*newCommit, error) {
	c := fields
	if t.head != (Hash{}) {
		parent := t.head
		c.Parent, c.Generation = &parent, t.generation+1
	}
	changes := map[string]FileChange{}
	for path, nw := range delta {
		old := find(t.entries, path)
		switch {
		case old == nil && nw == nil, old != nil && nw != nil && old.SameContent(*nw):
			continue
		}
		var ch FileChange
		if old != nil {
			s := StateOf(*old, false)
			ch.Old = &s
		}
		if nw != nil {
			s := StateOf(*nw, true)
			ch.New = &s
		}
		changes[path] = ch
	}
	var err error
	if c.Changes, err = EncodeChanges(changes); err != nil {
		return nil, err
	}
	// Every entry of delta is written, one with the same content too: it may be elsewhere.
	entries := withDelta(t.entries, delta)
	c.Files, c.Bytes = uint64(len(entries)), 0
	for _, e := range entries {
		c.Bytes += e.Size
	}
	root, pages, err := BuildTree(entries)
	if err != nil {
		return nil, err
	}
	c.Root = root
	out := &newCommit{root: root, generation: c.Generation}
	if out.id, out.data, err = c.Encode(); err != nil {
		return nil, err
	}
	for _, p := range pages {
		if _, ok := t.known[p.Hash]; !ok {
			t.known[p.Hash] = struct{}{}
			out.pages = append(out.pages, p)
		}
	}
	t.head, t.generation, t.entries = out.id, c.Generation, entries
	return out, nil
}

// find is the entry at path in entries, sorted by path, or nil.
func find(entries []Entry, path string) *Entry {
	i, ok := search(entries, path)
	if !ok {
		return nil
	}
	return &entries[i]
}

// search is where path is in entries, sorted by path, or would be.
func search(entries []Entry, path string) (int, bool) {
	return slices.BinarySearchFunc(entries, path, func(e Entry, p string) int { return strings.Compare(e.Path, p) })
}

// withDelta is entries, sorted by path, with delta applied (nil entry: delete).
func withDelta(entries []Entry, delta map[string]*Entry) []Entry {
	out := make([]Entry, 0, len(entries)+len(delta))
	i := 0
	for _, path := range sortedKeys(delta) {
		for i < len(entries) && entries[i].Path < path {
			out = append(out, entries[i])
			i++
		}
		if i < len(entries) && entries[i].Path == path {
			i++
		}
		if e := delta[path]; e != nil {
			out = append(out, *e)
		}
	}
	return append(out, entries[i:]...)
}

// upload is an immutable object to store.
type upload struct {
	key  string
	data []byte
	// chunk: data is a chunk's raw bytes. Chunks of an edited file mostly exist already, so
	// ask before encoding and sending them.
	chunk bool
}

// storing is the requests that store commits, their pages and uploads. Every name is known,
// so no object waits for another; only the ref swap must come after all of them.
func (r *Repo) storing(commits []*newCommit, uploads []upload) []func(context.Context) error {
	var steps []func(context.Context) error
	put := func(key string, data []byte) {
		steps = append(steps, func(ctx context.Context) error {
			_, err := r.Store.PutNew(ctx, key, data)
			return err
		})
	}
	for _, c := range commits {
		put(CommitKey(c.id), c.data)
	}
	for _, c := range commits {
		for _, p := range c.pages {
			put(PageKey(p.Hash), p.Data)
		}
	}
	for _, u := range uploads {
		if !u.chunk {
			put(u.key, u.data)
			continue
		}
		steps = append(steps, func(ctx context.Context) error {
			if _, ok, err := r.Store.Stat(ctx, u.key); err != nil || ok {
				return err
			}
			_, err := r.Store.PutNew(ctx, u.key, EncodeBlob(u.data))
			return err
		})
	}
	return steps
}

// together runs steps at once, parallelism at a time, and waits for them all. The first
// error cancels the others and is returned.
func together(ctx context.Context, steps ...func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	slots := make(chan struct{}, parallelism)
	for _, step := range steps {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			err := ctx.Err()
			if err == nil {
				err = step(ctx)
			}
			if err != nil {
				once.Do(func() { first = err; cancel() })
			}
		})
	}
	wg.Wait()
	return first
}

// areStored reports whether every pack and chunk that entries name is stored. What is found
// is added to seen, if not nil: under one lease it stays stored.
func (r *Repo) areStored(ctx context.Context, entries []Entry, seen map[string]bool) (bool, error) {
	if seen == nil {
		seen = map[string]bool{}
	}
	missing := map[string]bool{}
	for _, e := range entries {
		switch e.Loc.Kind {
		case Packed:
			missing[PackKey(e.Loc.Pack)] = true
		case Chunked:
			for _, c := range e.Loc.Chunks {
				missing[ChunkKey(c.Hash)] = true
			}
		}
	}
	var mu sync.Mutex
	var steps []func(context.Context) error
	for key := range missing {
		if seen[key] {
			delete(missing, key)
			continue
		}
		steps = append(steps, func(ctx context.Context) error {
			_, ok, err := r.Store.Stat(ctx, key)
			if ok {
				mu.Lock()
				seen[key] = true
				delete(missing, key)
				mu.Unlock()
			}
			return err
		})
	}
	err := together(ctx, steps...)
	return err == nil && len(missing) == 0, err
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

// prepareFiles places the edited files' bytes as the Rust pail does (prepare_files): symlinks
// and small files inline, content already stored reused, large files in chunks, the rest in
// packs in path order. It returns each path's new entry, nil for a delete; the objects to
// store before a ref names them; and the entries whose bytes are where reuse has them.
func prepareFiles(edits map[string]FileEdit, reuse map[Hash]Loc) (out map[string]*Entry, uploads []upload, reused []Entry) {
	type inPack struct {
		pack     int
		off, len uint64
	}
	packs := []*PackBuilder{{}}
	pushed := map[Hash]inPack{}
	pending := map[string]inPack{}
	chunkSeen := map[Hash]struct{}{}
	var chunks []upload
	out = make(map[string]*Entry, len(edits))
	for _, path := range sortedKeys(edits) {
		f := edits[path]
		if f.Delete {
			out[path] = nil
			continue
		}
		h := HashOf(f.Data)
		e := &Entry{Path: path, Kind: f.Kind, Size: uint64(len(f.Data)), Hash: h}
		out[path] = e
		loc, stored := reuse[h]
		switch {
		case f.Kind == Symlink || len(f.Data) <= InlineMax:
			e.Loc = Loc{Kind: Inline, Data: slices.Clone(f.Data)}
		case stored:
			e.Loc = loc
			reused = append(reused, *e)
		case len(f.Data) >= ChunkThreshold:
			e.Loc = Loc{Kind: Chunked}
			for _, s := range ChunkSpans(f.Data) {
				piece := f.Data[s[0] : s[0]+s[1]]
				ch := HashOf(piece)
				if _, ok := chunkSeen[ch]; !ok {
					chunkSeen[ch] = struct{}{}
					chunks = append(chunks, upload{key: ChunkKey(ch), data: piece, chunk: true})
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
		uploads = append(uploads, upload{key: PackKey(id), data: data})
	}
	for path, p := range pending {
		out[path].Loc = Loc{Kind: Packed, Pack: ids[p.pack], Off: p.off, Len: p.len}
	}
	return out, append(uploads, chunks...), reused
}

// badPath reports whether no checkout writes path (src/repo.rs bad_path): it is not a plain
// relative one, or is under a .pail or a .git, whose config and hooks name programs to run.
// Case is ignored, as some file systems do.
func badPath(path string) bool {
	for seg := range strings.SplitSeq(path, "/") {
		switch asciiLower(seg) {
		case "", ".", "..", ".pail", ".git":
			return true
		}
	}
	return strings.Contains(path, "\x00")
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r
	}, s)
}

// badPut is a path that delta adds to entries and may not, if there is one. One that is there already, from
// before paths were checked, can be changed and deleted.
func badPut(delta map[string]*Entry, entries []Entry) (path string, bad bool) {
	for path, e := range delta {
		if e != nil && badPath(path) && find(entries, path) == nil {
			return path, true
		}
	}
	return "", false
}

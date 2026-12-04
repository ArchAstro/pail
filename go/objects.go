package pail

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ArchAstro/pail/go/internal/serde"
)

// Commits and refs (src/objects.rs). A commit is an immutable JSON object named by its
// BLAKE3 hash; a ref is a small mutable JSON object naming one commit.

// Commit is one commit. Linear history: at most one parent.
type Commit struct {
	Parent *Hash `json:"parent"`
	// Root is the manifest's root page.
	Root Hash `json:"root"`
	// Generation is the depth in history; a root commit is 0.
	Generation uint64 `json:"generation"`
	Files      uint64 `json:"files"`
	Bytes      uint64 `json:"bytes"`
	// Author and Committer are "Name <email>"; dates are "<unix seconds> <+hhmm>".
	Author        string            `json:"author"`
	AuthorDate    string            `json:"author_date"`
	Committer     string            `json:"committer"`
	CommitterDate string            `json:"committer_date"`
	Message       string            `json:"message"`
	Meta          map[string]string `json:"meta,omitempty"`
	// Changes lists every path the commit changed against its parent, kept as the JSON it
	// was stored as; nil in commits written before change lists.
	Changes json.RawMessage `json:"changes,omitempty"`
}

// MaintenanceMeta marks a commit that changes how files are stored, not what they are.
const MaintenanceMeta = "pail.maintenance"

// IsMaintenance reports whether the commit is maintenance (a repack), not work.
func (c *Commit) IsMaintenance() bool {
	_, ok := c.Meta[MaintenanceMeta]
	return ok
}

// Subject is the message's first line.
func (c *Commit) Subject() string {
	s, _, _ := strings.Cut(c.Message, "\n")
	return strings.TrimSuffix(s, "\r")
}

// Encode is the commit's stored bytes and id, the bytes serde_json writes for it.
func (c *Commit) Encode() (Hash, []byte, error) {
	var j jsonw
	j.open('{')
	j.key("parent")
	if c.Parent != nil {
		j.hash(*c.Parent)
	} else {
		j.null()
	}
	j.key("root")
	j.hash(c.Root)
	j.key("generation")
	j.u64(c.Generation)
	j.key("files")
	j.u64(c.Files)
	j.key("bytes")
	j.u64(c.Bytes)
	for _, f := range [][2]string{
		{"author", c.Author}, {"author_date", c.AuthorDate},
		{"committer", c.Committer}, {"committer_date", c.CommitterDate},
		{"message", c.Message},
	} {
		j.key(f[0])
		j.str(f[1])
	}
	if len(c.Meta) > 0 {
		j.key("meta")
		j.open('{')
		for _, k := range sortedKeys(c.Meta) {
			j.key(k)
			j.str(c.Meta[k])
		}
		j.close('}')
	}
	if c.Changes != nil {
		j.key("changes")
		j.buf = append(j.buf, c.Changes...)
	}
	j.close('}')
	if j.err != nil {
		return Hash{}, nil, j.err
	}
	return HashOf(j.buf), j.buf, nil
}

// DecodeCommit checks data against the commit's id and decodes it.
func DecodeCommit(id Hash, data []byte) (*Commit, error) {
	if got := HashOf(data); got != id {
		return nil, fmt.Errorf("%w: commit hash mismatch: expected %s, got %s", ErrCorrupt, id, got)
	}
	if err := checkFormat("commit "+id.Short(), data); err != nil {
		return nil, err
	}
	var c Commit
	if err := serde.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%w: commit %s: %w", ErrCorrupt, id.Short(), err)
	}
	if string(c.Changes) == "null" {
		c.Changes = nil // serde reads a null Option as absent
	}
	return &c, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// FileState is one version of a file in a change list.
type FileState struct {
	Kind Kind
	Size uint64
	Hash Hash
	// Loc is where its bytes live; Unresolved for an old side, which carries none.
	Loc Loc
}

// FileChange is one path's change: nil Old is an add, nil New a delete.
type FileChange struct {
	Old, New *FileState
}

// StateOf is an entry as a change list records it; withLoc keeps where its bytes live.
func StateOf(e Entry, withLoc bool) FileState {
	s := FileState{Kind: e.Kind, Size: e.Size, Hash: e.Hash, Loc: Loc{Kind: Unresolved}}
	if withLoc {
		s.Loc = e.Loc
	}
	return s
}

// Entry is the file at path in this state.
func (s FileState) Entry(path string) Entry {
	return Entry{Path: path, Kind: s.Kind, Size: s.Size, Hash: s.Hash, Loc: s.Loc}
}

var kindTags = [...]string{File: "f", Exec: "x", Symlink: "l"}

// EncodeChanges is a change list as a commit stores it (objects.rs Changes::new).
func EncodeChanges(changes map[string]FileChange) (json.RawMessage, error) {
	var j jsonw
	state := func(s *FileState) {
		j.open('{')
		j.key("k")
		j.str(kindTags[s.Kind])
		j.key("s")
		j.u64(s.Size)
		j.key("h")
		j.hash(s.Hash)
		switch s.Loc.Kind {
		case Inline:
			j.key("l")
			j.open('{')
			j.key("i")
			j.str(hex.EncodeToString(s.Loc.Data))
			j.close('}')
		case Packed:
			j.key("l")
			j.open('{')
			j.key("p")
			j.open('[')
			j.elem()
			j.hash(s.Loc.Pack)
			j.elem()
			j.u64(s.Loc.Off)
			j.elem()
			j.u64(s.Loc.Len)
			j.close(']')
			j.close('}')
		case Chunked:
			j.key("l")
			j.open('{')
			j.key("c")
			j.open('[')
			for _, c := range s.Loc.Chunks {
				j.elem()
				j.open('[')
				j.elem()
				j.hash(c.Hash)
				j.elem()
				j.u64(c.Len)
				j.close(']')
			}
			j.close(']')
			j.close('}')
		}
		j.close('}')
	}
	j.open('{')
	for _, path := range sortedKeys(changes) {
		c := changes[path]
		j.key(path)
		j.open('{')
		if c.Old != nil {
			j.key("old")
			state(c.Old)
		}
		if c.New != nil {
			j.key("new")
			state(c.New)
		}
		j.close('}')
	}
	j.close('}')
	return j.buf, j.err
}

// ParseChanges reads a commit's change list.
func ParseChanges(raw json.RawMessage) (map[string]FileChange, error) {
	type wireState struct {
		K string `json:"k"`
		S uint64 `json:"s"`
		H Hash   `json:"h"`
		// One of i (inline bytes, hex), p (pack, offset, length) and c (chunks).
		L *json.RawMessage `json:"l"`
	}
	var wire map[string]struct {
		Old *wireState `json:"old"`
		New *wireState `json:"new"`
	}
	if err := serde.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("%w: change list: %w", ErrCorrupt, err)
	}
	conv := func(w *wireState) (*FileState, error) {
		if w == nil {
			return nil, nil
		}
		s := &FileState{Size: w.S, Hash: w.H, Loc: Loc{Kind: Unresolved}}
		switch w.K {
		case "f":
			s.Kind = File
		case "x":
			s.Kind = Exec
		case "l":
			s.Kind = Symlink
		default:
			return nil, fmt.Errorf("%w: file kind %q", ErrCorrupt, w.K)
		}
		if w.L == nil {
			return s, nil
		}
		var loc map[string]json.RawMessage
		var once struct { // refuses a kind given twice, of which the map keeps the last
			I *json.RawMessage `json:"i"`
			P *json.RawMessage `json:"p"`
			C *json.RawMessage `json:"c"`
		}
		if err := errors.Join(serde.Unmarshal(*w.L, &loc), serde.Unmarshal(*w.L, &once)); err != nil {
			return nil, fmt.Errorf("%w: file location: %w", ErrCorrupt, err)
		}
		if len(loc) != 1 {
			return nil, fmt.Errorf("%w: a file location of %d kinds", ErrCorrupt, len(loc))
		}
		for kind, raw := range loc {
			var err error
			switch kind {
			case "i":
				var h string
				s.Loc.Kind = Inline
				if err = serde.Unmarshal(raw, &h); err == nil {
					s.Loc.Data, err = hex.DecodeString(h)
				}
			case "p":
				var p [3]json.RawMessage
				s.Loc.Kind = Packed
				if err = serde.Unmarshal(raw, &p); err == nil {
					err = unmarshalAll(p[:], &s.Loc.Pack, &s.Loc.Off, &s.Loc.Len)
				}
			case "c":
				var cs [][2]json.RawMessage
				s.Loc.Kind = Chunked
				err = serde.Unmarshal(raw, &cs)
				s.Loc.Chunks = make([]ChunkRef, len(cs))
				for i, c := range cs {
					if err == nil {
						err = unmarshalAll(c[:], &s.Loc.Chunks[i].Hash, &s.Loc.Chunks[i].Len)
					}
				}
			default:
				err = fmt.Errorf("unknown kind %q", kind)
			}
			if err != nil {
				return nil, fmt.Errorf("%w: file location: %w", ErrCorrupt, err)
			}
		}
		return s, nil
	}
	out := make(map[string]FileChange, len(wire))
	for path, w := range wire {
		old, err := conv(w.Old)
		if err != nil {
			return nil, err
		}
		nw, err := conv(w.New)
		if err != nil {
			return nil, err
		}
		out[path] = FileChange{Old: old, New: nw}
	}
	return out, nil
}

func unmarshalAll(raw []json.RawMessage, into ...any) error {
	for i, v := range into {
		if err := serde.Unmarshal(raw[i], v); err != nil {
			return err
		}
	}
	return nil
}

// ChangeList is the commit's changes in path order, or nil if it records none.
func (c *Commit) ChangeList() ([]Change, error) {
	if c.Changes == nil {
		return nil, nil
	}
	m, err := ParseChanges(c.Changes)
	if err != nil {
		return nil, err
	}
	out := make([]Change, 0, len(m))
	for _, p := range sortedKeys(m) {
		ch := Change{Path: p}
		if s := m[p].Old; s != nil {
			e := s.Entry(p)
			ch.Old = &e
		}
		if s := m[p].New; s != nil {
			e := s.Entry(p)
			ch.New = &e
		}
		out = append(out, ch)
	}
	return out, nil
}

// Landed is an intent and the commit it landed as.
type Landed struct {
	Intent string `json:"intent"`
	Commit Hash   `json:"commit"`
}

// Lineage says which version of a branch's history a ref holds: a rewrite bumps Epoch and
// names its reflog record.
type Lineage struct {
	Epoch   uint64  `json:"epoch,omitempty"`
	Rewrite *string `json:"rewrite,omitempty"`
}

// RefValue is a ref's body.
type RefValue struct {
	Commit Hash `json:"commit"`
	// Root and Generation are the commit's, so a writer can build on the head without
	// fetching it.
	Root       *Hash   `json:"root,omitempty"`
	Generation *uint64 `json:"generation,omitempty"`
	// Recent lists the intents landed most recently, newest last.
	Recent []Landed `json:"recent,omitempty"`
	Lineage
}

// Encode is the ref's body as serde_json writes it.
func (r *RefValue) Encode() []byte {
	var j jsonw
	j.open('{')
	j.key("commit")
	j.hash(r.Commit)
	if r.Root != nil {
		j.key("root")
		j.hash(*r.Root)
	}
	if r.Generation != nil {
		j.key("generation")
		j.u64(*r.Generation)
	}
	if len(r.Recent) > 0 {
		j.key("recent")
		j.open('[')
		for _, l := range r.Recent {
			j.elem()
			j.open('{')
			j.key("intent")
			j.str(l.Intent)
			j.key("commit")
			j.hash(l.Commit)
			j.close('}')
		}
		j.close(']')
	}
	if r.Epoch != 0 {
		j.key("epoch")
		j.u64(r.Epoch)
	}
	if r.Rewrite != nil {
		j.key("rewrite")
		j.str(*r.Rewrite)
	}
	j.close('}')
	return j.buf
}

// DecodeRef reads a ref's body.
func DecodeRef(data []byte) (*RefValue, error) {
	if err := checkFormat("the branch", data); err != nil {
		return nil, err
	}
	var r RefValue
	if err := serde.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("%w: ref: %w", ErrCorrupt, err)
	}
	return &r, nil
}

// Rewrite is a rewrite of a branch, kept at reflog/<branch>/<id>.
type Rewrite struct {
	Old   Hash    `json:"old"`
	New   Hash    `json:"new"`
	Epoch uint64  `json:"epoch,omitempty"` // missing in records older than epochs
	Prev  *string `json:"prev,omitempty"`
	// Op is what rewrote it: rebase, undo or reset.
	Op   string `json:"op,omitempty"`
	By   string `json:"by,omitempty"`
	Date string `json:"date,omitempty"`
	// Map takes each rewritten commit of the old history to its successor (nil: dropped).
	Map map[Hash]*Hash `json:"map,omitempty"`
}

// Object names.
func CommitKey(h Hash) string            { return "commits/" + h.Hex() }
func PageKey(h Hash) string              { return "pages/" + h.Hex() }
func RefKey(branch string) string        { return "refs/" + branch }
func ReflogKey(branch, id string) string { return "reflog/" + branch + "/" + id }

// ValidateBranch checks a branch name as pail does: ASCII letters, digits and -_./, no
// empty, . or .. segment.
func ValidateBranch(name string) error {
	ok := name != "" && !strings.HasPrefix(name, "/") && !strings.HasSuffix(name, "/") &&
		!strings.Contains(name, "//")
	for _, seg := range strings.Split(name, "/") {
		if seg == "." || seg == ".." {
			ok = false
		}
	}
	for _, c := range name {
		if !(c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune("-_./", c))) {
			ok = false
		}
	}
	if !ok {
		return fmt.Errorf("invalid branch name %q", name)
	}
	return nil
}

// validateNewBranch checks the name of a branch about to be created. Listings of a pail
// released before this check take every key with ".tmp" in it for a temporary file
// (src/store.rs list_meta), so its gc does not see such a branch and deletes the commits that
// only it reaches.
func validateNewBranch(name string) error {
	if err := ValidateBranch(name); err != nil {
		return err
	}
	if strings.Contains(name, ".tmp") {
		return fmt.Errorf("invalid name %q for a new branch: pail gc may not see a branch with .tmp in its name, and delete its commits", name)
	}
	return nil
}

// NowDate is the current time as a Git-style date, "<unix seconds> +0000". PAIL_DATE
// ("<unix seconds> [<+zone>]") stands in for it, as in the Rust pail.
func NowDate() string {
	if d := strings.Fields(os.Getenv("PAIL_DATE")); len(d) > 0 {
		if _, err := strconv.ParseUint(d[0], 10, 64); err == nil {
			zone := "+0000"
			if len(d) > 1 {
				zone = d[1]
			}
			return d[0] + " " + zone
		}
	}
	return strconv.FormatInt(time.Now().Unix(), 10) + " +0000"
}

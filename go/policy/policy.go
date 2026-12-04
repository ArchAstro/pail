// Package policy is pail's branch policy (src/policy.rs): who may read a repository, write
// each branch, set its default branch and collect its garbage. A repository's policy is
// policy.json on its _policy branch. Parse, Decide and RequestOp are checked against the
// Quint model verify/policy.qnt (policy_refinement_test.go), as the Rust ones are.
//
// Identity is a principal and groups, matched exactly (a host naming users by email should
// lowercase them); "*" in a list matches everyone.
package policy

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ArchAstro/pail/go/internal/serde"
)

type Op int

const (
	Read Op = iota
	// Write creates a new object, or overwrites/compare-and-swaps a ref.
	Write
	// Delete deletes, or overwrites an immutable object.
	Delete
)

type Rule struct {
	Writers        []string `json:"writers"`
	Approvals      *uint32  `json:"approvals,omitempty"`
	RequiredChecks []string `json:"required_checks,omitempty"`
}

type Policy struct {
	Version  uint32          `json:"version"`
	Readers  *[]string       `json:"readers,omitempty"` // absent: everyone
	Admins   []string        `json:"admins"`
	GC       []string        `json:"gc"`
	Branches map[string]Rule `json:"branches"`
}

// Caller is who is asking, as the policy sees them.
type Caller struct {
	Principal string
	Groups    []string
}

type Decision struct {
	Allow  bool
	Reason string
}

var contentPrefixes = []string{"commits/", "pages/", "packs/", "chunks/"}

func IsContentKey(key string) bool {
	for _, prefix := range contentPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// Parse mirrors Policy::parse, with serde's strictness (internal/serde).
func Parse(data []byte) (*Policy, error) {
	var doc struct {
		Version  uint32   `json:"version"`
		Readers  []string `json:"readers,omitempty"`
		Admins   []string `json:"admins,omitempty"`
		GC       []string `json:"gc,omitempty"`
		Branches map[string]struct {
			Writers        []string `json:"writers,omitempty"`
			Approvals      *uint32  `json:"approvals,omitempty"`
			RequiredChecks []string `json:"required_checks,omitempty"`
		} `json:"branches,omitempty"`
	}
	if err := serde.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("invalid policy.json: %w", err)
	}
	if doc.Version != 1 {
		return nil, fmt.Errorf("unsupported policy version %d (this library reads version 1)", doc.Version)
	}
	p := &Policy{Version: doc.Version, Admins: doc.Admins, GC: doc.GC, Branches: map[string]Rule{}}
	if doc.Readers != nil {
		p.Readers = &doc.Readers
	}
	for glob, rule := range doc.Branches {
		if glob == "" || strings.Contains(glob[:len(glob)-1], "*") {
			return nil, fmt.Errorf("branch pattern %q: use an exact name or a single trailing *", glob)
		}
		p.Branches[glob] = Rule(rule)
	}
	return p, nil
}

func (c Caller) isAny(who []string) bool {
	for _, w := range who {
		if w == "*" || w == c.Principal {
			return true
		}
		for _, g := range c.Groups {
			if g == w {
				return true
			}
		}
	}
	return false
}

func (p *Policy) readers() []string {
	if p.Readers == nil {
		return []string{"*"}
	}
	return *p.Readers
}

// RuleFor is the rule for branch and the pattern that matched: exact first,
// then the longest trailing-* prefix.
func (p *Policy) RuleFor(branch string) (string, Rule, bool) {
	if rule, ok := p.Branches[branch]; ok {
		return branch, rule, true
	}
	best, found := "", false
	for glob := range p.Branches {
		prefix, ok := strings.CutSuffix(glob, "*")
		if !ok || !strings.HasPrefix(branch, prefix) {
			continue
		}
		if !found || len(glob) > len(best) {
			best, found = glob, true
		}
	}
	if !found {
		return "", Rule{}, false
	}
	return best, p.Branches[best], true
}

// WritesAnything reports whether the caller may write at least one branch (and so create content).
func (p *Policy) WritesAnything(c Caller) bool {
	for _, rule := range p.Branches {
		if c.isAny(rule.Writers) {
			return true
		}
	}
	return false
}

// Decide mirrors Policy::decide: may c do op to the object key (relative to the repository)?
func (p *Policy) Decide(c Caller, op Op, key string) Decision {
	allow := func(reason string) Decision { return Decision{Allow: true, Reason: reason} }
	deny := func(reason string) Decision { return Decision{Reason: reason} }
	if op == Read {
		if c.isAny(p.readers()) {
			return allow("reader")
		}
		return deny("not a reader of this repository")
	}
	for _, kind := range []string{"refs/", "intents/", "reflog/", "drafts/"} {
		rest, ok := strings.CutPrefix(key, kind)
		if !ok {
			continue
		}
		branch := rest
		if kind != "refs/" {
			// intents/<branch>/<id>.json, reflog/<branch>/<ts> and drafts/<branch>/<id>:
			// the branch is all but the last segment. A draft is its branch's writers', who
			// could publish it.
			branch = ""
			if i := strings.LastIndex(rest, "/"); i >= 0 {
				branch = rest[:i]
			}
		}
		glob, rule, found := p.RuleFor(branch)
		switch {
		case found && c.isAny(rule.Writers):
			return allow(fmt.Sprintf("writer of %s (rule %q)", branch, glob))
		case found:
			return deny(fmt.Sprintf("%s is protected (rule %q): its writers do not include %s", branch, glob, c.Principal))
		default:
			return deny(fmt.Sprintf("no rule lets anyone write %s", branch))
		}
	}
	if name, ok := strings.CutPrefix(key, "locks/"); ok {
		// Leases: a writer holds a shared one while it writes; gc holds the
		// exclusive one while it deletes, so it never deletes what a commit in
		// flight reuses.
		switch {
		case strings.HasPrefix(name, "shared-") && p.WritesAnything(c):
			return allow("a writer's lease")
		case strings.HasPrefix(name, "shared-"):
			return deny("not a writer of any branch")
		case strings.HasPrefix(name, "exclusive-") && c.isAny(p.GC):
			return allow("gc's lease")
		default:
			return deny("only gc takes the exclusive lease")
		}
	}
	if IsContentKey(key) {
		switch {
		case op == Delete && c.isAny(p.GC):
			return allow("gc")
		case op == Delete:
			return deny("history is create-only: only gc may delete or overwrite it")
		case p.WritesAnything(c):
			return allow("create-only content")
		default:
			return deny("not a writer of any branch")
		}
	}
	if key == "HEAD" {
		if c.isAny(p.Admins) {
			return allow("admin")
		}
		return deny("only admins set the default branch")
	}
	return deny(fmt.Sprintf("%s is outside pail's layout", key))
}

var LayoutDirs = []string{"refs", "intents", "reflog", "drafts", "commits", "pages", "packs", "chunks", "locks"}

// IsLayoutKey reports whether key is inside pail's layout: HEAD or an
// object under one of its directories. Repositories may nest (acme/a and
// acme/a/b), so without this a key like "b/refs/main" in repository a would
// reach repository b's objects around b's policy.
func IsLayoutKey(key string) bool {
	if key == "HEAD" {
		return true
	}
	dir, _, found := strings.Cut(key, "/")
	return found && slices.Contains(LayoutDirs, dir)
}

// IsLayoutPrefix is the same for a listing prefix: empty (the whole repository,
// whose result is filtered), HEAD, a directory's bare name (pail lists "locks", as
// object_store paths carry no trailing slash; the result is filtered too), or a
// directory and below.
func IsLayoutPrefix(prefix string) bool {
	return prefix == "" || slices.Contains(LayoutDirs, prefix) || IsLayoutKey(prefix)
}

// RequestOp maps a request to a policy op exactly as serve.rs does: reads
// are GET/HEAD; immutable content may only be created (a PUT without
// If-None-Match: * or a DELETE counts as rewriting history); everything else
// writes.
func RequestOp(method, key, ifNoneMatch string) Op {
	content := IsContentKey(key)
	switch {
	case method == http.MethodGet || method == http.MethodHead:
		return Read
	case method == http.MethodPut && content && ifNoneMatch != "*":
		return Delete
	case method == http.MethodDelete && content:
		return Delete
	default:
		return Write
	}
}

// IsPolicyBranchKey reports whether key is an object of the _policy branch.
func IsPolicyBranchKey(key string) bool {
	return key == "refs/"+Branch || strings.HasPrefix(key, "intents/"+Branch+"/") || strings.HasPrefix(key, "reflog/"+Branch+"/") || strings.HasPrefix(key, "drafts/"+Branch+"/")
}

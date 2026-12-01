// Package policy is pail's branch policy (src/policy.rs): who may read a repository, write
// each branch, set its default branch and collect its garbage. A repository's policy is
// policy.json on its _policy branch. Parse, Decide and RequestOp are checked against the
// Quint model verify/policy.qnt (policy_refinement_test.go), as the Rust ones are.
//
// Identity is a principal and groups, matched exactly (a host naming users by email should
// lowercase them); "*" in a list matches everyone.
package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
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

// objectFields decodes a JSON object into its exact-case fields, as serde does for a struct:
// Go's encoding/json would also accept "Readers" for "readers", and would let the last of
// two "readers" win where serde refuses the document.
func objectFields(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, errors.New("not a JSON object")
		}
		name, _ := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, errors.New("not a JSON object")
		}
		if _, dup := fields[name]; dup {
			return nil, fmt.Errorf("duplicate field `%s`", name)
		}
		fields[name] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil, errors.New("not a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the JSON object")
	}
	return fields, nil
}

// stringList decodes a list of strings; like serde, null (or a null element) is an error.
func stringList(raw json.RawMessage) ([]string, error) {
	var items []*string
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, errors.New("want a list of strings")
	}
	out := make([]string, len(items))
	for i, item := range items {
		if item == nil {
			return nil, errors.New("want a list of strings")
		}
		out[i] = *item
	}
	return out, nil
}

// Parse mirrors Policy::parse (and serde's strictness: exact field
// names, no nulls, a required version).
func Parse(data []byte) (*Policy, error) {
	fail := func(err error) (*Policy, error) { return nil, fmt.Errorf("invalid policy.json: %w", err) }
	fields, err := objectFields(data)
	if err != nil {
		return fail(err)
	}
	p := &Policy{Branches: map[string]Rule{}}
	rawVersion, ok := fields["version"]
	if !ok || json.Unmarshal(rawVersion, &p.Version) != nil {
		return fail(errors.New("missing or invalid version"))
	}
	if p.Version != 1 {
		return nil, fmt.Errorf("unsupported policy version %d (this library reads version 1)", p.Version)
	}
	for name, dst := range map[string]*[]string{"admins": &p.Admins, "gc": &p.GC} {
		if raw, ok := fields[name]; ok {
			if *dst, err = stringList(raw); err != nil {
				return fail(fmt.Errorf("%s: %w", name, err))
			}
		}
	}
	if raw, ok := fields["readers"]; ok {
		readers, err := stringList(raw)
		if err != nil {
			return fail(fmt.Errorf("readers: %w", err))
		}
		p.Readers = &readers
	}
	if raw, ok := fields["branches"]; ok {
		var branches map[string]json.RawMessage
		if err := json.Unmarshal(raw, &branches); err != nil || branches == nil {
			return fail(errors.New("branches: want an object"))
		}
		for glob, rawRule := range branches {
			if glob == "" || strings.Contains(glob[:len(glob)-1], "*") {
				return nil, fmt.Errorf("branch pattern %q: use an exact name or a single trailing *", glob)
			}
			rule, err := parseRule(rawRule)
			if err != nil {
				return fail(fmt.Errorf("branch %q: %w", glob, err))
			}
			p.Branches[glob] = rule
		}
	}
	return p, nil
}

func parseRule(raw json.RawMessage) (Rule, error) {
	var rule Rule
	fields, err := objectFields(raw)
	if err != nil {
		return rule, err
	}
	if raw, ok := fields["writers"]; ok {
		if rule.Writers, err = stringList(raw); err != nil {
			return rule, fmt.Errorf("writers: %w", err)
		}
	}
	if raw, ok := fields["required_checks"]; ok {
		if rule.RequiredChecks, err = stringList(raw); err != nil {
			return rule, fmt.Errorf("required_checks: %w", err)
		}
	}
	// serde reads a null Option as absent.
	if raw, ok := fields["approvals"]; ok && string(bytes.TrimSpace(raw)) != "null" {
		var n uint32
		if json.Unmarshal(raw, &n) != nil {
			return rule, errors.New("approvals: want a non-negative integer")
		}
		rule.Approvals = &n
	}
	return rule, nil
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

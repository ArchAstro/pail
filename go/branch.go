package pail

import (
	"context"
	"errors"
	"fmt"

	"github.com/ArchAstro/pail/go/store"
)

// HeadKey is the object naming the store's default branch (src/rev.rs STORE_HEAD_KEY).
const HeadKey = "HEAD"

// ErrExists: a branch that CreateBranch would create already exists.
var ErrExists = errors.New("pail: branch exists")

// Init makes s a repository whose default branch is defaultBranch: it writes HEAD, as
// `pail init` does. The branch itself starts with its first commit.
func Init(ctx context.Context, s *store.Store, defaultBranch string) (*Repo, error) {
	if err := ValidateBranch(defaultBranch); err != nil {
		return nil, err
	}
	var j jsonw
	j.open('{')
	j.key("branch")
	j.str(defaultBranch)
	j.close('}')
	if j.err != nil {
		return nil, j.err
	}
	if err := s.Put(ctx, HeadKey, j.buf); err != nil {
		return nil, fmt.Errorf("init: %w", err)
	}
	return NewRepo(s), nil
}

// CreateBranch makes branch point at the commit at. It fails with ErrExists if the branch
// exists.
func (r *Repo) CreateBranch(ctx context.Context, branch string, at Hash) error {
	if err := ValidateBranch(branch); err != nil {
		return err
	}
	c, err := r.Commit(ctx, at)
	if err != nil {
		return err
	}
	ref := RefValue{Commit: at, Root: &c.Root, Generation: &c.Generation}
	_, ok, err := r.Store.Cas(ctx, RefKey(branch), ref.Encode(), nil)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrExists, branch)
	}
	return nil
}

// DeleteBranch removes branch if it points at expected; otherwise it returns a
// *ConflictError with the branch's head. The store has no conditional delete, so a commit
// that lands between the check and the delete is dropped with the branch, as in the Rust
// pail.
func (r *Repo) DeleteBranch(ctx context.Context, branch string, expected Hash) error {
	ref, _, ok, err := r.ReadRef(ctx, branch)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: branch %s", ErrNotFound, branch)
	}
	if ref.Commit != expected {
		return &ConflictError{Branch: branch, Head: ref.Commit}
	}
	return r.Store.Delete(ctx, RefKey(branch))
}

// IsAncestor reports whether commit a is b or in b's history (src/repo.rs is_ancestor).
func (r *Repo) IsAncestor(ctx context.Context, a, b Hash) (bool, error) {
	ca, err := r.Commit(ctx, a)
	if err != nil {
		return false, err
	}
	for cur := &b; cur != nil; {
		if *cur == a {
			return true, nil
		}
		c, err := r.Commit(ctx, *cur)
		if err != nil {
			return false, err
		}
		if c.Generation <= ca.Generation {
			return false, nil
		}
		cur = c.Parent
	}
	return false, nil
}

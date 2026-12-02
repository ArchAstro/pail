package pail

import (
	"context"
	"encoding/json"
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
// exists. Like CommitChanges it holds the write lease, so a concurrent gc does not delete a
// commit no other branch reaches between the check that it exists and the new ref.
func (r *Repo) CreateBranch(ctx context.Context, branch string, at Hash) error {
	if err := ValidateBranch(branch); err != nil {
		return err
	}
	return r.leased(ctx, func(l *lease) error {
		// Not from the cache, which may remember a commit that gc has deleted since.
		c, err := r.fetchCommit(ctx, at)
		if err != nil {
			return err
		}
		ref := RefValue{Commit: at, Root: &c.Root, Generation: &c.Generation}
		created, err := r.swapRef(ctx, l, branch, &ref, nil)
		if err != nil {
			return err
		}
		if !created {
			return fmt.Errorf("%w: %s", ErrExists, branch)
		}
		return nil
	})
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

// landedSince reports whether commit, swapped onto branch when its lineage was from, landed
// (src/repo.rs landed_since): the branch has it, or the first rewrite since replaced a tip
// that had it.
func (r *Repo) landedSince(ctx context.Context, branch string, commit Hash, from Lineage) (bool, error) {
	now, _, ok, err := r.ReadRef(ctx, branch)
	if err != nil || !ok {
		return false, err
	}
	if landed, err := r.IsAncestor(ctx, commit, now.Commit); err != nil || landed {
		return landed, err
	}
	// Walk the branch's rewrites back to the first one after from.
	at := now.Rewrite
	for n := 0; at != nil && n < rewriteChainMax; n++ {
		if from.Rewrite != nil && *at == *from.Rewrite {
			return false, nil
		}
		rw, err := r.readRewrite(ctx, branch, *at)
		if err != nil {
			return false, err
		}
		if rw.Epoch == from.Epoch+1 {
			return r.IsAncestor(ctx, commit, rw.Old)
		}
		if rw.Epoch <= from.Epoch {
			return false, nil
		}
		at = rw.Prev
	}
	return false, nil
}

// rewriteChainMax is how many rewrites back a branch's history is followed.
const rewriteChainMax = 256

// readRewrite reads a rewrite's record.
func (r *Repo) readRewrite(ctx context.Context, branch, id string) (*Rewrite, error) {
	data, err := r.read(ctx, ReflogKey(branch, id))
	if err != nil {
		return nil, err
	}
	var rw Rewrite
	if err := json.Unmarshal(data, &rw); err != nil {
		return nil, fmt.Errorf("%w: rewrite %s/%s: %w", ErrCorrupt, branch, id, err)
	}
	if err := requireFields(data, "old", "new"); err != nil {
		return nil, fmt.Errorf("%w: rewrite %s/%s: %w", ErrCorrupt, branch, id, err)
	}
	return &rw, nil
}

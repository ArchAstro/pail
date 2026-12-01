package policy

import (
	"context"

	pail "github.com/ArchAstro/pail/go"
)

const (
	// Branch holds the policy.
	Branch = "_policy"
	// File is the policy's path on Branch.
	File = "policy.json"
)

// Load reads a repository's policy (Policy::load): nil when it has none, an error when its
// policy.json is invalid. A host reading repositories it does not trust sets the
// repository's MaxObject first.
func Load(ctx context.Context, repo *pail.Repo) (*Policy, error) {
	ref, _, ok, err := repo.ReadRef(ctx, Branch)
	if err != nil || !ok {
		return nil, err
	}
	root := ref.Root
	if root == nil {
		c, err := repo.Commit(ctx, ref.Commit)
		if err != nil {
			return nil, err
		}
		root = &c.Root
	}
	e, ok, err := repo.Entry(ctx, *root, File)
	if err != nil || !ok {
		return nil, err
	}
	data, err := repo.ReadFile(ctx, e)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

package store

import (
	"context"
	"sync"

	"golang.org/x/oauth2"
)

// Static is a credential that never changes, such as a token the host was handed.
type Static Credential

func (s Static) Credential(context.Context) (Credential, error) { return Credential(s), nil }

// Invalidate reports false: asking again gives the same credential.
func (Static) Invalidate() bool { return false }

// tokenSource adapts an OAuth token source (application default credentials).
type tokenSource struct {
	mu sync.Mutex
	ts oauth2.TokenSource
}

func (t *tokenSource) Credential(context.Context) (Credential, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tok, err := t.ts.Token()
	if err != nil {
		return Credential{}, err
	}
	return Credential{Token: tok.AccessToken, ExpiresAt: tok.Expiry}, nil
}

// Invalidate reports false: the token source refreshes on its own schedule.
func (*tokenSource) Invalidate() bool { return false }

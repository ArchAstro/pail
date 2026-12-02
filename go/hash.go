// Package pail reads and writes pail repositories in an object store, in the formats the
// Rust pail writes (src/hash.rs, enc.rs, pack.rs, manifest.rs, objects.rs): a Go program
// and the pail CLI can read what the other wrote. Go writes take no write leases and publish
// no intents, so do not write from Go to a bucket that Rust also writes or runs gc on.
package pail

import (
	"encoding/hex"
	"fmt"

	"lukechampine.com/blake3"
)

// Hash is a BLAKE3 content hash: the identity of every immutable object and of file content.
type Hash [32]byte

// HashOf hashes data.
func HashOf(data []byte) Hash { return Hash(blake3.Sum256(data)) }

// Hex is the hash in lowercase hex, as object names and JSON carry it.
func (h Hash) Hex() string { return hex.EncodeToString(h[:]) }

func (h Hash) String() string { return h.Hex() }

// Short is the first six bytes in hex, as pail prints commit ids.
func (h Hash) Short() string { return hex.EncodeToString(h[:6]) }

// ParseHash reads a hash from 64 hex characters.
func ParseHash(s string) (Hash, error) {
	var h Hash
	if len(s) != 64 {
		return h, fmt.Errorf("hash must be 32 bytes: %q", s)
	}
	if _, err := hex.Decode(h[:], []byte(s)); err != nil {
		return h, fmt.Errorf("hash must be hex: %q", s)
	}
	return h, nil
}

// MarshalText writes the hash as hex, so JSON carries it as a string.
func (h Hash) MarshalText() ([]byte, error) { return []byte(h.Hex()), nil }

// UnmarshalText reads a hex hash.
func (h *Hash) UnmarshalText(b []byte) error {
	v, err := ParseHash(string(b))
	if err != nil {
		return err
	}
	*h = v
	return nil
}

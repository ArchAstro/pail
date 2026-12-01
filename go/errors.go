package pail

import "errors"

var (
	// ErrNotFound: an object, ref or path that does not exist.
	ErrNotFound = errors.New("pail: not found")
	// ErrCorrupt: an object that does not decode, or does not match its hash.
	ErrCorrupt = errors.New("pail: corrupt object")
	// ErrLimit: an object larger than the reader allows.
	ErrLimit = errors.New("pail: limit exceeded")
)

package pail

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The version of the stored format (docs/format.md, src/format.rs). Nothing in format 1 says
// one: a JSON object of a later format has a `format` field, a page a version byte and a blob
// a codec byte, so that a reader does not misread them; and locks/format-<n> marks the bucket,
// which every writer sees in the listing it makes when it takes its lease.

// Format is the newest stored format this library reads and the one it writes.
const Format = 1

const formatMarker = locksPrefix + "format-"

// ErrFormat: the bucket, or an object in it, was written by a newer pail. Upgrade the library
// to use the repository.
var ErrFormat = errors.New("pail: format not supported by this version")

func unsupported(what, found string) error {
	return fmt.Errorf("%w: %s is in format %s, and this pail knows up to %d", ErrFormat, what, found, Format)
}

// checkFormat fails if a stored JSON object says it is in a format this library does not
// know. It comes before decoding: a newer object need not have this format's fields.
func checkFormat(what string, data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrCorrupt, what, err)
	}
	v, ok := fields["format"]
	if !ok || string(v) == "null" {
		return nil
	}
	if n, err := strconv.ParseUint(string(v), 10, 64); err != nil || n < 1 || n > Format {
		return unsupported(what, string(v))
	}
	return nil
}

// checkMarker fails if key, from a listing of locks/, marks the bucket as a format this
// library does not know. A marker is not a lease: it never expires.
func checkMarker(key string) error {
	v, ok := strings.CutPrefix(key, formatMarker)
	if !ok {
		return nil
	}
	if n, err := strconv.ParseUint(v, 10, 64); err != nil || n > Format {
		return unsupported("the bucket", v)
	}
	return nil
}

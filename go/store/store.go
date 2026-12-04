// Package store is pail's bucket (src/store.rs): immutable content-addressed objects plus
// compare-and-swap on mutable ones, over GCS, S3, a local directory or memory. Each backend
// follows one contract, the Quint model verify/store_spec.qnt, which store_refinement_test.go
// checks it against.
package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	// ErrNotFound: the object does not exist.
	ErrNotFound = errors.New("store: object not found")
	// ErrPrecondition: a conditional write found the object in another state.
	ErrPrecondition = errors.New("store: precondition failed")
	// ErrUnauthenticated: the store refused the credential.
	ErrUnauthenticated = errors.New("store: unauthenticated")
	// ErrTooLarge: an object larger than the read allows.
	ErrTooLarge = errors.New("store: object too large")
	// ErrPermission: the credential may not do this.
	ErrPermission = errors.New("store: permission denied")

	// errBusy, with ErrPrecondition: S3 refused a conditional write because another request to
	// the key was under way. It says nothing about whether the object exists.
	errBusy = errors.New("store: a concurrent request to the object is under way")
)

// Version is a mutable object's version token: an S3 ETag, a GCS generation (with its ETag),
// or a local file's content digest.
type Version struct {
	ETag       string `json:"etag,omitempty"`
	Generation string `json:"version,omitempty"`
}

// ObjInfo is a listed object.
type ObjInfo struct {
	Key      string
	Size     int64
	Modified time.Time
	// Version changes whenever the object is written.
	Version string
}

// Cond is a write's precondition.
type Cond struct {
	// IfAbsent writes only if no object has the key.
	IfAbsent bool
	// IfMatch writes only if the object is at this version.
	IfMatch *Version
}

// Backend is one kind of object store. Keys are full object names (the store's prefix
// included). A conditional write that does not apply returns ErrPrecondition.
type Backend interface {
	// Get reads a whole object; with max >= 0, one larger than max bytes is ErrTooLarge.
	Get(ctx context.Context, key string, max int64) ([]byte, Version, error)
	// GetRange reads length bytes at off (length < 0: to the end) and the object's size.
	GetRange(ctx context.Context, key string, off, length int64) ([]byte, int64, error)
	Head(ctx context.Context, key string) (ObjInfo, error)
	Put(ctx context.Context, key string, data []byte, cond Cond) (Version, error)
	Delete(ctx context.Context, key string) error
	// List returns every object under prefix, recursively.
	List(ctx context.Context, prefix string) ([]ObjInfo, error)
}

// Credential is what a store request is signed with.
type Credential struct {
	// Token is a GCS OAuth access token or a pail proxy's bearer token.
	Token string
	// AWS keys sign S3 requests.
	AWS *AWSKeys
	// ExpiresAt is when to ask for a new one; zero never expires.
	ExpiresAt time.Time
}

// AWSKeys are S3 credentials.
type AWSKeys struct {
	AccessKeyID, SecretAccessKey, SessionToken string
}

// CredentialSource gives the store its credential, for a host that serves many people,
// each with a store handle of their own.
type CredentialSource interface {
	Credential(ctx context.Context) (Credential, error)
	// Invalidate drops a cached credential after the store refused it, and reports
	// whether asking again could give a different one.
	Invalidate() bool
}

// Options configures Open.
type Options struct {
	// Credentials to send. Nil uses the cloud SDK's ambient chain (application default
	// credentials for GCS, the AWS config chain for S3).
	Credentials CredentialSource
	// GCSBaseURL points gs:// at an emulator (PAIL_GCS_BASE_URL also does).
	GCSBaseURL string
}

// Store is a bucket and a prefix in it.
type Store struct {
	backend Backend
	prefix  string
	creds   CredentialSource
	// URL is the store's URL as opened.
	URL string
}

// fileDir is the directory a file URL names to the Rust pail (url::Url::path): the path as
// written, with a few characters escaped, so file:///a/my%20repo and file:///a/my repo are both
// the directory "my%20repo". A path that its parser would rewrite is refused.
func fileDir(u *url.URL) (string, error) {
	path := u.RawPath // as written, if not as u.EscapedPath() would write it
	if path == "" {
		path = u.EscapedPath()
	}
	if strings.Contains(path, "\\") || strings.Contains(strings.ToLower(path), "%2e") || strings.HasSuffix(u.Path, " ") {
		return "", fmt.Errorf("store path %q: no backslashes, %%2e or space at the end", path)
	}
	var b strings.Builder
	for _, c := range []byte(path) {
		if c <= ' ' || c >= 0x7f || strings.IndexByte("\"<>`{}", c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return filepath.Clean(b.String()), nil
}

// Open opens file:///abs/dir, s3://bucket/prefix, gs://bucket/prefix or memory://name.
func Open(ctx context.Context, rawURL string, opts Options) (*Store, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid store url %s: %w", rawURL, err)
	}
	prefix := strings.Trim(u.EscapedPath(), "/")
	var b Backend
	switch u.Scheme {
	case "file":
		var dir string
		if dir, err = fileDir(u); err == nil {
			b, err = NewFile(dir)
		}
		prefix = ""
	case "memory":
		b, prefix = NewMemory(), ""
	case "gs":
		base := opts.GCSBaseURL
		if base == "" {
			base = os.Getenv("PAIL_GCS_BASE_URL")
		}
		b, err = NewGCS(ctx, u.Host, base, opts.Credentials)
	case "s3":
		b, err = NewS3(ctx, u.Host, opts.Credentials)
	default:
		return nil, fmt.Errorf("unsupported store scheme %s:// (use file://, s3://, gs:// or memory://)", u.Scheme)
	}
	if err != nil {
		return nil, err
	}
	if u.Scheme == "gs" || u.Scheme == "s3" {
		if u.Host == "" {
			return nil, fmt.Errorf("missing bucket in %s", rawURL)
		}
		// object_store escapes some characters in object names that Go would send as they
		// are, and drops empty segments; the Rust pail's URL parser resolves dot segments. A
		// prefix of plain segments is named the same by both.
		for _, seg := range strings.Split(prefix, "/") {
			if prefix != "" && (seg == "" || seg == "." || seg == "..") {
				return nil, fmt.Errorf("store prefix %q: no empty, . or .. segments", prefix)
			}
		}
		for _, c := range prefix {
			if !(c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_./", c))) {
				return nil, fmt.Errorf("store prefix %q: use letters, digits and -_./", prefix)
			}
		}
	}
	return &Store{backend: b, prefix: prefix, creds: opts.Credentials, URL: rawURL}, nil
}

// New is a store over a backend, at a prefix in it.
func New(b Backend, prefix, url string) *Store {
	return &Store{backend: b, prefix: strings.Trim(prefix, "/"), URL: url}
}

func (s *Store) path(key string) string {
	if s.prefix == "" {
		return key
	}
	return s.prefix + "/" + key
}

// GetOpt reads an object with its version; ok is false if it does not exist.
func (s *Store) GetOpt(ctx context.Context, key string) (data []byte, v Version, ok bool, err error) {
	return s.GetOptMax(ctx, key, -1)
}

// GetOptMax is GetOpt refusing an object larger than max bytes with ErrTooLarge
// (max < 0: any size).
func (s *Store) GetOptMax(ctx context.Context, key string, max int64) (data []byte, v Version, ok bool, err error) {
	err = s.retry(ctx, func() error {
		var e error
		data, v, e = s.backend.Get(ctx, s.path(key), max)
		return e
	})
	if errors.Is(err, ErrNotFound) {
		return nil, Version{}, false, nil
	}
	if err != nil {
		return nil, Version{}, false, fmt.Errorf("get %s: %w", key, err)
	}
	return data, v, true, nil
}

// Get reads an object that must exist.
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	data, _, ok, err := s.GetOpt(ctx, key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("object not found: %s: %w", key, ErrNotFound)
	}
	return data, nil
}

// ReadRange reads length bytes at off (length < 0: to the end) and the object's size; ok is
// false if it does not exist.
func (s *Store) ReadRange(ctx context.Context, key string, off, length int64) (data []byte, size int64, ok bool, err error) {
	err = s.retry(ctx, func() error {
		var e error
		data, size, e = s.backend.GetRange(ctx, s.path(key), off, length)
		return e
	})
	if errors.Is(err, ErrNotFound) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("range read %s: %w", key, err)
	}
	return data, size, true, nil
}

// GetRange reads a range of an object that must exist.
func (s *Store) GetRange(ctx context.Context, key string, off, length int64) ([]byte, error) {
	data, _, ok, err := s.ReadRange(ctx, key, off, length)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("object not found: %s: %w", key, ErrNotFound)
	}
	return data, nil
}

// PutNew writes an immutable object and reports whether it created it. Retrying is safe:
// content addressing means an existing object holds the same bytes.
func (s *Store) PutNew(ctx context.Context, key string, data []byte) (bool, error) {
	created := false
	err := s.retry(ctx, func() error {
		_, e := s.backend.Put(ctx, s.path(key), data, Cond{IfAbsent: true})
		if e == nil {
			created = true
		}
		if errors.Is(e, errBusy) {
			return transient(errors.New(e.Error())) // ask again: "exists" is not known
		}
		return e
	})
	if errors.Is(err, ErrPrecondition) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("put %s: %w", key, err)
	}
	return created, nil
}

// Put writes unconditionally (side records: intents, reflogs, drafts' scratch).
func (s *Store) Put(ctx context.Context, key string, data []byte) error {
	err := s.retry(ctx, func() error {
		_, e := s.backend.Put(ctx, s.path(key), data, Cond{})
		return e
	})
	if err != nil {
		return fmt.Errorf("put %s: %w", key, err)
	}
	return nil
}

// Cas writes data if the object is at expected (nil: if it does not exist). swapped is false
// on a conflict. Only a refused credential is retried: a retried swap could not tell its own
// earlier success from a loss.
func (s *Store) Cas(ctx context.Context, key string, data []byte, expected *Version) (v Version, swapped bool, err error) {
	cond := Cond{IfAbsent: expected == nil, IfMatch: expected}
	v, err = s.backend.Put(ctx, s.path(key), data, cond)
	if errors.Is(err, ErrUnauthenticated) && s.invalidate() {
		v, err = s.backend.Put(ctx, s.path(key), data, cond)
	}
	if errors.Is(err, ErrPrecondition) {
		return Version{}, false, nil
	}
	if err != nil {
		return Version{}, false, fmt.Errorf("cas %s: %w", key, err)
	}
	return v, true, nil
}

// Delete removes an object; deleting one that does not exist is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	err := s.retry(ctx, func() error { return s.backend.Delete(ctx, s.path(key)) })
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("delete %s: %w", key, err)
	}
	return nil
}

// Stat is an object's metadata; ok is false if it does not exist.
func (s *Store) Stat(ctx context.Context, key string) (info ObjInfo, ok bool, err error) {
	err = s.retry(ctx, func() error {
		var e error
		info, e = s.backend.Head(ctx, s.path(key))
		return e
	})
	if errors.Is(err, ErrNotFound) {
		return ObjInfo{}, false, nil
	}
	if err != nil {
		return ObjInfo{}, false, fmt.Errorf("head %s: %w", key, err)
	}
	info.Key = key
	return info, true, nil
}

// List lists the objects under the directory prefix, keys relative to the store, sorted.
func (s *Store) List(ctx context.Context, prefix string) ([]ObjInfo, error) {
	// As object_store lists: a prefix names a directory, "refs" and "refs/" alike.
	var items []ObjInfo
	full := s.prefix
	if p := strings.Trim(prefix, "/"); p != "" {
		full = s.path(p)
	}
	if full != "" {
		full += "/"
	}
	err := s.retry(ctx, func() error {
		var e error
		items, e = s.backend.List(ctx, full)
		return e
	})
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", prefix, err)
	}
	strip := 0
	if s.prefix != "" {
		strip = len(s.prefix) + 1
	}
	out := items[:0]
	for _, it := range items {
		if len(it.Key) < strip {
			continue
		}
		it.Key = it.Key[strip:]
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (s *Store) invalidate() bool {
	return s.creds != nil && s.creds.Invalidate()
}

// retry retries transient failures of idempotent operations, and a refused credential
// once with a fresh one. Definitive answers come back at once.
func (s *Store) retry(ctx context.Context, op func() error) error {
	refreshed := false
	for attempt := 0; ; {
		err := op()
		switch {
		case err == nil:
			return nil
		case errors.Is(err, ErrUnauthenticated) && !refreshed && s.invalidate():
			refreshed = true
			continue
		case errors.Is(err, ErrNotFound), errors.Is(err, ErrPrecondition), errors.Is(err, ErrTooLarge),
			errors.Is(err, ErrUnauthenticated), errors.Is(err, ErrPermission),
			errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
			!isTransient(err), attempt >= 6:
			return err
		}
		attempt++
		ms := min(int64(100)<<attempt, 5000)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(ms/2+rand.Int64N(ms/2)) * time.Millisecond):
		}
	}
}

// readMax reads a whole body, refusing more than max bytes (max < 0: any size).
func readMax(r io.Reader, max int64) ([]byte, error) {
	if max >= 0 {
		r = io.LimitReader(r, max+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, transient(err)
	}
	if max >= 0 && int64(len(data)) > max {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, max)
	}
	return data, nil
}

// readCapped reads a ranged body, at most length bytes (length < 0: all of it).
func readCapped(r io.Reader, length int64) ([]byte, error) {
	if length >= 0 {
		r = io.LimitReader(r, length)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, transient(err)
	}
	return data, nil
}

// conditionalError is a conditional write's failure: a swap of an object that no longer
// exists did not apply (S3 answers it with 404), like any other precondition.
func conditionalError(cond Cond, err error) error {
	if cond.IfMatch != nil && errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrPrecondition, err)
	}
	return err
}

// transientError marks a failure worth retrying: a dropped connection, a 5xx, throttling.
type transientError struct{ err error }

func (e transientError) Error() string { return e.err.Error() }
func (e transientError) Unwrap() error { return e.err }

func transient(err error) error { return transientError{err} }

func isTransient(err error) bool {
	var t transientError
	return errors.As(err, &t)
}

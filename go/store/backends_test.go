package store

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A file:// URL names the directory as written, percent escapes and all, as the Rust pail
// takes it: file:///x/my%20repo is the directory "my%20repo".
func TestFileURLsKeepTheirEscapes(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(context.Background(), "file://"+dir+"/my%20repo", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(context.Background(), "HEAD", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "my%20repo", "HEAD")); err != nil {
		t.Fatalf("wrote elsewhere: %v", err)
	}
}

func TestCloudPrefixesArePlain(t *testing.T) {
	open := func(url string) error {
		_, err := Open(context.Background(), url, Options{GCSBaseURL: "http://127.0.0.1:1"})
		return err
	}
	// The Rust pail would read and write each of these under another name.
	for _, bad := range []string{"my%20repo", "a%2Fb", "%61", "a//b", "a/../b", "a/./b", "..", "a/%2e%2e/b"} {
		if open("gs://b/"+bad) == nil {
			t.Errorf("prefix %s was accepted", bad)
		}
	}
	for _, ok := range []string{"gs://b", "gs://b/", "gs://b/acme/app-1.2_x/", "gs://b//acme/"} {
		if err := open(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
}

// Listings leave out writes in progress: object_store's, <name>#<digits>, and those of the Rust
// pail's swaps, <name>.tmp<pid>. Nothing else is taken for one.
func TestFileListingsSkipTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(context.Background(), "file://"+dir, Options{})
	os.MkdirAll(filepath.Join(dir, "packs"), 0o755)
	for _, n := range []string{"bb.pack#7", "a#b", "cc.pack", "main.tmp123", "main.tmp12-3x", "v1.tmpl", "x.tmp", ".lock"} {
		os.WriteFile(filepath.Join(dir, "packs", n), []byte("x"), 0o644)
	}
	got, err := s.List(context.Background(), "packs/")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range got {
		keys = append(keys, o.Key)
	}
	if strings.Join(keys, " ") != "packs/.lock packs/a#b packs/cc.pack packs/v1.tmpl packs/x.tmp" {
		t.Fatalf("listed %v", keys)
	}
}

func TestGetOptMaxRefusesLargeObjects(t *testing.T) {
	s := New(NewMemory(), "", "memory://")
	s.Put(context.Background(), "k", make([]byte, 100))
	if _, _, _, err := s.GetOptMax(context.Background(), "k", 99); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("%v", err)
	}
	if d, _, ok, err := s.GetOptMax(context.Background(), "k", 100); err != nil || !ok || len(d) != 100 {
		t.Fatalf("%v", err)
	}
}

// rotating hands out OLD until invalidated, then NEW.
type rotating struct {
	mu  sync.Mutex
	key string
}

func (r *rotating) Credential(context.Context) (Credential, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return Credential{AWS: &AWSKeys{AccessKeyID: r.key, SecretAccessKey: "s"}}, nil
}

func (r *rotating) Invalidate() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.key = "NEWKEY"
	return true
}

// After S3 refuses a credential, the retry carries the one the source gives next.
func TestS3RetriesWithTheNewCredential(t *testing.T) {
	// AWS answers an expired session token with 400, some S3 APIs with 403.
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) { testS3RetriesWithTheNewCredential(t, status) })
	}
}

func testS3RetriesWithTheNewCredential(t *testing.T, status int) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		if strings.Contains(r.Header.Get("Authorization"), "Credential=OLDKEY/") {
			w.WriteHeader(status)
			w.Write([]byte(`<Error><Code>ExpiredToken</Code><Message>expired</Message></Error>`))
			return
		}
		w.Write([]byte("body"))
	}))
	defer srv.Close()
	t.Setenv("AWS_ENDPOINT", srv.URL)
	t.Setenv("AWS_REGION", "us-east-1")
	s, err := Open(context.Background(), "s3://bucket/p", Options{Credentials: &rotating{key: "OLDKEY"}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := s.Get(context.Background(), "k")
	if err != nil || string(data) != "body" {
		t.Fatalf("get: %q %v (requests: %v)", data, err, seen)
	}
	if len(seen) != 2 || !strings.Contains(seen[1], "Credential=NEWKEY/") {
		t.Fatalf("requests: %v", seen)
	}
}

// s3At is an S3 store whose requests handler answers.
func s3At(t *testing.T, handler http.HandlerFunc) *Store {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT", srv.URL)
	t.Setenv("AWS_REGION", "us-east-1")
	s, err := Open(context.Background(), "s3://bucket/p", Options{Credentials: Static{AWS: &AWSKeys{AccessKeyID: "a", SecretAccessKey: "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// S3 answers a create-only write with 409 when another request to the key is under way, a
// delete too: the object may not exist, so a commit that took it as stored could name nothing.
func TestS3ConflictOnCreateIsNotExistence(t *testing.T) {
	var mu sync.Mutex
	var puts int
	s := s3At(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if puts++; puts == 1 {
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`<Error><Code>ConditionalRequestConflict</Code><Message>conflict</Message></Error>`))
		}
	})
	created, err := s.PutNew(context.Background(), "packs/x", []byte("x"))
	if err != nil || !created || puts != 2 {
		t.Fatalf("created=%v %v after %d requests", created, err, puts)
	}
	puts = 0
	if _, swapped, err := s.Cas(context.Background(), "refs/x", []byte("x"), nil); err != nil || swapped || puts != 1 {
		t.Fatalf("swapped=%v %v after %d requests, want a conflict after one", swapped, err, puts)
	}
}

// Some S3 APIs answer a create-only write of an existing object with 304: it exists.
func TestS3NotModifiedOnCreateMeansItExists(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()
	t.Setenv("AWS_ENDPOINT", srv.URL)
	t.Setenv("AWS_REGION", "us-east-1")
	s, err := Open(context.Background(), "s3://bucket/p", Options{Credentials: Static{AWS: &AWSKeys{AccessKeyID: "a", SecretAccessKey: "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.PutNew(context.Background(), "commits/x", []byte("x"))
	if err != nil || created {
		t.Fatalf("created=%v %v", created, err)
	}
}

// Listings take every page, and one cut short without a way to the rest is an error: the
// exclusive lease of a gc may be in what is missing.
func TestListingsAreWhole(t *testing.T) {
	pages := func(last string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("continuation-token") == "" {
				w.Write([]byte(`<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>t</NextContinuationToken><Contents><Key>p/locks/a</Key></Contents></ListBucketResult>`))
				return
			}
			w.Write([]byte(`<ListBucketResult><IsTruncated>` + last + `</IsTruncated><Contents><Key>p/locks/b</Key></Contents></ListBucketResult>`))
		}
	}
	for _, last := range []string{"false", "true"} {
		srv := httptest.NewServer(pages(last))
		defer srv.Close()
		gcs, err := Open(context.Background(), "gs://bucket/p", Options{GCSBaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		for name, s := range map[string]*Store{"gcs": gcs, "s3": s3At(t, pages(last))} {
			got, err := s.List(context.Background(), "locks/")
			if last == "false" && (err != nil || len(got) != 2) {
				t.Errorf("%s: %v %v", name, got, err)
			}
			if last == "true" && err == nil {
				t.Errorf("%s: part of a listing passed for all of it: %v", name, got)
			}
		}
	}
}

// A delete does not fall between a swap's read and its write, which would bring the object
// back after the delete returned.
func TestFileDeletesWaitForSwaps(t *testing.T) {
	ctx := context.Background()
	f, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Put(ctx, "refs/a", []byte("1"), Cond{}); err != nil {
		t.Fatal(err)
	}
	unlock, err := f.lock() // a swap under way
	if err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- f.Delete(ctx, "refs/a") }()
	select {
	case err := <-deleted:
		t.Errorf("deleted during a swap (%v)", err)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	if !t.Failed() {
		if err := <-deleted; err != nil {
			t.Error(err)
		}
	}
}

// A file URL names the directory it names to the Rust pail (checked against url 2's path()), or
// none.
func TestFileURLs(t *testing.T) {
	for path, want := range map[string]string{
		"/a/b.c-d_e~f/":   "/a/b.c-d_e~f",
		"/my repo":        "/my%20repo",
		"/my%20repo":      "/my%20repo",
		"/a^b|c":          "/a^b|c",
		"/[x]'(y)*!$&+,;": "/[x]'(y)*!$&+,;",
		"/[`{<>}\"":       "/[%60%7B%3C%3E%7D%22",
		"/é^":             "/%C3%A9^",
		"/a/../b/./c":     "/b/c",
		"/a%2Fb":          "/a%2Fb",
		"/a\\b":           "",
		"/a/%2E%2e/b":     "",
		"/a ":             "",
	} {
		u, err := url.Parse("file://" + path)
		if err != nil {
			t.Fatal(err)
		}
		got, err := fileDir(u)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q is %q (%v), want %q", path, got, err, want)
		}
	}
}

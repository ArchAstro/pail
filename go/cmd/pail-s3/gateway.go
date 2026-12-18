package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	pail "github.com/ArchAstro/pail/go"
	"github.com/ArchAstro/pail/go/policy"
)

const maxSize = 8 << 20

type gateway struct {
	repo   *pail.Repo
	caller policy.Caller
	branch string
	pinned pail.Hash
	write  bool
	secret string
}

// A single local identity is chosen by the operator, never by an HTTP header.
func (g *gateway) permitted(ctx context.Context, write bool) bool {
	if write && !g.write {
		return false
	}
	p, err := policy.Load(ctx, g.repo)
	if err != nil {
		return false
	}
	if p == nil {
		return true
	}
	key := pail.RefKey(g.branch)
	return g.caller.Principal != "" && p.Decide(g.caller, policy.Read, key).Allow && (!write || p.Decide(g.caller, policy.Write, key).Allow)
}

// Resolve once for the entire request, including the expected head of a write.
func (g *gateway) snapshot(ctx context.Context) (pail.Hash, *pail.Commit, error) {
	id := g.pinned
	if g.branch != "" {
		ref, _, ok, err := g.repo.ReadRef(ctx, g.branch)
		if err != nil {
			return id, nil, err
		}
		if !ok {
			return id, nil, pail.ErrNotFound
		}
		id = ref.Commit
	}
	c, err := g.repo.Commit(ctx, id)
	return id, c, err
}

func respond(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_ = xml.NewEncoder(w).Encode(struct {
		XMLName       xml.Name `xml:"Error"`
		Code, Message string
	}{Code: code, Message: http.StatusText(status)})
}

func validKey(key string) bool {
	return len(key) <= 1024 && utf8.ValidString(key) && !strings.ContainsAny(key, "\\\r\n") && pail.ValidPath(key)
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !signed(r, g.secret) {
		respond(w, 403, "AccessDenied")
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != "pail" {
		respond(w, 404, "NoSuchBucket")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		respond(w, 400, "InvalidArgument")
		return
	}
	q.Del("x-id") // operation hint added by some SDKs
	mutate := r.Method == "PUT" || r.Method == "DELETE"
	if !mutate && r.Method != "GET" && r.Method != "HEAD" {
		respond(w, 501, "NotImplemented")
		return
	}
	if key != "" && !validKey(key) {
		respond(w, 400, "InvalidArgument")
		return
	}
	// Never acknowledge storage, permission or metadata options we can't apply.
	for name := range r.Header {
		if strings.HasPrefix(name, "X-Amz-Server-Side-Encryption") || strings.HasPrefix(name, "X-Amz-Meta-") ||
			strings.HasPrefix(name, "X-Amz-Grant-") || name == "X-Amz-Acl" || name == "X-Amz-Tagging" || name == "X-Amz-Copy-Source" {
			respond(w, 501, "NotImplemented")
			return
		}
	}
	if key != "" && len(q) != 0 {
		respond(w, 501, "NotImplemented")
		return
	}
	ctx := r.Context()
	if !g.permitted(ctx, mutate) {
		respond(w, 403, "AccessDenied")
		return
	}
	id, c, err := g.snapshot(ctx)
	if err != nil {
		respond(w, 503, "ServiceUnavailable")
		return
	}
	if key == "" {
		switch {
		case r.Method == "HEAD" && len(q) == 0:
			w.WriteHeader(200)
		case r.Method == "GET" && q.Get("list-type") == "2":
			g.list(ctx, w, q, id, c)
		default:
			respond(w, 501, "NotImplemented")
		}
		return
	}
	entry, exists, err := g.repo.Entry(ctx, c.Root, key)
	if err != nil {
		respond(w, 503, "ServiceUnavailable")
		return
	}
	if mutate {
		g.change(w, r, id, key, entry, exists)
		return
	}
	if !exists {
		respond(w, 404, "NoSuchKey")
		return
	}
	if entry.Size > maxSize {
		respond(w, 413, "EntityTooLarge")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", etag(entry.Hash))
	// Some clients preserve the wire case of metadata keys.
	w.Header()["x-amz-meta-pail-commit"] = []string{id.Hex()}
	if r.Method == "HEAD" {
		w.Header().Set("Content-Length", strconv.FormatUint(entry.Size, 10))
		w.Header().Set("Last-Modified", commitTime(c).Format(http.TimeFormat))
		return
	}
	body, err := g.repo.ReadFile(ctx, entry)
	if err != nil {
		respond(w, 503, "ServiceUnavailable")
		return
	}
	http.ServeContent(w, r, key, commitTime(c), bytes.NewReader(body))
}

func commitTime(c *pail.Commit) time.Time {
	seconds, _, _ := strings.Cut(c.CommitterDate, " ")
	unix, _ := strconv.ParseInt(seconds, 10, 64)
	return time.Unix(unix, 0).UTC()
}

func etag(hash pail.Hash) string { return `"` + hash.Hex() + `"` }

func (g *gateway) change(w http.ResponseWriter, r *http.Request, id pail.Hash, key string, old pail.Entry, exists bool) {
	match, none := r.Header.Get("If-Match"), r.Header.Get("If-None-Match")
	if none != "" && (none != "*" || match != "") {
		respond(w, 400, "InvalidArgument")
		return
	}
	if (none == "*" && exists) || (match != "" && (!exists || (match != "*" && match != etag(old.Hash)))) {
		respond(w, 412, "PreconditionFailed")
		return
	}
	edit := pail.FileEdit{Delete: r.Method == "DELETE", Kind: pail.File}
	if exists && old.Kind == pail.Exec {
		edit.Kind = pail.Exec
	}
	if edit.Delete && !exists {
		w.WriteHeader(204)
		return
	}
	if !edit.Delete {
		if exists && old.Kind == pail.Symlink {
			respond(w, 409, "InvalidObjectState")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSize))
		if err != nil {
			var max *http.MaxBytesError
			if errors.As(err, &max) {
				respond(w, 413, "EntityTooLarge")
			} else {
				respond(w, 400, "IncompleteBody")
			}
			return
		}
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != r.Header.Get("X-Amz-Content-Sha256") {
			respond(w, 400, "XAmzContentSHA256Mismatch")
			return
		}
		edit.Data = body
	}
	fields := pail.CommitFields{Message: fmt.Sprintf("s3: %s %s", r.Method, key), Author: pail.Signature{Name: "pail-s3", Email: "pail@example.com"}}
	next, err := g.repo.CommitChanges(r.Context(), g.branch, id, map[string]pail.FileEdit{key: edit}, fields)
	switch {
	case errors.Is(err, pail.ErrConflict):
		respond(w, 409, "ConditionalRequestConflict")
	case err != nil:
		respond(w, 503, "ServiceUnavailable")
	default:
		w.Header().Set("X-Pail-Commit", next.Hex())
		if edit.Delete {
			w.WriteHeader(204)
		} else {
			w.Header().Set("ETag", etag(pail.HashOf(edit.Data)))
		}
	}
}

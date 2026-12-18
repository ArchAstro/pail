package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	pail "github.com/ArchAstro/pail/go"
	"github.com/ArchAstro/pail/go/policy"
	"github.com/ArchAstro/pail/go/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, err error, code string) {
	t.Helper()
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != code {
		t.Fatalf("expected %s; got %v", code, err)
	}
}

func fixture(t *testing.T) *gateway {
	t.Helper()
	s, err := store.Open(t.Context(), "memory://test", store.Options{})
	require(t, err)
	repo, err := pail.Init(t.Context(), s, "main")
	require(t, err)
	h, err := repo.CommitChanges(t.Context(), "main", pail.Hash{}, map[string]pail.FileEdit{"hello": {Data: []byte("world")}}, pail.CommitFields{Message: "initial"})
	require(t, err)
	require(t, repo.CreateBranch(t.Context(), "work", h))
	secret := make([]byte, 32)
	_, err = rand.Read(secret)
	require(t, err)
	return &gateway{repo: repo, branch: "work", write: true, secret: hex.EncodeToString(secret), caller: policy.Caller{Principal: "sam"}}
}

func sdk(t *testing.T, h http.Handler, secret string) *s3.Client {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	return s3.New(s3.Options{BaseEndpoint: &server.URL, Region: "us-east-1", UsePathStyle: true, RetryMaxAttempts: 1,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "pail", SecretAccessKey: secret}, nil
		}),
	})
}

func put(key string, body []byte) *s3.PutObjectInput {
	return &s3.PutObjectInput{Bucket: aws.String("pail"), Key: &key, Body: bytes.NewReader(body)}
}

func read(t *testing.T, c *s3.Client, key, subset, want string) {
	t.Helper()
	req := &s3.GetObjectInput{Bucket: aws.String("pail"), Key: &key}
	if subset != "" {
		req.Range = &subset
	}
	obj, err := c.GetObject(t.Context(), req)
	require(t, err)
	defer obj.Body.Close()
	b, err := io.ReadAll(obj.Body)
	require(t, err)
	if string(b) != want {
		t.Fatalf("got %d bytes, want %d", len(b), len(want))
	}
}

func TestBranchAndCommit(t *testing.T) {
	ctx := t.Context()
	g := fixture(t)
	c := sdk(t, g, g.secret)
	key := "dir/a + b%.txt"
	read(t, c, "hello", "bytes=1-3", "orl")
	item, err := c.PutObject(ctx, put(key, []byte("one")))
	require(t, err)
	meta, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("pail"), Key: &key})
	require(t, err)
	if aws.ToString(meta.ETag) != aws.ToString(item.ETag) || aws.ToInt64(meta.ContentLength) != 3 {
		t.Fatal("head disagrees with put")
	}
	id, err := pail.ParseHash(meta.Metadata["pail-commit"])
	require(t, err)
	pinned := &gateway{repo: g.repo, pinned: id, secret: g.secret}
	snapshot := sdk(t, pinned, g.secret)
	next := put(key, []byte("two"))
	next.IfMatch = meta.ETag
	_, err = c.PutObject(ctx, next)
	require(t, err)
	stale := put(key, []byte("stale"))
	stale.IfMatch = meta.ETag
	_, err = c.PutObject(ctx, stale)
	wantError(t, err, "PreconditionFailed")
	create := put(key, nil)
	create.IfNoneMatch = aws.String("*")
	_, err = c.PutObject(ctx, create)
	wantError(t, err, "PreconditionFailed")
	read(t, c, key, "", "two")
	read(t, snapshot, key, "", "one")
	_, err = snapshot.PutObject(ctx, put(key, nil))
	wantError(t, err, "AccessDenied")
	_, err = c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("pail"), Key: &key})
	require(t, err)
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("pail"), Key: &key})
	wantError(t, err, "NoSuchKey")
	read(t, snapshot, key, "", "one")
	main, _, _, err := g.repo.ReadRef(ctx, "main")
	require(t, err)
	if main.Generation == nil || *main.Generation != 0 {
		t.Fatal("main moved")
	}
}

func TestList(t *testing.T) {
	g := fixture(t)
	c := sdk(t, g, g.secret)
	ctx := t.Context()
	for _, k := range []string{"a/b", "a/c", "b c"} {
		_, err := c.PutObject(ctx, put(k, nil))
		require(t, err)
	}
	q := &s3.ListObjectsV2Input{Bucket: aws.String("pail"), Delimiter: aws.String("/"), MaxKeys: aws.Int32(1)}
	first, err := c.ListObjectsV2(ctx, q)
	require(t, err)
	if len(first.CommonPrefixes) != 1 || aws.ToString(first.CommonPrefixes[0].Prefix) != "a/" || !aws.ToBool(first.IsTruncated) {
		t.Fatal("missing prefix")
	}
	q.ContinuationToken = first.NextContinuationToken
	second, err := c.ListObjectsV2(ctx, q)
	require(t, err)
	if len(second.Contents) != 1 || aws.ToString(second.Contents[0].Key) != "b c" {
		t.Fatal("unexpected second page")
	}
	_, err = c.PutObject(ctx, put("new", nil))
	require(t, err)
	_, err = c.ListObjectsV2(ctx, q)
	wantError(t, err, "InvalidToken")
}

func TestAccess(t *testing.T) {
	g := fixture(t)
	ctx := t.Context()
	c := sdk(t, g, g.secret)
	_, err := sdk(t, g, g.secret+"!").PutObject(ctx, put("key", nil))
	wantError(t, err, "AccessDenied")
	_, err = c.PutObject(ctx, put(".Git/config", nil))
	wantError(t, err, "InvalidArgument")
	withMeta := put("hello", nil)
	withMeta.Metadata = map[string]string{"label": "draft"}
	_, err = c.PutObject(ctx, withMeta)
	wantError(t, err, "NotImplemented")
	tamper := sdk(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = io.NopCloser(bytes.NewReader([]byte("new")))
		g.ServeHTTP(w, r)
	}), g.secret)
	_, err = tamper.PutObject(ctx, put("hello", []byte("old")))
	wantError(t, err, "XAmzContentSHA256Mismatch")
	read(t, c, "hello", "", "world")
	_, err = g.repo.CommitChanges(ctx, policy.Branch, pail.Hash{}, map[string]pail.FileEdit{
		policy.File: {Data: []byte(`{"version":1,"readers":["sam"],"branches":{"work":{"writers":["lee"]}}}`)},
	}, pail.CommitFields{Message: "protect"})
	require(t, err)
	read(t, c, "hello", "", "world")
	_, err = c.PutObject(ctx, put("hello", nil))
	wantError(t, err, "AccessDenied")
	unlisted := &gateway{repo: g.repo, branch: "work", caller: policy.Caller{Principal: "lee"}, secret: g.secret}
	_, err = sdk(t, unlisted, g.secret).ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("pail")})
	wantError(t, err, "AccessDenied")
}

func TestConcurrentCreate(t *testing.T) {
	g := fixture(t)
	c := sdk(t, g, g.secret)
	results := make(chan error, 2)
	for _, body := range []string{"first", "second"} {
		go func() {
			req := put("claim", []byte(body))
			req.IfNoneMatch = aws.String("*")
			_, err := c.PutObject(t.Context(), req)
			results <- err
		}()
	}
	one, two := <-results, <-results
	if one == nil {
		one, two = two, one
	}
	require(t, two)
	var api smithy.APIError
	if !errors.As(one, &api) || (api.ErrorCode() != "PreconditionFailed" && api.ErrorCode() != "ConditionalRequestConflict") {
		t.Fatalf("expected one conflicting create, got %v", one)
	}
}

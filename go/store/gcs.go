package store

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2/google"
)

// GCS speaks Cloud Storage's XML API, as the Rust pail's object_store client does: writes
// carry x-goog-if-generation-match (0: create only), versions are generations. It runs
// unchanged against the pail-gcs-emulator the Rust tests use.
type GCS struct {
	bucket string
	base   string
	creds  CredentialSource
	client *http.Client
}

// NewGCS opens a bucket. base is an emulator's URL ("" for Cloud Storage). Without
// credentials it uses application default credentials, or none against an emulator.
func NewGCS(ctx context.Context, bucket, base string, creds CredentialSource) (*GCS, error) {
	if base == "" {
		base = "https://storage.googleapis.com"
		if creds == nil {
			ts, err := google.DefaultTokenSource(ctx, "https://www.googleapis.com/auth/devstorage.read_write")
			if err != nil {
				return nil, fmt.Errorf("gcs credentials: %w", err)
			}
			creds = &tokenSource{ts: ts}
		}
	}
	return &GCS{bucket: bucket, base: strings.TrimSuffix(base, "/"), creds: creds, client: http.DefaultClient}, nil
}

func (g *GCS) url(key string, query url.Values) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	u := g.base + "/" + url.PathEscape(g.bucket)
	if key != "" {
		u += "/" + strings.Join(segs, "/")
	}
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

func (g *GCS) do(ctx context.Context, method, u string, body []byte, header http.Header) (*http.Response, []byte, error) {
	return g.doCapped(ctx, method, u, body, header, -1)
}

// doCapped is do reading at most limit bytes of the response (limit < 0: all of it).
func (g *GCS) doCapped(ctx context.Context, method, u string, body []byte, header http.Header, limit int64) (*http.Response, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, nil, err
	}
	for k, vs := range header {
		req.Header[k] = vs
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	if g.creds != nil {
		c, err := g.creds.Credential(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("gcs credentials: %w", err)
		}
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
	} else {
		req.Header.Set("Authorization", "Bearer emulator")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, transient(err)
	}
	defer resp.Body.Close()
	var out io.Reader = resp.Body
	if limit >= 0 && resp.StatusCode < 300 {
		out = io.LimitReader(out, limit)
	}
	data, err := io.ReadAll(out)
	if err != nil {
		return nil, nil, transient(err)
	}
	return resp, data, statusError(method, u, resp.StatusCode, data)
}

// statusError maps an HTTP status to the store's errors.
func statusError(method, u string, status int, body []byte) error {
	if status < 300 {
		return nil
	}
	msg := fmt.Errorf("%s %s: %d %s", method, u, status, bytes.TrimSpace(body[:min(len(body), 300)]))
	switch {
	case status == http.StatusNotFound:
		return fmt.Errorf("%w: %w", ErrNotFound, msg)
	case status == http.StatusPreconditionFailed, status == http.StatusNotModified:
		return fmt.Errorf("%w: %w", ErrPrecondition, msg)
	case status == http.StatusUnauthorized:
		return fmt.Errorf("%w: %w", ErrUnauthenticated, msg)
	case status == http.StatusForbidden:
		return fmt.Errorf("%w: %w", ErrPermission, msg)
	case status == http.StatusRequestedRangeNotSatisfiable:
		return fmt.Errorf("%w: %w", ErrRange, msg)
	case status == http.StatusTooManyRequests || status >= 500 || status == http.StatusRequestTimeout:
		return transient(msg)
	default:
		return msg
	}
}

func gcsVersion(h http.Header) Version {
	return Version{ETag: h.Get("ETag"), Generation: h.Get("x-goog-generation")}
}

func (g *GCS) Get(ctx context.Context, key string, max int64) ([]byte, Version, error) {
	limit := max
	if max >= 0 {
		limit = max + 1
	}
	resp, data, err := g.doCapped(ctx, http.MethodGet, g.url(key, nil), nil, nil, limit)
	if err != nil {
		return nil, Version{}, err
	}
	if max >= 0 && int64(len(data)) > max {
		return nil, Version{}, fmt.Errorf("%w: %s is more than %d bytes", ErrTooLarge, key, max)
	}
	return data, gcsVersion(resp.Header), nil
}

func (g *GCS) GetRange(ctx context.Context, key string, off, length int64) ([]byte, int64, error) {
	if length == 0 {
		info, err := g.Head(ctx, key)
		return []byte{}, info.Size, err
	}
	r := fmt.Sprintf("bytes=%d-", off)
	if length > 0 {
		r += strconv.FormatInt(off+length-1, 10)
	}
	resp, data, err := g.doCapped(ctx, http.MethodGet, g.url(key, nil), nil, http.Header{"Range": {r}}, length)
	if err != nil {
		return nil, 0, err
	}
	// A 200 instead of 206 is the whole object from its start (GCS ignores Range for an
	// object it decompresses in transit); doCapped kept only what was asked for.
	if resp.StatusCode != http.StatusPartialContent {
		if off > 0 {
			return nil, 0, fmt.Errorf("gcs: %s: the range was not honoured", key)
		}
	}
	size := int64(len(data))
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if i := strings.LastIndexByte(cr, '/'); i >= 0 {
			if n, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil {
				size = n
			}
		}
	}
	return data, size, nil
}

func (g *GCS) Head(ctx context.Context, key string) (ObjInfo, error) {
	resp, _, err := g.do(ctx, http.MethodHead, g.url(key, nil), nil, nil)
	if err != nil {
		return ObjInfo{}, err
	}
	size, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	modified, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	v := gcsVersion(resp.Header)
	return ObjInfo{Key: key, Size: size, Modified: modified, Version: firstOf(v.Generation, v.ETag)}, nil
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (g *GCS) Put(ctx context.Context, key string, data []byte, cond Cond) (Version, error) {
	h := http.Header{"Content-Type": {"application/octet-stream"}}
	switch {
	case cond.IfAbsent:
		h.Set("x-goog-if-generation-match", "0")
	case cond.IfMatch != nil:
		if cond.IfMatch.Generation == "" {
			return Version{}, errors.New("gcs: swapping needs the object's generation")
		}
		h.Set("x-goog-if-generation-match", cond.IfMatch.Generation)
	}
	resp, _, err := g.do(ctx, http.MethodPut, g.url(key, nil), data, h)
	if err != nil {
		return Version{}, conditionalError(cond, err)
	}
	return gcsVersion(resp.Header), nil
}

func (g *GCS) Delete(ctx context.Context, key string) error {
	_, _, err := g.do(ctx, http.MethodDelete, g.url(key, nil), nil, nil)
	return err
}

type listResult struct {
	Contents []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Generation   string `xml:"Generation"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

func (g *GCS) List(ctx context.Context, prefix string) ([]ObjInfo, error) {
	var out []ObjInfo
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		_, data, err := g.do(ctx, http.MethodGet, g.url("", q), nil, nil)
		if err != nil {
			return nil, err
		}
		var res listResult
		if err := xml.Unmarshal(data, &res); err != nil {
			return nil, fmt.Errorf("gcs list: %w", err)
		}
		for _, c := range res.Contents {
			modified, _ := time.Parse(time.RFC3339, c.LastModified)
			out = append(out, ObjInfo{Key: c.Key, Size: c.Size, Modified: modified, Version: firstOf(c.Generation, c.ETag)})
		}
		if !res.IsTruncated {
			return out, nil
		}
		if res.NextContinuationToken == "" {
			// Part of a listing is not one: a missing lease or intent means something.
			return nil, errors.New("gcs list: truncated, with no token for the rest")
		}
		token = res.NextContinuationToken
	}
}

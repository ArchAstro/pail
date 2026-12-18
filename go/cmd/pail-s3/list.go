package main

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pail "github.com/ArchAstro/pail/go"
)

type object struct {
	Key, ETag, LastModified string
	Size                    uint64
}

type commonPrefix struct{ Prefix string }

type listResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	Name, Prefix          string
	EncodingType          string `xml:",omitempty"`
	Delimiter             string `xml:",omitempty"`
	ContinuationToken     string `xml:",omitempty"`
	NextContinuationToken string `xml:",omitempty"`
	MaxKeys, KeyCount     int
	IsTruncated           bool
	Contents              []object
	CommonPrefixes        []commonPrefix
}

// The cursor identifies a position in one immutable manifest. Don't silently
// splice together two versions if a branch moves between requests.
func (g *gateway) list(ctx context.Context, w http.ResponseWriter, q url.Values, id pail.Hash, c *pail.Commit) {
	for k, v := range q {
		switch k {
		case "list-type", "prefix", "delimiter", "encoding-type", "max-keys", "continuation-token":
		default:
			respond(w, 501, "NotImplemented")
			return
		}
		if len(v) != 1 {
			respond(w, 400, "InvalidArgument")
			return
		}
	}
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	out := listResult{Name: "pail", MaxKeys: 1000, EncodingType: q.Get("encoding-type"), ContinuationToken: q.Get("continuation-token")}
	if q.Has("max-keys") {
		n, err := strconv.Atoi(q.Get("max-keys"))
		if err != nil || n < 0 || n > 1000 {
			respond(w, 400, "InvalidArgument")
			return
		}
		out.MaxKeys = n
	}
	if out.EncodingType != "" && out.EncodingType != "url" {
		respond(w, 400, "InvalidArgument")
		return
	}
	encode := func(s string) string {
		if out.EncodingType == "url" {
			return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
		}
		return s
	}
	out.Prefix, out.Delimiter = encode(prefix), encode(delim)
	scope := id.Hex() + "\x00" + prefix + "\x00" + delim + "\x00"
	offset := 0
	if out.ContinuationToken != "" {
		data, err := base64.RawURLEncoding.DecodeString(out.ContinuationToken)
		value, ok := strings.CutPrefix(string(data), scope)
		n, e := strconv.Atoi(value)
		if err != nil || !ok || e != nil || n < 0 {
			respond(w, 400, "InvalidToken")
			return
		}
		offset = n
	}
	files, err := g.repo.Entries(ctx, c.Root)
	if err != nil {
		respond(w, 503, "ServiceUnavailable")
		return
	}
	if offset > len(files) {
		respond(w, 400, "InvalidToken")
		return
	}
	modified := commitTime(c).Format(time.RFC3339)
	lastPrefix := ""
	for i := offset; i < len(files) && out.MaxKeys > 0; i++ {
		e := files[i]
		rest, ok := strings.CutPrefix(e.Path, prefix)
		if !ok || !validKey(e.Path) {
			continue
		}
		group := ""
		if delim != "" {
			if first, _, found := strings.Cut(rest, delim); found {
				group = prefix + first + delim
				if group == lastPrefix {
					continue
				}
			}
		}
		if out.KeyCount == out.MaxKeys {
			out.IsTruncated = true
			out.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(scope + strconv.Itoa(i)))
			break
		}
		if group != "" {
			lastPrefix = group
			out.CommonPrefixes = append(out.CommonPrefixes, commonPrefix{encode(group)})
		} else {
			out.Contents = append(out.Contents, object{Key: encode(e.Path), ETag: etag(e.Hash), LastModified: modified, Size: e.Size})
		}
		out.KeyCount++
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(out)
}

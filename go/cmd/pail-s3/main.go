// Command pail-s3 exposes one branch or commit to a local, path-style S3 client.
package main

import (
	"context"
	"crypto/subtle"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	pail "github.com/ArchAstro/pail/go"
	"github.com/ArchAstro/pail/go/policy"
	"github.com/ArchAstro/pail/go/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

func main() {
	port := flag.Uint("port", 9000, "loopback port (0 picks a free port)")
	branch := flag.String("branch", "", "follow an existing branch")
	commit := flag.String("commit", "", "pin a full commit ID (read-only)")
	write := flag.Bool("write", false, "allow PUT and DELETE on the selected branch")
	as := flag.String("as", "", "local principal for repositories with branch policy")
	flag.Parse()
	if flag.NArg() != 0 || (*branch == "") == (*commit == "") || (*write && *branch == "") || *port > 65535 {
		log.Fatal("usage: pail --store URL s3 (-branch NAME [-write] | -commit ID) [-as PRINCIPAL] [-port PORT]")
	}
	g := &gateway{branch: *branch, write: *write, caller: policy.Caller{Principal: *as}, secret: os.Getenv("PAIL_S3_SECRET")}
	if len(g.secret) < 32 {
		log.Fatal("set PAIL_S3_SECRET to a separate random secret of at least 32 bytes")
	}
	if *branch != "" {
		if err := pail.ValidateBranch(*branch); err != nil || *branch == policy.Branch {
			log.Fatal("invalid or reserved branch")
		}
	} else {
		id, err := pail.ParseHash(*commit)
		if err != nil {
			log.Fatal("expected a full commit ID")
		}
		g.pinned = id
	}
	ctx := context.Background()
	repo, err := pail.Open(ctx, os.Getenv("PAIL_STORE"), store.Options{})
	if err != nil {
		log.Fatal("cannot open PAIL_STORE: use a file://, gs:// or s3:// store")
	}
	repo.MaxObject = maxSize
	g.repo = repo
	if !g.permitted(ctx, *write) {
		log.Fatal("cannot read policy or access denied; check -as and branch permissions")
	}
	if _, _, err := g.snapshot(ctx); err != nil {
		log.Fatal("cannot resolve the requested revision")
	}
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("http://%s\n", ln.Addr())
	// ReadFile and CommitChanges work on whole files. Bound concurrent buffers.
	slots := make(chan struct{}, 8)
	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-r.Context().Done():
			return
		}
		g.ServeHTTP(w, r)
	})
	server := http.Server{
		Handler:           http.TimeoutHandler(serve, 90*time.Second, "request timeout"),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute,
	}
	log.Fatal(server.Serve(ln))
}

// Verify header-based SigV4 with the SDK's own canonical request and signer.
// Only the local secret is used here, never the backing store's credentials.
func signed(r *http.Request, secret string) bool {
	stamp, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil || time.Since(stamp).Abs() > 5*time.Minute {
		return false
	}
	raw := r.Header.Get("Authorization")
	_, tail, ok := strings.Cut(raw, ", SignedHeaders=")
	if !ok {
		return false
	}
	names, _, ok := strings.Cut(tail, ", Signature=")
	if !ok {
		return false
	}
	clone := r.Clone(r.Context())
	clone.Header = make(http.Header)
	clone.ContentLength = 0
	for name := range strings.SplitSeq(names, ";") {
		switch name {
		case "host": // The SDK reads Request.Host directly.
		case "content-length":
			clone.ContentLength = r.ContentLength
		default:
			values := r.Header.Values(name)
			if len(values) == 0 {
				return false
			}
			clone.Header[http.CanonicalHeaderKey(name)] = values
		}
	}
	// Never act on a write condition excluded from the signature.
	for _, h := range []string{"If-Match", "If-None-Match"} {
		if len(r.Header.Values(h)) > 1 || r.Header.Get(h) != clone.Header.Get(h) {
			return false
		}
	}
	digest := r.Header.Get("X-Amz-Content-Sha256")
	if len(digest) != 64 {
		return false
	}
	creds := aws.Credentials{AccessKeyID: "pail", SecretAccessKey: secret}
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	err = signer.SignHTTP(r.Context(), creds, clone, digest, "s3", "us-east-1", stamp)
	return err == nil && subtle.ConstantTimeCompare([]byte(raw), []byte(clone.Header.Get("Authorization"))) == 1
}

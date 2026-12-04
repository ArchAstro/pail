package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// S3 writes with S3's conditional puts (If-None-Match: * to create, If-Match: <etag> to
// swap), as the Rust pail does with object_store's ETagMatch mode. AWS_ENDPOINT (the Rust
// pail's variable) or AWS_ENDPOINT_URL points it at another S3 API, path-style.
type S3 struct {
	bucket string
	client *s3.Client
}

// NewS3 opens a bucket with the AWS config chain, or the credentials given.
func NewS3(ctx context.Context, bucket string, creds CredentialSource) (*S3, error) {
	var opts []func(*config.LoadOptions) error
	if creds != nil {
		opts = append(opts, config.WithCredentialsProvider(awsProvider{creds}))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("s3 config: %w", err)
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	endpoint := os.Getenv("AWS_ENDPOINT")
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if creds != nil {
			// Ask the source on every request, without the SDK's credential cache: after the
			// store invalidates a refused credential, the retry must carry the new one. The
			// source caches as it sees fit.
			o.Credentials = awsProvider{creds}
		}
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true
		} else if cfg.BaseEndpoint != nil {
			o.UsePathStyle = true
		}
		// The store retries itself (Store.retry); a CAS must not be retried at all.
		o.RetryMaxAttempts = 1
	})
	return &S3{bucket: bucket, client: client}, nil
}

type awsProvider struct{ src CredentialSource }

func (p awsProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	c, err := p.src.Credential(ctx)
	if err != nil {
		return aws.Credentials{}, err
	}
	if c.AWS == nil {
		return aws.Credentials{}, errors.New("the credential has no AWS keys")
	}
	return aws.Credentials{
		AccessKeyID: c.AWS.AccessKeyID, SecretAccessKey: c.AWS.SecretAccessKey,
		SessionToken: c.AWS.SessionToken, CanExpire: !c.ExpiresAt.IsZero(), Expires: c.ExpiresAt,
	}, nil
}

// s3Error maps an SDK error to the store's errors.
func s3Error(err error) error {
	if err == nil {
		return nil
	}
	var re *smithyhttp.ResponseError
	var ae smithy.APIError
	if errors.As(err, &re) {
		switch status := re.HTTPStatusCode(); {
		case (status == http.StatusBadRequest || status == http.StatusForbidden) &&
			errors.As(err, &ae) && strings.Contains(ae.ErrorCode(), "Expired"):
			// S3 answers an expired session token with 400, some S3 APIs with 403.
			return fmt.Errorf("%w: %w", ErrUnauthenticated, err)
		case status == http.StatusNotFound:
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		case status == http.StatusConflict:
			// A concurrent write or delete of the key was under way. This one did not apply, but
			// the object may not exist either.
			return fmt.Errorf("%w: %w: %w", ErrPrecondition, errBusy, err)
		case status == http.StatusPreconditionFailed, status == http.StatusNotModified:
			// 304: some S3 APIs answer If-None-Match: * on an existing object with it.
			return fmt.Errorf("%w: %w", ErrPrecondition, err)
		case status == http.StatusUnauthorized:
			return fmt.Errorf("%w: %w", ErrUnauthenticated, err)
		case status == http.StatusForbidden:
			return fmt.Errorf("%w: %w", ErrPermission, err)
		case status == http.StatusRequestedRangeNotSatisfiable:
			return fmt.Errorf("%w: %w", ErrRange, err)
		case status == http.StatusTooManyRequests, status >= 500:
			return transient(err)
		}
		return err
	}
	if errors.As(err, &ae) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return transient(err) // connection-level failure
}

func s3Version(etag, versionID *string) Version {
	return Version{ETag: aws.ToString(etag), Generation: aws.ToString(versionID)}
}

func (b *S3) Get(ctx context.Context, key string, max int64) ([]byte, Version, error) {
	out, err := b.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &b.bucket, Key: &key})
	if err != nil {
		return nil, Version{}, s3Error(err)
	}
	defer out.Body.Close()
	data, err := readMax(out.Body, max)
	if err != nil {
		return nil, Version{}, err
	}
	return data, s3Version(out.ETag, out.VersionId), nil
}

func (b *S3) GetRange(ctx context.Context, key string, off, length int64) ([]byte, int64, error) {
	if length == 0 {
		info, err := b.Head(ctx, key)
		return []byte{}, info.Size, err
	}
	r := fmt.Sprintf("bytes=%d-", off)
	if length > 0 {
		r += strconv.FormatInt(off+length-1, 10)
	}
	out, err := b.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &b.bucket, Key: &key, Range: &r})
	if err != nil {
		return nil, 0, s3Error(err)
	}
	defer out.Body.Close()
	if off > 0 && aws.ToString(out.ContentRange) == "" {
		return nil, 0, fmt.Errorf("s3: %s: the range was not honoured", key)
	}
	data, err := readCapped(out.Body, length)
	if err != nil {
		return nil, 0, transient(err)
	}
	size := int64(len(data))
	if cr := aws.ToString(out.ContentRange); cr != "" {
		if i := strings.LastIndexByte(cr, '/'); i >= 0 {
			if n, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil {
				size = n
			}
		}
	}
	return data, size, nil
}

func (b *S3) Head(ctx context.Context, key string) (ObjInfo, error) {
	out, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &b.bucket, Key: &key})
	if err != nil {
		return ObjInfo{}, s3Error(err)
	}
	v := s3Version(out.ETag, out.VersionId)
	return ObjInfo{Key: key, Size: aws.ToInt64(out.ContentLength), Modified: aws.ToTime(out.LastModified),
		Version: firstOf(v.Generation, v.ETag)}, nil
}

func (b *S3) Put(ctx context.Context, key string, data []byte, cond Cond) (Version, error) {
	in := &s3.PutObjectInput{Bucket: &b.bucket, Key: &key, Body: bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data)))}
	switch {
	case cond.IfAbsent:
		in.IfNoneMatch = aws.String("*")
	case cond.IfMatch != nil:
		if cond.IfMatch.ETag == "" {
			return Version{}, errors.New("s3: swapping needs the object's ETag")
		}
		in.IfMatch = aws.String(cond.IfMatch.ETag)
	}
	out, err := b.client.PutObject(ctx, in)
	if err != nil {
		return Version{}, conditionalError(cond, s3Error(err))
	}
	return s3Version(out.ETag, out.VersionId), nil
}

func (b *S3) Delete(ctx context.Context, key string) error {
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &b.bucket, Key: &key})
	return s3Error(err)
}

func (b *S3) List(ctx context.Context, prefix string) ([]ObjInfo, error) {
	var out []ObjInfo
	p := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{Bucket: &b.bucket, Prefix: &prefix})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, s3Error(err)
		}
		for _, o := range page.Contents {
			out = append(out, ObjInfo{Key: aws.ToString(o.Key), Size: aws.ToInt64(o.Size),
				Modified: aws.ToTime(o.LastModified), Version: aws.ToString(o.ETag)})
		}
		if aws.ToBool(page.IsTruncated) && aws.ToString(page.NextContinuationToken) == "" {
			return nil, errors.New("s3 list: truncated, with no token for the rest")
		}
	}
	return out, nil
}

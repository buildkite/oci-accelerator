// Package objectstore shares verified cache entries through an S3-compatible
// bucket. Objects are named by digest alone, so callers must obtain upstream
// approval for the exact request before reading one.
package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/buildkite/oci-accelerator/internal/cache"
)

var (
	errUnavailable = errors.New("object store unavailable")
	errNoRegion    = errors.New("object store needs an AWS region, such as AWS_REGION")
	errAWSConfig   = errors.New("object store couldn't load the AWS configuration")
)

// headerTimeout bounds how long an approved origin stream waits, unread, for
// the bucket to answer before the request falls back to it.
const headerTimeout = 2 * time.Second

// Config locates the bucket. Credentials and region come from the AWS SDK's
// default configuration chain.
type Config struct {
	Bucket      string
	Prefix      string        // Optional object name prefix, without leading or trailing slashes.
	Endpoint    string        // Optional HTTPS endpoint for S3-compatible stores.
	PathStyle   bool          // Address objects as https://host/bucket/key.
	FillTimeout time.Duration // Bounds each whole transfer.
}

// Store reads and writes digest-named objects in one bucket.
type Store struct {
	client        *s3.Client
	bucket        string
	prefix        string
	fillTimeout   time.Duration
	headerTimeout time.Duration
}

// Open loads the AWS SDK's default configuration and returns a Store. It fails
// when no region resolves, rather than guessing one. Errors omit the SDK's
// cause, which can name local configuration files.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	awsConfig, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, errAWSConfig
	}
	if awsConfig.Region == "" {
		return nil, errNoRegion
	}

	return newStore(s3.NewFromConfig(awsConfig, clientOptions(cfg)), cfg), nil
}

// clientOptions applies the Store's addressing, redirect, and checksum policy.
// Only Config.Endpoint selects a custom endpoint. Endpoints from
// AWS_ENDPOINT_URL or shared config are cleared, because they bypass the HTTPS
// check on the setting. Redirects aren't followed, for the same reason.
// Checksums are sent and validated only when an operation requires them,
// because some S3-compatible stores reject the SDK's default checksums.
func clientOptions(cfg Config) func(*s3.Options) {
	return func(o *s3.Options) {
		o.BaseEndpoint = nil
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = cfg.PathStyle
		o.HTTPClient = withoutRedirects(o.HTTPClient)
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	}
}

// withoutRedirects copies the SDK's HTTP client so it returns redirects
// instead of following them. The SDK follows 307 and 308 redirects, even from
// HTTPS to HTTP, and keeps signed headers when the host stays the same.
func withoutRedirects(c aws.HTTPClient) aws.HTTPClient {
	if buildable, ok := c.(*awshttp.BuildableClient); ok {
		c = buildable.Freeze()
	}

	client := *c.(*http.Client)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client
}

func newStore(client *s3.Client, cfg Config) *Store {
	return &Store{
		client:        client,
		bucket:        cfg.Bucket,
		prefix:        strings.Trim(cfg.Prefix, "/"),
		fillTimeout:   cfg.FillTimeout,
		headerTimeout: headerTimeout,
	}
}

// Fetch opens the object for meta.Digest. Call it only after upstream approved
// the exact request, with metadata it validated. The body is verified against
// meta and the whole transfer is bounded by the fill timeout. A missing object
// returns cache.ErrMiss, and a canceled ctx returns its error. Any other
// failure, including no response headers within the header timeout, wraps
// errUnavailable. The caller owns and must close the returned body.
func (s *Store) Fetch(ctx context.Context, meta cache.Metadata) (io.ReadCloser, error) {
	transfer, cancel := context.WithTimeout(ctx, s.fillTimeout)
	headers := time.AfterFunc(s.headerTimeout, cancel)
	output, err := s.client.GetObject(transfer, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.objectKey(meta.Digest)),
	})
	// A timer that fired as the response arrived still rejects it. Refusing a
	// late answer is the safe direction, because origin is still available.
	answered := headers.Stop()
	if err != nil {
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Only a missing key is a miss. A missing bucket also answers 404,
		// and must look like a fault rather than a cold bucket.
		var missing *types.NoSuchKey
		if answered && errors.As(err, &missing) {
			return nil, cache.ErrMiss
		}
		return nil, fmt.Errorf("%w: %w", errUnavailable, err)
	}

	// Validate before accepting, while the caller can still use origin.
	if !answered || output.ContentLength == nil || *output.ContentLength != meta.Size {
		output.Body.Close()
		cancel()
		return nil, fmt.Errorf("%w: late or mismatched response headers", errUnavailable)
	}

	return &fetchedBody{ReadCloser: cache.VerifyBody(transfer, output.Body, meta, nil), cancel: cancel}, nil
}

// objectKey names a digest's object, such as "prefix/sha256/<hex>".
func (s *Store) objectKey(digest string) string {
	name := strings.Replace(digest, ":", "/", 1)
	if s.prefix == "" {
		return name
	}
	return s.prefix + "/" + name
}

// fetchedBody releases the transfer's deadline when the caller closes it.
type fetchedBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *fetchedBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

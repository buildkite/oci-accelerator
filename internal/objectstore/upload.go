package objectstore

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/buildkite/oci-accelerator/internal/cache"
)

// Built-in upload limits. A single PutObject stores at most 5 GiB.
const (
	uploadWorkers       = 4
	uploadQueueSize     = 256
	maxUploadObjectSize = 5 << 30
)

// UploadOutcomes lists every upload outcome, in the order metrics report them.
var UploadOutcomes = []string{"uploaded", "exists", "oversized", "dropped", "evicted", "failed", "canceled"}

// UploadStats is a point-in-time snapshot of an Uploader's counters.
type UploadStats struct {
	Outcomes map[string]uint64 // Upload decisions, keyed by UploadOutcomes.
	Bytes    uint64            // Bytes sent in completed PUTs.
	Queued   int               // Uploads waiting for a worker.
}

// Uploader copies committed cache entries to the bucket in the background.
// Each upload reopens the entry through open, checks whether the object
// exists, and stores it only when it's missing. Enqueue never blocks: a full
// queue drops the upload.
type Uploader struct {
	store         *Store
	open          func(context.Context, cache.Metadata) (io.ReadSeekCloser, error)
	maxObjectSize int64

	queue   chan cache.Metadata
	ctx     context.Context
	cancel  context.CancelFunc
	workers sync.WaitGroup

	mu       sync.Mutex // guards closed, outcomes, and bytes.
	closed   bool
	outcomes map[string]uint64
	bytes    uint64
}

// NewUploader starts the upload workers. open must return a reader for a
// committed entry, or an error once the entry is gone. Close stops them.
func NewUploader(store *Store, open func(context.Context, cache.Metadata) (io.ReadSeekCloser, error)) *Uploader {
	ctx, cancel := context.WithCancel(context.Background())
	u := &Uploader{
		store:         store,
		open:          open,
		maxObjectSize: maxUploadObjectSize,
		queue:         make(chan cache.Metadata, uploadQueueSize),
		ctx:           ctx,
		cancel:        cancel,
		outcomes:      map[string]uint64{},
	}

	for range uploadWorkers {
		u.workers.Add(1)
		go u.work()
	}
	return u
}

// Enqueue schedules an upload of a committed entry. Call it only for entries
// that didn't come from the bucket.
func (u *Uploader) Enqueue(meta cache.Metadata) {
	if meta.Size > u.maxObjectSize {
		u.record("oversized", 0)
		return
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		u.outcomes["dropped"]++
		return
	}
	select {
	case u.queue <- meta:
	default:
		u.outcomes["dropped"]++
	}
}

// Close drops queued uploads, cancels running ones, and waits for the workers.
// Call it before closing the cache that open reads from.
func (u *Uploader) Close() {
	u.mu.Lock()
	if !u.closed {
		u.closed = true
		u.cancel()
		close(u.queue)
	}
	u.mu.Unlock()

	u.workers.Wait()
}

// Stats returns a snapshot of the upload counters.
func (u *Uploader) Stats() UploadStats {
	u.mu.Lock()
	defer u.mu.Unlock()

	outcomes := make(map[string]uint64, len(UploadOutcomes))
	for _, outcome := range UploadOutcomes {
		outcomes[outcome] = u.outcomes[outcome]
	}
	return UploadStats{Outcomes: outcomes, Bytes: u.bytes, Queued: len(u.queue)}
}

func (u *Uploader) work() {
	defer u.workers.Done()

	for meta := range u.queue {
		if u.ctx.Err() != nil {
			u.record("dropped", 0)
			continue
		}
		u.upload(meta)
	}
}

func (u *Uploader) upload(meta cache.Metadata) {
	body, err := u.open(u.ctx, meta)
	if err != nil {
		u.record(u.outcome("evicted"), 0)
		return
	}
	defer body.Close()

	exists, err := u.store.exists(u.ctx, meta.Digest)
	switch {
	case err != nil:
		u.record(u.outcome("failed"), 0)
	case exists:
		u.record("exists", 0)
	case u.store.put(u.ctx, meta, body) != nil:
		u.record(u.outcome("failed"), 0)
	default:
		u.record("uploaded", uint64(meta.Size))
	}
}

// outcome reports a failure as canceled once Close has stopped the uploads.
func (u *Uploader) outcome(failure string) string {
	if u.ctx.Err() != nil {
		return "canceled"
	}
	return failure
}

func (u *Uploader) record(outcome string, bytes uint64) {
	u.mu.Lock()
	u.outcomes[outcome]++
	u.bytes += bytes
	u.mu.Unlock()
}

// exists reports whether the bucket holds the object for digest. It shares
// Fetch's header limit, and any answer other than found or NotFound is an error,
// so a slow bucket or a missing permission gets no PUT. A HEAD response has no
// body, so a missing bucket looks like a missing object, and its PUT fails.
func (s *Store) exists(ctx context.Context, digest string) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	headers := time.AfterFunc(s.headerTimeout, cancel)
	defer headers.Stop()

	_, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.objectKey(digest)),
	})
	var missing *types.NotFound
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &missing) && ctx.Err() == nil:
		return false, nil
	default:
		return false, err
	}
}

// put stores a committed entry's verified bytes, bounded by the fill timeout.
// A PUT that doesn't finish leaves no object.
func (s *Store) put(ctx context.Context, meta cache.Metadata, body io.ReadSeeker) error {
	ctx, cancel := context.WithTimeout(ctx, s.fillTimeout)
	defer cancel()

	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(s.objectKey(meta.Digest)),
		Body:          body,
		ContentLength: aws.Int64(meta.Size),
		ContentType:   aws.String("application/octet-stream"),
	})
	return err
}

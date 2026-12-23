package objectstore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildkite/oci-accelerator/internal/cache"
)

func TestUploaderStoresOnlyMissingObjects(t *testing.T) {
	meta := testMeta("layer bytes")
	wantPath := "/layers/team/sha256/" + strings.TrimPrefix(meta.Digest, "sha256:")

	for _, tc := range []struct {
		name, outcome string
		exists        bool
		wantPuts      int32
		wantOpens     int32
	}{
		{name: "missing", outcome: "uploaded", wantPuts: 1, wantOpens: 1},
		// An object already in the bucket doesn't pin its cache entry.
		{name: "exists", outcome: "exists", exists: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := &fakeBucket{objects: map[string]string{}}
			if tc.exists {
				bucket.objects[wantPath] = "layer bytes"
			}

			store := testStore(t, Config{Prefix: "team"}, bucket.serve)
			var opened, closed atomic.Int32
			uploader := NewUploader(store, countingOpen("layer bytes", &opened, &closed))
			defer uploader.Close()

			uploader.Enqueue(meta)
			stats := awaitUploads(t, uploader, 1)
			uploader.Close()

			if opened.Load() != tc.wantOpens || closed.Load() != tc.wantOpens {
				t.Errorf("entries opened %d, closed %d", opened.Load(), closed.Load())
			}

			if stats.Outcomes[tc.outcome] != 1 || bucket.puts.Load() != tc.wantPuts || bucket.objects[wantPath] != "layer bytes" {
				t.Fatalf("stats=%+v puts=%d objects=%v", stats, bucket.puts.Load(), bucket.objects)
			}

			wantBytes := uint64(0)
			if tc.wantPuts == 1 {
				wantBytes = uint64(meta.Size)
				assertPlainPut(t, bucket.putHeader, meta.Size)
			}
			if stats.Bytes != wantBytes {
				t.Errorf("uploaded bytes = %d, want %d", stats.Bytes, wantBytes)
			}
		})
	}
}

func TestUploaderSkipsWhatItCantUpload(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		open          func(context.Context, cache.Metadata) (io.ReadSeekCloser, error)
		head          int
		slow          bool
		size          int64
		wantRequests  int32
	}{
		{name: "oversized", outcome: "oversized", open: openString("layer bytes"), size: maxUploadObjectSize + 1},
		{name: "evicted at size limit", outcome: "evicted", size: maxUploadObjectSize, wantRequests: 1, open: func(context.Context, cache.Metadata) (io.ReadSeekCloser, error) {
			return nil, cache.ErrMiss
		}},
		// A HEAD that S3 refuses or doesn't answer in time must not lead to a PUT.
		{name: "forbidden", outcome: "failed", open: openString("layer bytes"), head: http.StatusForbidden, wantRequests: 1},
		{name: "slow head", outcome: "failed", open: openString("layer bytes"), slow: true, wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := &fakeBucket{objects: map[string]string{}, headStatus: tc.head}
			if tc.slow {
				release := make(chan struct{})
				t.Cleanup(func() { close(release) })
				bucket.block = release
			}

			store := testStore(t, Config{}, bucket.serve)
			store.headerTimeout = 50 * time.Millisecond
			uploader := NewUploader(store, tc.open)
			defer uploader.Close()

			meta := testMeta("layer bytes")
			if tc.size != 0 {
				meta.Size = tc.size
			}

			uploader.Enqueue(meta)
			stats := awaitUploads(t, uploader, 1)

			if stats.Outcomes[tc.outcome] != 1 || bucket.requests.Load() != tc.wantRequests || bucket.puts.Load() != 0 {
				t.Fatalf("stats=%+v requests=%d puts=%d", stats, bucket.requests.Load(), bucket.puts.Load())
			}
		})
	}
}

func TestUploaderDropsWorkWhenFull(t *testing.T) {
	release := make(chan struct{})
	bucket := &fakeBucket{objects: map[string]string{}, block: release}
	store := testStore(t, Config{}, bucket.serve)
	uploader := NewUploader(store, openString("layer bytes"))
	defer uploader.Close()
	defer close(release)

	// Fill every worker, wait until each is blocked, then fill the queue.
	for range uploadWorkers {
		uploader.Enqueue(testMeta("layer bytes"))
	}
	awaitCondition(t, func() bool { return bucket.requests.Load() == uploadWorkers })
	for range uploadQueueSize + 1 {
		uploader.Enqueue(testMeta("layer bytes"))
	}

	stats := uploader.Stats()
	if stats.Outcomes["dropped"] != 1 || stats.Queued != uploadQueueSize {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestUploaderCloseCancelsRunningAndDropsQueuedUploads(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	bucket := &fakeBucket{objects: map[string]string{}, blockPut: block}
	store := testStore(t, Config{}, bucket.serve)
	var opened, closed atomic.Int32
	uploader := NewUploader(store, countingOpen("layer bytes", &opened, &closed))

	for range uploadWorkers + 2 {
		uploader.Enqueue(testMeta("layer bytes"))
	}
	awaitCondition(t, func() bool { return bucket.puts.Load() == uploadWorkers })
	uploader.Close()
	uploader.Enqueue(testMeta("layer bytes"))

	stats := uploader.Stats()
	if stats.Outcomes["canceled"] != uploadWorkers || stats.Outcomes["dropped"] != 3 || stats.Outcomes["uploaded"] != 0 || len(bucket.objects) != 0 {
		t.Fatalf("stats=%+v objects=%v", stats, bucket.objects)
	}
	// Every pinned entry is released before Close returns.
	if opened.Load() != uploadWorkers || closed.Load() != uploadWorkers {
		t.Errorf("entries opened %d, closed %d", opened.Load(), closed.Load())
	}
}

// fakeBucket answers HEAD and PUT for one in-memory bucket. A PUT stores its
// body only once fully read, like S3.
type fakeBucket struct {
	mu         sync.Mutex
	objects    map[string]string
	headStatus int
	block      <-chan struct{} // delays every request until closed.
	blockPut   <-chan struct{} // delays PUTs until closed or canceled.
	requests   atomic.Int32
	puts       atomic.Int32
	putHeader  http.Header
}

func (b *fakeBucket) serve(w http.ResponseWriter, r *http.Request) {
	b.requests.Add(1)
	if b.block != nil {
		select {
		case <-b.block:
		case <-r.Context().Done():
			return
		}
	}

	switch r.Method {
	case http.MethodHead:
		b.mu.Lock()
		_, ok := b.objects[r.URL.Path]
		b.mu.Unlock()
		switch {
		case b.headStatus != 0:
			w.WriteHeader(b.headStatus)
		case ok:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}

	case http.MethodPut:
		b.puts.Add(1)
		if b.blockPut != nil {
			select {
			case <-b.blockPut:
			case <-r.Context().Done():
				return
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		b.mu.Lock()
		b.objects[r.URL.Path] = string(body)
		b.putHeader = r.Header.Clone()
		b.mu.Unlock()
		w.WriteHeader(http.StatusOK)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// assertPlainPut requires a single signed request body with no checksum
// trailer, which S3-compatible stores may not support.
func assertPlainPut(t *testing.T, h http.Header, size int64) {
	t.Helper()
	if h.Get("Content-Length") != strconv.FormatInt(size, 10) || h.Get("Content-Encoding") != "" || h.Get("X-Amz-Trailer") != "" {
		t.Errorf("PUT headers = %v", h)
	}
	for name := range h {
		if strings.HasPrefix(name, "X-Amz-Checksum-") {
			t.Errorf("PUT sent %s", name)
		}
	}
	if !strings.HasPrefix(h.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		t.Errorf("PUT is not SigV4 signed: %q", h.Get("Authorization"))
	}
}

func openString(body string) func(context.Context, cache.Metadata) (io.ReadSeekCloser, error) {
	return func(context.Context, cache.Metadata) (io.ReadSeekCloser, error) {
		return nopSeekCloser{strings.NewReader(body)}, nil
	}
}

type nopSeekCloser struct{ io.ReadSeeker }

func (nopSeekCloser) Close() error { return nil }

// countingOpen counts the entries it opens and the readers callers close.
func countingOpen(body string, opened, closed *atomic.Int32) func(context.Context, cache.Metadata) (io.ReadSeekCloser, error) {
	return func(context.Context, cache.Metadata) (io.ReadSeekCloser, error) {
		opened.Add(1)
		return &countedCloser{ReadSeeker: strings.NewReader(body), closed: closed}, nil
	}
}

type countedCloser struct {
	io.ReadSeeker
	closed *atomic.Int32
}

func (c *countedCloser) Close() error {
	c.closed.Add(1)
	return nil
}

// awaitUploads waits until n uploads have an outcome.
func awaitUploads(t *testing.T, u *Uploader, n uint64) UploadStats {
	t.Helper()
	var stats UploadStats
	awaitCondition(t, func() bool {
		stats = u.Stats()
		var total uint64
		for _, count := range stats.Outcomes {
			total += count
		}
		return total == n
	})
	return stats
}

func awaitCondition(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal(errors.New("condition not reached"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

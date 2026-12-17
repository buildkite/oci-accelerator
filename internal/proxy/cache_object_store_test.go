package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildkite/oci-accelerator/internal/cache"
	"github.com/buildkite/oci-accelerator/internal/objectstore"
)

func TestObjectStoreFillRequiresOriginApprovalAndThenServesLocally(t *testing.T) {
	const content = "authorized object store bytes"
	objects, requests := testBucket(t, content)
	var gets atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first := gets.Add(1) == 1
		if r.Header.Get("Authorization") != "Bearer allowed" {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}

		blobHeaders(w, content)
		if first {
			io.WriteString(w, content)
		} else {
			// An origin fallback must be distinguishable from either hit.
			io.WriteString(w, strings.Repeat("x", len(content)))
		}
	}))
	t.Cleanup(origin.Close)

	seed, writer := cacheFixture(t, origin, 1<<20, nil)
	seed.SetObjectStoreFetcher(objects.Fetch)
	uploads := objectstore.NewUploader(objects, func(ctx context.Context, meta cache.Metadata) (io.ReadSeekCloser, error) {
		return seed.cache.Get(ctx, meta)
	})
	t.Cleanup(uploads.Close)
	seed.SetObjectStoreUploader(uploads.Enqueue, uploads.Stats)

	resp, got := getBlob(t, writer, origin.URL+blobURL(content), "Bearer allowed")
	if resp.StatusCode != 200 || got != content {
		t.Fatalf("cold delivery = %d %q", resp.StatusCode, got)
	}
	awaitNoActiveRequests(t, seed)
	if !waitUntil(waitTestTimeout, func() bool { return uploads.Stats().Outcomes["uploaded"] == 1 }) {
		t.Fatalf("upload = %+v", uploads.Stats())
	}
	misses := seed.metrics.snapshot().s3["miss"]
	if seed.cache.Stats().Entries != 1 || misses != 1 || requests() != "GET HEAD PUT" {
		t.Fatalf("cold cache = %+v, S3 misses = %d, bucket requests = %s", seed.cache.Stats(), misses, requests())
	}

	// Start with a fresh disk cache and the same bucket.
	p, client := cacheFixture(t, origin, 1<<20, nil)
	p.SetObjectStoreFetcher(objects.Fetch)

	for i := 1; i <= 2; i++ {
		resp, got := getBlob(t, client, origin.URL+blobURL(content), "Bearer allowed")
		if resp.StatusCode != 200 || got != content {
			t.Fatalf("delivery %d = %d %q", i, resp.StatusCode, got)
		}
		awaitNoActiveRequests(t, p)
	}

	resp, got = getBlob(t, client, origin.URL+blobURL(content), "Bearer denied")
	if resp.StatusCode != 401 || got != "denied\n" {
		t.Fatalf("denial = %d %q", resp.StatusCode, got)
	}
	awaitNoActiveRequests(t, p)

	m := p.metrics.snapshot()
	if gets.Load() != 4 || requests() != "GET HEAD PUT GET" || m.s3["hit"] != 1 || m.s3Bytes != uint64(len(content)) ||
		m.servedEntries["s3"] != 1 || m.servedEntries["cache"] != 1 || m.upstreamBytes != uint64(len("denied\n")) || p.cache.Stats().Entries != 1 {
		t.Fatalf("origin=%d s3=%s metrics=%+v store=%+v", gets.Load(), requests(), m, p.cache.Stats())
	}
}

func testBucket(t *testing.T, content string) (*objectstore.Store, func() string) {
	t.Helper()
	key := fmt.Sprintf("/layers/ci/sha256/%x", sha256.Sum256([]byte(content)))
	var mu sync.Mutex
	var methods []string
	var stored []byte
	bucket := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != key {
			t.Errorf("bucket path = %q, want %q", r.URL.Path, key)
		}

		mu.Lock()
		defer mu.Unlock()
		methods = append(methods, r.Method)
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != content {
				t.Errorf("PUT body = %q, error %v", data, err)
			}
			stored = data
		case http.MethodGet, http.MethodHead:
			if stored == nil {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
				return
			}
			w.Write(stored)
		}
	}))
	t.Cleanup(bucket.Close)

	dir := t.TempDir()
	bundle := filepath.Join(dir, "ca.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: bucket.Certificate().Raw})
	if err := os.WriteFile(bundle, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CA_BUNDLE", bundle)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_REGION", "us-west-2")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")

	store, err := objectstore.Open(t.Context(), objectstore.Config{Bucket: "layers", Prefix: "ci", Endpoint: bucket.URL, FillTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return store, func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(methods, " ")
	}
}

func TestObjectStoreMissOrFailureUsesApprovedOriginBody(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		err           error
	}{
		{name: "missing", outcome: "miss", err: cache.ErrMiss},
		{name: "unavailable", outcome: "unavailable", err: errors.New("object store unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const content = "origin fallback bytes"
			var gets atomic.Int32
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gets.Add(1)
				blobHeaders(w, content)
				io.WriteString(w, content)
			}))
			defer origin.Close()
			p, client := cacheFixture(t, origin, 1<<20, nil)
			objects := &remoteBodyStub{err: tc.err}
			p.SetObjectStoreFetcher(objects.fetch)

			resp, got := getBlob(t, client, origin.URL+blobURL(content), "Bearer allowed")
			awaitNoActiveRequests(t, p)
			m := p.metrics.snapshot()
			if resp.StatusCode != 200 || got != content || gets.Load() != 1 || objects.requests.Load() != 1 ||
				m.s3[tc.outcome] != 1 || m.s3Bytes != 0 || m.servedEntries["origin"] != 1 || p.cache.Stats().Entries != 1 {
				t.Fatalf("response=%d %q origin=%d s3=%d metrics=%+v", resp.StatusCode, got, gets.Load(), objects.requests.Load(), m)
			}
		})
	}
}

func TestObjectStoreIsTriedOnlyWhenNoPeerServes(t *testing.T) {
	for _, peerServes := range []bool{true, false} {
		t.Run(map[bool]string{true: "peer hit", false: "peer unavailable"}[peerServes], func(t *testing.T) {
			const content = "bytes held by peer and bucket"
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				blobHeaders(w, content)
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer origin.Close()
			p, client := cacheFixture(t, origin, 1<<20, nil)
			peer := &remoteBodyStub{content: content}
			if !peerServes {
				peer.err = errors.New("no live hint")
			}
			objects := &remoteBodyStub{content: content}
			p.SetPeerFetcher(peer.fetch)
			p.SetObjectStoreFetcher(objects.fetch)

			resp, got := getBlob(t, client, origin.URL+blobURL(content), "Bearer allowed")
			awaitNoActiveRequests(t, p)
			m := p.metrics.snapshot()
			wantSource, wantObjects := "peer", int32(0)
			if !peerServes {
				wantSource, wantObjects = "s3", 1
			}
			wantPeerOutcome := map[bool]string{true: "hit", false: "unavailable"}[peerServes]
			if resp.StatusCode != 200 || got != content || peer.requests.Load() != 1 || objects.requests.Load() != wantObjects || m.servedEntries[wantSource] != 1 || m.peers[wantPeerOutcome] != 1 {
				t.Fatalf("response=%d %q peer=%d s3=%d metrics=%+v", resp.StatusCode, got, peer.requests.Load(), objects.requests.Load(), m)
			}
		})
	}
}

// S3 objects are named by digest alone, so a repository grant must never reach
// them without upstream approval of the exact request.
func TestRepositoryGrantStillAuthorizesObjectStoreMissUpstream(t *testing.T) {
	const seed = "local approval"
	const content = "only stored in the bucket"
	var gets atomic.Int32
	var denied atomic.Bool
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		if denied.Load() {
			http.Error(w, "denied", http.StatusNotFound)
			return
		}
		body := content
		if r.URL.Path == blobURL(seed) {
			body = seed
		}
		blobHeaders(w, body)
		io.WriteString(w, body)
	}))
	defer origin.Close()
	p, client := cacheFixture(t, origin, 1<<20, nil)
	p.authorization = newAuthorizationCache(time.Minute, time.Minute, 100)
	resp, body := getBlob(t, client, origin.URL+blobURL(seed), "Bearer reader")
	if resp.StatusCode != 200 || body != seed {
		t.Fatalf("initial approval = %d %q", resp.StatusCode, body)
	}

	objects := &remoteBodyStub{content: content}
	p.SetObjectStoreFetcher(objects.fetch)
	denied.Store(true)
	// The repository grant is live: a local hit needs no upstream request.
	resp, body = getBlob(t, client, origin.URL+blobURL(seed), "Bearer reader")
	if resp.StatusCode != 200 || body != seed || gets.Load() != 1 {
		t.Fatalf("grant hit = %d %q, origin=%d", resp.StatusCode, body, gets.Load())
	}

	// The live grant covers this repository, but the digest isn't cached
	// locally. Upstream must still be asked, and its denial must win.
	resp, body = getBlob(t, client, origin.URL+blobURL(content), "Bearer reader")
	if resp.StatusCode != 404 || body != "denied\n" || gets.Load() != 2 || objects.requests.Load() != 0 {
		t.Fatalf("grant miss = %d %q, origin=%d s3=%d", resp.StatusCode, body, gets.Load(), objects.requests.Load())
	}

	denied.Store(false)
	resp, body = getBlob(t, client, origin.URL+blobURL(content), "Bearer reader")
	if resp.StatusCode != 200 || body != content || gets.Load() != 3 || objects.requests.Load() != 1 {
		t.Fatalf("approved miss = %d %q, origin=%d s3=%d", resp.StatusCode, body, gets.Load(), objects.requests.Load())
	}
	awaitNoActiveRequests(t, p)

	// A grant whose local entry is found but can't be read must also go
	// upstream rather than fall back to the bucket.
	request, _ := http.NewRequest(http.MethodGet, origin.URL+blobURL(content), nil)
	meta, ok := objectMetadata(request, &http.Response{StatusCode: 200, ContentLength: int64(len(content)), Header: http.Header{"Content-Type": {"application/octet-stream"}}})
	if !ok {
		t.Fatal("content is not cacheable")
	}
	if err := os.Remove(filepath.Join(p.cfg.Cache.Dir, meta.Key, "body")); err != nil {
		t.Fatal(err)
	}
	denied.Store(true)
	resp, body = getBlob(t, client, origin.URL+blobURL(content), "Bearer reader")
	if resp.StatusCode != 404 || body != "denied\n" || gets.Load() != 4 || objects.requests.Load() != 1 {
		t.Fatalf("unreadable grant entry = %d %q, origin=%d s3=%d", resp.StatusCode, body, gets.Load(), objects.requests.Load())
	}
}

func TestObjectStoreRangeFillCountsObjectStoreBytes(t *testing.T) {
	const content = "0123456789abcdef"
	var gets atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		blobHeaders(w, content)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer origin.Close()
	p, client := cacheFixture(t, origin, 1<<20, nil)
	objects := &remoteBodyStub{content: content}
	p.SetObjectStoreFetcher(objects.fetch)

	resp, got := requestRange(t, client, origin.URL+blobURL(content), "range", "bytes=1-3")
	if resp.StatusCode != http.StatusPartialContent || got != "123" {
		t.Fatalf("cold range = %d %q", resp.StatusCode, got)
	}
	waitForFills(t, p, 0)
	shutdown(t, p)

	// The detached fill reports the bytes it read from S3 when it finishes.
	m := p.metrics.snapshot()
	if gets.Load() != 1 || objects.requests.Load() != 1 || m.s3Bytes != uint64(len(content)) || m.upstreamBytes != 0 || p.cache.Stats().Entries != 1 {
		t.Fatalf("origin=%d s3=%d metrics=%+v store=%+v", gets.Load(), objects.requests.Load(), m, p.cache.Stats())
	}
}

func TestRemoteBodyForwardsOnlyRegistryEarlyHints(t *testing.T) {
	const content = "remote layer"
	server := func(source, body string) *httptest.Server {
		s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Source", source)
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del("X-Source")
			blobHeaders(w, body)
			io.WriteString(w, body)
		}))
		t.Cleanup(s.Close)
		return s
	}

	origin := server("registry", "origin layer")
	remote := server("remote", content)
	fetch := func(ctx context.Context, _ cache.Metadata) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, remote.URL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := remote.Client().Do(req)
		if err != nil {
			return nil, err
		}
		return resp.Body, nil
	}

	for _, source := range []string{"peer", "s3"} {
		t.Run(source, func(t *testing.T) {
			p, client := cacheFixture(t, origin, 1<<20, nil)
			if source == "peer" {
				p.SetPeerFetcher(fetch)
			} else {
				p.SetObjectStoreFetcher(fetch)
			}

			var hints []string
			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
					hints = append(hints, fmt.Sprintf("%d %s", code, h.Get("X-Source")))
					return nil
				},
			})
			resp, got, err := waitRequest(t, client, origin.URL+blobURL(content), "Bearer allowed", "", ctx)
			if err != nil || resp.StatusCode != http.StatusOK || string(got) != content {
				t.Fatalf("response = %v %q, error %v", resp, got, err)
			}
			if len(hints) != 1 || hints[0] != "103 registry" {
				t.Fatalf("informational responses = %q, want only 103 registry", hints)
			}
		})
	}
}

func TestRemoteBodyDoesNotBlameObjectStoreForCancellation(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()

	calls := 0
	tr := registryTransport{fetchObjectStore: func(fetch context.Context, _ cache.Metadata) (io.ReadCloser, error) {
		calls++
		if got, ok := fetch.Deadline(); !ok || !got.Equal(deadline) {
			t.Errorf("fetch deadline = %v, want %v", got, deadline)
		}
		cancel()
		if fetch.Err() != context.Canceled {
			t.Error("fetch did not inherit cancellation")
		}
		return nil, fetch.Err()
	}}

	// Cancel during the first lookup, then try again after cancellation.
	for range 2 {
		stats := &requestStats{}
		if body := tr.remoteBody(ctx, cache.Metadata{}, stats); body != nil || stats.s3 != "" || calls != 1 {
			t.Fatalf("canceled fetch = %v, outcome %q, calls %d", body, stats.s3, calls)
		}
	}
}

// remoteBodyStub serves content through the shared body verifier, or fails
// with err. It stands in for a peer or the S3 client.
type remoteBodyStub struct {
	content  string
	err      error
	requests atomic.Int32
}

func (s *remoteBodyStub) fetch(ctx context.Context, meta cache.Metadata) (io.ReadCloser, error) {
	s.requests.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return cache.VerifyBody(ctx, io.NopCloser(strings.NewReader(s.content)), meta, nil), nil
}

func TestCommittedFillsQueueUploadsUnlessFromObjectStore(t *testing.T) {
	const content = "bytes worth sharing"
	for _, tc := range []struct {
		name        string
		source      string // origin, peer, or s3
		limit       int64
		rangeHeader string
		wantUploads int
	}{
		{name: "origin fill", source: "origin", limit: 1 << 20, wantUploads: 1},
		{name: "peer fill", source: "peer", limit: 1 << 20, wantUploads: 1},
		{name: "detached range fill", source: "origin", limit: 1 << 20, rangeHeader: "bytes=1-3", wantUploads: 1},
		{name: "s3 fill", source: "s3", limit: 1 << 20},
		// Without a verified local entry there is nothing to upload.
		{name: "uncached delivery", source: "origin", limit: 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				blobHeaders(w, content)
				io.WriteString(w, content)
			}))
			defer origin.Close()
			p, client := cacheFixture(t, origin, tc.limit, nil)
			switch tc.source {
			case "peer":
				p.SetPeerFetcher((&remoteBodyStub{content: content}).fetch)
			case "s3":
				p.SetObjectStoreFetcher((&remoteBodyStub{content: content}).fetch)
			}
			var mu sync.Mutex
			var uploads []cache.Metadata
			p.SetObjectStoreUploader(func(meta cache.Metadata) {
				mu.Lock()
				uploads = append(uploads, meta)
				mu.Unlock()
			}, nil)

			if tc.rangeHeader != "" {
				requestRange(t, client, origin.URL+blobURL(content), "range", tc.rangeHeader)
				waitForFills(t, p, 0)
			} else {
				getBlob(t, client, origin.URL+blobURL(content), "Bearer allowed")
			}
			awaitNoActiveRequests(t, p)
			shutdown(t, p)

			mu.Lock()
			defer mu.Unlock()
			if len(uploads) != tc.wantUploads {
				t.Fatalf("uploads = %+v, want %d", uploads, tc.wantUploads)
			}
			if tc.wantUploads == 1 && (uploads[0].Digest != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content))) || uploads[0].Size != int64(len(content))) {
				t.Fatalf("upload = %+v", uploads[0])
			}
		})
	}
}

func TestMetricsReportObjectStoreUploads(t *testing.T) {
	origin := httptest.NewTLSServer(http.NotFoundHandler())
	defer origin.Close()
	p, _ := cacheFixture(t, origin, 1<<20, nil)
	p.SetObjectStoreUploader(func(cache.Metadata) {}, func() objectstore.UploadStats {
		return objectstore.UploadStats{Outcomes: map[string]uint64{"uploaded": 3, "dropped": 1}, Bytes: 42, Queued: 2}
	})

	w := httptest.NewRecorder()
	p.MetricsHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, want := range []string{
		`oci_accelerator_s3_uploads_total{outcome="uploaded"} 3`,
		`oci_accelerator_s3_uploads_total{outcome="dropped"} 1`,
		`oci_accelerator_s3_uploads_total{outcome="canceled"} 0`,
		"oci_accelerator_s3_upload_bytes_total 42",
		"oci_accelerator_s3_upload_queue 2",
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("metrics lack %q", want)
		}
	}
}

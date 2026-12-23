package proxy

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/buildkite/oci-accelerator/internal/cache"
)

// resolveResponse meters the upstream body and returns one of three outcomes:
// 1. a response whose Body the caller must close (bypass, cache hit, or fill)
// 2. retry=true after the upstream body has been closed, so the caller must not touch it
// 3. an error if cancelled while waiting.
func (t registryTransport) resolveResponse(req *http.Request, resp *http.Response, permitted, mayWait bool, stats *requestStats) (*http.Response, bool, error) {
	// Meter every upstream byte read, whatever the outcome below.
	stream := &countedBody{ReadCloser: resp.Body, stats: stats}
	resp.Body = stream

	// Bypass when caching is off or this response isn't permitted to be cached.
	if t.cache == nil || !permitted {
		return resp, false, nil
	}

	// Derive the cache key. A response the store can't key is also a bypass.
	meta, ok := objectMetadata(req, resp)
	if !ok {
		// Diagnostics only: record when the response's Vary or Docker-Content-Digest
		// header is what would reject caching, so users can gauge cache-effectiveness
		// loss from CDN header conventions. Upper bound — other reasons (e.g.
		// Content-Encoding) may also apply — and it never changes the bypass decision.
		// Re-derives the digest from the request since meta is empty here.
		if object, eligible := immutableObjectRequest(req); eligible {
			if reason := cacheHeaderRejection(resp.Header, object.digest); reason == "vary" || reason == "digest_mismatch" {
				stats.reject = reason
			}
		}

		return resp, false, nil
	}

	// Serve from cache on a hit. Otherwise record the miss and fall through to fill.
	if body, err := t.cache.Get(req.Context(), meta); err == nil {
		stats.cache = "hit"
		resp.Body.Close()
		resp.Body = body
		return resp, false, nil
	} else {
		stats.cache = "miss"
	}

	// We already made our own authorized GET. If another request is already
	// filling this object, drop our body and wait for its fill instead of
	// downloading twice. Saves the download, not the GET.
	if mayWait && t.fillWaitTimeout > 0 {
		if completed, active := t.cache.Completion(meta); active {
			return t.waitForFill(req.Context(), resp, meta, completed, stats)
		}
	}

	// Don't start a fill if the client has already gone away.
	if req.Context().Err() != nil {
		return resp, false, nil
	}

	// Begin a new fill. If admission is refused, record why and still try
	// remote bytes below, streaming them without storing.
	fill, err := t.cache.Begin(meta)
	if err != nil {
		stats.fill = "bypass"
		var admission *cache.AdmissionError
		if errors.As(err, &admission) {
			stats.admission = admission.Reason.String()
		}
	}

	// Remote sources change only the body, never origin approval or headers.
	// Admit the fill first so concurrent requests can coalesce while remote
	// headers arrive. Even an object that cannot be stored can use remote bytes.
	if remote := t.remoteBody(req.Context(), meta, stats); remote != nil {
		stream.Close()
		stream = remote
		resp.Body = stream
	}

	if fill == nil {
		return resp, false, nil
	}

	// Share each committed fill through the bucket, unless it came from there.
	var committed func()
	if t.uploadObjectStore != nil && stats.source != objectStoreSource {
		committed = func() { t.uploadObjectStore(meta) }
	}

	if fetch, _ := req.Context().Value(rangeFetchKey{}).(*rangeFetch); fetch != nil {
		// Detach the fetch from client cancellation, but abort the fill if the client or fetch already went away.
		if !fetch.stopClient() || fetch.client.Err() != nil || fetch.ctx.Err() != nil {
			fill.Abort()
			stats.fill = "aborted"
			resp.Body.Close()
			return nil, false, context.Canceled
		}

		// Mark the fetch detached so the response path won't tie the body's close to fetch.finish.
		fetch.detached = true

		// Only the pump owns these mutable counters. Request metrics must not
		// race or double count a fill that outlives the response handler. The
		// copied source keeps remote bytes off the upstream counter.
		background := &requestStats{fill: "none", source: stats.source}
		stream.stats = background
		body := &fillingBody{ReadCloser: stream, fill: fill, ctx: req.Context(), stats: background, committed: committed}
		stats.fill = "background"

		// Hand the body to the background pump, returning its client-facing pipe as the response body.
		resp.Body = t.pumpRangeFill(fetch, body)

		return resp, false, nil
	}

	// Mirror the upstream stream into the fill as the client reads it.
	resp.Body = &fillingBody{ReadCloser: stream, fill: fill, ctx: req.Context(), stats: stats, committed: committed}
	return resp, false, nil
}

// waitForFill closes the upstream body and waits for an in-flight fill of the
// same object. On a hit it returns resp with a cache body. Otherwise it returns
// retry=true for a fresh GET, or an error on cancellation. Call only for an
// active fill with a positive timeout. The retry's new denials are relayed, and a
// full-GET fill is never handed to a waiter.
func (t registryTransport) waitForFill(ctx context.Context, resp *http.Response, meta cache.Metadata, completed <-chan struct{}, stats *requestStats) (*http.Response, bool, error) {
	// Drop the upstream stream because we're serving from the coalesced fill instead.
	resp.Body.Close()

	// Track the in-flight wait so metrics reflect concurrent coalescers.
	t.metrics.activeWaits.Inc()
	defer t.metrics.activeWaits.Dec()

	// Bound the wait so a stalled fill can't block this request indefinitely.
	timer := time.NewTimer(t.fillWaitTimeout)
	defer timer.Stop()

	select {
	// Fill finished: serve it from cache if the object is now present.
	case <-completed:
		stats.wait = "complete"
		if body, err := t.cache.Get(ctx, meta); err == nil {
			resp.Body = body
			stats.cache = "wait_hit"
			return resp, false, nil
		}

	// Client went away while waiting.
	case <-ctx.Done():
		stats.wait = "canceled"
		return nil, false, ctx.Err()

	// Waited long enough, so give up and fall back to a fresh upstream GET.
	case <-timer.C:
		stats.wait = "timeout"
	}

	// Completion or timeout can race cancellation. Do not request a new
	// upstream GET when cancellation is already observable.
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	// No cached body materialized, so signal the caller to retry with a fresh GET.
	stats.fallback = "retry"
	return nil, true, nil
}

// remoteBody tries a peer, then the object store, after upstream approved
// this request. It returns the first accepted body, or nil when the approved
// origin body should be used. Neither source runs on the grant path, because
// the object store names objects by digest alone.
func (t registryTransport) remoteBody(ctx context.Context, meta cache.Metadata, stats *requestStats) *countedBody {
	ctx = remoteFetchContext{ctx}

	if t.fetchPeer != nil {
		if body, err := t.fetchPeer(ctx, meta); err == nil {
			stats.peer = "hit"
			stats.source = peerSource
			return &countedBody{ReadCloser: body, stats: stats}
		}

		// A client that went away says nothing about the peer's health.
		if ctx.Err() != nil {
			return nil
		}
		stats.peer = "unavailable"
	} else if ctx.Err() != nil {
		return nil
	}

	if t.fetchObjectStore != nil {
		body, err := t.fetchObjectStore(ctx, meta)
		switch {
		case err == nil:
			stats.s3 = "hit"
			stats.source = objectStoreSource
			return &countedBody{ReadCloser: body, stats: stats}
		case ctx.Err() != nil:
			// A client that went away says nothing about the bucket's health.
		case errors.Is(err, cache.ErrMiss):
			stats.s3 = "miss"
		default:
			stats.s3 = "unavailable"
		}
	}

	return nil
}

// Keep cancellation and deadlines, but hide the reverse proxy's HTTP trace.
// Otherwise it forwards informational responses from peers and S3 to clients.
// Hiding Value also hides the standard library's cancel key, so each context
// derived from this one starts a goroutine to watch for cancellation. That
// costs a goroutine per derived context but doesn't leak, and is intentional.
type remoteFetchContext struct{ context.Context }

func (remoteFetchContext) Value(any) any { return nil }

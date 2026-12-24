package proxy

import (
	"fmt"
	"net/http"
	"runtime"
	runtimemetrics "runtime/metrics"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/buildkite/oci-accelerator/internal/cache"
	"github.com/buildkite/oci-accelerator/internal/objectstore"
)

const metricsNamespace = "oci_accelerator"

type metrics struct {
	registry                                                              *prometheus.Registry
	requests, statuses, cache, fills, waits, fallback, rejects, peers, s3 *prometheus.CounterVec
	servedBytes, servedEntries                                            *prometheus.CounterVec
	upstream, upstreamBytes, downstreamBytes, peerBytes, s3Bytes          prometheus.Counter
	duration                                                              prometheus.Histogram
	activeRequests, activeWaits                                           prometheus.Gauge
}

func newMetrics() *metrics {
	registry := prometheus.NewRegistry()
	factory := promauto.With(registry)

	vec := func(name, label, help string) *prometheus.CounterVec {
		return factory.NewCounterVec(prometheus.CounterOpts{Namespace: metricsNamespace, Name: name, Help: help}, []string{label})
	}
	counter := func(name, help string) prometheus.Counter {
		return factory.NewCounter(prometheus.CounterOpts{Namespace: metricsNamespace, Name: name, Help: help})
	}
	gauge := func(name, help string) prometheus.Gauge {
		return factory.NewGauge(prometheus.GaugeOpts{Namespace: metricsNamespace, Name: name, Help: help})
	}

	// Counters update independently, so a scrape can observe part of a request.
	m := &metrics{
		registry:        registry,
		requests:        vec("requests_total", "outcome", "Completed requests."),
		statuses:        vec("request_status_total", "class", "Responses by status class."),
		cache:           vec("cache_total", "outcome", "Cache lookups."),
		fills:           vec("fills_total", "outcome", "Cache fills by requests."),
		waits:           vec("waits_total", "outcome", "Waits for another request's fill."),
		fallback:        vec("fallbacks_total", "outcome", "Requests that fetched upstream again after a wait failed."),
		rejects:         vec("cache_rejections_total", "reason", "Responses not cached because of their headers."),
		peers:           vec("peer_fetches_total", "outcome", "Peer source selections."),
		s3:              vec("s3_fetches_total", "outcome", "S3 lookups."),
		servedBytes:     vec("served_bytes_total", "source", "Immutable-object 200 response body bytes written downstream, including interrupted transfers, by body source."),
		servedEntries:   vec("served_entries_total", "source", "Completed immutable-object 200 response deliveries, not unique objects, by body source."),
		upstream:        counter("upstream_get_attempts_total", "GET connection-acquisition attempts, including transport retries and DNS/dial/TLS failures before sending."),
		upstreamBytes:   counter("upstream_body_bytes_total", "Body bytes read from upstream registries."),
		downstreamBytes: counter("downstream_bytes_total", "Body bytes sent to clients."),
		peerBytes:       counter("peer_body_bytes_total", "Body bytes read from peers."),
		s3Bytes:         counter("s3_body_bytes_total", "Body bytes read from S3."),
		activeRequests:  gauge("active_requests", "Requests in progress."),
		activeWaits:     gauge("active_waits", "Requests waiting for another request's fill or mutable capture."),
		duration: factory.NewHistogram(prometheus.HistogramOpts{
			Namespace: metricsNamespace, Name: "request_duration_seconds", Help: "Request duration.",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 5},
		}),
	}

	// Start these series at zero. The optional peer and S3 sources appear on
	// first delivery.
	for _, source := range []string{"cache", "origin"} {
		m.servedBytes.WithLabelValues(source)
		m.servedEntries.WithLabelValues(source)
	}

	return m
}

type requestStats struct {
	cache, fill         string
	wait, fallback      string
	admission           string
	reject              string
	upstreamBytes       int64
	upstreamGetAttempts uint64
	peer                string
	peerBytes           int64
	s3                  string
	s3Bytes             int64
	source              bodySource
	// immutable marks the original request as a full immutable-object GET,
	// decided before hop-by-hop stripping so a bypassed Range or conditional
	// request that becomes a plain GET upstream stays out of served-source metrics.
	immutable bool
}

type statsKey struct{}

// MetricsHandler returns the Prometheus handler. The command serves it on a
// separate metrics listener, never on the proxy listener. A gather error drops
// only the affected series, so the rest of the scrape is still served.
func (p *Proxy) MetricsHandler() http.Handler {
	return promhttp.HandlerFor(p.metrics.registry, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError})
}

// proxyCollector reports values owned by the store, uploader, and runtime,
// reading each owner once per scrape so its samples are consistent.
type proxyCollector struct{ p *Proxy }

// Describe sends every series the collector can report, including the S3
// upload series that Collect sends only when an uploader is installed.
func (proxyCollector) Describe(out chan<- *prometheus.Desc) {
	for _, desc := range proxyDescs {
		out <- desc
	}
}

func (c proxyCollector) Collect(out chan<- prometheus.Metric) {
	const counter, gauge = prometheus.CounterValue, prometheus.GaugeValue
	emit := func(desc *prometheus.Desc, kind prometheus.ValueType, value float64, labels ...string) {
		out <- prometheus.MustNewConstMetric(desc, kind, value, labels...)
	}

	// Emit cache occupancy, fill, eviction, and admission statistics.
	cs := cacheStats(c.p)
	emit(cacheEntriesDesc, gauge, float64(cs.Entries))
	emit(cacheFillsDesc, gauge, float64(cs.Fills+cs.Pending))
	emit(cacheBytesDesc, gauge, float64(cs.Bytes))
	emit(cacheReservedBytesDesc, gauge, float64(cs.Reserved))
	emit(cacheReadersDesc, gauge, float64(cs.Readers))
	emit(cacheEvictionsDesc, counter, float64(cs.Evictions))
	emit(storeFillSuccessDesc, counter, float64(cs.FillSuccess))
	emit(storeFillFailureDesc, counter, float64(cs.FillFailure))
	emit(storeFillAbortDesc, counter, float64(cs.FillAbort))
	emit(storeFillExpiryDesc, counter, float64(cs.FillExpiry))

	for reason := cache.AdmissionReason(0); reason < cache.AdmissionReasonCount; reason++ {
		emit(cacheAdmissionsDesc, counter, float64(cs.Admissions[reason]), reason.String())
	}

	// Emit S3 upload counters when an uploader is installed.
	if c.p.uploadStats != nil {
		uploads := c.p.uploadStats()
		for _, outcome := range objectstore.UploadOutcomes {
			emit(s3UploadsDesc, counter, float64(uploads.Outcomes[outcome]), outcome)
		}
		emit(s3UploadBytesDesc, counter, float64(uploads.Bytes))
		emit(s3UploadQueueDesc, gauge, float64(uploads.Queued))
	}

	// Emit connection and process-level runtime gauges.
	emit(activeConnectionsDesc, gauge, float64(c.p.connectionCount()))
	emit(heapAllocBytesDesc, gauge, float64(heapAllocBytes()))
	emit(goroutinesDesc, gauge, float64(runtime.NumGoroutine()))
}

var (
	cacheEntriesDesc       = proxyDesc("cache_entries", "Entries in the cache.")
	cacheFillsDesc         = proxyDesc("cache_fills", "Fills in progress, including reservations still staging.")
	cacheBytesDesc         = proxyDesc("cache_bytes", "Bytes stored in the cache, excluding filesystem overhead.")
	cacheReservedBytesDesc = proxyDesc("cache_reserved_bytes", "Bytes reserved for fills in progress.")
	cacheReadersDesc       = proxyDesc("cache_readers", "Open readers of cached entries.")
	cacheEvictionsDesc     = proxyDesc("cache_evictions_total", "Entries evicted to stay within limits.")
	storeFillSuccessDesc   = proxyDesc("store_fill_success_total", "Fills committed to disk.")
	storeFillFailureDesc   = proxyDesc("store_fill_failure_total", "Fills that failed.")
	storeFillAbortDesc     = proxyDesc("store_fill_abort_total", "Fills abandoned before completion.")
	storeFillExpiryDesc    = proxyDesc("store_fill_expiry_total", "Fills that exceeded their time limit.")
	cacheAdmissionsDesc    = proxyDesc("cache_admissions_total", "Cache admission decisions.", "reason")
	s3UploadsDesc          = proxyDesc("s3_uploads_total", "Upload decisions.", "outcome")
	s3UploadBytesDesc      = proxyDesc("s3_upload_bytes_total", "Object bytes stored by completed PUTs, excluding retries.")
	s3UploadQueueDesc      = proxyDesc("s3_upload_queue", "Uploads waiting for a worker.")
	activeConnectionsDesc  = proxyDesc("active_connections", "Open client connections.")
	heapAllocBytesDesc     = proxyDesc("heap_alloc_bytes", "Go heap allocation, not RSS.")
	goroutinesDesc         = proxyDesc("goroutines", "Running goroutines.")

	proxyDescs = []*prometheus.Desc{
		cacheEntriesDesc, cacheFillsDesc, cacheBytesDesc, cacheReservedBytesDesc, cacheReadersDesc, cacheEvictionsDesc,
		storeFillSuccessDesc, storeFillFailureDesc, storeFillAbortDesc, storeFillExpiryDesc, cacheAdmissionsDesc,
		s3UploadsDesc, s3UploadBytesDesc, s3UploadQueueDesc,
		activeConnectionsDesc, heapAllocBytesDesc, goroutinesDesc,
	}
)

func proxyDesc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc(prometheus.BuildFQName(metricsNamespace, "", name), help, labels, nil)
}

func cacheStats(p *Proxy) cache.Stats {
	if p.cache == nil {
		return cache.Stats{}
	}
	return p.cache.Stats()
}

func (p *Proxy) connectionCount() int { p.mu.Lock(); defer p.mu.Unlock(); return len(p.conns) }

// heapAllocBytes returns the live heap-object bytes without stopping the world.
// Reading "/memory/classes/heap/objects:bytes" via runtime/metrics avoids the
// stop-the-world pause that runtime.ReadMemStats imposes on every scrape.
func heapAllocBytes() uint64 {
	samples := []runtimemetrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	runtimemetrics.Read(samples)
	if samples[0].Value.Kind() != runtimemetrics.KindUint64 {
		return 0
	}
	return samples[0].Value.Uint64()
}

func (m *metrics) finish(s *requestStats, outcome string, status int, d time.Duration, downstream int64) {
	m.requests.WithLabelValues(outcome).Inc()
	m.statuses.WithLabelValues(statusClass(status)).Inc()
	m.cache.WithLabelValues(s.cache).Inc()

	// Detached range fills report their outcome when their pump finishes.
	if s.fill != "none" && s.fill != "background" {
		m.fills.WithLabelValues(s.fill).Inc()
	}
	if s.wait != "" {
		m.waits.WithLabelValues(s.wait).Inc()
	}
	if s.fallback != "" {
		m.fallback.WithLabelValues(s.fallback).Inc()
	}
	if s.reject != "" {
		m.rejects.WithLabelValues(s.reject).Inc()
	}
	if s.peer != "" {
		m.peers.WithLabelValues(s.peer).Inc()
	}
	if s.s3 != "" {
		m.s3.WithLabelValues(s.s3).Inc()
	}

	m.upstreamBytes.Add(float64(s.upstreamBytes))
	m.peerBytes.Add(float64(s.peerBytes))
	m.s3Bytes.Add(float64(s.s3Bytes))
	m.downstreamBytes.Add(float64(downstream))

	// Scope by request shape and status, not storage admission, so uncached
	// origin responses still count. Grant hits record "hit".
	if s.immutable && status == http.StatusOK {
		source := "origin"
		switch {
		case s.cache == "hit" || s.cache == "wait_hit":
			source = "cache"
		case s.source == peerSource:
			source = "peer"
		case s.source == objectStoreSource:
			source = "s3"
		}
		m.servedBytes.WithLabelValues(source).Add(float64(downstream))
		if outcome == "complete" {
			m.servedEntries.WithLabelValues(source).Inc()
		}
	}

	m.duration.Observe(d.Seconds())

	// Drop the gauge last so zero means every finished request is fully recorded.
	// Detached range fills report separately.
	m.activeRequests.Dec()
}

func statusClass(status int) string {
	if status >= 100 && status < 600 {
		return fmt.Sprintf("%dxx", status/100)
	}
	return "other"
}

package observ

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/pascalinthecloud/terrastrata/internal/httpx"
)

// httpDurationBuckets must span two very different regimes on one histogram:
// fast cache hits (single-digit milliseconds) and slow cold fetches — a provider
// zip streamed from the upstream registry can take tens of seconds. Prometheus's
// DefBuckets top out at 10s, which collapses every slower request into +Inf and
// blinds the zip-route p95/p99. Extend the tail to 120s so that latency is
// actually measurable; the extra buckets are negligible on the fast routes.
var httpDurationBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 40, 80, 120,
}

// upstreamDurationBuckets reach further still, since one observation may cover
// the whole transfer of a large archive.
var upstreamDurationBuckets = []float64{
	0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 40, 80, 160, 320, 640,
}

// cacheDurationBuckets start low enough for a local file open.
var cacheDurationBuckets = []float64{
	0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30, 60, 300,
}

// Metrics holds terrastrata's Prometheus collectors and the registry they belong
// to. It satisfies mirror.Metrics, modules.Metrics, prewarm.Metrics,
// fetch.Metrics, cache.Metrics and cache.EvictorMetrics.
type Metrics struct {
	registry *prometheus.Registry

	buildInfo *prometheus.GaugeVec

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec
	httpBytes    *prometheus.CounterVec
	httpInFlight prometheus.Gauge

	cacheLookups   *prometheus.CounterVec
	versionsIndex  *prometheus.CounterVec
	moduleVersions *prometheus.CounterVec
	moduleDowns    *prometheus.CounterVec
	prewarm        *prometheus.CounterVec

	upstreamRequests *prometheus.CounterVec
	upstreamDuration *prometheus.HistogramVec
	upstreamBytes    *prometheus.CounterVec

	cacheOps       *prometheus.CounterVec
	cacheDuration  *prometheus.HistogramVec
	pendingUploads prometheus.Gauge
	cacheSize      prometheus.Gauge
	cacheBudget    prometheus.Gauge
	evictions      prometheus.Counter
	evictedBytes   prometheus.Counter
	integrityFail  prometheus.Counter
	unverified     prometheus.Counter
}

// NewMetrics creates and registers terrastrata's collectors on a private
// registry (plus standard Go/process collectors), avoiding global state.
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		registry: reg,
		buildInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "terrastrata_build_info",
			Help: "Always 1; the running build is in the labels.",
		}, []string{"version", "commit"}),
		cacheLookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_cache_lookups_total",
			Help: "Cache lookups by resource kind and result.",
		}, []string{"resource", "result"}),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_http_requests_total",
			Help: "HTTP requests by route and status code; code is \"aborted\" for a response cut off partway.",
		}, []string{"route", "code"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "terrastrata_http_request_duration_seconds",
			Help:    "HTTP request duration by route.",
			Buckets: httpDurationBuckets,
		}, []string{"route"}),
		httpBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_http_response_bytes_total",
			Help: "Response body bytes sent to clients by route.",
		}, []string{"route"}),
		httpInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "terrastrata_http_requests_in_flight",
			Help: "HTTP requests currently being served.",
		}),
		versionsIndex: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_versions_index_total",
			Help: "Versions-index requests by upstream registry and outcome (fresh, revalidated, coalesced, stale, not_found, canceled, error).",
		}, []string{"upstream", "outcome"}),
		moduleVersions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_module_versions_total",
			Help: "Module version-list requests by outcome (as for terrastrata_versions_index_total).",
		}, []string{"outcome"}),
		moduleDowns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_module_downloads_total",
			Help: "Module download resolutions by outcome (cached, bypass, not_found, canceled, error).",
		}, []string{"outcome"}),
		prewarm: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_prewarm_total",
			Help: "Startup pre-warm operations by resource and result.",
		}, []string{"resource", "result"}),
		upstreamRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_upstream_requests_total",
			Help: "Requests to upstream registries and archive hosts by registry, operation and outcome (ok, not_found, rate_limited, client_error, server_error, timeout, error). Retries count individually.",
		}, []string{"upstream", "operation", "outcome"}),
		upstreamDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "terrastrata_upstream_request_duration_seconds",
			Help:    "Duration of upstream requests by registry and operation; for archives, of the whole download.",
			Buckets: upstreamDurationBuckets,
		}, []string{"upstream", "operation"}),
		upstreamBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_upstream_received_bytes_total",
			Help: "Body bytes received from upstream by registry and operation.",
		}, []string{"upstream", "operation"}),
		cacheOps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "terrastrata_cache_operations_total",
			Help: "Operations on each cache layer (local, durable) by operation (get, put) and result (hit, miss, ok, error).",
		}, []string{"layer", "operation", "result"}),
		cacheDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "terrastrata_cache_operation_duration_seconds",
			Help:    "Duration of cache operations by layer and operation; for get, until the object is open for reading.",
			Buckets: cacheDurationBuckets,
		}, []string{"layer", "operation"}),
		pendingUploads: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "terrastrata_cache_pending_uploads",
			Help: "Uploads to the durable cache layer queued or in progress.",
		}),
		cacheSize: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "terrastrata_cache_size_bytes",
			Help: "Total size of the local filesystem cache: measured on each housekeeping sweep, estimated in between.",
		}),
		cacheBudget: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "terrastrata_cache_max_bytes",
			Help: "Configured size budget of the local filesystem cache; 0 means unbounded.",
		}),
		evictions: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "terrastrata_cache_evictions_total",
			Help: "Cache files evicted to stay within the size budget.",
		}),
		evictedBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "terrastrata_cache_evicted_bytes_total",
			Help: "Cache bytes evicted to stay within the size budget.",
		}),
		integrityFail: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "terrastrata_cache_integrity_failures_total",
			Help: "Objects from the durable cache layer rejected by verification: an archive with the wrong digest, or an archives index with a foreign URL.",
		}),
		unverified: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "terrastrata_cache_unverified_archives_total",
			Help: "Provider archives from the durable cache layer served unverified because no digest was available to check them against.",
		}),
	}
	reg.MustRegister(
		m.buildInfo,
		m.httpRequests, m.httpDuration, m.httpBytes, m.httpInFlight,
		m.cacheLookups, m.versionsIndex, m.moduleVersions, m.moduleDowns, m.prewarm,
		m.upstreamRequests, m.upstreamDuration, m.upstreamBytes,
		m.cacheOps, m.cacheDuration, m.pendingUploads,
		m.cacheSize, m.cacheBudget, m.evictions, m.evictedBytes, m.integrityFail, m.unverified,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// SetBuildInfo publishes the running build.
func (m *Metrics) SetBuildInfo(version, commit string) {
	m.buildInfo.WithLabelValues(version, commit).Set(1)
}

// SetCacheBudget publishes the configured local cache budget, so that a dashboard
// or alert can relate the cache size to it.
func (m *Metrics) SetCacheBudget(bytes int64) {
	m.cacheBudget.Set(float64(bytes))
}

// CacheLookup implements mirror.Metrics.
func (m *Metrics) CacheLookup(resource string, hit bool) {
	result := "miss"
	if hit {
		result = "hit"
	}
	m.cacheLookups.WithLabelValues(resource, result).Inc()
}

// VersionsIndexOutcome implements mirror.Metrics. Cardinality is bounded by the
// configured upstreams, so the hostname is safe as a label.
func (m *Metrics) VersionsIndexOutcome(upstream, outcome string) {
	m.versionsIndex.WithLabelValues(upstream, outcome).Inc()
}

// ModuleDownload implements modules.Metrics.
func (m *Metrics) ModuleDownload(outcome string) {
	m.moduleDowns.WithLabelValues(outcome).Inc()
}

// ModuleVersionsOutcome implements modules.Metrics.
func (m *Metrics) ModuleVersionsOutcome(outcome string) {
	m.moduleVersions.WithLabelValues(outcome).Inc()
}

// UpstreamRequest implements fetch.Metrics. Every label comes from a fixed set:
// the configured upstreams and the constants naming operations and outcomes.
func (m *Metrics) UpstreamRequest(upstream, operation, outcome string, d time.Duration) {
	m.upstreamRequests.WithLabelValues(upstream, operation, outcome).Inc()
	m.upstreamDuration.WithLabelValues(upstream, operation).Observe(d.Seconds())
}

// UpstreamBytes implements fetch.Metrics.
func (m *Metrics) UpstreamBytes(upstream, operation string, n int64) {
	m.upstreamBytes.WithLabelValues(upstream, operation).Add(float64(n))
}

// CacheOperation implements cache.Metrics.
func (m *Metrics) CacheOperation(layer, op, result string, d time.Duration) {
	m.cacheOps.WithLabelValues(layer, op, result).Inc()
	m.cacheDuration.WithLabelValues(layer, op).Observe(d.Seconds())
}

// PendingUploads implements cache.Metrics.
func (m *Metrics) PendingUploads(n int) {
	m.pendingUploads.Set(float64(n))
}

// PrewarmResult implements prewarm.Metrics.
func (m *Metrics) PrewarmResult(resource string, ok bool) {
	result := "error"
	if ok {
		result = "ok"
	}
	m.prewarm.WithLabelValues(resource, result).Inc()
}

// CacheSize implements cache.EvictorMetrics.
func (m *Metrics) CacheSize(bytes int64) {
	m.cacheSize.Set(float64(bytes))
}

// Evicted implements cache.EvictorMetrics.
func (m *Metrics) Evicted(files int, bytes int64) {
	m.evictions.Add(float64(files))
	m.evictedBytes.Add(float64(bytes))
}

// IntegrityFailure implements cache.Metrics. Any non-zero value here is worth
// investigating: it means shared storage held something terrastrata did not put
// there.
func (m *Metrics) IntegrityFailure() {
	m.integrityFail.Inc()
}

// ArchiveUnverified counts an archive served without a digest to check it
// against.
func (m *Metrics) ArchiveUnverified() {
	m.unverified.Inc()
}

// Handler returns the /metrics HTTP handler scoped to terrastrata's registry.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Middleware records request counts, latency and size. The route label uses the
// matched ServeMux pattern (populated after routing), keeping cardinality bounded.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := httpx.Record(w)
		code := "aborted"

		m.httpInFlight.Inc()
		// Deferred, so that a response broken off by a panic is counted too.
		defer func() {
			m.httpInFlight.Dec()
			route := r.Pattern
			if route == "" {
				route = "other"
			}
			m.httpRequests.WithLabelValues(route, code).Inc()
			m.httpDuration.WithLabelValues(route).Observe(time.Since(start).Seconds())
			m.httpBytes.WithLabelValues(route).Add(float64(rec.Bytes))
		}()

		next.ServeHTTP(rec, r)
		code = strconv.Itoa(rec.Status)
	})
}

package observ

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/pascalinthecloud/terrastrata/internal/httpx"
)

// TestMetricsSurface verifies that recorded values render under their expected
// names in the /metrics output (end-to-end through the real registry).
func TestMetricsSurface(t *testing.T) {
	m := NewMetrics()
	m.CacheLookup("versions", true)
	m.VersionsIndexOutcome("registry.terraform.io", "stale")
	m.PrewarmResult("zip", true)
	m.PrewarmResult("archives", false)

	body := scrape(t, m)

	for _, want := range []string{
		`terrastrata_cache_lookups_total{resource="versions",result="hit"} 1`,
		`terrastrata_versions_index_total{outcome="stale",upstream="registry.terraform.io"} 1`,
		`terrastrata_prewarm_total{resource="zip",result="ok"} 1`,
		`terrastrata_prewarm_total{resource="archives",result="error"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
}

func TestMiddlewareRecordsRouteAndStatus(t *testing.T) {
	m := NewMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /widgets/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	h := m.Middleware(mux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/widgets/42", nil))

	body := scrape(t, m)
	want := `terrastrata_http_requests_total{code="201",route="GET /widgets/{id}"} 1`
	if !strings.Contains(body, want) {
		t.Errorf("metrics output missing %q", want)
	}
	if !strings.Contains(body, `terrastrata_http_request_duration_seconds_count{route="GET /widgets/{id}"} 1`) {
		t.Error("metrics output missing duration observation for the route")
	}
}

func TestMiddlewareLabelsUnroutedRequestsAsOther(t *testing.T) {
	m := NewMetrics()
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/nowhere", nil))

	body := scrape(t, m)
	want := `terrastrata_http_requests_total{code="404",route="other"} 1`
	if !strings.Contains(body, want) {
		t.Errorf("metrics output missing %q", want)
	}
}

func TestEvictorMetricsSurface(t *testing.T) {
	m := NewMetrics()
	m.CacheSize(12345)
	m.Evicted(3, 999)

	body := scrape(t, m)
	for _, want := range []string{
		`terrastrata_cache_size_bytes 12345`,
		`terrastrata_cache_evictions_total 3`,
		`terrastrata_cache_evicted_bytes_total 999`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
}

// TestHTTPDurationBucketsCoverSlowRequests guards the widened latency buckets:
// the tail must extend past DefBuckets' 10s ceiling so slow cold zip fetches are
// measurable rather than collapsing into +Inf.
func TestHTTPDurationBucketsCoverSlowRequests(t *testing.T) {
	m := NewMetrics()
	// Drive one request through the middleware so the histogram series exist.
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest("GET", "/x", nil)
	req.Pattern = "GET /x"
	h.ServeHTTP(httptest.NewRecorder(), req)

	body := scrape(t, m)
	// le labels are unique to the duration histogram in this registry, so their
	// presence confirms the tail buckets exist (order of labels is not asserted).
	for _, le := range []string{"20", "40", "80", "120"} {
		if !strings.Contains(body, `le="`+le+`"`) {
			t.Errorf("missing histogram bucket le=%s — wide latency buckets not configured", le)
		}
	}
}

func TestUpstreamAndCacheMetricsSurface(t *testing.T) {
	m := NewMetrics()
	m.SetBuildInfo("1.2.3", "abc")
	m.SetCacheBudget(1000)
	m.UpstreamRequest("registry.terraform.io", "provider_versions", "timeout", time.Second)
	m.UpstreamBytes("registry.terraform.io", "provider_archive", 42)
	m.CacheOperation("durable", "get", "error", time.Millisecond)
	m.PendingUploads(3)
	m.ModuleVersionsOutcome("stale")
	m.IntegrityFailure()
	m.ArchiveUnverified()

	body := scrape(t, m)
	for _, want := range []string{
		`terrastrata_build_info{commit="abc",version="1.2.3"} 1`,
		`terrastrata_cache_max_bytes 1000`,
		`terrastrata_upstream_requests_total{operation="provider_versions",outcome="timeout",upstream="registry.terraform.io"} 1`,
		`terrastrata_upstream_request_duration_seconds_count{operation="provider_versions",upstream="registry.terraform.io"} 1`,
		`terrastrata_upstream_received_bytes_total{operation="provider_archive",upstream="registry.terraform.io"} 42`,
		`terrastrata_cache_operations_total{layer="durable",operation="get",result="error"} 1`,
		`terrastrata_cache_operation_duration_seconds_count{layer="durable",operation="get"} 1`,
		`terrastrata_cache_pending_uploads 3`,
		`terrastrata_module_versions_total{outcome="stale"} 1`,
		`terrastrata_cache_integrity_failures_total 1`,
		`terrastrata_cache_unverified_archives_total 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
}

// A response cut off partway looks like a 200 from its status line. It must not
// be counted as one.
func TestMiddlewareCountsAbortedResponses(t *testing.T) {
	m := NewMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /x", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("half"))
		panic(http.ErrAbortHandler)
	})
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the abort was swallowed")
			}
		}()
		m.Middleware(mux).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
	}()

	body := scrape(t, m)
	for _, want := range []string{
		`terrastrata_http_requests_total{code="aborted",route="GET /x"} 1`,
		`terrastrata_http_response_bytes_total{route="GET /x"} 4`,
		`terrastrata_http_requests_in_flight 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
}

// Everything logged with a request's context must be traceable to the request,
// through derived loggers and past the request's own lifetime.
func TestLoggerAddsTheRequestID(t *testing.T) {
	var buf strings.Builder
	log := NewLogger(&buf, slog.LevelInfo)
	h := httpx.RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		log.InfoContext(r.Context(), "plain")
		log.With("k", "v").InfoContext(context.WithoutCancel(r.Context()), "derived")
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Request-Id", "req-1")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if n := strings.Count(buf.String(), `"request_id":"req-1"`); n != 2 {
		t.Errorf("request_id on %d of 2 lines: %s", n, buf.String())
	}

	buf.Reset()
	log.Info("startup")
	if strings.Contains(buf.String(), "request_id") {
		t.Errorf("request_id without a request: %s", buf.String())
	}
}

func TestNewLoggerRespectsLevel(t *testing.T) {
	var buf strings.Builder
	log := NewLogger(&buf, slog.LevelWarn)
	log.Info("hidden")
	log.Warn("visible")
	out := buf.String()
	if strings.Contains(out, "hidden") {
		t.Error("info line logged despite warn level")
	}
	if !strings.Contains(out, "visible") || !strings.Contains(out, `"level":"WARN"`) {
		t.Errorf("expected JSON warn line, got %q", out)
	}
}

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("metrics status = %d", rec.Code)
	}
	b, _ := io.ReadAll(rec.Result().Body)
	return string(b)
}

// The dashboard, the alerts and the metrics reference name series in plain text,
// where a rename or a typo goes unnoticed until someone needs them.
func TestMetricNamesMatchTheirConsumers(t *testing.T) {
	descs := make(chan *prometheus.Desc)
	go func() { NewMetrics().registry.Describe(descs); close(descs) }()
	exported := map[string]bool{}
	fqName := regexp.MustCompile(`fqName: "(terrastrata_\w+)"`)
	for d := range descs {
		if m := fqName.FindStringSubmatch(d.String()); m != nil {
			exported[m[1]] = true
		}
	}
	if len(exported) == 0 {
		t.Fatal("no metrics found")
	}

	const root = "../../"
	name := regexp.MustCompile(`\bterrastrata_\w+`)
	suffix := regexp.MustCompile(`_(bucket|count|sum)$`)
	mentioned := func(path string) map[string]bool {
		b, err := os.ReadFile(root + path)
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, n := range name.FindAllString(string(b), -1) {
			if !exported[n] {
				n = suffix.ReplaceAllString(n, "")
			}
			names[n] = true
		}
		return names
	}

	const reference = "docs/src/content/docs/reference/metrics.md"
	for _, path := range []string{
		reference,
		"docs/src/content/docs/guides/observability.md",
		"docs/src/content/docs/guides/troubleshooting.md",
		"deploy/local/README.md",
		"deploy/local/grafana/dashboards/terrastrata.json",
		"deploy/helm/terrastrata/templates/prometheusrule.yaml",
	} {
		for n := range mentioned(path) {
			if !exported[n] {
				t.Errorf("%s mentions %s, which is not exported", path, n)
			}
		}
	}
	documented := mentioned(reference)
	for n := range exported {
		if !documented[n] {
			t.Errorf("%s is missing from %s", n, reference)
		}
	}
}

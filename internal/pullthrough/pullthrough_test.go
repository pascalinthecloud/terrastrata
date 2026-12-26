package pullthrough

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/fetch"
	"github.com/pascalinthecloud/terrastrata/internal/freshness"
)

// memCache is an in-memory Cache. refuse makes Put fail, like a full volume.
type memCache struct {
	mu     sync.Mutex
	data   map[string][]byte
	refuse bool
}

func (m *memCache) Get(_ context.Context, key string) (io.ReadCloser, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[key]
	if !ok {
		return nil, false, nil
	}
	return io.NopCloser(bytes.NewReader(b)), true, nil
}

func (m *memCache) Put(_ context.Context, key string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if m.refuse {
		return errors.New("disk full")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	m.data[key] = b
	return nil
}

type fakeHealth struct{ down atomic.Bool }

func (h *fakeHealth) Degraded() bool { return h.down.Load() }
func (h *fakeHealth) MarkDegraded()  { h.down.Store(true) }

func newStore(t *testing.T, c Cache) *Store {
	t.Helper()
	s, err := New(Options{
		Cache:      c,
		StagingDir: t.TempDir(),
		Logger:     slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// seedIndex caches body under key as if fetched age ago.
func seedIndex(t *testing.T, c Cache, key, body string, age time.Duration) {
	t.Helper()
	raw, err := freshness.Wrap([]byte(body), time.Now().Add(-age))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Put(context.Background(), key, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
}

// A registry that accepts connections but never answers must not make every
// client wait out its full timeout when there is a stale copy to serve.
func TestRevalidateDoesNotWaitOutASlowUpstream(t *testing.T) {
	c := &memCache{}
	s := newStore(t, c)
	s.staleWait = 30 * time.Millisecond
	seedIndex(t, c, "k", `"old"`, time.Hour)

	health := &fakeHealth{}
	release := make(chan struct{})
	var fetches atomic.Int64
	ix := Index{Key: "k", TTL: time.Minute, Health: health, Fetch: func(context.Context) ([]byte, error) {
		fetches.Add(1)
		<-release
		return []byte(`"new"`), nil
	}}

	start := time.Now()
	res, err := s.Revalidate(context.Background(), ix)
	if err != nil || res.Cache != CacheStale || string(res.Body) != `"old"` {
		t.Fatalf("Revalidate = %q %s, %v; want the stale copy", res.Body, res.Cache, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("waited %s", d)
	}
	// The next client does not even start waiting.
	if !health.Degraded() {
		t.Error("a revalidation that outlasted its wait did not mark the upstream degraded")
	}
	if res, _ := s.Revalidate(context.Background(), ix); res.Outcome != OutcomeStale || fetches.Load() != 1 {
		t.Errorf("outcome = %s after %d fetches, want stale without a second fetch", res.Outcome, fetches.Load())
	}

	// The abandoned refetch still lands in the cache.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if res, _ := s.Revalidate(context.Background(), ix); res.Cache == CacheHit && string(res.Body) == `"new"` {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the late refetch never refreshed the cache")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// With nothing to fall back on, a degraded upstream is still asked: refusing to
// try would turn a brief failure into thirty seconds of them.
func TestRevalidateTriesADegradedUpstreamWhenNothingIsCached(t *testing.T) {
	s := newStore(t, &memCache{})
	health := &fakeHealth{}
	health.MarkDegraded()
	res, err := s.Revalidate(context.Background(), Index{Key: "k", TTL: time.Minute, Health: health,
		Fetch: func(context.Context) ([]byte, error) { return []byte(`"v"`), nil }})
	if err != nil || res.Outcome != OutcomeRevalidated {
		t.Errorf("Revalidate = %+v, %v; want a fetch", res, err)
	}
}

func TestRevalidatePassesOnADefinitive404(t *testing.T) {
	c := &memCache{}
	s := newStore(t, c)
	seedIndex(t, c, "k", `"old"`, time.Hour)
	_, err := s.Revalidate(context.Background(), Index{Key: "k", TTL: time.Minute, Health: &fakeHealth{},
		Fetch: func(context.Context) ([]byte, error) { return nil, fetch.ErrNotFound }})
	if !errors.Is(err, fetch.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound rather than the stale copy", err)
	}
}

// An index stamped in the future would otherwise never expire, letting whoever
// can write to the bucket pin clients to an old version list.
func TestFreshRejectsTheFuture(t *testing.T) {
	s := newStore(t, &memCache{})
	for _, tc := range []struct {
		age  time.Duration
		want bool
	}{
		{30 * time.Second, true},
		{2 * time.Minute, false},
		{-time.Minute, true}, // ordinary clock skew between replicas
		{-24 * time.Hour, false},
	} {
		if got := s.fresh(time.Now().Add(-tc.age), time.Minute); got != tc.want {
			t.Errorf("fresh(age %s) = %v, want %v", tc.age, got, tc.want)
		}
	}
}

func TestDocumentRebuildsAnUnusableCachedCopy(t *testing.T) {
	c := &memCache{data: map[string][]byte{"k": []byte("junk")}}
	s := newStore(t, c)
	d := Document{Key: "k",
		Check: func(b []byte) error {
			if string(b) != "good" {
				return errors.New("junk")
			}
			return nil
		},
		Build: func(context.Context) ([]byte, error) { return []byte("good"), nil },
	}
	for _, want := range []string{CacheMiss, CacheHit} {
		res, err := s.Document(context.Background(), d)
		if err != nil || string(res.Body) != "good" || res.Cache != want {
			t.Errorf("Document = %q %s, %v; want good %s", res.Body, res.Cache, err, want)
		}
	}
}

func serveBlob(s *Store, b Blob) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.ServeBlob(w, r, b); err != nil {
			s.Fail(w, r, err)
		}
	}
}

// A volume that refuses writes must not fail the request.
func TestServeBlobWithoutAWorkingCache(t *testing.T) {
	s := newStore(t, &memCache{refuse: true})
	ts := httptest.NewServer(serveBlob(s, Blob{Key: "k", Fetch: func(_ context.Context, dst io.Writer) error {
		_, err := io.WriteString(dst, "payload")
		return err
	}}))
	defer ts.Close()
	resp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "payload" {
		t.Errorf("body = %q, %v", body, err)
	}
	assertEmptyDir(t, s.staging)
}

func TestServeBlobDiscardsAFailedFetch(t *testing.T) {
	c := &memCache{}
	s := newStore(t, c)
	rec := httptest.NewRecorder()
	serveBlob(s, Blob{Key: "k", Fetch: func(_ context.Context, dst io.Writer) error {
		_, _ = io.WriteString(dst, "half")
		return errors.New("checksum mismatch")
	}})(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "half") {
		t.Errorf("response = %d %q", rec.Code, rec.Body)
	}
	if len(c.data) != 0 {
		t.Error("a failed download reached the cache")
	}
	assertEmptyDir(t, s.staging)
}

// tornCache serves an object whose read fails partway, like a durable-layer
// stream that resets.
type tornCache struct{ memCache }

func (*tornCache) Get(context.Context, string) (io.ReadCloser, bool, error) {
	return io.NopCloser(io.MultiReader(strings.NewReader("half of the archive"), errReader{})), true, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// A read that fails after the headers went out must break the connection. Ending
// a chunked response normally would pass the truncated archive off as whole.
func TestTornReadIsNotServedAsComplete(t *testing.T) {
	s := newStore(t, &tornCache{})
	ts := httptest.NewServer(serveBlob(s, Blob{Key: "k"}))
	defer ts.Close()
	resp, err := http.Get(ts.URL)
	if err != nil {
		return // aborted before the headers were flushed: also a visible failure
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("client read %q without an error", body)
	}
}

func TestFailMapsErrorsToStatus(t *testing.T) {
	s := newStore(t, &memCache{})
	_, diskErr := os.Open("/nonexistent/file")
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want int
	}{
		{"not found", t.Context(), fetch.ErrNotFound, http.StatusNotFound},
		{"upstream failure", t.Context(), errors.New("boom"), http.StatusBadGateway},
		{"local disk failure", t.Context(), diskErr, http.StatusInternalServerError},
		{"client gone", gone, context.Canceled, StatusClientClosedRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			s.Fail(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(tc.ctx), tc.err)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

// Coalesced work runs on its own goroutine, out of reach of the recovery
// middleware, so a panic there has to come back as an ordinary failure.
func TestPanicInFetchIsA500(t *testing.T) {
	s := newStore(t, &memCache{})
	rec := httptest.NewRecorder()
	serveBlob(s, Blob{Key: "k", Fetch: func(context.Context, io.Writer) error { panic("boom") }})(
		rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	assertEmptyDir(t, s.staging)
}

func TestOversizedCachedDocumentIsAMiss(t *testing.T) {
	c := &memCache{data: map[string][]byte{"k": make([]byte, maxDocumentBytes+1)}}
	if _, hit := newStore(t, c).read(context.Background(), "k"); hit {
		t.Error("an oversized document was read into memory and served")
	}
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%d staged files left behind", len(entries))
	}
}

// Degraded describes a whole registry but may be the doing of one document in it.
// The other indexes are served stale without a wait, and still refreshed.
func TestRevalidateRefreshesBehindADegradedUpstream(t *testing.T) {
	c := &memCache{}
	s := newStore(t, c)
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	s.now = func() time.Time { return time.Unix(0, clock.Load()) }
	seedIndex(t, c, "k", `"old"`, time.Hour)

	health := &fakeHealth{} // stays degraded: something else keeps failing
	health.MarkDegraded()
	fetched := make(chan struct{}, 10)
	var working atomic.Bool
	ix := Index{Key: "k", TTL: time.Minute, Health: health, Fetch: func(context.Context) ([]byte, error) {
		defer func() { fetched <- struct{}{} }()
		if !working.Load() {
			return nil, errors.New("boom")
		}
		return []byte(`"new"`), nil
	}}
	expect := func(cache, body string) {
		t.Helper()
		res, err := s.Revalidate(context.Background(), ix)
		if err != nil || res.Cache != cache || string(res.Body) != body {
			t.Fatalf("Revalidate = %q %s, %v; want %s %s", res.Body, res.Cache, err, body, cache)
		}
	}
	await := func() {
		t.Helper()
		select {
		case <-fetched:
		case <-time.After(2 * time.Second):
			t.Fatal("no refresh in the background")
		}
	}

	expect(CacheStale, `"old"`)
	await()
	// A registry that is really down is not asked again for every request.
	for range 3 {
		expect(CacheStale, `"old"`)
	}
	time.Sleep(20 * time.Millisecond)
	if n := len(fetched); n != 0 {
		t.Errorf("%d more refreshes right after a failed one, want 0", n)
	}

	working.Store(true)
	clock.Add(int64(refreshEvery))
	expect(CacheStale, `"old"`)
	await()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if res, _ := s.Revalidate(context.Background(), ix); res.Cache == CacheHit && string(res.Body) == `"new"` {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the refresh never reached the cache")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Paths can be as long as the header limit allows, and errors about them quote them.
func TestRejectedRequestsAreLoggedBounded(t *testing.T) {
	long := strings.Repeat("a", 60<<10)
	_, diskErr := os.Open("/nonexistent/" + long[:200])
	for name, err := range map[string]error{
		"rejected":     errors.New("invalid component " + long),
		"local":        errors.Join(diskErr, errors.New(long)),
		"unknown path": fetch.ErrNotFound,
	} {
		var out bytes.Buffer
		s := newStore(t, &memCache{})
		s.log = slog.New(slog.NewTextHandler(&out, nil))
		s.Fail(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/"+long, nil), err)
		if out.Len() == 0 || out.Len() > 2<<10 {
			t.Errorf("%s: logged %d bytes, want a short line", name, out.Len())
		}
	}
}

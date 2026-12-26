package mirror

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/cache"
	"github.com/pascalinthecloud/terrastrata/internal/freshness"
)

// seedVersions stores a versions index as if it had been fetched at fetchedAt.
func seedVersions(tb testing.TB, c Cache, coords Coordinates, body []byte, fetchedAt time.Time) {
	tb.Helper()
	raw, err := freshness.Wrap(body, fetchedAt)
	if err != nil {
		tb.Fatal(err)
	}
	if err := c.Put(context.Background(), VersionsCacheKey(coords), strings.NewReader(string(raw))); err != nil {
		tb.Fatal(err)
	}
}

// newDirHandler is newTestHandlerTTL with access to the cache and its directory.
func newDirHandler(t *testing.T, base string, ttl time.Duration) (*Handler, *cache.Local, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := cache.NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(Options{
		Cache:      c,
		Upstreams:  SingleUpstream("registry.terraform.io", NewUpstream(base, "terrastrata-test", 5*time.Second)),
		StagingDir: t.TempDir(),
		IndexTTL:   ttl,
		Logger:     discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return h, c, dir
}

func get(h *Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	multiMux(h).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// Every spelling of a provider address must share one cache entry and one metric
// series; otherwise a client can create as many of either as it likes.
func TestProviderAddressIsCanonicalised(t *testing.T) {
	reg := newFakeRegistry(t)
	h, _, dir := newDirHandler(t, reg.server.URL, 0)
	rec := &recordingMetrics{outcomes: map[string]int{}}
	h.metrics = rec

	for _, p := range []string{
		"/registry.terraform.io/hashicorp/null/index.json",
		"/Registry.Terraform.IO/hashicorp/null/index.json",
		"/REGISTRY.TERRAFORM.IO/HashiCorp/NULL/index.json",
	} {
		if code := get(h, p).Code; code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", p, code)
		}
	}
	if n := reg.hits.Load(); n != 1 {
		t.Errorf("upstream requests = %d, want 1", n)
	}
	if len(rec.upstreams) != 1 || rec.upstreams["registry.terraform.io"] != 3 {
		t.Errorf("metric hostnames = %v, want only registry.terraform.io", rec.upstreams)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("cache roots = %v, want one", entries)
	}
}

// A 200 that lists no versions is a broken upstream, not a provider that lost all
// its releases. Storing it would replace a good index with one that fails every
// terraform init for a whole TTL.
func TestEmptyVersionsListKeepsTheLastGoodIndex(t *testing.T) {
	for name, body := range map[string]string{
		"empty object": `{}`,
		"empty list":   `{"versions":[]}`,
		"html":         `<html>maintenance</html>`,
	} {
		t.Run(name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, body)
			}))
			defer up.Close()
			h, c, _ := newDirHandler(t, up.URL, time.Minute)

			const path = "/registry.terraform.io/hashicorp/null/index.json"
			if code := get(h, path).Code; code != http.StatusBadGateway {
				t.Errorf("with nothing cached: status = %d, want 502", code)
			}
			coords, _ := ValidateProvider("registry.terraform.io", "hashicorp", "null")
			seedVersions(t, c, coords, []byte(`{"versions":{"3.2.0":{}}}`), time.Now().Add(-time.Hour))
			for range 2 {
				rec := get(h, path)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "3.2.0") {
					t.Errorf("got %d %q, want the last known good index", rec.Code, rec.Body)
				}
			}
		})
	}
}

// The stricter archives-index check also covers what is already on the local
// volume, where an older version may have warmed it from shared storage.
func TestForeignCachedArchivesIndexIsRebuilt(t *testing.T) {
	reg := newFakeRegistry(t)
	h, c, _ := newDirHandler(t, reg.server.URL, 0)
	if err := c.Put(context.Background(), testIndexKey, strings.NewReader(foreignIndex)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"MISS", "HIT"} {
		rec := get(h, "/"+testIndexKey)
		if strings.Contains(rec.Body.String(), "evil.example") {
			t.Fatal("served an archives index pointing at a foreign host")
		}
		if rec.Code != http.StatusOK || rec.Header().Get("X-Cache") != want {
			t.Errorf("got %d X-Cache=%q, want 200 %s", rec.Code, rec.Header().Get("X-Cache"), want)
		}
	}
}

// One platform with metadata we could never serve must not take the version down
// for every other platform.
func TestArchivesIndexOmitsUnusablePlatforms(t *testing.T) {
	sum := digestOf([]byte("zip"))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/providers/acme/thing/versions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"versions":[{"version":"1.0.0","platforms":[
			{"os":"linux","arch":"amd64"},{"os":"linux","arch":"arm64"},{"os":"windows","arch":"amd64"}]}]}`)
	})
	mux.HandleFunc("GET /v1/providers/acme/thing/1.0.0/download/{os}/{arch}", func(w http.ResponseWriter, r *http.Request) {
		meta := DownloadMeta{Filename: "thing.zip", DownloadURL: "https://x.example/thing.zip", Shasum: strings.ToUpper(sum)}
		switch r.PathValue("os") + "_" + r.PathValue("arch") {
		case "linux_arm64":
			meta.Filename = "../thing.zip"
		case "windows_amd64":
			meta.Shasum = "not-a-digest"
		}
		_ = json.NewEncoder(w).Encode(meta)
	})
	up := httptest.NewServer(mux)
	defer up.Close()
	h, _, _ := newDirHandler(t, up.URL, 0)

	rec := get(h, "/registry.terraform.io/acme/thing/1.0.0.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var idx ArchivesIndex
	if err := json.Unmarshal(rec.Body.Bytes(), &idx); err != nil {
		t.Fatal(err)
	}
	if len(idx.Archives) != 2 {
		t.Fatalf("archives = %v, want linux_amd64 and windows_amd64", idx.Archives)
	}
	// Terraform compares hashes as strings, against lowercase hex.
	if got := idx.Archives["linux_amd64"].Hashes; len(got) != 1 || got[0] != "zh:"+sum {
		t.Errorf("hashes = %v, want lowercase zh:%s", got, sum)
	}
	if got := idx.Archives["windows_amd64"].Hashes; got != nil {
		t.Errorf("hashes = %v, want none for a malformed checksum", got)
	}
}

// panicOnce panics on its first write and behaves afterwards.
type panicOnce struct {
	Cache
	once sync.Once
}

func (p *panicOnce) Put(ctx context.Context, key string, r io.Reader) error {
	p.once.Do(func() { panic("boom") })
	return p.Cache.Put(ctx, key, r)
}

// The coalesced fetch runs on its own goroutine, out of reach of the recovery
// middleware: a panic there used to end the process.
func TestPanicDuringACoalescedFetchDoesNotKillTheProcess(t *testing.T) {
	reg := newFakeRegistry(t)
	h, err := NewHandler(Options{
		Cache:      &panicOnce{Cache: newMapCache()},
		Upstreams:  SingleUpstream("registry.terraform.io", NewUpstream(reg.server.URL, "t", 5*time.Second)),
		StagingDir: t.TempDir(),
		Logger:     discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	const path = "/registry.terraform.io/hashicorp/null/index.json"
	if code := get(h, path).Code; code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", code)
	}
	if code := get(h, path).Code; code != http.StatusOK {
		t.Errorf("status after the panic = %d, want 200", code)
	}
}

// Nothing of a rejected archive may remain, in the cache or in staging.
func TestRejectedArchiveLeavesNothingBehind(t *testing.T) {
	reg := newFakeRegistry(t)
	reg.servedShasum = digestOf([]byte("something else")) // well-formed, but wrong
	staging := t.TempDir()
	c := newMapCache()
	h, err := NewHandler(Options{
		Cache:      c,
		Upstreams:  SingleUpstream("registry.terraform.io", NewUpstream(reg.server.URL, "t", 5*time.Second)),
		StagingDir: staging,
		Logger:     discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := get(h, "/"+testZipKey).Code; code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", code)
	}
	if reg.zipHits.Load() != 1 {
		t.Errorf("archive downloads = %d, want 1", reg.zipHits.Load())
	}
	if len(c.data) != 0 {
		t.Errorf("cache holds %d objects, want 0", len(c.data))
	}
	if left, _ := filepath.Glob(filepath.Join(staging, "*")); len(left) != 0 {
		t.Errorf("staging holds %v, want nothing", left)
	}
}

// An archives index is cached for good, so a platform must not go missing from it
// because of an answer that was no package metadata at all.
func TestArchivesIndexIsNotBuiltFromABrokenAnswer(t *testing.T) {
	const notice = `{"message":"maintenance"}`
	for name, broken := range map[string][]string{
		"one platform":  {"arm64"},
		"all platforms": {"amd64", "arm64"},
	} {
		t.Run(name, func(t *testing.T) {
			var recovered atomic.Bool
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/providers/acme/thing/versions", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"versions":[{"version":"1.0.0","platforms":[
					{"os":"linux","arch":"amd64"},{"os":"linux","arch":"arm64"}]}]}`)
			})
			mux.HandleFunc("GET /v1/providers/acme/thing/1.0.0/download/linux/{arch}", func(w http.ResponseWriter, r *http.Request) {
				if !recovered.Load() && slices.Contains(broken, r.PathValue("arch")) {
					_, _ = io.WriteString(w, notice)
					return
				}
				_ = json.NewEncoder(w).Encode(DownloadMeta{Filename: "thing.zip", Shasum: digestOf([]byte("zip"))})
			})
			up := httptest.NewServer(mux)
			defer up.Close()
			h, _, _ := newDirHandler(t, up.URL, 0)

			const path = "/registry.terraform.io/acme/thing/1.0.0.json"
			if rec := get(h, path); rec.Code != http.StatusBadGateway {
				t.Errorf("during maintenance: got %d %s, want 502", rec.Code, rec.Body)
			}
			recovered.Store(true)
			rec := get(h, path)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "linux_amd64") ||
				!strings.Contains(rec.Body.String(), "linux_arm64") {
				t.Errorf("afterwards: got %d %s, want both platforms", rec.Code, rec.Body)
			}
		})
	}
}

// Metadata that names only unusable packages leaves nothing to serve, and nothing
// worth caching.
func TestArchivesIndexIsNeverEmpty(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/versions") {
			_, _ = io.WriteString(w, `{"versions":[{"version":"1.0.0","platforms":[{"os":"linux","arch":"amd64"}]}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"filename":"../thing.zip"}`)
	}))
	defer up.Close()
	h, _, _ := newDirHandler(t, up.URL, 0)
	if rec := get(h, "/registry.terraform.io/acme/thing/1.0.0.json"); rec.Code != http.StatusBadGateway {
		t.Errorf("got %d %s, want 502", rec.Code, rec.Body)
	}
}

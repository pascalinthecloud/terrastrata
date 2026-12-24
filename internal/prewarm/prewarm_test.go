package prewarm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/cache"
	"github.com/pascalinthecloud/terrastrata/internal/mirror"
)

func TestParseEntry(t *testing.T) {
	cases := []struct {
		in   string
		want Entry
	}{
		{"hashicorp/null", Entry{Hostname: "registry.terraform.io", Namespace: "hashicorp", Type: "null"}},
		{"hashicorp/azurerm@3.110.0", Entry{Hostname: "registry.terraform.io", Namespace: "hashicorp", Type: "azurerm", Version: "3.110.0"}},
		{"example.com/acme/foo@1.0.0", Entry{Hostname: "example.com", Namespace: "acme", Type: "foo", Version: "1.0.0"}},
	}
	for _, c := range cases {
		got, err := parseEntry(c.in, "")
		if err != nil {
			t.Errorf("parseEntry(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseEntry(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}

	// A supplied default host wins over the registry.terraform.io fallback for
	// host-less entries, but never overrides an explicit host.
	got, err := parseEntry("hashicorp/null", "mirror.corp.example")
	if err != nil || got.Hostname != "mirror.corp.example" {
		t.Errorf("parseEntry with default host = %+v, err=%v", got, err)
	}
	got, err = parseEntry("example.com/acme/foo", "mirror.corp.example")
	if err != nil || got.Hostname != "example.com" {
		t.Errorf("explicit host must win: %+v, err=%v", got, err)
	}

	for _, bad := range []string{"null", "a/b/c/d", "/type", "ns/"} {
		if _, err := parseEntry(bad, ""); err == nil {
			t.Errorf("parseEntry(%q): expected error", bad)
		}
	}
}

// fakeRegistry implements the upstream registry protocol for hashicorp/null@3.2.0.
type fakeRegistry struct {
	server *httptest.Server
	hits   atomic.Int64
}

func newFakeRegistry(t *testing.T) *fakeRegistry {
	t.Helper()
	zip := []byte("PK\x03\x04 fake provider zip")
	sum := sha256.Sum256(zip)
	fr := &fakeRegistry{}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/providers/hashicorp/null/versions", func(w http.ResponseWriter, _ *http.Request) {
		fr.hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"versions": []map[string]any{
				{"version": "3.2.0", "platforms": []map[string]string{{"os": "linux", "arch": "amd64"}}},
			},
		})
	})
	mux.HandleFunc("GET /v1/providers/hashicorp/null/3.2.0/download/linux/amd64", func(w http.ResponseWriter, _ *http.Request) {
		fr.hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"os": "linux", "arch": "amd64",
			"filename":     "terraform-provider-null_3.2.0_linux_amd64.zip",
			"download_url": fr.server.URL + "/zip",
			"shasum":       hex.EncodeToString(sum[:]),
		})
	})
	mux.HandleFunc("GET /zip", func(w http.ResponseWriter, _ *http.Request) {
		fr.hits.Add(1)
		_, _ = w.Write(zip)
	})

	fr.server = httptest.NewServer(mux)
	t.Cleanup(fr.server.Close)
	return fr
}

func newTestMux(t *testing.T, upstreamURL, cacheDir string) http.Handler {
	t.Helper()
	c, err := cache.NewLocal(cacheDir)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	h, err := mirror.NewHandler(mirror.Options{
		Cache:      c,
		Upstreams:  mirror.SingleUpstream("registry.terraform.io", mirror.NewUpstream(upstreamURL, "prewarm-test", 5*time.Second)),
		StagingDir: t.TempDir(),
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	mux := http.NewServeMux()
	h.Routes(mux)
	return mux
}

func TestRunWarmsVersionsArchivesAndZip(t *testing.T) {
	reg := newFakeRegistry(t)
	cacheDir := t.TempDir()
	mux := newTestMux(t, reg.server.URL, cacheDir)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rec := &recordMetrics{ok: map[string]int{}}

	Run(context.Background(), mux, "registry.terraform.io", []string{"hashicorp/null@3.2.0"}, []string{"linux_amd64"}, rec, log)

	// All three artifacts should be cached on disk.
	for _, rel := range []string{
		"registry.terraform.io/hashicorp/null/index.json",
		"registry.terraform.io/hashicorp/null/3.2.0.json",
		"registry.terraform.io/hashicorp/null/3.2.0/download/linux_amd64/terraform-provider-null_3.2.0_linux_amd64.zip",
	} {
		if _, err := os.Stat(filepath.Join(cacheDir, rel)); err != nil {
			t.Errorf("expected cached artifact %q: %v", rel, err)
		}
	}
	// And each resource should be recorded as a successful warm.
	for _, resource := range []string{"versions", "archives", "zip"} {
		if rec.ok[resource] != 1 {
			t.Errorf("PrewarmResult ok[%q] = %d, want 1", resource, rec.ok[resource])
		}
	}
}

// recordMetrics records successful pre-warm results per resource.
type recordMetrics struct {
	mu sync.Mutex
	ok map[string]int
}

func (r *recordMetrics) PrewarmResult(resource string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ok {
		r.ok[resource]++
	}
}

func TestRunVersionsOnlyWhenNoVersionPinned(t *testing.T) {
	reg := newFakeRegistry(t)
	cacheDir := t.TempDir()
	mux := newTestMux(t, reg.server.URL, cacheDir)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	Run(context.Background(), mux, "registry.terraform.io", []string{"hashicorp/null"}, []string{"linux_amd64"}, NopMetrics{}, log)

	if _, err := os.Stat(filepath.Join(cacheDir, "registry.terraform.io/hashicorp/null/index.json")); err != nil {
		t.Errorf("versions index should be warmed: %v", err)
	}
	// No version pinned -> archives/zip must not be fetched.
	if _, err := os.Stat(filepath.Join(cacheDir, "registry.terraform.io/hashicorp/null/3.2.0.json")); !os.IsNotExist(err) {
		t.Errorf("archives should not be warmed without a pinned version (err=%v)", err)
	}
}

func TestRunSkipsInvalidEntries(t *testing.T) {
	reg := newFakeRegistry(t)
	mux := newTestMux(t, reg.server.URL, t.TempDir())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Must not panic on a malformed entry; it is logged and skipped.
	Run(context.Background(), mux, "registry.terraform.io", []string{"not-a-valid-entry-with-too/many/slashes/here"}, []string{"linux_amd64"}, NopMetrics{}, log)
}

// Warming runs on a bare goroutine: a panicking handler must cost one resource,
// not the process.
func TestRunSurvivesAPanickingHandler(t *testing.T) {
	var results atomic.Int64
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("partial"))
		panic(http.ErrAbortHandler)
	})
	Run(context.Background(), h, "", []string{"hashicorp/null", "hashicorp/random"}, nil,
		resultFunc(func(_ string, ok bool) {
			if ok {
				t.Error("an aborted response was counted as warmed")
			}
			results.Add(1)
		}), slog.New(slog.DiscardHandler))
	if n := results.Load(); n != 2 {
		t.Errorf("results = %d, want 2", n)
	}
}

type resultFunc func(resource string, ok bool)

func (f resultFunc) PrewarmResult(resource string, ok bool) { f(resource, ok) }

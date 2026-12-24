// Package prewarm seeds the cache at startup by replaying mirror requests
// against terrastrata's own handler in-process. Replaying through the real
// handler reuses all of its logic — validation, caching, checksum verification —
// with no duplication, and keeps pre-warming entirely best-effort: failures are
// logged, never fatal.
package prewarm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/pascalinthecloud/terrastrata/internal/mirror"
)

// defaultHostname is assumed when a provider entry omits the registry host and
// no mirror hostname was supplied.
const defaultHostname = "registry.terraform.io"

// maxConcurrency bounds how many providers are warmed in parallel.
const maxConcurrency = 4

// Metrics records pre-warm outcomes. Pass NopMetrics{} to disable.
type Metrics interface {
	// PrewarmResult records a warmed resource ("versions", "archives", "zip")
	// and whether it succeeded.
	PrewarmResult(resource string, ok bool)
}

// NopMetrics is a no-op Metrics.
type NopMetrics struct{}

// PrewarmResult implements Metrics and does nothing.
func (NopMetrics) PrewarmResult(string, bool) {}

// Entry is a parsed provider to warm. Version is optional: when empty only the
// versions index is warmed; when set, that version's archives index and zips
// (for the configured platforms) are warmed too.
type Entry struct {
	Hostname  string
	Namespace string
	Type      string
	Version   string
}

// parseEntry parses "[host/]namespace/type[@version]". Entries without a host
// default to defaultHost (the hostname the mirror serves).
func parseEntry(raw, defaultHost string) (Entry, error) {
	if defaultHost == "" {
		defaultHost = defaultHostname
	}
	pathPart, version, _ := strings.Cut(raw, "@")
	segs := strings.Split(pathPart, "/")
	var e Entry
	switch len(segs) {
	case 2:
		e = Entry{Hostname: defaultHost, Namespace: segs[0], Type: segs[1]}
	case 3:
		e = Entry{Hostname: segs[0], Namespace: segs[1], Type: segs[2]}
	default:
		return Entry{}, fmt.Errorf("prewarm: invalid provider %q (want [host/]namespace/type[@version])", raw)
	}
	e.Version = version
	if e.Namespace == "" || e.Type == "" {
		return Entry{}, fmt.Errorf("prewarm: invalid provider %q", raw)
	}
	return e, nil
}

// Run warms every configured provider through handler, concurrently and
// best-effort. Entries without an explicit host default to hostname (the
// hostname the mirror serves). It returns when all warming is done or ctx is
// cancelled.
func Run(ctx context.Context, handler http.Handler, hostname string, providers, platforms []string, metrics Metrics, log *slog.Logger) {
	if metrics == nil {
		metrics = NopMetrics{}
	}
	log.Info("prewarm starting", "providers", len(providers), "platforms", platforms)

	sem := make(chan struct{}, maxConcurrency)
	var wg sync.WaitGroup
	for _, raw := range providers {
		entry, err := parseEntry(raw, hostname)
		if err != nil {
			log.Warn("prewarm skip", "entry", raw, "err", err)
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(e Entry) {
			defer wg.Done()
			defer func() { <-sem }()
			warmProvider(ctx, handler, e, platforms, metrics, log)
		}(entry)
	}
	wg.Wait()
	log.Info("prewarm complete")
}

func warmProvider(ctx context.Context, handler http.Handler, e Entry, platforms []string, metrics Metrics, log *slog.Logger) {
	base := "/" + e.Hostname + "/" + e.Namespace + "/" + e.Type

	status := warm(ctx, handler, base+"/index.json", log)
	metrics.PrewarmResult("versions", status == http.StatusOK)
	if status != http.StatusOK {
		log.Warn("prewarm versions failed", "provider", e.Namespace+"/"+e.Type, "status", status)
		return
	}
	if e.Version == "" {
		return
	}

	archivesPath := base + "/" + e.Version + ".json"
	status, body := fetch(ctx, handler, archivesPath, log)
	metrics.PrewarmResult("archives", status == http.StatusOK)
	if status != http.StatusOK {
		log.Warn("prewarm archives failed", "provider", e.Namespace+"/"+e.Type, "version", e.Version, "status", status)
		return
	}
	var idx mirror.ArchivesIndex
	if err := json.Unmarshal(body, &idx); err != nil {
		log.Warn("prewarm archives decode failed", "version", e.Version, "err", err)
		return
	}

	// Archive URLs are relative to the version JSON document; resolve against its
	// directory and warm only the requested platforms.
	dir := path.Dir(archivesPath)
	for _, plat := range platforms {
		arch, ok := idx.Archives[plat]
		if !ok {
			// Most likely a typo in PREWARM_PLATFORMS, which would otherwise only
			// show up as a cold cache.
			log.Warn("prewarm skip, version is not published for platform",
				"provider", e.Namespace+"/"+e.Type, "version", e.Version, "platform", plat)
			continue
		}
		zipPath := dir + "/" + arch.URL
		status := warm(ctx, handler, zipPath, log)
		metrics.PrewarmResult("zip", status == http.StatusOK)
		if status != http.StatusOK {
			log.Warn("prewarm zip failed", "version", e.Version, "platform", plat, "status", status)
			continue
		}
		log.Debug("prewarmed zip", "version", e.Version, "platform", plat)
	}
}

// warm issues an in-process GET and discards the body (so large zips are never
// buffered here — the handler still streams them to the cache). Returns the
// status code.
func warm(ctx context.Context, handler http.Handler, urlPath string, log *slog.Logger) int {
	return serve(ctx, handler, urlPath, io.Discard, log)
}

// fetch issues an in-process GET and captures the (small) JSON body.
func fetch(ctx context.Context, handler http.Handler, urlPath string, log *slog.Logger) (int, []byte) {
	var buf strings.Builder
	status := serve(ctx, handler, urlPath, &buf, log)
	return status, []byte(buf.String())
}

// serve runs one request. There is no server around the handler here to catch a
// panic, and handlers do panic on purpose: http.ErrAbortHandler is how one breaks
// off a response it cannot complete. Either way the resource was not warmed.
func serve(ctx context.Context, handler http.Handler, urlPath string, out io.Writer, log *slog.Logger) (status int) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		status = http.StatusInternalServerError
		if v != http.ErrAbortHandler { //nolint:errorlint // a sentinel, compared as net/http does
			log.Error("panic recovered", "err", v, "path", urlPath, "stack", string(debug.Stack()))
		}
	}()
	rw := &respWriter{out: out}
	handler.ServeHTTP(rw, newRequest(ctx, urlPath))
	return rw.statusOrOK()
}

func newRequest(ctx context.Context, urlPath string) *http.Request {
	// The host is irrelevant to the mux; only the path drives routing.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://prewarm"+urlPath, nil)
	return req
}

// respWriter is a minimal http.ResponseWriter that records the status code and
// forwards the body to a configurable writer (a buffer or io.Discard).
type respWriter struct {
	header http.Header
	status int
	out    io.Writer
}

func (w *respWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *respWriter) WriteHeader(status int) { w.status = status }

func (w *respWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.out.Write(b)
}

// statusOrOK reports the recorded status, defaulting to 200 when the handler
// wrote a body without an explicit WriteHeader.
func (w *respWriter) statusOrOK() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

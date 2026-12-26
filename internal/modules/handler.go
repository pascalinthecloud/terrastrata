// Package modules implements the Terraform module registry protocol as a
// pull-through cache over an upstream module registry.
//
// Terraform has no module *mirror* protocol — only the registry protocol — so
// terrastrata acts as a caching registry rather than a mirror: consumers address
// it directly (source = "tf-mirror.internal/namespace/name/system") and it
// serves the same protocol it consumes upstream.
//
// The one translation it performs is on the download endpoint's X-Terraform-Get
// header, which is rewritten to point at terrastrata's own archive endpoint so
// the module archive is fetched, cached, and served here instead of from
// wherever the upstream registry points (typically a GitHub tarball).
package modules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/fetch"
	"github.com/pascalinthecloud/terrastrata/internal/iox"
	"github.com/pascalinthecloud/terrastrata/internal/pullthrough"
)

const (
	// maxArchiveBytes caps a single module archive we will stage and cache. Real
	// module tarballs are well under a megabyte; this only guards against a
	// hostile or broken upstream filling the disk. A stream exceeding it is
	// rejected, never truncated.
	//
	// Unlike provider zips, the module registry protocol publishes no checksum,
	// so a module archive cannot be verified against upstream-published bytes the
	// way a provider zip is. Integrity rests on the https-only fetch.
	maxArchiveBytes = 512 << 20 // 512 MiB

	// maxUnpackedBytes caps what an archive may expand to while it is repacked.
	// Compressed size alone says little: gzip packs zeros a thousand to one.
	maxUnpackedBytes = 1 << 30 // 1 GiB
)

// Download outcome labels for the module download metric, besides those of
// pullthrough.FailureOutcome.
const (
	outcomeCached = "cached"
	outcomeBypass = "bypass"
)

// cacheBypass is the X-Cache value for a source terrastrata does not host.
const cacheBypass = "BYPASS"

// Metrics records module cache and download outcomes. The server supplies a
// Prometheus-backed implementation; tests can use NopMetrics.
type Metrics interface {
	// CacheLookup records whether a lookup for the given resource kind
	// ("module_versions", "module_location", "module_archive") hit the cache.
	CacheLookup(resource string, hit bool)
	// ModuleDownload records how a download request was resolved: "cached" (the
	// archive is re-hosted by terrastrata), "bypass" (a source we cannot cache,
	// passed through verbatim), or one of pullthrough.FailureOutcome's.
	ModuleDownload(outcome string)
	// ModuleVersionsOutcome records how a versions request was satisfied; see
	// the pullthrough.Outcome constants.
	ModuleVersionsOutcome(outcome string)
}

// NopMetrics is a no-op Metrics.
type NopMetrics struct{}

// CacheLookup implements Metrics and does nothing.
func (NopMetrics) CacheLookup(string, bool) {}

// ModuleDownload implements Metrics and does nothing.
func (NopMetrics) ModuleDownload(string) {}

// ModuleVersionsOutcome implements Metrics and does nothing.
func (NopMetrics) ModuleVersionsOutcome(string) {}

// Cache is the subset of internal/cache used by the handler.
type Cache = pullthrough.Cache

// Handler serves the module registry protocol backed by a pull-through cache.
type Handler struct {
	store    *pullthrough.Store
	upstream *Upstream
	metrics  Metrics
	log      *slog.Logger

	// versionsTTL is how long a cached versions document is served before it is
	// revalidated against upstream. Zero disables expiry.
	versionsTTL time.Duration

	// maxArchive and maxUnpacked default to the constants above; tests lower
	// them so the caps can be exercised without moving half a gigabyte.
	maxArchive  int64
	maxUnpacked int64

	// signer signs and verifies archive URLs when auth is enabled. Nil when no
	// AUTH_TOKEN is configured, leaving the archive endpoint open (the default
	// internal-network mode). See sign.go for why the URL rather than a header
	// carries the authorization.
	signer *signer

	// now returns the current time; overridable in tests for deterministic TTL.
	now func() time.Time
}

// Options configures a Handler. Cache, Upstream and Logger are required.
type Options struct {
	Cache      Cache
	Upstream   *Upstream
	Metrics    Metrics // defaults to NopMetrics{} when nil
	StagingDir string
	// VersionsTTL is the versions-document freshness window; zero disables expiry.
	VersionsTTL time.Duration
	// AuthToken is the bearer token guarding the registry endpoints. When it is
	// set, archive URLs minted by the download endpoint are signed with it and
	// the archive endpoint rejects unsigned requests — the archive route cannot
	// use the bearer header itself (see ArchivePattern and sign.go). Empty
	// leaves the archive endpoint unauthenticated, matching auth being off.
	AuthToken string
	Logger    *slog.Logger
}

// NewHandler builds a module Handler, creating the staging directory if needed.
func NewHandler(opts Options) (*Handler, error) {
	if opts.Metrics == nil {
		opts.Metrics = NopMetrics{}
	}
	if opts.Upstream == nil {
		return nil, errors.New("modules: Options.Upstream is required")
	}
	h := &Handler{
		upstream:    opts.Upstream,
		metrics:     opts.Metrics,
		versionsTTL: opts.VersionsTTL,
		maxArchive:  maxArchiveBytes,
		maxUnpacked: maxUnpackedBytes,
		signer:      newSigner(opts.AuthToken),
		now:         time.Now,
		log:         opts.Logger,
	}
	store, err := pullthrough.New(pullthrough.Options{
		Cache:      opts.Cache,
		StagingDir: opts.StagingDir,
		OnLookup:   func(resource string, hit bool) { h.metrics.CacheLookup(resource, hit) },
		Now:        func() time.Time { return h.now() },
		Logger:     opts.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("modules: %w", err)
	}
	h.store = store
	return h, nil
}

// discoveryDoc is the service discovery document Terraform fetches from
// /.well-known/terraform.json to locate the module registry API. Only modules.v1
// is advertised: terrastrata is a module registry but a provider *mirror*, and
// advertising providers.v1 would invite clients to use it as a provider registry
// it does not implement.
var discoveryDoc = []byte(`{"modules.v1":"/v1/modules/"}` + "\n")

// Discovery serves the Terraform service discovery document. It must be
// reachable unauthenticated: it is the first request a client makes, before any
// credentials are looked up.
func (h *Handler) Discovery(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(discoveryDoc)
}

// RoutesMeta registers the module metadata endpoints (versions and download).
// They are registered separately from the archive endpoint because the archive
// must stay outside bearer auth — see ArchivePattern.
func (h *Handler) RoutesMeta(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/modules/{namespace}/{name}/{system}/versions", h.handleVersions)
	mux.HandleFunc("GET /v1/modules/{namespace}/{name}/{system}/{version}/download", h.handleDownload)
}

// ArchivePattern is the route pattern for the module archive endpoint.
//
// It is registered by the caller, on the root mux and *outside* any auth
// middleware, for two reasons. First, Terraform attaches registry credentials
// only to registry requests; the go-getter fetch of X-Terraform-Get that follows
// carries no Authorization header, so an authenticated archive endpoint would
// break terraform init whenever AUTH_TOKEN is set. Second, module patterns and
// the provider zip pattern overlap without either being more specific, so Go's
// ServeMux panics if both are registered on the same mux.
//
// Being outside the bearer middleware does not mean unauthorized: when
// AUTH_TOKEN is set, the handler requires the short-lived signature that the
// (authenticated) download endpoint puts in the URL. See sign.go.
const ArchivePattern = "GET /v1/modules/{namespace}/{name}/{system}/{version}/archive"

// coords validates the namespace/name/system triple from the request path.
func coords(r *http.Request) (Coordinates, error) {
	return Validate(r.PathValue("namespace"), r.PathValue("name"), r.PathValue("system"))
}

// versionCoords validates the full coordinate including the version.
func versionCoords(r *http.Request) (Coordinates, error) {
	c, err := coords(r)
	if err != nil {
		return Coordinates{}, err
	}
	return c.withVersion(r.PathValue("version"))
}

// handleVersions serves a module's version list with TTL-based revalidation: the
// list grows as new versions are published.
func (h *Handler) handleVersions(w http.ResponseWriter, r *http.Request) {
	c, err := coords(r)
	if err != nil {
		h.store.Reject(w, r, http.StatusBadRequest, err)
		return
	}
	res, err := h.store.Revalidate(r.Context(), pullthrough.Index{
		Key:      VersionsCacheKey(c),
		Resource: "module_versions",
		TTL:      h.versionsTTL,
		Health:   h.upstream,
		Fetch:    func(ctx context.Context) ([]byte, error) { return h.upstream.ListVersions(ctx, c) },
	})
	h.metrics.ModuleVersionsOutcome(res.Outcome)
	if err != nil {
		h.store.Fail(w, r, err)
		return
	}
	pullthrough.WriteJSON(w, res)
}

// location is the cached result of resolving a module version's source. Exactly
// one of Source or Bypass is set.
type location struct {
	// Source is the upstream archive URL terrastrata will fetch and re-host.
	Source Source `json:"source,omitempty"`
	// Bypass is an upstream X-Terraform-Get we cannot cache (git::, an unknown
	// archive type, …), passed through to the client verbatim.
	Bypass string `json:"bypass,omitempty"`
}

func parseLocation(raw []byte) (location, error) {
	var loc location
	if err := json.Unmarshal(raw, &loc); err != nil {
		return location{}, fmt.Errorf("modules: decode location: %w", err)
	}
	if loc.Bypass == "" && loc.Source.URL == "" {
		return location{}, errors.New("modules: location names no source")
	}
	return loc, nil
}

// handleDownload answers the module download endpoint with an X-Terraform-Get
// header, per the module registry protocol (204 No Content plus the header).
//
// It deliberately does not fetch the archive: the archive endpoint populates the
// cache lazily, so coalescing sits where the real load is and a client that only
// resolves metadata never triggers a download.
func (h *Handler) handleDownload(w http.ResponseWriter, r *http.Request) {
	c, err := versionCoords(r)
	if err != nil {
		h.store.Reject(w, r, http.StatusBadRequest, err)
		return
	}

	loc, status, err := h.location(r.Context(), c)
	if err != nil {
		h.metrics.ModuleDownload(pullthrough.FailureOutcome(r.Context(), err))
		h.store.Fail(w, r, err)
		return
	}

	get, outcome := loc.Bypass, outcomeBypass
	if get == "" {
		get, outcome = h.rehostedGet(c, loc.Source), outcomeCached
	} else {
		status = cacheBypass
	}
	h.metrics.ModuleDownload(outcome)

	w.Header().Set("X-Terraform-Get", get)
	w.Header().Set("X-Cache", status)
	w.WriteHeader(http.StatusNoContent)
}

// location returns the source of c's archive, from the cache if possible, along
// with the X-Cache status describing where it came from.
func (h *Handler) location(ctx context.Context, c Coordinates) (location, string, error) {
	res, err := h.store.Document(ctx, pullthrough.Document{
		Key:      LocationCacheKey(c),
		Resource: "module_location",
		Check:    func(body []byte) error { _, err := parseLocation(body); return err },
		Build:    func(ctx context.Context) ([]byte, error) { return h.resolve(ctx, c) },
	})
	if err != nil {
		return location{}, "", err
	}
	loc, err := parseLocation(res.Body)
	return loc, res.Cache, err
}

// resolve asks upstream where c's archive lives and encodes the answer.
func (h *Handler) resolve(ctx context.Context, c Coordinates) ([]byte, error) {
	raw, err := h.upstream.Location(ctx, c)
	if err != nil {
		return nil, err
	}
	var loc location
	if src, ok := ParseSource(raw, h.upstream.AllowHTTP()); ok {
		loc.Source = src
	} else {
		// Not something we can fetch and re-host (git::, s3::, an archive type
		// we cannot name). Hand the client the upstream source so terraform init
		// still works where it has direct network access, rather than failing
		// outright on a module we merely cannot cache.
		h.log.WarnContext(ctx, "module source is not cacheable, passing through",
			"module", fmt.Sprintf("%s/%s/%s", c.Namespace, c.Name, c.System),
			"version", c.Version, "source", redactSource(raw))
		loc.Bypass = raw
	}
	return json.Marshal(loc)
}

// redactSource renders a go-getter source for a log: private registries put
// access tokens in these.
func redactSource(raw string) string {
	getter := ""
	if m := forcedGetterRe.FindStringSubmatch(raw); m != nil {
		getter, raw = m[1]+"::", m[2]
	}
	u, err := url.Parse(raw)
	if err != nil {
		return getter + "(unparseable)"
	}
	return getter + fetch.Redact(u)
}

// rehostedGet builds the X-Terraform-Get value pointing at terrastrata's own
// archive endpoint, signed when auth is enabled so the (unauthenticated) archive
// route still only serves clients that came through the authenticated download
// endpoint.
func (h *Handler) rehostedGet(c Coordinates, src Source) string {
	get := RehostedGet(c, src)
	if h.signer == nil {
		return get
	}
	return get + h.signer.query(c, h.now())
}

// ArchiveHandler returns the http.HandlerFunc for the archive endpoint, which
// the caller mounts per ArchivePattern.
func (h *Handler) ArchiveHandler() http.HandlerFunc { return h.handleArchive }

// handleArchive serves the module archive.
func (h *Handler) handleArchive(w http.ResponseWriter, r *http.Request) {
	c, err := versionCoords(r)
	if err != nil {
		h.store.Reject(w, r, http.StatusBadRequest, err)
		return
	}
	// Authorize before anything else: an unsigned request must not read the
	// cache or reach upstream.
	if h.signer != nil {
		q := r.URL.Query()
		if err := h.signer.verify(c, q.Get(paramExpiry), q.Get(paramSignature), h.now()); err != nil {
			h.store.Reject(w, r, http.StatusForbidden, err)
			return
		}
	}
	if err := h.store.ServeBlob(w, r, pullthrough.Blob{
		Key:         ArchiveCacheKey(c),
		Resource:    "module_archive",
		ContentType: "application/octet-stream",
		Fetch:       func(ctx context.Context, dst io.Writer) error { return h.fetchArchive(ctx, c, dst) },
	}); err != nil {
		h.store.Fail(w, r, err)
	}
}

// fetchArchive downloads c's archive into dst, enforcing the size caps and, for
// a GitHub tarball, unwrapping it.
func (h *Handler) fetchArchive(ctx context.Context, c Coordinates, dst io.Writer) error {
	rc, src, err := h.openArchive(ctx, c)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	capped := iox.NewCapReader(rc, h.maxArchive)
	if src.Repack {
		err = repackStripRoot(dst, capped, h.maxUnpacked)
	} else {
		_, err = io.Copy(dst, capped)
	}
	if err != nil {
		return fmt.Errorf("modules: stage archive: %w", err)
	}
	return nil
}

// openArchive starts downloading c's archive. A bypassed location has no
// terrastrata-hosted archive, so requesting one is a 404: the client was handed
// the upstream URL and should never have come here.
func (h *Handler) openArchive(ctx context.Context, c Coordinates) (io.ReadCloser, Source, error) {
	loc, status, err := h.location(ctx, c)
	if err != nil {
		return nil, Source{}, err
	}
	for {
		if loc.Bypass != "" {
			return nil, Source{}, fmt.Errorf("%w: module source is not hosted by this registry", ErrNotFound)
		}
		rc, err := h.upstream.FetchArchive(ctx, loc.Source.URL)
		if err == nil || status != pullthrough.CacheHit {
			return rc, loc.Source, err
		}
		// The location is cached for good, but private registries hand out
		// signed URLs that expire. Once the archive itself has been evicted, the
		// old URL would keep failing forever, so ask for a current one.
		renewed, ok := h.renewLocation(ctx, c, loc)
		if !ok {
			return nil, Source{}, err
		}
		loc, status = renewed, pullthrough.CacheMiss
	}
}

// renewLocation resolves c again, replacing the cached location. It reports false
// when that yields nothing new to try.
func (h *Handler) renewLocation(ctx context.Context, c Coordinates, old location) (location, bool) {
	body, err := h.resolve(ctx, c)
	if err != nil {
		return location{}, false
	}
	loc, err := parseLocation(body)
	if err != nil || loc == old {
		return location{}, false
	}
	h.store.Write(ctx, LocationCacheKey(c), body)
	return loc, true
}

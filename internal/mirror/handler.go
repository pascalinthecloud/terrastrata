// Package mirror implements the Terraform provider network mirror protocol as a
// pull-through cache over an upstream provider registry. It validates request
// coordinates, translates registry responses into mirror responses, and serves
// provider archives from the cache, fetching from upstream on a miss.
//
// What happens on a hit, a miss or an outage is internal/pullthrough's business;
// this package supplies the protocol and the integrity rules.
package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/iox"
	"github.com/pascalinthecloud/terrastrata/internal/pullthrough"
)

// maxZipBytes caps a single provider archive we will stage and cache. Real
// provider zips are tens of MB; this guards against a hostile/broken upstream
// filling the disk. A stream exceeding it is rejected, never truncated.
const maxZipBytes = 1 << 30 // 1 GiB

// Metrics records cache outcomes. The server supplies a Prometheus-backed
// implementation; tests and bare setups can use NopMetrics.
type Metrics interface {
	// CacheLookup records whether a lookup for the given resource kind
	// ("versions", "archives", "zip") hit the cache.
	CacheLookup(resource string, hit bool)
	// VersionsIndexOutcome records how a versions-index request for the given
	// upstream hostname was satisfied; see the pullthrough.Outcome constants. The
	// hostname distinguishes which registry is degraded when several are
	// mirrored.
	VersionsIndexOutcome(upstream, outcome string)
}

// Versions-index outcome labels.
const (
	outcomeFresh       = pullthrough.OutcomeFresh
	outcomeRevalidated = pullthrough.OutcomeRevalidated
	outcomeCoalesced   = pullthrough.OutcomeCoalesced
	outcomeStale       = pullthrough.OutcomeStale
)

// NopMetrics is a no-op Metrics.
type NopMetrics struct{}

// CacheLookup implements Metrics and does nothing.
func (NopMetrics) CacheLookup(string, bool) {}

// VersionsIndexOutcome implements Metrics and does nothing.
func (NopMetrics) VersionsIndexOutcome(string, string) {}

// Handler serves the Terraform provider network mirror protocol, backed by a
// pull-through cache over an upstream provider registry.
type Handler struct {
	store   *pullthrough.Store
	metrics Metrics
	log     *slog.Logger

	// upstreams maps each registry hostname this mirror serves to its upstream
	// client, keyed by lowercased hostname. Requests addressing a hostname that
	// is not present are 404s: the network mirror protocol namespaces providers
	// by hostname, and silently proxying an unknown hostname to some other
	// upstream would cache that upstream's content under foreign cache keys
	// (aliasing).
	upstreams map[string]*Upstream

	// indexTTL is how long a cached versions index is served before it is
	// revalidated against upstream. Zero disables expiry (cache forever).
	indexTTL time.Duration

	// now returns the current time; overridable in tests for deterministic TTL.
	now func() time.Time
}

// Cache is the subset of internal/cache used by the handler.
type Cache = pullthrough.Cache

// Options configures a Handler. Cache, Upstreams and Logger are required.
type Options struct {
	Cache   Cache
	Metrics Metrics // defaults to NopMetrics{} when nil
	// Upstreams maps each registry hostname this mirror serves (the {hostname}
	// segment clients request) to its upstream client. Hostnames are matched
	// case-insensitively; requests for a hostname not present are rejected with
	// a 404. Use SingleUpstream for the common one-registry case.
	Upstreams map[string]*Upstream
	// StagingDir is a writable directory for verifying zips; created if absent.
	StagingDir string
	// IndexTTL is the versions-index freshness window; zero disables expiry.
	IndexTTL time.Duration
	Logger   *slog.Logger
}

// NewHandler builds a mirror Handler from Options, creating the staging
// directory if needed.
func NewHandler(opts Options) (*Handler, error) {
	if opts.Metrics == nil {
		opts.Metrics = NopMetrics{}
	}
	if len(opts.Upstreams) == 0 {
		return nil, errors.New("mirror: Options.Upstreams must have at least one entry")
	}
	// Normalize once so lookups can be a plain map hit rather than a scan.
	upstreams := make(map[string]*Upstream, len(opts.Upstreams))
	for hostname, u := range opts.Upstreams {
		if hostname == "" {
			return nil, errors.New("mirror: Options.Upstreams has an empty hostname")
		}
		if u == nil {
			return nil, fmt.Errorf("mirror: Options.Upstreams[%q] is nil", hostname)
		}
		upstreams[strings.ToLower(hostname)] = u
	}
	h := &Handler{
		upstreams: upstreams,
		metrics:   opts.Metrics,
		indexTTL:  opts.IndexTTL,
		now:       time.Now,
		log:       opts.Logger,
	}
	store, err := pullthrough.New(pullthrough.Options{
		Cache:      opts.Cache,
		StagingDir: opts.StagingDir,
		OnLookup:   func(resource string, hit bool) { h.metrics.CacheLookup(resource, hit) },
		Now:        func() time.Time { return h.now() },
		Logger:     opts.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("mirror: %w", err)
	}
	h.store = store
	return h, nil
}

// SingleUpstream builds the Upstreams map for a mirror serving one registry.
func SingleUpstream(hostname string, u *Upstream) map[string]*Upstream {
	return map[string]*Upstream{hostname: u}
}

// provider validates the request's hostname/namespace/type triple and enforces
// that it addresses a hostname this mirror serves.
func (h *Handler) provider(r *http.Request) (Coordinates, error) {
	c, err := ValidateProvider(r.PathValue("hostname"), r.PathValue("namespace"), r.PathValue("type"))
	if err != nil {
		return Coordinates{}, err
	}
	if _, ok := h.upstreams[c.Hostname]; !ok {
		return Coordinates{}, fmt.Errorf("%w: hostname %q is not served by this mirror", ErrNotFound, c.Hostname)
	}
	return c, nil
}

// upstreamFor returns the upstream client for c's hostname. Every path that
// reaches it has already gone through provider(), which rejects an unserved
// hostname, so a miss here would be a programming error rather than bad input.
func (h *Handler) upstreamFor(c Coordinates) *Upstream { return h.upstreams[c.Hostname] }

// reject maps a coordinate error to a client response: a hostname this mirror
// does not serve is a 404, any syntax error a 400.
func (h *Handler) reject(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, ErrNotFound) {
		status = http.StatusNotFound
	}
	h.store.Reject(w, r, status, err)
}

// Routes registers the mirror endpoints on a ServeMux. The caller owns the mux
// (and adds /health, /metrics, and middleware).
func (h *Handler) Routes(mux *http.ServeMux) {
	// Order doesn't matter: Go's ServeMux prefers the most specific pattern, so
	// the literal "index.json" wins over the "{versionfile}" wildcard.
	mux.HandleFunc("GET /{hostname}/{namespace}/{type}/index.json", h.handleVersions)
	mux.HandleFunc("GET /{hostname}/{namespace}/{type}/{versionfile}", h.handleArchives)
	mux.HandleFunc("GET /{hostname}/{namespace}/{type}/{version}/download/{platform}/{filename}", h.handleZip)
}

// handleVersions serves the versions index with TTL-based revalidation. Unlike
// archives and zips (immutable per version), the versions list grows over time.
func (h *Handler) handleVersions(w http.ResponseWriter, r *http.Request) {
	c, err := h.provider(r)
	if err != nil {
		h.reject(w, r, err)
		return
	}
	upstream := h.upstreamFor(c)
	res, err := h.store.Revalidate(r.Context(), pullthrough.Index{
		Key:      VersionsCacheKey(c),
		Resource: "versions",
		TTL:      h.indexTTL,
		Health:   upstream,
		Fetch: func(ctx context.Context) ([]byte, error) {
			versions, err := upstream.ListVersions(ctx, c)
			if err != nil {
				return nil, err
			}
			return json.Marshal(BuildVersionsIndex(versions))
		},
	})
	h.metrics.VersionsIndexOutcome(c.Hostname, res.Outcome)
	if err != nil {
		h.store.Fail(w, r, err)
		return
	}
	pullthrough.WriteJSON(w, res)
}

// handleArchives serves the archives index of one version.
func (h *Handler) handleArchives(w http.ResponseWriter, r *http.Request) {
	version, ok := strings.CutSuffix(r.PathValue("versionfile"), ".json")
	if !ok {
		// Not a "<version>.json" request — nothing else lives at this depth.
		http.NotFound(w, r)
		return
	}
	c, err := h.provider(r)
	if err == nil {
		c, err = c.withVersion(version)
	}
	if err != nil {
		h.reject(w, r, err)
		return
	}
	res, err := h.store.Document(r.Context(), pullthrough.Document{
		Key:      ArchivesCacheKey(c),
		Resource: "archives",
		Check:    func(body []byte) error { return checkArchivesIndex(c, body) },
		Build:    func(ctx context.Context) ([]byte, error) { return h.buildArchives(ctx, c) },
	})
	if err != nil {
		h.store.Fail(w, r, err)
		return
	}
	pullthrough.WriteJSON(w, res)
}

// buildArchives assembles the archives index for c's version from upstream.
func (h *Handler) buildArchives(ctx context.Context, c Coordinates) ([]byte, error) {
	upstream := h.upstreamFor(c)
	versions, err := upstream.ListVersions(ctx, c)
	if err != nil {
		return nil, err
	}
	platforms, err := PlatformsForVersion(versions, c.Version)
	if err != nil {
		return nil, err
	}
	idx, err := BuildArchivesIndex(ctx, upstream, c, platforms)
	if err != nil {
		return nil, err
	}
	if n := len(platforms) - len(idx.Archives); n > 0 {
		h.log.WarnContext(ctx, "left platforms with unusable metadata out of the archives index",
			"key", ArchivesCacheKey(c), "omitted", n)
	}
	return json.Marshal(idx)
}

// handleZip serves a provider archive.
func (h *Handler) handleZip(w http.ResponseWriter, r *http.Request) {
	c, err := h.provider(r)
	if err == nil {
		c, err = c.withVersion(r.PathValue("version"))
	}
	if err == nil {
		c, err = c.withDownload(r.PathValue("platform"), r.PathValue("filename"))
	}
	if err != nil {
		h.reject(w, r, err)
		return
	}
	if err := h.store.ServeBlob(w, r, pullthrough.Blob{
		Key:         ZipCacheKey(c),
		Resource:    "zip",
		ContentType: "application/zip",
		Fetch:       func(ctx context.Context, dst io.Writer) error { return h.fetchZip(ctx, c, dst) },
	}); err != nil {
		h.store.Fail(w, r, err)
	}
}

// fetchZip downloads c's archive into dst, verifying the upstream-published
// filename, the size cap, and the SHA-256. A filename mismatch is reported as
// not found: no such file exists.
func (h *Handler) fetchZip(ctx context.Context, c Coordinates, dst io.Writer) error {
	upstream := h.upstreamFor(c)
	osName, arch, _ := strings.Cut(c.Platform, "_")
	meta, err := upstream.GetDownload(ctx, c, osName, arch)
	if err != nil {
		return err
	}
	if meta.Filename != c.Filename {
		return fmt.Errorf("%w: requested filename does not match upstream", ErrNotFound)
	}
	// Refuse to mirror an archive the registry won't vouch for: without a
	// published checksum we cannot guarantee integrity, so we must not cache it.
	if !isSHA256Hex(meta.Shasum) {
		return fmt.Errorf("mirror: upstream checksum %q is not a SHA-256 hex digest", meta.Shasum)
	}

	rc, err := upstream.FetchZip(ctx, meta.DownloadURL)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(dst, hasher), iox.NewCapReader(rc, maxZipBytes)); err != nil {
		return fmt.Errorf("mirror: fetch zip: %w", err)
	}
	// Case-insensitive: registries publish lowercase hex, but uppercase is
	// equally valid and must not fail verification.
	if got := hex.EncodeToString(hasher.Sum(nil)); !strings.EqualFold(got, meta.Shasum) {
		return fmt.Errorf("mirror: upstream zip checksum mismatch: got %s, registry says %s", got, meta.Shasum)
	}
	return nil
}

// isSHA256Hex reports whether s is a hex-encoded SHA-256 digest.
func isSHA256Hex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

package modules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/fetch"
	"github.com/pascalinthecloud/terrastrata/internal/flight"
)

// defaultModulesPath is the module API prefix assumed when an upstream does not
// answer service discovery. It is what registry.terraform.io and everything
// modelled on it serves.
const defaultModulesPath = "/v1/modules/"

const (
	// discoveryRetryAfter bounds how often discovery is repeated against a
	// registry that offers none, so its absence costs one extra request every
	// few minutes rather than one per module request.
	discoveryRetryAfter = 5 * time.Minute
	// discoveryErrorRetryAfter is the same after a failure that says nothing
	// about whether the registry offers discovery. It is short because requests
	// go to a guessed path until then.
	discoveryErrorRetryAfter = 15 * time.Second
)

// Operation labels on upstream request metrics.
const (
	opDiscovery = "module_discovery"
	opVersions  = "module_versions"
	opDownload  = "module_download"
	opArchive   = "module_archive"
)

// errNoService reports a registry that answered service discovery without naming
// a usable module service.
var errNoService = errors.New("no modules.v1 service advertised")

// Upstream talks to a Terraform module registry using the module registry
// protocol. Unlike the provider path — where terrastrata translates the registry
// protocol into the network mirror protocol — modules have no mirror protocol,
// so terrastrata speaks the same protocol in both directions and acts as a
// caching registry.
type Upstream struct {
	client *fetch.Client

	// allowHTTP permits plain-http archive URLs. Derived from the base URL's
	// scheme: an operator who configured an http:// upstream (local dev) has
	// opted out of TLS; against an https registry a plain-http source would be a
	// downgrade and is refused.
	allowHTTP bool

	log *slog.Logger

	// Service discovery state. The module registry protocol says a client reads
	// /.well-known/terraform.json and uses the modules.v1 path it advertises;
	// hardcoding /v1/modules/ works for registry.terraform.io but 404s against a
	// private registry (Artifactory, Nexus) that advertises its own path.
	//
	// Discovery is lazy rather than done at startup: a registry that is briefly
	// unreachable must not stop terrastrata from starting or from serving what it
	// already has cached.
	discovery flight.Group

	mu          sync.Mutex
	modulesPath string    // resolved absolute prefix, ending in "/"; empty until discovered
	lastAttempt time.Time // when discovery last came up empty, for the retry cooldown
	guessing    bool      // the last attempt failed without a verdict; see modulesAPI
}

// NewUpstream constructs an Upstream client. base must be an absolute URL with
// no trailing slash (config.FromEnv guarantees this).
func NewUpstream(base, userAgent string, timeout time.Duration, log *slog.Logger, opts ...fetch.Option) *Upstream {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Upstream{
		client:    fetch.New(base, userAgent, timeout, opts...),
		allowHTTP: strings.HasPrefix(base, "http://"),
		log:       log,
	}
}

// Degraded reports whether the registry failed recently.
func (u *Upstream) Degraded() bool { return u.client.Degraded() }

// MarkDegraded records that the registry is not answering in useful time.
func (u *Upstream) MarkDegraded() { u.client.MarkDegraded() }

// modulesAPI returns the absolute prefix for module API requests, ending in "/".
//
// The first call performs service discovery against the upstream; the answer is
// cached for the life of the process, since a registry moving its API path is not
// something that happens under a running client. Without an answer the result is
// defaultModulesPath, and discovery is repeated after a cooldown.
//
// guessed distinguishes the two reasons for having no answer. A registry that
// answered but offers no discovery, or refuses it, is taken to use the default
// path. One that could not be asked might keep its API elsewhere, so a 404 from the default path
// proves nothing.
func (u *Upstream) modulesAPI(ctx context.Context) (prefix string, guessed bool) {
	if prefix, guessed, ok := u.knownAPI(); ok {
		return prefix, guessed
	}
	prefix, _, err := flight.Do(ctx, &u.discovery, "", u.discoverModulesAPI)

	u.mu.Lock()
	defer u.mu.Unlock()
	if err == nil {
		if u.modulesPath == "" {
			u.log.InfoContext(ctx, "module API path resolved by service discovery", "upstream", u.client.Base(), "path", prefix)
		}
		u.modulesPath = prefix
		return prefix, false
	}
	if ctx.Err() != nil {
		return u.client.Base() + defaultModulesPath, true // the caller left; nothing was learned
	}
	u.lastAttempt = time.Now()
	u.guessing = !fetch.IsVerdict(err) && !errors.Is(err, errNoService)
	u.log.WarnContext(ctx, "module service discovery failed, assuming the default API path",
		"upstream", u.client.Base(), "path", defaultModulesPath, "err", err)
	return u.client.Base() + defaultModulesPath, u.guessing
}

// knownAPI answers modulesAPI without a request, if an earlier one still counts.
func (u *Upstream) knownAPI() (prefix string, guessed, ok bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.modulesPath != "" {
		return u.modulesPath, false, true
	}
	cooldown := discoveryRetryAfter
	if u.guessing {
		cooldown = discoveryErrorRetryAfter
	}
	if u.lastAttempt.IsZero() || time.Since(u.lastAttempt) >= cooldown {
		return "", false, false
	}
	return u.client.Base() + defaultModulesPath, u.guessing, true
}

// discoverModulesAPI reads /.well-known/terraform.json and resolves the
// modules.v1 service it advertises. The value may be relative (the usual case)
// or absolute, and is resolved against the discovery document's own URL, as the
// protocol requires and as Terraform's client does.
func (u *Upstream) discoverModulesAPI(ctx context.Context) (string, error) {
	endpoint := u.client.Base() + "/.well-known/terraform.json"
	doc, err := u.client.GetDocument(ctx, opDiscovery, endpoint)
	if err != nil {
		return "", err
	}
	// Decoded loosely: other services may advertise objects rather than strings.
	var services map[string]any
	if err := json.Unmarshal(doc.Body, &services); err != nil {
		return "", fmt.Errorf("modules: decode %s: %w (%w)", endpoint, err, errNoService)
	}
	advertised, _ := services["modules.v1"].(string)
	if advertised == "" {
		return "", fmt.Errorf("modules: %s: %w", endpoint, errNoService)
	}

	base, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("modules: parse %s: %w", endpoint, err)
	}
	ref, err := url.Parse(advertised)
	if err != nil {
		return "", fmt.Errorf("modules: parse modules.v1 %q: %w (%w)", advertised, err, errNoService)
	}
	resolved := base.ResolveReference(ref)
	// A discovery document must not talk us into a plaintext API when the
	// upstream itself is https; that would be a downgrade an attacker on the
	// path could ask for.
	if resolved.Scheme != "https" && (resolved.Scheme != "http" || !u.allowHTTP) {
		return "", fmt.Errorf("modules: modules.v1 %q is not https (%w)", advertised, errNoService)
	}
	out := resolved.String()
	if !strings.HasSuffix(out, "/") {
		out += "/"
	}
	return out, nil
}

// AllowHTTP reports whether plain-http archive sources are tolerated.
func (u *Upstream) AllowHTTP() bool { return u.allowHTTP }

// get requests a module API document below the discovered prefix.
func (u *Upstream) get(ctx context.Context, operation, path string) (doc fetch.Document, endpoint string, err error) {
	prefix, guessed := u.modulesAPI(ctx)
	endpoint = prefix + path
	doc, err = u.client.GetDocument(ctx, operation, endpoint)
	if guessed && errors.Is(err, ErrNotFound) {
		// Passing this on as "no such module" would fail a client that could
		// have been given a stale copy, and send its owner looking for a module
		// that is right where it always was.
		err = fmt.Errorf("modules: %s answered 404, but service discovery failed and its module API may be elsewhere", endpoint)
	}
	return doc, endpoint, err
}

// ListVersions returns the raw versions document for a module via
// GET {modules.v1}/:namespace/:name/:system/versions. The body is returned as
// received (after a well-formedness check) because terrastrata serves the same
// protocol it consumes.
func (u *Upstream) ListVersions(ctx context.Context, c Coordinates) ([]byte, error) {
	doc, endpoint, err := u.get(ctx, opVersions, fmt.Sprintf("%s/%s/%s/versions",
		url.PathEscape(c.Namespace), url.PathEscape(c.Name), url.PathEscape(c.System)))
	if err != nil {
		return nil, err
	}
	// Validate before caching so a proxy error page never becomes a cached
	// "versions" document.
	var parsed VersionsResponse
	if err := json.Unmarshal(doc.Body, &parsed); err != nil {
		return nil, fmt.Errorf("modules: decode %s: %w", endpoint, err)
	}
	if len(parsed.Modules) == 0 {
		return nil, fmt.Errorf("modules: %s returned no modules", endpoint)
	}
	return doc.Body, nil
}

// Location resolves a module version's source via
// GET {modules.v1}/:namespace/:name/:system/:version/download, which answers with
// the X-Terraform-Get header. The spec prescribes 204 No Content; some
// registries answer 200, so both are accepted.
//
// A relative header value is resolved against the download endpoint's URL, as
// the protocol requires and as Terraform's own client does.
func (u *Upstream) Location(ctx context.Context, c Coordinates) (string, error) {
	doc, endpoint, err := u.get(ctx, opDownload, fmt.Sprintf("%s/%s/%s/%s/download",
		url.PathEscape(c.Namespace), url.PathEscape(c.Name),
		url.PathEscape(c.System), url.PathEscape(c.Version)))
	if err != nil {
		return "", err
	}
	get := doc.Header.Get("X-Terraform-Get")
	if get == "" {
		return "", fmt.Errorf("modules: %s returned no X-Terraform-Get header", endpoint)
	}
	return resolveLocation(endpoint, get)
}

// resolveLocation turns a possibly-relative X-Terraform-Get value into an
// absolute source. Relative values are resolved against the download endpoint,
// per the protocol.
func resolveLocation(endpoint, get string) (string, error) {
	if !strings.HasPrefix(get, "/") && !strings.HasPrefix(get, "./") && !strings.HasPrefix(get, "../") {
		return get, nil
	}
	base, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("modules: parse download endpoint %q: %w", endpoint, err)
	}
	ref, err := url.Parse(get)
	if err != nil {
		return "", fmt.Errorf("modules: parse X-Terraform-Get from %s: malformed url", endpoint)
	}
	return base.ResolveReference(ref).String(), nil
}

// FetchArchive streams a module archive from an absolute URL. The caller owns
// and must Close the returned reader. Only https is permitted, plus plain http
// when the upstream base itself is http.
func (u *Upstream) FetchArchive(ctx context.Context, archiveURL string) (io.ReadCloser, error) {
	return u.client.GetArchive(ctx, opArchive, archiveURL)
}

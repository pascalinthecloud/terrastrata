// Package fetch is the HTTP client terrastrata uses to talk to upstream
// registries and the archive hosts they point at.
//
// Both protocols (provider mirror and module registry) go through it, so every
// outbound request gets the same treatment:
//
//   - https only, on every redirect hop as well as the first request, unless the
//     operator configured an http:// upstream;
//   - bounded in time: metadata by a total deadline, archives by a stall timeout
//     plus a generous overall ceiling. Requests run detached from the client that
//     triggered them (see internal/flight), so nothing else would ever end them;
//   - bounded in size, failing rather than truncating;
//   - retried when a failure is quick and transient;
//   - measured, with the registry's recent health remembered so callers holding a
//     stale copy can serve it without waiting out another timeout;
//   - free of credentials and signed query strings in errors and logs.
package fetch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/iox"
)

// ErrNotFound reports a definitive 404 from upstream. Handlers map it to a 404,
// where every other failure is a 502.
var ErrNotFound = errors.New("upstream: not found")

// errInsecure reports a URL refused for not being https.
var errInsecure = errors.New("https required")

const (
	// maxAttempts bounds how often one request is tried.
	maxAttempts = 3
	// retryBase is the first retry's nominal delay; it doubles per attempt.
	retryBase = 200 * time.Millisecond
	// maxRetryAfter is the longest Retry-After worth waiting for with a client
	// on the line. Anything longer fails the request right away.
	maxRetryAfter = 3 * time.Second

	// maxDocumentBytes caps a metadata document.
	maxDocumentBytes = 8 << 20
	// maxTransferTime is the ceiling on one archive download. The stall timeout
	// is what normally catches a stuck transfer; this only stops a peer that
	// trickles bytes just fast enough to never look stalled.
	maxTransferTime = time.Hour
	// maxRedirects matches net/http's default.
	maxRedirects = 10

	// degradedFor is how long a registry counts as degraded after a failure.
	degradedFor = 30 * time.Second
)

// Request outcomes, as metric label values.
const (
	OutcomeOK          = "ok"
	OutcomeNotFound    = "not_found"
	OutcomeRateLimited = "rate_limited"
	OutcomeClientError = "client_error"
	OutcomeServerError = "server_error"
	OutcomeTimeout     = "timeout"
	OutcomeError       = "error"
)

// Metrics records outbound requests.
type Metrics interface {
	// UpstreamRequest records one attempt against upstream. Operation names the
	// kind of request ("versions", "download", "archive", ...). For archives the
	// duration covers the whole transfer.
	UpstreamRequest(upstream, operation, outcome string, d time.Duration)
	// UpstreamBytes records body bytes received.
	UpstreamBytes(upstream, operation string, n int64)
}

type nopMetrics struct{}

func (nopMetrics) UpstreamRequest(string, string, string, time.Duration) {}
func (nopMetrics) UpstreamBytes(string, string, int64)                   {}

// Client talks to one upstream registry.
type Client struct {
	name    string
	base    *url.URL      // without userinfo
	user    *url.Userinfo // from the configured base URL; sent to that origin only
	ua      string
	timeout time.Duration
	http    *http.Client
	metrics Metrics

	// degradedUntil is the UnixNano instant until which the registry counts as
	// degraded; zero when healthy.
	degradedUntil atomic.Int64
}

// Option configures a Client.
type Option func(*Client)

// WithMetrics records requests under the given upstream label.
func WithMetrics(name string, m Metrics) Option {
	return func(c *Client) { c.name, c.metrics = name, m }
}

// New returns a Client for the registry at base, an absolute URL without a
// trailing slash (config.FromEnv guarantees this). timeout bounds one metadata
// request end to end, and the longest silence tolerated during a download.
func New(base, userAgent string, timeout time.Duration, opts ...Option) *Client {
	u, err := url.Parse(base)
	if err != nil {
		// Unreachable for a validated base. An empty URL makes every request
		// fail its scheme check instead of panicking here.
		u = &url.URL{}
	}
	c := &Client{
		name:    u.Host,
		user:    u.User,
		ua:      userAgent,
		timeout: timeout,
		metrics: nopMetrics{},
	}
	stripped := *u
	stripped.User = nil
	c.base = &stripped

	c.http = &http.Client{
		CheckRedirect: c.checkRedirect,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   16, // archives indexes fan out per platform
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Base returns the registry's base URL, without credentials or trailing slash.
func (c *Client) Base() string { return c.base.String() }

// Degraded reports whether the registry failed recently enough that a caller
// holding a stale copy should serve it rather than wait on another attempt.
// Callers with nothing to fall back on should try regardless.
func (c *Client) Degraded() bool { return time.Now().UnixNano() < c.degradedUntil.Load() }

// MarkDegraded records that the registry is not answering in useful time. The
// next metadata response clears it.
func (c *Client) MarkDegraded() {
	c.degradedUntil.Store(time.Now().Add(degradedFor).UnixNano())
}

// checkScheme refuses anything but https, except that an http:// upstream (local
// development, MinIO) has opted the operator out of TLS.
func (c *Client) checkScheme(u *url.URL) error {
	if u.Host != "" && (u.Scheme == "https" || (u.Scheme == "http" && c.base.Scheme == "http")) {
		return nil
	}
	return fmt.Errorf("refusing url %q (%w)", Redact(u), errInsecure)
}

// checkRedirect applies checkScheme to every hop. Without it an https URL could
// redirect to http, and an archive with no published checksum would then arrive
// over a connection anyone on the path can rewrite.
func (c *Client) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	// net/http carries the header along to any subdomain, and to any other port
	// of the same host. Neither has to be the registry.
	if !c.isBase(req.URL) {
		req.Header.Del("Authorization")
	}
	return c.checkScheme(req.URL)
}

// isBase reports whether u has the configured registry's origin.
func (c *Client) isBase(u *url.URL) bool {
	return u.Scheme == c.base.Scheme &&
		strings.EqualFold(u.Hostname(), c.base.Hostname()) &&
		port(u) == port(c.base)
}

// port returns u's port, spelled out when it is the scheme's default.
func port(u *url.URL) string {
	switch p := u.Port(); {
	case p != "":
		return p
	case u.Scheme == "https":
		return "443"
	default:
		return "80"
	}
}

// Document is a metadata response, read whole.
type Document struct {
	Header http.Header
	Body   []byte
}

// GetDocument fetches a small metadata document. It accepts 200 and 204, maps a
// 404 to ErrNotFound, and feeds the registry's health state.
func (c *Client) GetDocument(ctx context.Context, operation, endpoint string) (Document, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var doc Document
	err := c.retry(ctx, func() error {
		start := time.Now()
		resp, err := c.do(ctx, endpoint, "application/json")
		if err != nil {
			c.observe(operation, err, start)
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := iox.ReadAll(resp.Body, maxDocumentBytes)
		c.metrics.UpstreamBytes(c.name, operation, int64(len(body)))
		if err != nil {
			err = fmt.Errorf("upstream: read %s: %w", redactString(endpoint), clean(err))
			c.observe(operation, err, start)
			return err
		}
		c.observe(operation, nil, start)
		doc = Document{Header: resp.Header, Body: body}
		return nil
	})
	c.recordHealth(err)
	return doc, err
}

// GetJSON fetches a metadata document and decodes it into dst.
func (c *Client) GetJSON(ctx context.Context, operation, endpoint string, dst any) error {
	doc, err := c.GetDocument(ctx, operation, endpoint)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(doc.Body, dst); err != nil {
		return fmt.Errorf("upstream: decode %s: %w", redactString(endpoint), err)
	}
	return nil
}

// GetArchive opens a download of arbitrary size. The caller must Close the
// reader, and must treat a read error as a failed download: the stream ends in
// io.EOF only when it arrived whole.
func (c *Client) GetArchive(ctx context.Context, operation, endpoint string) (io.ReadCloser, error) {
	// Two layers: the ceiling on the whole transfer, and a cancel the stall
	// timer can pull with a cause.
	ctx, cancelTotal := context.WithTimeout(ctx, maxTransferTime)
	ctx, cancel := context.WithCancelCause(ctx)

	var (
		resp  *http.Response
		start time.Time
	)
	err := c.retry(ctx, func() error {
		start = time.Now()
		var err error
		resp, err = c.do(ctx, endpoint, "") //nolint:bodyclose // closed by the archive returned below
		if err != nil {
			c.observe(operation, err, start)
		}
		return err
	})
	if err != nil {
		cancel(nil)
		cancelTotal()
		return nil, err
	}
	return &archive{
		body:   iox.NewStallReader(ctx, cancel, resp.Body, c.timeout),
		cancel: cancelTotal,
		done:   func(err error) { c.observe(operation, err, start) },
		count:  func(n int64) { c.metrics.UpstreamBytes(c.name, operation, n) },
	}, nil
}

// archive is a download in progress. It records its outcome once, when the
// transfer finishes, fails, or is abandoned.
type archive struct {
	body   io.ReadCloser
	cancel context.CancelFunc
	done   func(error)
	count  func(int64)
	ended  bool
}

func (a *archive) Read(p []byte) (int, error) {
	n, err := a.body.Read(p)
	a.count(int64(n))
	switch {
	case errors.Is(err, io.EOF):
		a.finish(nil)
	case err != nil:
		err = fmt.Errorf("upstream: download interrupted: %w", clean(err))
		a.finish(err)
	}
	return n, err
}

func (a *archive) Close() error {
	a.finish(errors.New("abandoned"))
	err := a.body.Close()
	a.cancel()
	return err
}

func (a *archive) finish(err error) {
	if !a.ended {
		a.ended = true
		a.done(err)
	}
}

// statusError is a response the caller cannot use.
type statusError struct {
	endpoint   string
	status     string
	code       int
	retryAfter time.Duration
}

func (e *statusError) Error() string {
	return fmt.Sprintf("upstream: GET %s: unexpected status %s", e.endpoint, e.status)
}

// do issues one GET and classifies the response. A returned response always has
// a usable status, and its body is the caller's to close.
func (c *Client) do(ctx context.Context, endpoint, accept string) (*http.Response, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("upstream: %w (unparseable url)", errInsecure)
	}
	if err := c.checkScheme(u); err != nil {
		return nil, fmt.Errorf("upstream: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("upstream: %w", clean(err))
	}
	req.Header.Set("User-Agent", c.ua)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	// Credentials configured in UPSTREAM_BASE go to that origin and nowhere
	// else. Keeping them off every URL string is what keeps them out of errors,
	// logs, cached documents, and the sources handed to clients.
	if c.user != nil && u.User == nil && c.isBase(u) {
		password, _ := c.user.Password()
		req.SetBasicAuth(c.user.Username(), password)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upstream: GET %s: %w", Redact(u), clean(err))
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return resp, nil
	}
	// Drain a little so the connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	return nil, &statusError{
		endpoint:   Redact(u),
		status:     resp.Status,
		code:       resp.StatusCode,
		retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
	}
}

// IsVerdict reports whether err is the registry's considered answer to a request,
// a 404 or another refusal, rather than a failure that may be gone next time.
func IsVerdict(err error) bool {
	if errors.Is(err, ErrNotFound) {
		return true
	}
	var se *statusError
	return errors.As(err, &se) && se.code >= 400 && se.code < 500 &&
		se.code != http.StatusRequestTimeout && se.code != http.StatusTooManyRequests
}

// retry runs attempt until it succeeds, fails for good, or runs out of tries.
func (c *Client) retry(ctx context.Context, attempt func() error) error {
	for i := 0; ; i++ {
		err := attempt()
		if err == nil || i == maxAttempts-1 {
			return err
		}
		delay, ok := retryDelay(err, i)
		if !ok {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
	}
}

// retryDelay decides whether err is worth another attempt, and when.
//
// Only quick failures qualify: a refused or reset connection, a 5xx, a 429. A
// timeout does not, since the caller has already waited that long once and
// repeating it multiplies an outage instead of riding out a blip.
func retryDelay(err error, attempt int) (time.Duration, bool) {
	backoff := retryBase << attempt
	backoff += rand.N(backoff) //nolint:gosec // jitter, not a secret

	var se *statusError
	switch {
	case errors.As(err, &se):
		if se.code != http.StatusTooManyRequests && se.code < 500 || se.code == http.StatusNotImplemented {
			return 0, false
		}
		if se.retryAfter > maxRetryAfter {
			return 0, false
		}
		return max(backoff, se.retryAfter), true
	case errors.Is(err, ErrNotFound), errors.Is(err, errInsecure), errors.Is(err, iox.ErrTooLarge),
		errors.Is(err, context.Canceled), isTimeout(err):
		return 0, false
	}
	return backoff, true
}

// recordHealth updates the degraded state from a metadata request's final
// outcome. Any deliberate answer, a 404 included, proves the registry is up. A
// request we canceled ourselves says nothing either way.
func (c *Client) recordHealth(err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	switch outcome(err) {
	case OutcomeTimeout, OutcomeError, OutcomeServerError, OutcomeRateLimited:
		c.MarkDegraded()
	default:
		c.degradedUntil.Store(0)
	}
}

func (c *Client) observe(operation string, err error, start time.Time) {
	c.metrics.UpstreamRequest(c.name, operation, outcome(err), time.Since(start))
}

// outcome classifies an error into a bounded set of metric labels.
func outcome(err error) string {
	var se *statusError
	switch {
	case err == nil:
		return OutcomeOK
	case errors.Is(err, ErrNotFound):
		return OutcomeNotFound
	case errors.As(err, &se):
		switch {
		case se.code == http.StatusTooManyRequests:
			return OutcomeRateLimited
		case se.code >= 500:
			return OutcomeServerError
		default:
			return OutcomeClientError
		}
	case isTimeout(err):
		return OutcomeTimeout
	default:
		return OutcomeError
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, iox.ErrStalled) ||
		(errors.As(err, &ne) && ne.Timeout())
}

// parseRetryAfter reads the delay-seconds form of Retry-After. The HTTP-date
// form is ignored, which leaves the normal backoff in place.
func parseRetryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(min(secs, 24*60*60)) * time.Second
}

// Redact renders a URL for logs and errors without its credentials or query.
// Archive hosts redirect to pre-signed URLs, whose query string is itself a
// credential until it expires.
func Redact(u *url.URL) string {
	r := *u
	r.User = nil
	if r.RawQuery != "" {
		r.RawQuery = "redacted"
	}
	r.Fragment = ""
	return r.String()
}

// redactString is Redact for a URL still in string form.
func redactString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparseable url)"
	}
	return Redact(u)
}

// clean unwraps a *url.Error, which repeats the full URL of the hop that failed
// (signed query included) in its message.
func clean(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

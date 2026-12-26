// Package pullthrough is the request-side half of the cache: look something up,
// fetch it once when it is missing no matter how many clients are asking, store
// it, and serve it.
//
// The provider mirror and the module registry differ in protocol, not in this.
// They describe what to fetch and how to check it; how a miss, a stale copy, an
// outage, a full disk or a torn read is handled lives here, once.
//
// Three kinds of object exist: an index that grows over time and is revalidated
// (Revalidate), a document that never changes once published (Document), and an
// archive too large to hold in memory (ServeBlob).
package pullthrough

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/fetch"
	"github.com/pascalinthecloud/terrastrata/internal/flight"
	"github.com/pascalinthecloud/terrastrata/internal/freshness"
	"github.com/pascalinthecloud/terrastrata/internal/httpx"
	"github.com/pascalinthecloud/terrastrata/internal/iox"
)

const (
	// maxDocumentBytes caps a cached document read into memory. It leaves room
	// for the freshness envelope around the largest document fetch accepts, and
	// exists because the durable layer is writable by others: an oversized
	// object there must not exhaust this process's memory.
	maxDocumentBytes = 16 << 20

	// defaultStaleWait is how long a client waits for a revalidation when there
	// is a stale copy to serve instead.
	defaultStaleWait = 5 * time.Second

	// refreshEvery limits how often one index is refetched in the background while
	// its upstream is degraded.
	refreshEvery = 30 * time.Second

	// maxClockSkew is how far in the future an index may claim to have been
	// fetched before it is considered expired. Without the limit, a replica with
	// a fast clock (or anyone who can write to the bucket) could stamp an index
	// that never expires, pinning clients to an old version list.
	maxClockSkew = 5 * time.Minute

	// StatusClientClosedRequest is nginx's convention for a client that hung up
	// before its response was ready. Nobody receives it. It keeps impatient
	// clients out of the 5xx rate in metrics and logs.
	StatusClientClosedRequest = 499
)

// X-Cache header values.
const (
	CacheHit   = "HIT"
	CacheMiss  = "MISS"
	CacheStale = "STALE"
)

// Outcomes of an index request, as metric label values.
const (
	OutcomeFresh       = "fresh"       // served within its TTL
	OutcomeRevalidated = "revalidated" // this request refetched it
	OutcomeCoalesced   = "coalesced"   // shared another request's refetch
	OutcomeStale       = "stale"       // last known good, upstream did not deliver
	OutcomeNotFound    = "not_found"   // upstream says it does not exist
	OutcomeCanceled    = "canceled"    // the client left before there was an answer
	OutcomeError       = "error"       // upstream failed and nothing was cached
)

// FailureOutcome classifies a failed request. Only OutcomeError is a problem on
// this side or upstream; keeping typos and impatient clients out of it is what
// makes the series fit to alert on.
func FailureOutcome(ctx context.Context, err error) string {
	switch {
	case ctx.Err() != nil:
		return OutcomeCanceled
	case errors.Is(err, fetch.ErrNotFound):
		return OutcomeNotFound
	default:
		return OutcomeError
	}
}

// Cache is the subset of internal/cache used here.
type Cache interface {
	Get(ctx context.Context, key string) (io.ReadCloser, bool, error)
	Put(ctx context.Context, key string, r io.Reader) error
}

// Health is an upstream's recent condition; *fetch.Client implements it.
type Health interface {
	// Degraded reports whether the upstream failed recently.
	Degraded() bool
	// MarkDegraded records that it did not answer in useful time.
	MarkDegraded()
}

// Options configures a Store. Cache, StagingDir and Logger are required.
type Options struct {
	Cache Cache
	// StagingDir holds archives while they are verified. It must be on a
	// writable volume: the container's root filesystem is read-only.
	StagingDir string
	// OnLookup records a cache lookup per resource kind.
	OnLookup func(resource string, hit bool)
	// Now returns the current time; defaults to time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Store serves objects through the cache.
type Store struct {
	cache     Cache
	staging   string
	onLookup  func(string, bool)
	now       func() time.Time
	log       *slog.Logger
	staleWait time.Duration
	group     flight.Group

	// attempts holds when each cached index was last refetched without success.
	attemptsMu sync.Mutex
	attempts   map[string]time.Time
}

// New builds a Store, creating the staging directory if needed.
func New(opts Options) (*Store, error) {
	if err := os.MkdirAll(opts.StagingDir, 0o750); err != nil {
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	s := &Store{
		cache:     opts.Cache,
		staging:   opts.StagingDir,
		onLookup:  opts.OnLookup,
		now:       opts.Now,
		log:       opts.Logger,
		staleWait: defaultStaleWait,
		attempts:  map[string]time.Time{},
	}
	if s.onLookup == nil {
		s.onLookup = func(string, bool) {}
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s, nil
}

// Result is a document ready to serve.
type Result struct {
	Body    []byte
	Cache   string // X-Cache value
	Outcome string // set by Revalidate, including when it returns an error
}

// Index describes a document that changes over time and is revalidated on a TTL.
type Index struct {
	Key      string
	Resource string        // lookup label
	TTL      time.Duration // zero or less never expires
	Health   Health
	// Fetch retrieves the current document. It must reject a response that is
	// not a usable index: whatever it returns replaces the last known good copy.
	Fetch func(ctx context.Context) ([]byte, error)
}

// Revalidate returns an index, refetching it once its TTL has passed.
//
// Surviving a registry outage is the point of the mirror, so a client holding
// out for a refetch never waits long when a stale copy exists: it is served as
// soon as the refetch fails or staleWait passes, and immediately while the
// upstream is known to be degraded. A refetch outlives the clients waiting on
// it, so a slow registry still ends up refreshing the cache.
//
// Degraded covers a whole registry, but can be the doing of one broken document in
// it. So a stale copy served for that reason is refetched in the background, and
// the other indexes stay current.
func (s *Store) Revalidate(ctx context.Context, ix Index) (Result, error) {
	cached, fetchedAt, hit := s.loadIndex(ctx, ix.Key)
	if hit && s.fresh(fetchedAt, ix.TTL) {
		s.onLookup(ix.Resource, true)
		return Result{Body: cached, Cache: CacheHit, Outcome: OutcomeFresh}, nil
	}
	stale := Result{Body: cached, Cache: CacheStale, Outcome: OutcomeStale}

	refetch := func(ctx context.Context) ([]byte, error) {
		body, err := ix.Fetch(ctx)
		if err != nil {
			return nil, err
		}
		s.storeIndex(ctx, ix.Key, body)
		s.attempted(ix.Key, false)
		return body, nil
	}

	if hit && ix.Health.Degraded() {
		if s.refreshDue(ix.Key) {
			s.refresh(ctx, ix.Key, refetch)
		}
		s.onLookup(ix.Resource, true)
		s.log.DebugContext(ctx, "serving stale index, upstream is degraded",
			"key", ix.Key, "age", s.now().Sub(fetchedAt).Round(time.Second))
		return stale, nil
	}

	wait := ctx
	if hit {
		s.attempted(ix.Key, true)
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, s.staleWait)
		defer cancel()
	}
	body, led, err := flight.Do(wait, &s.group, ix.Key, refetch)

	if err == nil {
		s.onLookup(ix.Resource, false)
		// Only the request that fetched counts as a revalidation, so that series
		// tracks real upstream traffic rather than the size of the herd.
		outcome := OutcomeCoalesced
		if led {
			outcome = OutcomeRevalidated
		}
		return Result{Body: body, Cache: CacheMiss, Outcome: outcome}, nil
	}

	// A definitive 404 means the thing was removed, and is passed on. Anything
	// else is upstream's problem, not the client's.
	if hit && ctx.Err() == nil && !errors.Is(err, fetch.ErrNotFound) {
		if wait.Err() != nil {
			// Not failed yet, but too slow to be worth making the next client
			// wait for as well. A late success clears this.
			ix.Health.MarkDegraded()
		}
		s.onLookup(ix.Resource, true)
		s.log.WarnContext(ctx, "serving stale index after upstream failure",
			"key", ix.Key, "age", s.now().Sub(fetchedAt).Round(time.Second), "err", err)
		return stale, nil
	}
	s.onLookup(ix.Resource, false)
	return Result{Outcome: FailureOutcome(ctx, err)}, err
}

// refresh runs refetch without waiting for it.
func (s *Store) refresh(ctx context.Context, key string, refetch func(context.Context) ([]byte, error)) {
	s.attempted(key, true)
	// The work is detached from its caller, so one that has already left starts it
	// all the same.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	_, _, _ = flight.Do(gone, &s.group, key, func(ctx context.Context) ([]byte, error) {
		body, err := refetch(ctx)
		if err != nil {
			s.log.WarnContext(ctx, "background refresh of a stale index failed", "key", key, "err", err)
		}
		return body, err
	})
}

// refreshDue reports whether key may be refetched in the background again.
func (s *Store) refreshDue(key string) bool {
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	last, ok := s.attempts[key]
	return !ok || s.now().Sub(last) >= refreshEvery
}

// attempted notes that a refetch of key has started, or that it is over and done.
func (s *Store) attempted(key string, started bool) {
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	if started {
		s.attempts[key] = s.now()
	} else {
		delete(s.attempts, key)
	}
}

// fresh reports whether an index fetched at fetchedAt is within ttl.
func (s *Store) fresh(fetchedAt time.Time, ttl time.Duration) bool {
	if ttl <= 0 {
		return true
	}
	age := s.now().Sub(fetchedAt)
	return age < ttl && age > -maxClockSkew
}

func (s *Store) loadIndex(ctx context.Context, key string) (body []byte, fetchedAt time.Time, hit bool) {
	raw, ok := s.read(ctx, key)
	if !ok {
		return nil, time.Time{}, false
	}
	return freshness.Unwrap(raw)
}

func (s *Store) storeIndex(ctx context.Context, key string, body []byte) {
	wrapped, err := freshness.Wrap(body, s.now())
	if err != nil {
		s.log.WarnContext(ctx, "index envelope marshal failed", "key", key, "err", err)
		return
	}
	s.store(ctx, key, bytes.NewReader(wrapped))
}

// Document describes a document that never changes once it exists.
type Document struct {
	Key      string
	Resource string // lookup label
	// Check rejects a cached copy that cannot be used; it is then rebuilt.
	Check func(body []byte) error
	// Build produces the document from upstream.
	Build func(ctx context.Context) ([]byte, error)
}

// Document returns a cached document, building it on a miss.
func (s *Store) Document(ctx context.Context, d Document) (Result, error) {
	body, hit := s.read(ctx, d.Key)
	if hit {
		if err := d.Check(body); err != nil {
			s.log.WarnContext(ctx, "discarding unusable cached document", "key", d.Key, "err", err)
			hit = false
		}
	}
	s.onLookup(d.Resource, hit)
	if hit {
		return Result{Body: body, Cache: CacheHit}, nil
	}

	body, _, err := flight.Do(ctx, &s.group, d.Key, func(ctx context.Context) ([]byte, error) {
		body, err := d.Build(ctx)
		if err != nil {
			return nil, err
		}
		s.store(ctx, d.Key, bytes.NewReader(body))
		return body, nil
	})
	if err != nil {
		return Result{}, err
	}
	return Result{Body: body, Cache: CacheMiss}, nil
}

// Blob describes an archive.
type Blob struct {
	Key         string
	Resource    string // lookup label
	ContentType string
	// Fetch downloads the archive into dst. An error discards everything it
	// wrote, so it can verify as it goes and only has to report the verdict.
	Fetch func(ctx context.Context, dst io.Writer) error
}

// ServeBlob writes an archive to w, fetching it first on a miss. An error means
// nothing has been written yet and the caller still owns the response.
func (s *Store) ServeBlob(w http.ResponseWriter, r *http.Request, b Blob) error {
	ctx := r.Context()
	rc, hit := s.open(ctx, b.Key)
	s.onLookup(b.Resource, hit)
	if hit {
		s.stream(w, r, b, CacheHit, rc)
		return nil
	}

	// One request downloads, verifies, and fills the cache; the rest wait and
	// read it from there. A fleet of CI agents starting at once costs a single
	// upstream download.
	_, _, err := flight.Do(ctx, &s.group, b.Key, func(ctx context.Context) (struct{}, error) {
		staged, err := s.stage(ctx, b)
		if err != nil {
			return struct{}{}, err
		}
		defer s.discard(staged)
		s.store(ctx, b.Key, staged)
		return struct{}{}, nil
	})
	if err != nil {
		return err
	}
	// Still a MISS to the client: it was fetched to satisfy this burst.
	if rc, hit := s.open(ctx, b.Key); hit {
		s.stream(w, r, b, CacheMiss, rc)
		return nil
	}

	// The cache did not keep it (a full or failing volume). Fetch again and serve
	// straight from staging: slower, but the request succeeds.
	staged, err := s.stage(ctx, b)
	if err != nil {
		return err
	}
	defer s.discard(staged)
	s.stream(w, r, b, CacheMiss, staged)
	return nil
}

// stage downloads b to a temp file, rewound and ready to read.
func (s *Store) stage(ctx context.Context, b Blob) (*os.File, error) {
	f, err := os.CreateTemp(s.staging, "blob-*")
	if err != nil {
		return nil, fmt.Errorf("stage: %w", err)
	}
	ok := false
	defer func() { // also runs when Fetch panics
		if !ok {
			s.discard(f)
		}
	}()
	if err := b.Fetch(ctx, f); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("stage: rewind: %w", err)
	}
	ok = true
	return f, nil
}

func (s *Store) discard(f *os.File) {
	_ = f.Close()
	_ = os.Remove(f.Name()) //nolint:gosec // our own temp file
}

// stream copies rc to the response and closes it.
func (s *Store) stream(w http.ResponseWriter, r *http.Request, b Blob, status string, rc io.ReadCloser) {
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Type", b.ContentType)
	w.Header().Set("X-Cache", status)
	// Known for a local file, not for a stream straight from the durable layer.
	if f, ok := rc.(interface{ Stat() (os.FileInfo, error) }); ok {
		if info, err := f.Stat(); err == nil {
			w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		}
	}

	src := &sourceReader{r: rc}
	_, err := io.Copy(w, src)
	switch {
	case src.err != nil:
		// The status line is long gone. Returning normally would end a chunked
		// response cleanly and pass a truncated archive off as a complete one,
		// so break the connection: the client sees a failed download and retries.
		s.log.ErrorContext(r.Context(), "cached object unreadable, aborting the response", "key", b.Key, "err", src.err)
		panic(http.ErrAbortHandler)
	case err != nil:
		s.log.DebugContext(r.Context(), "client went away mid-response", "key", b.Key, "err", err)
	}
}

// sourceReader remembers a read failure, which io.Copy does not distinguish from
// a write failure: one is our fault, the other the client's.
type sourceReader struct {
	r   io.Reader
	err error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}

// open looks key up. The cache is never a hard dependency, so a failing cache
// reads as a miss.
func (s *Store) open(ctx context.Context, key string) (io.ReadCloser, bool) {
	rc, hit, err := s.cache.Get(ctx, key)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "cache read failed", "key", key, "err", err)
		}
		return nil, false
	}
	return rc, hit
}

// read is open for a document small enough to hold in memory.
func (s *Store) read(ctx context.Context, key string) ([]byte, bool) {
	rc, hit := s.open(ctx, key)
	if !hit {
		return nil, false
	}
	defer func() { _ = rc.Close() }()
	body, err := iox.ReadAll(rc, maxDocumentBytes)
	if err != nil {
		s.log.WarnContext(ctx, "cache read failed", "key", key, "err", err)
		return nil, false
	}
	return body, true
}

// Write stores a document outside the usual flow, replacing what is there.
func (s *Store) Write(ctx context.Context, key string, body []byte) {
	s.store(ctx, key, bytes.NewReader(body))
}

// store writes to the cache. Failing to is logged, not returned: whoever is
// waiting can still be served.
func (s *Store) store(ctx context.Context, key string, r io.Reader) {
	if err := s.cache.Put(ctx, key, r); err != nil {
		s.log.WarnContext(ctx, "cache write failed", "key", key, "err", err)
	}
}

// WriteJSON writes a document result.
func WriteJSON(w http.ResponseWriter, res Result) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(res.Body)))
	w.Header().Set("X-Cache", res.Cache)
	_, _ = w.Write(res.Body)
}

// Reject refuses a request with status. The reason goes to the log only.
func (s *Store) Reject(w http.ResponseWriter, r *http.Request, status int, err error) {
	s.log.WarnContext(r.Context(), "request rejected", "status", status, "path", httpx.Clip(r.URL.Path), "err", httpx.Clip(err.Error()))
	http.Error(w, http.StatusText(status), status)
}

// Fail answers a request whose object could not be produced.
func (s *Store) Fail(w http.ResponseWriter, r *http.Request, err error) {
	var (
		pe *flight.PanicError
		fe *os.PathError
	)
	switch {
	case r.Context().Err() != nil:
		s.log.DebugContext(r.Context(), "client went away before a response was ready", "path", httpx.Clip(r.URL.Path))
		w.WriteHeader(StatusClientClosedRequest)
	case errors.Is(err, fetch.ErrNotFound):
		s.Reject(w, r, http.StatusNotFound, err)
	case errors.As(err, &pe):
		s.log.ErrorContext(r.Context(), "panic recovered", "path", httpx.Clip(r.URL.Path), "err", httpx.Clip(pe.Error()), "stack", string(pe.Stack))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	case errors.As(err, &fe):
		// Our disk, not their registry: a 502 would send whoever is on call to
		// look in the wrong place.
		s.log.ErrorContext(r.Context(), "local storage failure", "path", httpx.Clip(r.URL.Path), "err", httpx.Clip(err.Error()))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	default:
		s.Reject(w, r, http.StatusBadGateway, err)
	}
}

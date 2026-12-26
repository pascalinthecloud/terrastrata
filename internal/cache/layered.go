package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/flight"
)

const (
	// defaultUploadTimeout bounds one background durable upload.
	defaultUploadTimeout = 5 * time.Minute
	// maxUploads bounds concurrent durable uploads. A cold start can store
	// hundreds of archives in a burst; the rest wait their turn.
	maxUploads = 4
)

// LayeredOption configures a Layered cache.
type LayeredOption func(*Layered)

// WithDurableVerifier makes every durable-layer hit pass through v before it is
// trusted. Without it, durable content is served as-is.
func WithDurableVerifier(v Verifier) LayeredOption {
	return func(l *Layered) { l.verify = v }
}

// WithMetrics records per-layer operations and verification failures.
func WithMetrics(m Metrics) LayeredOption {
	return func(l *Layered) { l.metrics = m }
}

// Layered composes a fast local cache with an optional durable cache (S3),
// implementing the lookup order local -> durable -> miss.
//
//   - Get: returns the first hit. A durable hit is copied into the local layer
//     ("warming") so subsequent reads are fast. Concurrent requests for the same
//     object share one download and one verification.
//   - Put: writes the local layer synchronously and the durable layer
//     asynchronously, so request latency never depends on the remote store. Drain
//     waits for uploads still in progress.
type Layered struct {
	local   Cache
	durable Cache // nil when S3 is disabled
	log     *slog.Logger
	verify  Verifier // nil trusts the durable layer
	metrics Metrics

	warming flight.Group

	uploadTimeout time.Duration
	uploadSlots   chan struct{}
	// uploadCtx is the parent of every upload; abortUploads ends them all when
	// Drain runs out of time.
	uploadCtx    context.Context
	abortUploads context.CancelFunc

	mu      sync.Mutex
	pending int
	idle    chan struct{} // closed when pending returns to zero

	// onDurablePut, if non-nil, is invoked after each async durable Put
	// completes. It exists purely as a test synchronization hook.
	onDurablePut func(key string, err error)
}

// NewLayered returns a Layered cache. durable may be nil, in which case Layered
// behaves as a thin wrapper over local.
func NewLayered(local, durable Cache, log *slog.Logger, opts ...LayeredOption) *Layered {
	l := &Layered{
		local:         local,
		durable:       durable,
		log:           log,
		metrics:       NopMetrics{},
		uploadTimeout: defaultUploadTimeout,
		uploadSlots:   make(chan struct{}, maxUploads),
	}
	l.uploadCtx, l.abortUploads = context.WithCancel(context.Background())
	for _, opt := range opts {
		opt(l)
	}
	return l
}

// Get implements Cache.
func (l *Layered) Get(ctx context.Context, key string) (io.ReadCloser, bool, error) {
	rc, hit, err := l.get(ctx, l.local, LayerLocal, key)
	if hit || l.durable == nil {
		return rc, hit, err
	}
	if err != nil {
		// A failing volume is exactly when the other copy is needed.
		l.log.WarnContext(ctx, "local cache read failed, trying the durable layer", "key", key, "err", err)
	}

	res, _, err := flight.Do(ctx, &l.warming, key, func(ctx context.Context) (warmth, error) {
		return l.warm(ctx, key)
	})
	if err != nil || res == absent {
		return nil, false, err
	}
	if res == warmed {
		if rc, hit, err := l.local.Get(ctx, key); err == nil && hit {
			return rc, true, nil
		}
		l.log.WarnContext(ctx, "cache warm read-back failed", "key", key)
	}

	// The local layer cannot hold the object. Serve it from the durable layer
	// directly, still verified.
	src, hit, err := l.openDurable(ctx, key)
	if err != nil || !hit {
		return nil, false, err
	}
	return src, true, nil
}

// warmth is the result of trying to warm an object.
type warmth int

const (
	absent     warmth = iota // not in the durable layer, or rejected by the verifier
	warmed                   // now in the local layer
	unwarmable               // exists, but the local layer would not take it
)

// warm copies key from the durable to the local layer, verifying it on the way.
// The object becomes visible locally only once it has passed.
func (l *Layered) warm(ctx context.Context, key string) (warmth, error) {
	src, hit, err := l.openDurable(ctx, key)
	if err != nil || !hit {
		return absent, err
	}
	defer func() { _ = src.Close() }()

	err = l.local.Put(ctx, key, src)
	switch {
	case err == nil:
		return warmed, nil
	case errors.Is(err, ErrIntegrity):
		// Reported as absent so the caller refetches from upstream, which
		// overwrites both layers: the entry is healed, not merely refused.
		return absent, nil
	default:
		l.log.WarnContext(ctx, "cache warm failed", "key", key, "err", err)
		return unwarmable, nil
	}
}

// openDurable opens key in the durable layer, with verification attached.
func (l *Layered) openDurable(ctx context.Context, key string) (io.ReadCloser, bool, error) {
	src, hit, err := l.get(ctx, l.durable, LayerDurable, key)
	if err != nil || !hit || l.verify == nil {
		return src, hit, err
	}
	return &reportingReader{
		ReadCloser: newVerifiedReader(ctx, key, src, l.verify),
		onReject: func(err error) {
			l.metrics.IntegrityFailure()
			l.log.ErrorContext(ctx, "durable cache object failed verification, discarding", "key", key, "err", err)
		},
	}, true, nil
}

// reportingReader calls onReject when a stream ends in ErrIntegrity.
type reportingReader struct {
	io.ReadCloser
	onReject func(error)
	reported bool
}

func (r *reportingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if !r.reported && errors.Is(err, ErrIntegrity) {
		r.reported = true
		r.onReject(err)
	}
	return n, err
}

// get reads one layer and records how it went. The duration is the time to a
// reader, not the transfer that follows.
func (l *Layered) get(ctx context.Context, layer Cache, name, key string) (io.ReadCloser, bool, error) {
	start := time.Now()
	rc, hit, err := layer.Get(ctx, key)
	result := ResultMiss
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, false, err // the client left; not the layer's failure
	case err != nil:
		result = ResultError
	case hit:
		result = ResultHit
	}
	l.metrics.CacheOperation(name, OpGet, result, time.Since(start))
	return rc, hit, err
}

// put writes one layer and records how it went.
func (l *Layered) put(ctx context.Context, layer Cache, name, key string, r io.Reader) error {
	start := time.Now()
	err := layer.Put(ctx, key, r)
	result := ResultOK
	if err != nil {
		result = ResultError
	}
	l.metrics.CacheOperation(name, OpPut, result, time.Since(start))
	return err
}

// Put writes the object to the local layer synchronously, then (if a durable
// layer exists) uploads it in the background by re-reading the local file — so
// nothing is buffered in memory and request latency never depends on the remote
// store.
func (l *Layered) Put(ctx context.Context, key string, r io.Reader) error {
	if err := l.put(ctx, l.local, LayerLocal, key, r); err != nil {
		return err
	}
	if l.durable == nil {
		return nil
	}
	// Opened now rather than when an upload slot is free: the evictor may delete
	// the file while it is queued, and an open file can still be read. Its space
	// is only given back once the upload is done.
	src, hit, err := l.local.Get(ctx, key)
	if err == nil && !hit {
		err = errors.New("no local copy")
	}
	if err != nil {
		err = fmt.Errorf("cache: read back for upload: %w", err)
	}
	l.track(+1)
	// Detached from ctx except for its values (the request ID in the logs): the
	// upload outlives the request that caused it.
	go l.upload(context.WithoutCancel(ctx), key, src, err)
	return nil
}

// upload stores src, the local copy of key, in the durable layer and closes it.
// openErr is the reason there is none.
func (l *Layered) upload(ctx context.Context, key string, src io.ReadCloser, openErr error) {
	defer l.track(-1)
	if openErr == nil {
		defer func() { _ = src.Close() }()
	}
	l.uploadSlots <- struct{}{}
	defer func() { <-l.uploadSlots }()

	ctx, cancel := context.WithTimeout(ctx, l.uploadTimeout)
	defer cancel()
	defer context.AfterFunc(l.uploadCtx, cancel)()

	err := openErr
	if err == nil {
		err = l.uploadCtx.Err() // out of time before its turn came
	}
	if err == nil {
		err = l.put(ctx, l.durable, LayerDurable, key, src)
	}
	if err != nil {
		l.log.ErrorContext(ctx, "durable cache put failed", "key", key, "err", err)
	} else {
		l.log.DebugContext(ctx, "durable cache put", "key", key)
	}
	if l.onDurablePut != nil {
		l.onDurablePut(key, err)
	}
}

// track adjusts the number of outstanding uploads.
func (l *Layered) track(delta int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending == 0 {
		l.idle = make(chan struct{})
	}
	l.pending += delta
	if l.pending == 0 {
		close(l.idle)
	}
	l.metrics.PendingUploads(l.pending)
}

// Drain waits for outstanding durable uploads. An object whose upload never
// finishes exists only on this replica's disk, and nothing uploads it later, so
// shutdown must not simply drop them. When ctx ends first the remaining uploads
// are aborted and Drain reports how many there were.
func (l *Layered) Drain(ctx context.Context) error {
	l.mu.Lock()
	pending, idle := l.pending, l.idle
	l.mu.Unlock()
	if pending == 0 {
		return nil
	}
	l.log.Info("waiting for durable uploads to finish", "pending", pending)
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		l.mu.Lock()
		left := l.pending
		l.mu.Unlock()
		l.abortUploads()
		return fmt.Errorf("cache: %d durable uploads abandoned: %w", left, ctx.Err())
	}
}

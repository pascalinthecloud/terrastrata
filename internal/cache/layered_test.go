package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

// memCache is an in-memory Cache used as a stand-in for the durable layer.
type memCache struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemCache() *memCache { return &memCache{data: map[string][]byte{}} }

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
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = data
	return nil
}

func (m *memCache) has(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.data[key]
	return ok
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestLayeredLocalHitSkipsDurable(t *testing.T) {
	local := newMemCache()
	durable := newMemCache()
	l := NewLayered(local, durable, discardLogger())
	ctx := context.Background()

	_ = local.Put(ctx, "k", bytes.NewReader([]byte("local-value")))

	rc, hit, err := l.Get(ctx, "k")
	if err != nil || !hit {
		t.Fatalf("Get hit=%v err=%v", hit, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "local-value" {
		t.Errorf("got %q, want local-value", got)
	}
}

func TestLayeredDurableHitWarmsLocal(t *testing.T) {
	local := newMemCache()
	durable := newMemCache()
	l := NewLayered(local, durable, discardLogger())
	ctx := context.Background()

	_ = durable.Put(ctx, "k", bytes.NewReader([]byte("durable-value")))

	rc, hit, err := l.Get(ctx, "k")
	if err != nil || !hit {
		t.Fatalf("Get hit=%v err=%v", hit, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "durable-value" {
		t.Errorf("got %q, want durable-value", got)
	}
	// Warming is synchronous within Get, so local must now hold the value.
	if !local.has("k") {
		t.Error("expected local layer to be warmed after durable hit")
	}
}

// brokenPutCache wraps a Cache so every Put fails after consuming the reader,
// simulating a degraded local layer (full disk, bad volume).
type brokenPutCache struct {
	Cache
	putErr error
}

func (b *brokenPutCache) Put(_ context.Context, _ string, r io.Reader) error {
	_, _ = io.Copy(io.Discard, r) // consume, like a real write would
	return b.putErr
}

// blindCache wraps a Cache so every Get misses, simulating a warm write whose
// read-back fails.
type blindCache struct{ Cache }

func (blindCache) Get(context.Context, string) (io.ReadCloser, bool, error) {
	return nil, false, nil
}

func TestLayeredDurableHitSurvivesWarmFailure(t *testing.T) {
	local := &brokenPutCache{Cache: newMemCache(), putErr: errors.New("disk full")}
	durable := newMemCache()
	l := NewLayered(local, durable, discardLogger())
	ctx := context.Background()

	_ = durable.Put(ctx, "k", bytes.NewReader([]byte("durable-value")))

	rc, hit, err := l.Get(ctx, "k")
	if err != nil || !hit {
		t.Fatalf("Get hit=%v err=%v, want durable hit despite warm failure", hit, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "durable-value" {
		t.Errorf("got %q, want durable-value", got)
	}
}

func TestLayeredDurableHitSurvivesWarmReadBackFailure(t *testing.T) {
	local := blindCache{newMemCache()}
	durable := newMemCache()
	l := NewLayered(local, durable, discardLogger())
	ctx := context.Background()

	_ = durable.Put(ctx, "k", bytes.NewReader([]byte("durable-value")))

	rc, hit, err := l.Get(ctx, "k")
	if err != nil || !hit {
		t.Fatalf("Get hit=%v err=%v, want durable hit despite read-back failure", hit, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "durable-value" {
		t.Errorf("got %q, want durable-value", got)
	}
}

func TestLayeredMiss(t *testing.T) {
	l := NewLayered(newMemCache(), newMemCache(), discardLogger())
	_, hit, err := l.Get(context.Background(), "absent")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if hit {
		t.Error("expected miss")
	}
}

func TestLayeredPutWritesBothLayers(t *testing.T) {
	local := newMemCache()
	durable := newMemCache()
	l := NewLayered(local, durable, discardLogger())

	done := make(chan error, 1)
	l.onDurablePut = func(_ string, err error) { done <- err }

	if err := l.Put(context.Background(), "k", bytes.NewReader([]byte("v"))); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// Local is synchronous.
	if !local.has("k") {
		t.Error("expected local layer written synchronously")
	}
	// Durable is asynchronous; wait for the hook.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("durable put: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async durable put")
	}
	if !durable.has("k") {
		t.Error("expected durable layer written asynchronously")
	}
}

func TestLayeredPutReportsDurableError(t *testing.T) {
	local := newMemCache()
	wantErr := errors.New("bucket gone")
	durable := &brokenPutCache{Cache: newMemCache(), putErr: wantErr}
	l := NewLayered(local, durable, discardLogger())

	done := make(chan error, 1)
	l.onDurablePut = func(_ string, err error) { done <- err }

	if err := l.Put(context.Background(), "k", bytes.NewReader([]byte("v"))); err != nil {
		t.Fatalf("Put: %v", err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, wantErr) {
			t.Fatalf("onDurablePut err = %v, want %v", err, wantErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async durable put")
	}
}

func TestLayeredPutWithoutDurable(t *testing.T) {
	local := newMemCache()
	l := NewLayered(local, nil, discardLogger())
	if err := l.Put(context.Background(), "k", bytes.NewReader([]byte("v"))); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !local.has("k") {
		t.Error("expected local write")
	}
	// And Get should still work with no durable layer.
	_, hit, err := l.Get(context.Background(), "k")
	if err != nil || !hit {
		t.Fatalf("Get hit=%v err=%v", hit, err)
	}
}

// recMetrics records what Layered reports.
type recMetrics struct {
	mu        sync.Mutex
	ops       map[string]int // "layer/op/result"
	integrity int
}

func (m *recMetrics) CacheOperation(layer, op, result string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ops == nil {
		m.ops = map[string]int{}
	}
	m.ops[layer+"/"+op+"/"+result]++
}

func (*recMetrics) PendingUploads(int) {}

func (m *recMetrics) IntegrityFailure() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.integrity++
}

func (m *recMetrics) count(op string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ops[op]
}

func TestLayeredVerifiesDurableContent(t *testing.T) {
	local := newMemCache()
	durable := newMemCache()
	var seen []string
	c := NewLayered(local, durable, discardLogger(), WithDurableVerifier(
		func(_ context.Context, key string, r io.Reader) error {
			body, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			seen = append(seen, key+":"+string(body))
			return nil
		}))

	if err := durable.Put(context.Background(), "k", bytes.NewReader([]byte("trustworthy"))); err != nil {
		t.Fatalf("durable Put: %v", err)
	}
	rc, hit, err := c.Get(context.Background(), "k")
	if err != nil || !hit {
		t.Fatalf("Get = hit %v, err %v; want a hit", hit, err)
	}
	defer func() { _ = rc.Close() }()

	// The verifier reads its own copy, so the caller still gets the object whole.
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(body) != "trustworthy" {
		t.Errorf("body = %q, want %q", body, "trustworthy")
	}
	if len(seen) != 1 || seen[0] != "k:trustworthy" {
		t.Errorf("verifier saw %v, want one call with the durable bytes", seen)
	}
}

// A durable object that fails verification must not reach the caller or the local
// layer, where the next request would serve it as a trusted local hit. Reporting
// a miss is what makes the handler refetch from upstream and repair both layers.
func TestLayeredRejectsUnverifiedDurableContent(t *testing.T) {
	local := newMemCache()
	durable := newMemCache()
	metrics := &recMetrics{}
	c := NewLayered(local, durable, discardLogger(),
		WithDurableVerifier(func(context.Context, string, io.Reader) error {
			return errors.New("digest mismatch")
		}),
		WithMetrics(metrics))

	if err := durable.Put(context.Background(), "k", bytes.NewReader([]byte("tampered"))); err != nil {
		t.Fatalf("durable Put: %v", err)
	}

	rc, hit, err := c.Get(context.Background(), "k")
	if err != nil {
		t.Fatalf("Get error = %v, want the rejection reported as a miss", err)
	}
	if hit {
		_ = rc.Close()
		t.Fatal("unverified durable content was served")
	}
	if local.has("k") {
		t.Error("unverified object reached the local layer")
	}
	if metrics.integrity != 1 {
		t.Errorf("integrity failures = %d, want 1", metrics.integrity)
	}
	// The durable copy is left alone: repairing it is the writer's job, and a
	// replica should not delete objects other replicas may be mid-read on.
	if !durable.has("k") {
		t.Error("durable object was deleted; that is not this layer's call")
	}
}

// Without a verifier, durable content is trusted as before.
func TestLayeredWithoutVerifierTrustsDurable(t *testing.T) {
	local := newMemCache()
	durable := newMemCache()
	c := NewLayered(local, durable, discardLogger())
	if err := durable.Put(context.Background(), "k", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatalf("durable Put: %v", err)
	}
	rc, hit, err := c.Get(context.Background(), "k")
	if err != nil || !hit {
		t.Fatalf("Get = hit %v, err %v; want a hit", hit, err)
	}
	_ = rc.Close()
}

func put(t *testing.T, c Cache, key, body string) {
	t.Helper()
	if err := c.Put(context.Background(), key, strings.NewReader(body)); err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
}

// Verification takes as long as hashing the object plus a registry round trip.
// Nobody may see the object in the meantime, and a crash in the middle must not
// leave it behind: it has to be checked before it is published, not after.
func TestLayeredNeverPublishesBeforeVerifying(t *testing.T) {
	local := newTestLocal(t)
	durable := newMemCache()
	put(t, durable, "k", "tampered")

	verifying, release := make(chan struct{}), make(chan struct{})
	l := NewLayered(local, durable, discardLogger(), WithDurableVerifier(
		func(_ context.Context, _ string, r io.Reader) error {
			_, _ = io.Copy(io.Discard, r)
			close(verifying)
			<-release
			return errors.New("digest mismatch")
		}))

	first := make(chan bool, 1)
	go func() {
		_, hit, _ := l.Get(context.Background(), "k")
		first <- hit
	}()
	<-verifying
	if _, hit, _ := local.Get(context.Background(), "k"); hit {
		t.Error("the object is visible in the local layer while still being verified")
	}
	close(release)
	if <-first {
		t.Error("a rejected object was served")
	}
}

// When the local layer cannot take the object it is streamed to the caller, but
// not unchecked: a rejected stream must break off instead of completing.
func TestLayeredVerifiesEvenWhenTheLocalLayerIsBroken(t *testing.T) {
	durable := newMemCache()
	put(t, durable, "k", "content")
	for _, tc := range []struct {
		name    string
		verdict error
	}{
		{"accepted", nil},
		{"rejected", errors.New("digest mismatch")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &brokenPutCache{Cache: newMemCache(), putErr: errors.New("disk full")}
			l := NewLayered(local, durable, discardLogger(), WithDurableVerifier(
				func(context.Context, string, io.Reader) error { return tc.verdict }))
			rc, hit, err := l.Get(context.Background(), "k")
			if err != nil || !hit {
				t.Fatalf("Get = hit %v, err %v", hit, err)
			}
			defer func() { _ = rc.Close() }()
			_, err = io.ReadAll(rc)
			if rejected := errors.Is(err, ErrIntegrity); rejected != (tc.verdict != nil) {
				t.Errorf("read error = %v", err)
			}
		})
	}
}

// A dropped S3 connection is not evidence of tampering.
func TestLayeredDownloadErrorIsNotAnIntegrityFailure(t *testing.T) {
	m := &recMetrics{}
	l := NewLayered(newTestLocal(t), tornCache{}, discardLogger(), WithMetrics(m), WithDurableVerifier(
		func(_ context.Context, _ string, r io.Reader) error {
			_, err := io.Copy(io.Discard, r)
			return err
		}))
	if rc, hit, _ := l.Get(context.Background(), "k"); hit {
		if _, err := io.ReadAll(rc); err == nil || errors.Is(err, ErrIntegrity) {
			t.Errorf("read error = %v, want the download error", err)
		}
		_ = rc.Close()
	}
	if m.integrity != 0 {
		t.Errorf("integrity failures = %d, want 0", m.integrity)
	}
}

type tornCache struct{}

func (tornCache) Get(context.Context, string) (io.ReadCloser, bool, error) {
	return io.NopCloser(io.MultiReader(strings.NewReader("half"), iotest.ErrReader(errors.New("reset")))), true, nil
}
func (tornCache) Put(context.Context, string, io.Reader) error { return nil }

// slowCache delays every Get, widening the window in which requests overlap.
type slowCache struct {
	*memCache
	delay time.Duration
	gets  atomic.Int64
}

func (s *slowCache) Get(ctx context.Context, key string) (io.ReadCloser, bool, error) {
	s.gets.Add(1)
	time.Sleep(s.delay)
	return s.memCache.Get(ctx, key)
}

// After a restart with an emptyDir every agent misses locally at once. That must
// cost one download from the bucket, not one per agent.
func TestLayeredCoalescesWarming(t *testing.T) {
	durable := &slowCache{memCache: newMemCache(), delay: 50 * time.Millisecond}
	put(t, durable, "k", "v")
	l := NewLayered(newTestLocal(t), durable, discardLogger())

	var wg sync.WaitGroup
	for range 25 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rc, hit, err := l.Get(context.Background(), "k")
			if err != nil || !hit {
				t.Errorf("Get = hit %v, err %v", hit, err)
				return
			}
			defer func() { _ = rc.Close() }()
			if b, _ := io.ReadAll(rc); string(b) != "v" {
				t.Errorf("body = %q", b)
			}
		}()
	}
	wg.Wait()
	if n := durable.gets.Load(); n != 1 {
		t.Errorf("durable downloads = %d, want 1", n)
	}
}

// failingGetCache errors on every read, like a volume with I/O errors.
type failingGetCache struct{ Cache }

func (failingGetCache) Get(context.Context, string) (io.ReadCloser, bool, error) {
	return nil, false, errors.New("input/output error")
}

func TestLayeredFallsBackToDurableWhenLocalReadsFail(t *testing.T) {
	durable := newMemCache()
	put(t, durable, "k", "v")
	m := &recMetrics{}
	l := NewLayered(failingGetCache{newMemCache()}, durable, discardLogger(), WithMetrics(m))
	rc, hit, err := l.Get(context.Background(), "k")
	if err != nil || !hit {
		t.Fatalf("Get = hit %v, err %v; want the durable copy", hit, err)
	}
	_ = rc.Close()
	if m.count("local/get/error") == 0 || m.count("durable/get/hit") == 0 {
		t.Errorf("recorded operations = %v", m.ops)
	}
}

// gatedPutCache holds every Put until released, and records the concurrency.
type gatedPutCache struct {
	*memCache
	release      chan struct{}
	running, max atomic.Int64
}

func (g *gatedPutCache) Put(ctx context.Context, key string, r io.Reader) error {
	n := g.running.Add(1)
	defer g.running.Add(-1)
	for {
		m := g.max.Load()
		if n <= m || g.max.CompareAndSwap(m, n) {
			break
		}
	}
	select {
	case <-g.release:
		return g.memCache.Put(ctx, key, r)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// An upload dropped at shutdown is never made up for later: the next start finds
// the object locally and has no reason to upload it.
func TestDrainWaitsForUploads(t *testing.T) {
	durable := &gatedPutCache{memCache: newMemCache(), release: make(chan struct{})}
	l := NewLayered(newTestLocal(t), durable, discardLogger())
	const n = 3 * maxUploads
	for i := range n {
		put(t, l, fmt.Sprintf("k%d", i), "v")
	}
	time.AfterFunc(30*time.Millisecond, func() { close(durable.release) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := l.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	for i := range n {
		if key := fmt.Sprintf("k%d", i); !durable.has(key) {
			t.Errorf("%s was not uploaded", key)
		}
	}
	if m := durable.max.Load(); m > maxUploads {
		t.Errorf("concurrent uploads = %d, want at most %d", m, maxUploads)
	}
}

func TestDrainGivesUpWhenOutOfTime(t *testing.T) {
	durable := &gatedPutCache{memCache: newMemCache(), release: make(chan struct{})}
	l := NewLayered(newTestLocal(t), durable, discardLogger())
	aborted := make(chan error, 1)
	l.onDurablePut = func(_ string, err error) { aborted <- err }
	put(t, l, "k", "v")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := l.Drain(ctx); err == nil || !strings.Contains(err.Error(), "1 durable uploads abandoned") {
		t.Errorf("Drain = %v, want it to report the abandoned upload", err)
	}
	select {
	case err := <-aborted:
		if err == nil {
			t.Error("the upload reported success")
		}
	case <-time.After(2 * time.Second):
		t.Error("the upload was not aborted")
	}
}

func TestDrainWithNothingPending(t *testing.T) {
	if err := NewLayered(newMemCache(), nil, discardLogger()).Drain(context.Background()); err != nil {
		t.Errorf("Drain = %v", err)
	}
}

// The evictor deletes the oldest files first, which are the ones that have been
// waiting longest for an upload slot.
func TestQueuedUploadSurvivesEviction(t *testing.T) {
	durable := &gatedPutCache{memCache: newMemCache(), release: make(chan struct{})}
	local := newTestLocal(t)
	l := NewLayered(local, durable, discardLogger())
	const n = 2 * maxUploads
	for i := range n {
		put(t, l, fmt.Sprintf("k%d", i), "v")
	}
	NewEvictor(local.root, 1, nil, discardLogger()).sweep()
	if _, hit, _ := local.Get(context.Background(), "k0"); hit {
		t.Fatal("nothing was evicted")
	}
	close(durable.release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := l.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	for i := range n {
		if key := fmt.Sprintf("k%d", i); !durable.has(key) {
			t.Errorf("%s was evicted before it was uploaded", key)
		}
	}
}

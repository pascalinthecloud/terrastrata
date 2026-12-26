package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/config"
	"github.com/pascalinthecloud/terrastrata/internal/observ"
)

const nullZipPath = "/registry.terraform.io/hashicorp/null/3.2.0/download/linux_amd64/terraform-provider-null_3.2.0_linux_amd64.zip"

// fakeS3 is a path-style object store speaking just enough of the S3 API for the
// real SDK client.
type fakeS3 struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	onPut   func(ctx context.Context)
}

func newFakeS3(t *testing.T) *fakeS3 {
	t.Helper()
	f := &fakeS3{objects: map[string][]byte{}, onPut: func(context.Context) {}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			f.onPut(r.Context())
			if err != nil || r.Context().Err() != nil {
				return
			}
			f.mu.Lock()
			f.objects[r.URL.Path] = body
			f.mu.Unlock()
		case http.MethodGet:
			f.mu.Lock()
			body, ok := f.objects[r.URL.Path]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
				return
			}
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeS3) object(cachePath string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objects["/bucket/tf-mirror"+cachePath]
}

func (f *fakeS3) replace(cachePath string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects["/bucket/tf-mirror"+cachePath] = body
}

// syncBuffer collects log output written from several goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// running is a service started through the production wiring.
type running struct {
	url  string
	logs *syncBuffer
	stop context.CancelFunc
	done <-chan error
}

func start(t *testing.T, cfg config.Config) *running {
	t.Helper()
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	a, err := newApp(ctx, cfg, observ.NewLogger(logs, slog.LevelDebug))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.run(ctx, ln) }()
	t.Cleanup(cancel)
	return &running{url: "http://" + ln.Addr().String(), logs: logs, stop: cancel, done: done}
}

// wait returns run's result.
func (r *running) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not shut down")
		return nil
	}
}

func appConfig(t *testing.T, upstream string, s3 *fakeS3) config.Config {
	t.Helper()
	cfg := config.Config{
		CacheDir:        t.TempDir(),
		Upstreams:       []config.UpstreamConfig{{Hostname: "registry.terraform.io", Base: upstream}},
		UpstreamTimeout: 5 * time.Second,
		IndexTTL:        time.Minute,
		ShutdownTimeout: 5 * time.Second,
	}
	if s3 != nil {
		cfg.S3 = config.S3Config{
			Bucket: "bucket", Prefix: "tf-mirror", Endpoint: s3.URL, Region: "de", AccessKey: "a", SecretKey: "s",
		}
	}
	return cfg
}

// An upload still running at shutdown is the only durable copy in the making.
func TestShutdownFinishesDurableUploads(t *testing.T) {
	reg, s3 := newFakeRegistry(t), newFakeS3(t)
	uploading := make(chan struct{}, 1)
	s3.onPut = func(context.Context) {
		uploading <- struct{}{}
		time.Sleep(300 * time.Millisecond)
	}
	svc := start(t, appConfig(t, reg.URL, s3))
	if r := get(t, svc.url+nullZipPath); r.status != http.StatusOK {
		t.Fatalf("zip = %d", r.status)
	}
	<-uploading
	svc.stop()
	if err := svc.wait(t); err != nil {
		t.Errorf("shutdown: %v", err)
	}
	if s3.object(nullZipPath) == nil {
		t.Error("the upload was dropped")
	}
}

// A bucket that never answers must not hold up the shutdown past its budget, nor
// let it pass for a clean one.
func TestShutdownReportsAbandonedUploads(t *testing.T) {
	reg, s3 := newFakeRegistry(t), newFakeS3(t)
	s3.onPut = func(ctx context.Context) { <-ctx.Done() }
	cfg := appConfig(t, reg.URL, s3)
	cfg.ShutdownTimeout = 200 * time.Millisecond
	svc := start(t, cfg)
	if r := get(t, svc.url+nullZipPath); r.status != http.StatusOK {
		t.Fatalf("zip = %d", r.status)
	}
	begin := time.Now()
	svc.stop()
	if err := svc.wait(t); err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Errorf("shutdown = %v, want it to report the abandoned upload", err)
	}
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("shutdown took %v", d)
	}
}

func TestShutdownDelayKeepsServing(t *testing.T) {
	cfg := appConfig(t, newFakeRegistry(t).URL, nil)
	cfg.ShutdownDelay = time.Second
	svc := start(t, cfg)
	get(t, svc.url+"/health")
	svc.stop()
	time.Sleep(100 * time.Millisecond)

	// A new connection, as a load balancer that has not caught up would open.
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get(svc.url + "/health")
	if err != nil {
		t.Fatalf("refused during the delay: %v", err)
	}
	_ = resp.Body.Close()
	if err := svc.wait(t); err != nil {
		t.Errorf("shutdown: %v", err)
	}
	if conn, err := net.Dial("tcp", strings.TrimPrefix(svc.url, "http://")); err == nil {
		_ = conn.Close()
		t.Error("still listening after shutdown")
	}
}

// The reason to run a mirror: a fresh replica, an empty volume, and a registry
// that is down. Everything has to come from the bucket.
func TestFreshReplicaServesFromTheBucketDuringAnOutage(t *testing.T) {
	reg, s3 := newFakeRegistry(t), newFakeS3(t)
	paths := []string{
		"/registry.terraform.io/hashicorp/null/index.json",
		"/registry.terraform.io/hashicorp/null/3.2.0.json",
		nullZipPath,
	}
	first := start(t, appConfig(t, reg.URL, s3))
	want := map[string]string{}
	for _, p := range paths {
		r := get(t, first.url+p)
		if r.status != http.StatusOK {
			t.Fatalf("%s = %d", p, r.status)
		}
		want[p] = r.body
	}
	first.stop()
	if err := first.wait(t); err != nil {
		t.Fatal(err)
	}

	reg.Close()
	cfg := appConfig(t, reg.URL, s3)
	cfg.IndexTTL = time.Nanosecond // so that the index is stale as well
	second := start(t, cfg)
	for _, p := range paths {
		if r := get(t, second.url+p); r.status != http.StatusOK || r.body != want[p] {
			t.Errorf("%s = %d %q, want 200 with the original content", p, r.status, r.body)
		}
	}
	// Vouched for by the cached index, not waved through.
	if m := get(t, second.url+"/metrics").body; !strings.Contains(m, "terrastrata_cache_unverified_archives_total 0") {
		t.Error("the archive was served unverified")
	}
}

// Through the real SDK client and the whole stack: what was tampered with in the
// bucket is replaced, reported, and never reaches a client.
func TestTamperedBucketIsHealedAndReported(t *testing.T) {
	reg, s3 := newFakeRegistry(t), newFakeS3(t)
	first := start(t, appConfig(t, reg.URL, s3))
	good := get(t, first.url+nullZipPath)
	first.stop()
	if err := first.wait(t); err != nil {
		t.Fatal(err)
	}

	s3.replace(nullZipPath, []byte("PK\x03\x04 malicious"))
	second := start(t, appConfig(t, reg.URL, s3))
	if r := get(t, second.url+nullZipPath); r.status != http.StatusOK || r.body != good.body {
		t.Errorf("zip = %d %q, want the registry's", r.status, r.body)
	}
	metrics := get(t, second.url+"/metrics").body
	for _, want := range []string{
		"terrastrata_cache_integrity_failures_total 1",
		`terrastrata_cache_operations_total{layer="durable",operation="get",result="hit"} 1`,
		`terrastrata_upstream_requests_total{operation="provider_archive",outcome="ok",upstream="registry.terraform.io"} 1`,
		`terrastrata_build_info{`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	second.stop()
	if err := second.wait(t); err != nil {
		t.Fatal(err)
	}
	if string(s3.object(nullZipPath)) != good.body {
		t.Error("the bucket was not repaired")
	}
}

func TestLogsCarryRequestIDsButNoCredentials(t *testing.T) {
	reg := newFakeRegistry(t)
	cfg := appConfig(t, strings.Replace(reg.URL, "http://", "http://user:hunter2@", 1), nil)
	svc := start(t, cfg)

	req, _ := http.NewRequest(http.MethodGet, svc.url+"/registry.terraform.io/hashicorp/absent/index.json", nil)
	req.Header.Set("X-Request-Id", "trace-me")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	svc.stop()
	if err := svc.wait(t); err != nil {
		t.Fatal(err)
	}

	logs := svc.logs.String()
	if strings.Contains(logs, "hunter2") {
		t.Errorf("credentials in the log:\n%s", logs)
	}
	seen := map[string]bool{}
	for dec := json.NewDecoder(strings.NewReader(logs)); ; {
		var line struct {
			Msg string `json:"msg"`
			ID  string `json:"request_id"`
		}
		if dec.Decode(&line) != nil {
			break
		}
		if line.ID == "trace-me" {
			seen[line.Msg] = true
		}
	}
	if !seen["request rejected"] || !seen["http request"] {
		t.Errorf("lines with the request ID = %v, want the reason and the access log", seen)
	}
}

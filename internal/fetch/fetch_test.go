package fetch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pascalinthecloud/terrastrata/internal/iox"
)

// recorder collects request outcomes as "operation/outcome".
type recorder struct {
	mu    sync.Mutex
	seen  []string
	bytes int64
}

func (r *recorder) UpstreamRequest(_, operation, outcome string, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, operation+"/"+outcome)
}

func (r *recorder) UpstreamBytes(_, _ string, n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bytes += n
}

func (r *recorder) outcomes() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.seen, " ")
}

func serve(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

// quiet writes a partial body and then goes silent until the client leaves.
func quiet(w http.ResponseWriter, r *http.Request) {
	_, _ = w.Write([]byte(`{"versions":[`))
	_ = http.NewResponseController(w).Flush()
	<-r.Context().Done()
}

func TestRetriesATransientFailure(t *testing.T) {
	var hits atomic.Int64
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "blip", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	rec := &recorder{}
	c := New(s.URL, "test", time.Second, WithMetrics("reg", rec))

	var got struct{ OK bool }
	if err := c.GetJSON(context.Background(), "versions", s.URL+"/x", &got); err != nil || !got.OK {
		t.Fatalf("GetJSON = %+v, %v", got, err)
	}
	if want := "versions/server_error versions/ok"; rec.outcomes() != want {
		t.Errorf("outcomes = %q, want %q", rec.outcomes(), want)
	}
	if c.Degraded() {
		t.Error("client is degraded although the request succeeded")
	}
}

func TestDoesNotRetryADefinitiveAnswer(t *testing.T) {
	for _, tc := range []struct {
		status     int
		retryAfter string
		outcome    string
	}{
		{http.StatusNotFound, "", OutcomeNotFound},
		{http.StatusForbidden, "", OutcomeClientError},
		{http.StatusNotImplemented, "", OutcomeServerError},
		{http.StatusTooManyRequests, "3600", OutcomeRateLimited}, // longer than anyone will wait
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
			})
			rec := &recorder{}
			c := New(s.URL, "test", time.Second, WithMetrics("reg", rec))
			_, err := c.GetDocument(context.Background(), "op", s.URL)
			if err == nil {
				t.Fatal("want an error")
			}
			if got := errors.Is(err, ErrNotFound); got != (tc.status == http.StatusNotFound) {
				t.Errorf("errors.Is(ErrNotFound) = %v for %d", got, tc.status)
			}
			if want := "op/" + tc.outcome; rec.outcomes() != want {
				t.Errorf("outcomes = %q, want exactly one %q", rec.outcomes(), want)
			}
		})
	}
}

// A document body that stalls must end by itself: these requests run detached
// from any client, so nothing else would unblock them, and every later request
// for the same key would join the stuck one.
func TestDocumentIsBoundedWhenTheBodyStalls(t *testing.T) {
	s := serve(t, quiet)
	c := New(s.URL, "test", 100*time.Millisecond)
	start := time.Now()
	_, err := c.GetDocument(context.Background(), "op", s.URL)
	if !isTimeout(err) {
		t.Errorf("err = %v, want a timeout", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %s, want roughly the 100ms timeout (and no retry of it)", d)
	}
	if !c.Degraded() {
		t.Error("client is not degraded after a timeout")
	}
}

func TestArchiveIsBoundedWhenTheBodyStalls(t *testing.T) {
	s := serve(t, quiet)
	rec := &recorder{}
	c := New(s.URL, "test", 100*time.Millisecond, WithMetrics("reg", rec))
	rc, err := c.GetArchive(context.Background(), "archive", s.URL)
	if err != nil {
		t.Fatalf("GetArchive: %v", err)
	}
	defer func() { _ = rc.Close() }()
	if _, err := io.ReadAll(rc); !errors.Is(err, iox.ErrStalled) {
		t.Errorf("read error = %v, want ErrStalled", err)
	}
	if want := "archive/timeout"; rec.outcomes() != want {
		t.Errorf("outcomes = %q, want %q", rec.outcomes(), want)
	}
}

// The stall timeout bounds silence, not duration: a slow but steady download
// longer than the timeout must complete.
func TestArchiveMayTakeLongerThanTheStallTimeout(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		for range 6 {
			_, _ = w.Write([]byte("chunk"))
			_ = http.NewResponseController(w).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	})
	rec := &recorder{}
	c := New(s.URL, "test", 200*time.Millisecond, WithMetrics("reg", rec))
	rc, err := c.GetArchive(context.Background(), "archive", s.URL)
	if err != nil {
		t.Fatalf("GetArchive: %v", err)
	}
	defer func() { _ = rc.Close() }()
	body, err := io.ReadAll(rc)
	if err != nil || len(body) != 30 {
		t.Errorf("read %d bytes, %v; want 30, nil", len(body), err)
	}
	if rec.outcomes() != "archive/ok" || rec.bytes != 30 {
		t.Errorf("recorded %q and %d bytes, want archive/ok and 30", rec.outcomes(), rec.bytes)
	}
}

// Checking only the first URL's scheme would let any https host bounce a
// download to plaintext, where module archives have no checksum to catch
// tampering.
func TestRefusesARedirectDowngrade(t *testing.T) {
	var reached atomic.Bool
	plain := serve(t, func(http.ResponseWriter, *http.Request) { reached.Store(true) })
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/x", http.StatusFound)
	}))
	defer secure.Close()

	c := New(secure.URL, "test", time.Second)
	c.http.Transport = secure.Client().Transport
	_, err := c.GetArchive(context.Background(), "archive", secure.URL)
	if !errors.Is(err, errInsecure) {
		t.Errorf("err = %v, want the downgrade refused", err)
	}
	if reached.Load() {
		t.Error("the plaintext host was contacted")
	}
}

func TestSchemeRestrictions(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) })
	strict := New("https://registry.example", "test", time.Second)
	for _, bad := range []string{s.URL, "ftp://host/x", "file:///etc/passwd", "://broken", ""} {
		if _, err := strict.GetArchive(context.Background(), "archive", bad); !errors.Is(err, errInsecure) {
			t.Errorf("GetArchive(%q) = %v, want a refusal", bad, err)
		}
	}
	// An http:// upstream is the operator opting out of TLS.
	rc, err := New(s.URL, "test", time.Second).GetArchive(context.Background(), "archive", s.URL)
	if err != nil {
		t.Fatalf("http upstream: %v", err)
	}
	_ = rc.Close()
}

// Credentials in UPSTREAM_BASE authenticate against that origin only, and never
// surface in anything we print.
func TestCredentialsStayWithTheirOriginAndOutOfErrors(t *testing.T) {
	var elsewhere atomic.Bool
	other := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _, ok := r.BasicAuth()
		elsewhere.Store(ok)
	})
	var user, pass string
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ = r.BasicAuth()
		http.Error(w, "no", http.StatusForbidden)
	})
	base := strings.Replace(s.URL, "http://", "http://ci:hunter2@", 1)
	c := New(base, "test", time.Second)

	if strings.Contains(c.Base(), "hunter2") {
		t.Errorf("Base() = %q leaks the password", c.Base())
	}
	_, err := c.GetDocument(context.Background(), "op", c.Base()+"/v1?sig=SECRET")
	if user != "ci" || pass != "hunter2" {
		t.Errorf("registry saw credentials %q/%q", user, pass)
	}
	if err == nil || strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v, want an error without credentials or query", err)
	}

	if _, err := c.GetDocument(context.Background(), "op", other.URL); err != nil {
		t.Fatalf("other origin: %v", err)
	}
	if elsewhere.Load() {
		t.Error("credentials were sent to another origin")
	}
}

// A failing redirect hop reports its URL through *url.Error, and for archive
// hosts that URL is pre-signed.
func TestTransportErrorsDoNotLeakSignedURLs(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/blob?sig=SECRET", http.StatusFound)
	})
	_, err := New(s.URL, "test", time.Second).GetArchive(context.Background(), "archive", s.URL)
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v, want an error without the signature", err)
	}
}

func TestDocumentSizeIsCapped(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, maxDocumentBytes+1))
	})
	_, err := New(s.URL, "test", 5*time.Second).GetDocument(context.Background(), "op", s.URL)
	if !errors.Is(err, iox.ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func TestDegradedClearsOnAnyAnswer(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	c := New(s.URL, "test", time.Second)
	c.MarkDegraded()
	if !c.Degraded() {
		t.Fatal("MarkDegraded had no effect")
	}
	_, _ = c.GetDocument(context.Background(), "op", s.URL)
	if c.Degraded() {
		t.Error("still degraded after the registry answered")
	}
}

func TestRedact(t *testing.T) {
	u, _ := url.Parse("https://user:pw@host/path?token=abc#frag")
	if got, want := Redact(u), "https://host/path?redacted"; got != want {
		t.Errorf("Redact = %q, want %q", got, want)
	}
}

// Assembling an archives index cancels the remaining lookups once one fails, which
// is no reason to think the registry is down.
func TestCanceledRequestsSayNothingAboutHealth(t *testing.T) {
	started := make(chan struct{}, 1)
	s := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
	})
	c := New(s.URL, "test", 5*time.Second)
	for _, degraded := range []bool{false, true} {
		if degraded {
			c.MarkDegraded()
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-started; cancel() }()
		if _, err := c.GetDocument(ctx, "op", s.URL); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if c.Degraded() != degraded {
			t.Errorf("degraded went from %v to %v on a canceled request", degraded, c.Degraded())
		}
	}
}

// net/http forwards an Authorization header to every port of the same host, and to
// its subdomains.
func TestCredentialsDoNotFollowARedirect(t *testing.T) {
	got := make(chan bool, 2)
	report := func(_ http.ResponseWriter, r *http.Request) {
		_, _, ok := r.BasicAuth()
		got <- ok
	}
	otherPort := serve(t, report)
	registry := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, otherPort.URL, http.StatusFound)
		case "/within":
			http.Redirect(w, r, "/target", http.StatusFound)
		default:
			report(w, r)
		}
	})
	c := New(strings.Replace(registry.URL, "http://", "http://ci:hunter2@", 1), "test", time.Second)
	for path, want := range map[string]bool{"/away": false, "/within": true} {
		if _, err := c.GetDocument(context.Background(), "op", c.Base()+path); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if sent := <-got; sent != want {
			t.Errorf("%s: credentials sent = %v, want %v", path, sent, want)
		}
	}
}

func TestIsBase(t *testing.T) {
	c := New("https://ci:pw@corp.example", "test", time.Second)
	for raw, want := range map[string]bool{
		"https://corp.example/x":     true,
		"https://CORP.example:443/x": true,
		"https://corp.example:8443/": false,
		"https://cdn.corp.example/":  false,
		"http://corp.example/":       false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.isBase(u); got != want {
			t.Errorf("isBase(%s) = %v, want %v", raw, got, want)
		}
	}
}

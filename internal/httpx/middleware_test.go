package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRequestIDGeneratesWhenAbsent(t *testing.T) {
	var seen string
	h := RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = RequestIDFromContext(r.Context())
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if seen == "" {
		t.Error("expected a generated request ID in context")
	}
	if got := rec.Header().Get("X-Request-Id"); got != seen {
		t.Errorf("response X-Request-Id = %q, want %q (same as context)", got, seen)
	}
}

func TestRequestIDReusesInboundHeader(t *testing.T) {
	var seen string
	h := RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = RequestIDFromContext(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-Id", "upstream-id-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if seen != "upstream-id-123" {
		t.Errorf("context request ID = %q, want inbound upstream-id-123", seen)
	}
	if got := rec.Header().Get("X-Request-Id"); got != "upstream-id-123" {
		t.Errorf("response X-Request-Id = %q, want echoed inbound ID", got)
	}
}

func TestRequestIDFromContextUnset(t *testing.T) {
	if got := RequestIDFromContext(t.Context()); got != "" {
		t.Errorf("RequestIDFromContext on bare context = %q, want empty", got)
	}
}

func TestLoggingEmitsAccessLine(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))

	h := Logging(log)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("short and stout"))
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/teapot", nil))

	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("access log is not one JSON line: %v (%q)", err, buf.String())
	}
	if line["status"] != float64(http.StatusTeapot) {
		t.Errorf("logged status = %v, want 418", line["status"])
	}
	if line["bytes"] != float64(len("short and stout")) {
		t.Errorf("logged bytes = %v, want %d", line["bytes"], len("short and stout"))
	}
	if line["path"] != "/teapot" {
		t.Errorf("logged path = %v", line["path"])
	}
}

func TestLoggingReusesExistingRecorder(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))

	var inner *ResponseRecorder
	h := Logging(log)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rec, ok := w.(*ResponseRecorder)
		if !ok {
			t.Fatal("handler did not receive a *ResponseRecorder")
		}
		inner = rec
		w.WriteHeader(http.StatusAccepted)
	}))

	// Pre-wrap, as metrics.Middleware does; Logging must not wrap again.
	outer := NewResponseRecorder(httptest.NewRecorder())
	h.ServeHTTP(outer, httptest.NewRequest(http.MethodGet, "/", nil))

	if inner != outer {
		t.Error("Logging wrapped an already-wrapped ResponseRecorder")
	}
	if outer.Status != http.StatusAccepted {
		t.Errorf("recorded status = %d, want 202", outer.Status)
	}
}

func TestRecoveryConvertsPanicTo500(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))

	h := Recovery(log)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	logged := buf.String()
	if !strings.Contains(logged, "panic recovered") || !strings.Contains(logged, "boom") {
		t.Errorf("panic log missing details: %q", logged)
	}
	if !strings.Contains(logged, "stack") {
		t.Errorf("panic log missing stack: %q", logged)
	}
}

func TestChainOrdersFirstOutermost(t *testing.T) {
	var order []string
	mw := func(name string) Middleware {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		order = append(order, "handler")
	}), mw("a"), mw("b"), mw("c"))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	want := []string{"a", "b", "c", "handler"}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
}

func TestResponseRecorderDefaultsAndAccounting(t *testing.T) {
	rec := NewResponseRecorder(httptest.NewRecorder())
	if rec.Status != http.StatusOK {
		t.Errorf("default status = %d, want 200", rec.Status)
	}
	n, err := rec.Write([]byte("abc"))
	if err != nil || n != 3 {
		t.Fatalf("Write = %d, %v", n, err)
	}
	_, _ = rec.Write([]byte("de"))
	if rec.Bytes != 5 {
		t.Errorf("Bytes = %d, want 5", rec.Bytes)
	}

	rec2 := NewResponseRecorder(httptest.NewRecorder())
	rec2.WriteHeader(http.StatusNotFound)
	if rec2.Status != http.StatusNotFound {
		t.Errorf("Status = %d, want 404", rec2.Status)
	}
}

func TestResponseRecorderUnwrapSupportsFlush(t *testing.T) {
	under := httptest.NewRecorder()
	rec := NewResponseRecorder(under)
	rc := http.NewResponseController(rec)
	if err := rc.Flush(); err != nil {
		t.Errorf("Flush through ResponseController: %v", err)
	}
	if !under.Flushed {
		t.Error("underlying writer was not flushed")
	}
}

func TestRequestIDReplacesAnUnusableInboundID(t *testing.T) {
	for _, id := range []string{strings.Repeat("a", maxRequestIDLen+1), "a b", "<script>", "a\tb", "ü"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Request-Id", id)
		rec := httptest.NewRecorder()
		RequestID(okHandler()).ServeHTTP(rec, req)
		if got := rec.Header().Get("X-Request-Id"); got == id || !validRequestID(got) {
			t.Errorf("inbound %q: X-Request-Id = %q, want a generated one", id, got)
		}
	}
}

func TestResponseRecorderKeepsTheFirstFinalStatus(t *testing.T) {
	rec := NewResponseRecorder(httptest.NewRecorder())
	rec.WriteHeader(http.StatusEarlyHints)
	if rec.Started() {
		t.Error("an informational status counted as the start of the response")
	}
	rec.WriteHeader(http.StatusNotFound)
	rec.WriteHeader(http.StatusInternalServerError)
	if rec.Status != http.StatusNotFound || !rec.Started() {
		t.Errorf("Status = %d, Started = %v, want 404 true", rec.Status, rec.Started())
	}
}

// accessLog runs one request through Logging and Recovery and returns the access
// log entry and what the client got.
func accessLog(t *testing.T, h http.HandlerFunc, req func(url string) (*http.Response, error)) (map[string]any, error) {
	t.Helper()
	var (
		mu  sync.Mutex
		buf bytes.Buffer
	)
	log := slog.New(slog.NewJSONHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := httptest.NewServer(Chain(h, Logging(log, "/health"), Recovery(log)))
	resp, err := req(srv.URL)
	if err == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	srv.Close() // waits for the handler, so the log is complete

	mu.Lock()
	defer mu.Unlock()
	for dec := json.NewDecoder(&buf); ; {
		var line map[string]any
		if dec.Decode(&line) != nil {
			t.Fatal("no access log line")
		}
		if line["msg"] == "http request" {
			return line, err
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A panic halfway through a download must not be papered over with an error
// message appended to the archive: the client has to see the transfer fail.
func TestPanicAfterTheResponseStartedCutsTheConnection(t *testing.T) {
	for name, value := range map[string]any{"panic": "boom", "deliberate abort": http.ErrAbortHandler} {
		t.Run(name, func(t *testing.T) {
			line, err := accessLog(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("half an archive"))
				_ = http.NewResponseController(w).Flush()
				panic(value)
			}, http.Get)
			if err == nil {
				t.Error("the client saw a complete response")
			}
			if line["aborted"] != true {
				t.Errorf("access log = %v, want it marked aborted", line)
			}
		})
	}
}

func TestLoggingKeepsProbesQuiet(t *testing.T) {
	status := http.StatusOK
	h := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	health := func(url string) (*http.Response, error) { return http.Get(url + "/health") }

	if line, _ := accessLog(t, h, health); line["level"] != "DEBUG" {
		t.Errorf("healthy probe logged at %v, want DEBUG", line["level"])
	}
	status = http.StatusInternalServerError
	if line, _ := accessLog(t, h, health); line["level"] != "INFO" {
		t.Errorf("failing probe logged at %v, want INFO", line["level"])
	}
}

func TestLoggingRecordsCacheAndClient(t *testing.T) {
	line, _ := accessLog(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Cache", "STALE")
	}, func(url string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodGet, url+"/x", nil)
		req.Header.Set("X-Forwarded-For", "10.1.2.3")
		req.Header.Set("User-Agent", strings.Repeat("u", 10*maxLoggedLen))
		return http.DefaultClient.Do(req)
	})
	if line["cache"] != "STALE" || line["forwarded_for"] != "10.1.2.3" {
		t.Errorf("access log = %v", line)
	}
	if ua, _ := line["user_agent"].(string); len(ua) > maxLoggedLen+len("…") {
		t.Errorf("user agent logged with %d bytes", len(ua))
	}
}

// A client that stops reading must not hold the handler forever.
func TestStalledClientIsCutOff(t *testing.T) {
	done := make(chan error, 1)
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := make([]byte, 1<<20)
		for {
			if _, err := w.Write(chunk); err != nil {
				done <- err
				return
			}
		}
	})
	srv := httptest.NewServer(StalledClients(100 * time.Millisecond)(h))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n") // and never read

	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("write error = %v, want a deadline", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("handler is still blocked on a client that stopped reading")
	}
}

// Neither a slow handler nor a keep-alive connection's previous request may count
// against the client.
func TestStalledClientsToleratesSlowHandlers(t *testing.T) {
	const limit = 100 * time.Millisecond
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * limit)
		_, _ = io.WriteString(w, "ok")
	})
	srv := httptest.NewServer(StalledClients(limit)(h))
	defer srv.Close()
	for i := range 3 {
		resp, err := http.Get(srv.URL)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(body) != "ok" {
			t.Errorf("request %d = %q, %v", i, body, err)
		}
	}
}

// Package httpx provides small, dependency-free HTTP middleware: request IDs,
// structured access logging, panic recovery, a guard against stalled clients, and
// optional bearer auth. Each
// middleware has the signature func(http.Handler) http.Handler and composes via
// Chain.
package httpx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

// Middleware decorates an http.Handler.
type Middleware func(http.Handler) http.Handler

// Chain applies middleware so the first listed runs outermost (first on the way
// in, last on the way out).
func Chain(h http.Handler, mws ...Middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// ResponseRecorder wraps http.ResponseWriter to capture the status code and the
// number of bytes written, for logging and metrics. It is shared so a request is
// only wrapped once.
type ResponseRecorder struct {
	http.ResponseWriter
	Status int
	Bytes  int

	started bool
}

// NewResponseRecorder returns a recorder defaulting to status 200.
func NewResponseRecorder(w http.ResponseWriter) *ResponseRecorder {
	return &ResponseRecorder{ResponseWriter: w, Status: http.StatusOK}
}

// Record returns w itself when it already is a recorder, or wraps it in one.
func Record(w http.ResponseWriter) *ResponseRecorder {
	if rec, ok := w.(*ResponseRecorder); ok {
		return rec
	}
	return NewResponseRecorder(w)
}

// WriteHeader records the status code and forwards it to the underlying writer.
// Like the underlying writer, it lets only the first final status count.
func (r *ResponseRecorder) WriteHeader(code int) {
	if !r.started && code >= 200 {
		r.Status = code
		r.started = true
	}
	r.ResponseWriter.WriteHeader(code)
}

// Write records the byte count and forwards to the underlying writer.
func (r *ResponseRecorder) Write(b []byte) (int, error) {
	r.started = true
	n, err := r.ResponseWriter.Write(b)
	r.Bytes += n
	return n, err
}

// Started reports whether a status line has been sent, after which the response
// can no longer be turned into an error.
func (r *ResponseRecorder) Started() bool { return r.started }

// Unwrap exposes the underlying writer to http.ResponseController (flush, hijack).
func (r *ResponseRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

type ctxKey int

const requestIDKey ctxKey = iota

// maxRequestIDLen bounds an inbound request ID, which is repeated in every log
// line of its request.
const maxRequestIDLen = 128

// RequestID ensures every request carries an ID: it reuses an inbound
// X-Request-Id when present and sane, otherwise generates one, and echoes it
// back.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if !validRequestID(id) {
			id = newID()
		}
		w.Header().Set("X-Request-Id", id)
		ctx := context.WithValue(r.Context(), requestIDKey, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// validRequestID accepts the characters used by the ID formats in circulation
// (UUIDs, ULIDs, W3C and AWS trace IDs, base64).
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for _, c := range []byte(id) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case strings.IndexByte("-_.:/+=;", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// RequestIDFromContext returns the request ID, or "" if unset.
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

// maxLoggedLen bounds a client-supplied string in a log line.
const maxLoggedLen = 512

// Clip shortens a string that a client controls, or that quotes one, for logging.
func Clip(s string) string {
	if len(s) > maxLoggedLen {
		return s[:maxLoggedLen] + "…"
	}
	return s
}

// Logging emits one structured access log line per request: at Info level, or at
// Debug for the operational endpoints, whose probes and scrapes would otherwise
// drown out the traffic. The request ID is not added here; the logger takes it
// from the context (see internal/observ).
func Logging(log *slog.Logger, quietPaths ...string) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := Record(w)
			completed := false
			// Deferred, so that a response broken off with http.ErrAbortHandler is
			// logged too. Those are the ones somebody will come asking about.
			defer func() {
				level := slog.LevelInfo
				if slices.Contains(quietPaths, r.URL.Path) && completed && rec.Status < 400 {
					level = slog.LevelDebug
				}
				attrs := []slog.Attr{
					slog.String("method", r.Method),
					slog.String("path", Clip(r.URL.Path)),
					slog.String("route", r.Pattern),
					slog.Int("status", rec.Status),
					slog.Int("bytes", rec.Bytes),
					slog.Duration("duration", time.Since(start)),
					slog.String("remote", r.RemoteAddr),
					slog.String("user_agent", Clip(r.UserAgent())),
				}
				if v := rec.Header().Get("X-Cache"); v != "" {
					attrs = append(attrs, slog.String("cache", v))
				}
				// Behind an ingress "remote" is always the ingress. This is only as
				// trustworthy as whatever sets it.
				if v := r.Header.Get("X-Forwarded-For"); v != "" {
					attrs = append(attrs, slog.String("forwarded_for", Clip(v)))
				}
				if !completed {
					attrs = append(attrs, slog.Bool("aborted", true))
				}
				log.LogAttrs(r.Context(), level, "http request", attrs...)
			}()
			next.ServeHTTP(rec, r)
			completed = true
		})
	}
}

// Recovery converts a panic in a downstream handler into a 500, logging the
// stack so one bad request can't take the process down.
//
// Once a response has started there is no turning it into an error: appending a
// message would only corrupt it. The connection is cut instead, which a client
// recognises as a failed download. http.ErrAbortHandler asks for exactly that and
// is passed on.
func Recovery(log *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := Record(w)
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				if v == http.ErrAbortHandler { //nolint:errorlint // a sentinel, compared as net/http does
					panic(v)
				}
				log.ErrorContext(r.Context(), "panic recovered",
					"err", v,
					"path", Clip(r.URL.Path),
					"stack", string(debug.Stack()),
				)
				if rec.Started() {
					panic(http.ErrAbortHandler)
				}
				http.Error(rec, "internal server error", http.StatusInternalServerError)
			}()
			next.ServeHTTP(rec, r)
		})
	}
}

// StalledClients cuts off a client that accepts no data for limit.
//
// http.Server.WriteTimeout covers a response as a whole and would sever large
// archives on slow links, so it is left off. Without either, a client that stops
// reading holds its connection, goroutine and open file for as long as it likes.
// The deadline here moves along with every write.
func StalledClients(limit time.Duration) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dw := &deadlineWriter{ResponseWriter: w, rc: http.NewResponseController(w), limit: limit}
			// The previous request on this connection left a deadline behind, and
			// this one may have to wait for upstream before its first write.
			_ = dw.rc.SetWriteDeadline(time.Time{})
			// What is still buffered gets written after the handler returns.
			defer dw.extend()
			next.ServeHTTP(dw, r)
		})
	}
}

type deadlineWriter struct {
	http.ResponseWriter
	rc    *http.ResponseController
	limit time.Duration
}

func (w *deadlineWriter) extend() {
	_ = w.rc.SetWriteDeadline(time.Now().Add(w.limit)) // unsupported outside a real server
}

func (w *deadlineWriter) Write(b []byte) (int, error) {
	w.extend()
	return w.ResponseWriter.Write(b)
}

// Unwrap exposes the underlying writer to http.ResponseController.
func (w *deadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand.Read never fails on supported platforms; fall back to a timestamp.
		return time.Now().UTC().Format("20060102150405.000000000")
	}
	return hex.EncodeToString(b[:])
}

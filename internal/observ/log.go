// Package observ wires terrastrata's observability: structured logging and
// Prometheus metrics.
package observ

import (
	"context"
	"io"
	"log/slog"

	"github.com/pascalinthecloud/terrastrata/internal/httpx"
)

// NewLogger returns a JSON slog.Logger writing to w at the given level. JSON is
// chosen for machine-parseable logs in aggregators (Loki, ELK, Cloud logging).
//
// Records logged with a request's context carry its request_id, so everything a
// request caused — down to a background upload that outlives it — can be found
// from its access log line.
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(requestIDHandler{slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
	})})
}

// requestIDHandler adds the context's request ID to each record.
type requestIDHandler struct{ slog.Handler }

func (h requestIDHandler) Handle(ctx context.Context, r slog.Record) error {
	if id := httpx.RequestIDFromContext(ctx); id != "" {
		r.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, r)
}

func (h requestIDHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return requestIDHandler{h.Handler.WithAttrs(attrs)}
}

func (h requestIDHandler) WithGroup(name string) slog.Handler {
	return requestIDHandler{h.Handler.WithGroup(name)}
}

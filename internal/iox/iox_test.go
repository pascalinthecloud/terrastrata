package iox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestCapReader(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		max  int64
		want string
		err  error
	}{
		{"under", "abc", 5, "abc", nil},
		{"exactly at the cap", "abcde", 5, "abcde", nil},
		{"one over", "abcdef", 5, "abcde", ErrTooLarge},
		{"far over", strings.Repeat("x", 10_000), 5, "xxxxx", ErrTooLarge},
		{"empty", "", 5, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadAll(strings.NewReader(tc.in), tc.max)
			if string(got) != tc.want || !errors.Is(err, tc.err) {
				t.Errorf("ReadAll = %q, %v; want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

// ctxBody blocks until its context ends, like a response body whose peer went
// quiet.
type ctxBody struct{ ctx context.Context }

func (b ctxBody) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }
func (ctxBody) Close() error               { return nil }

func TestStallReaderFailsAQuietPeer(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	r := NewStallReader(ctx, cancel, ctxBody{ctx}, 20*time.Millisecond)
	defer func() { _ = r.Close() }()
	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, ErrStalled) {
		t.Errorf("Read error = %v, want ErrStalled", err)
	}
}

// Time the consumer spends between reads must not count against the producer.
func TestStallReaderIgnoresASlowConsumer(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	r := NewStallReader(ctx, cancel, io.NopCloser(bytes.NewReader([]byte("ab"))), 20*time.Millisecond)
	defer func() { _ = r.Close() }()
	buf := make([]byte, 1)
	if _, err := r.Read(buf); err != nil {
		t.Fatalf("first Read: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	if _, err := r.Read(buf); err != nil {
		t.Errorf("Read after a slow consumer = %v, want nil", err)
	}
	if ctx.Err() != nil {
		t.Error("context was cancelled while no read was in progress")
	}
}

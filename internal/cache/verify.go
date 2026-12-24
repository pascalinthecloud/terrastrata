package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
)

// Verifier checks an object arriving from the durable layer. Returning an error
// means the bytes must not be served: the caller is told the object is absent,
// so it refetches from the authoritative source and repairs both layers.
//
// It may return without reading r to the end, for instance for a kind of object
// it has no way to check.
type Verifier func(ctx context.Context, key string, r io.Reader) error

// ErrIntegrity reports an object the Verifier rejected.
var ErrIntegrity = errors.New("cache: object failed verification")

// verifiedReader streams an object while a Verifier reads the same bytes
// alongside, and withholds the final io.EOF until there is a verdict. A rejected
// object therefore ends in ErrIntegrity where a good one ends in io.EOF.
//
// That single property covers both ways a durable object is used. Local.Put only
// commits a file whose source reached io.EOF, so a rejected object is never
// visible under its key, not even briefly. And an object streamed straight to a
// client breaks off with an error instead of completing.
type verifiedReader struct {
	src     io.ReadCloser
	tee     *io.PipeWriter
	verdict chan error
	final   error // sticky once the stream has ended
}

func newVerifiedReader(ctx context.Context, key string, src io.ReadCloser, verify Verifier) *verifiedReader {
	pr, pw := io.Pipe()
	v := &verifiedReader{src: src, tee: pw, verdict: make(chan error, 1)}
	go func() {
		v.verdict <- runVerifier(ctx, key, pr, verify)
		// Unblocks the tee when the verifier did not read to the end.
		_ = pr.Close()
	}()
	return v
}

// runVerifier turns a panicking verifier into a rejection: it runs on its own
// goroutine, where a panic would end the process.
func runVerifier(ctx context.Context, key string, r io.Reader, verify Verifier) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("verifier panicked: %v\n%s", p, debug.Stack())
		}
	}()
	return verify(ctx, key, r)
}

func (v *verifiedReader) Read(p []byte) (int, error) {
	if v.final != nil {
		return 0, v.final
	}
	n, err := v.src.Read(p)
	if n > 0 {
		// Fails once the verifier has returned early, which is fine: its verdict
		// is what counts.
		_, _ = v.tee.Write(p[:n])
	}
	switch {
	case errors.Is(err, io.EOF):
		_ = v.tee.Close()
		if verr := <-v.verdict; verr != nil {
			err = fmt.Errorf("%w: %w", ErrIntegrity, verr)
		}
		v.final = err
	case err != nil:
		// The download broke. That says nothing about the object's integrity.
		_ = v.tee.CloseWithError(err)
		v.final = err
	}
	return n, err
}

// Close implements io.Closer. It also releases the verifier when the stream is
// abandoned partway.
func (v *verifiedReader) Close() error {
	_ = v.tee.CloseWithError(io.ErrClosedPipe)
	return v.src.Close()
}

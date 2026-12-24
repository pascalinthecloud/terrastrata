// Package iox holds the small io helpers shared by terrastrata's network clients
// and archive handling.
package iox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// ErrStalled reports a stream that stopped making progress.
var ErrStalled = errors.New("transfer stalled")

// ErrTooLarge reports a stream longer than its cap.
var ErrTooLarge = errors.New("size limit exceeded")

// StallReader fails a read that makes no progress for too long.
//
// A total deadline is the wrong tool for a download that may legitimately take
// many minutes on a slow link, and no deadline at all means a peer that goes
// quiet mid-body blocks its reader forever. Bounding the gap between bytes
// separates slow from stuck.
type StallReader struct {
	rc     io.ReadCloser
	limit  time.Duration
	timer  *time.Timer
	cancel context.CancelCauseFunc
	ctx    context.Context
}

// NewStallReader wraps rc. cancel must be the cancel function of ctx, and ctx
// the context rc's transfer runs under: cancelling it is what unblocks a Read
// stuck in the network. Close releases the context.
func NewStallReader(ctx context.Context, cancel context.CancelCauseFunc, rc io.ReadCloser, limit time.Duration) *StallReader {
	t := time.AfterFunc(limit, func() { cancel(ErrStalled) })
	t.Stop() // armed only while a Read is in progress
	return &StallReader{rc: rc, limit: limit, timer: t, cancel: cancel, ctx: ctx}
}

// Read implements io.Reader. The clock runs only while waiting on the source, so
// a slow consumer is never mistaken for a stalled producer.
func (s *StallReader) Read(p []byte) (int, error) {
	s.timer.Reset(s.limit)
	n, err := s.rc.Read(p)
	s.timer.Stop()
	if err != nil && !errors.Is(err, io.EOF) {
		// Report why the context ended rather than a bare "context canceled".
		if cause := context.Cause(s.ctx); cause != nil {
			err = cause
		}
	}
	return n, err
}

// Close implements io.Closer.
func (s *StallReader) Close() error {
	s.timer.Stop()
	err := s.rc.Close()
	s.cancel(nil)
	return err
}

// CapReader fails with ErrTooLarge once more than its limit of bytes have been read,
// rather than ending early: a stream over its cap must be rejected, never
// silently truncated into something that looks complete.
type CapReader struct {
	r     io.Reader
	left  int64
	limit int64
}

// NewCapReader returns a reader over r limited to limit bytes.
func NewCapReader(r io.Reader, limit int64) *CapReader {
	return &CapReader{r: r, left: limit, limit: limit}
}

// Read implements io.Reader.
func (c *CapReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// Ask for one byte past the cap, so "exactly at the cap" stays
	// distinguishable from "over it".
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	if int64(n) > c.left {
		n = int(c.left)
		c.left = 0
		return n, fmt.Errorf("%w (%d bytes)", ErrTooLarge, c.limit)
	}
	c.left -= int64(n)
	return n, err
}

// ReadAll reads r whole, failing with ErrTooLarge past limit bytes.
func ReadAll(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(NewCapReader(r, limit))
}

// Package flight coalesces concurrent work: while a call for a key is in
// progress, everyone else asking for that key waits for its result instead of
// starting their own.
//
// It wraps golang.org/x/sync/singleflight with the two properties a proxy needs
// and the bare package does not provide:
//
//   - The work is detached from the caller that happened to start it. One client
//     hanging up must not abort the fetch the others are waiting on. Detached
//     work therefore has to bound itself; nothing here will ever cancel it.
//   - A panic in the work becomes an error for everyone waiting. Left alone,
//     singleflight re-panics on a goroutine of its own, where no recovery
//     middleware can reach it, so one malformed upstream response would take the
//     whole process down.
package flight

import (
	"context"
	"fmt"
	"runtime/debug"

	"golang.org/x/sync/singleflight"
)

// Group is a set of in-flight calls, keyed by string. The zero value is ready to
// use.
type Group struct{ g singleflight.Group }

// PanicError reports that coalesced work panicked.
type PanicError struct {
	Value any
	Stack []byte
}

// Error implements error. The stack is left out: it belongs in a log field, not
// in the middle of a wrapped message.
func (e *PanicError) Error() string { return fmt.Sprintf("panic: %v", e.Value) }

// Do runs fn at most once at a time per key and hands its result to every
// concurrent caller. led reports whether this call ran fn or shared another's.
//
// fn receives a context carrying ctx's values but neither its deadline nor its
// cancellation. Each caller still observes its own ctx: when that ends first, Do
// returns ctx's error and the work carries on for whoever else wants it.
func Do[T any](ctx context.Context, group *Group, key string, fn func(context.Context) (T, error)) (v T, led bool, err error) {
	detached := context.WithoutCancel(ctx)
	ran := false
	ch := group.g.DoChan(key, func() (res any, err error) {
		ran = true
		defer func() {
			if p := recover(); p != nil {
				res, err = nil, &PanicError{Value: p, Stack: debug.Stack()}
			}
		}()
		return fn(detached)
	})

	select {
	case <-ctx.Done():
		return v, false, ctx.Err()
	case r := <-ch:
		// ran is written before the channel send, so reading it here is ordered.
		if r.Err != nil {
			return v, ran, r.Err
		}
		return r.Val.(T), ran, nil
	}
}

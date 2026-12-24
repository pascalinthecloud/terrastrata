package flight

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDoCoalescesAndReportsOneLeader(t *testing.T) {
	var (
		g          Group
		runs, lead atomic.Int64
		wg         sync.WaitGroup
	)
	release := make(chan struct{})
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, led, err := Do(context.Background(), &g, "k", func(context.Context) (string, error) {
				runs.Add(1)
				<-release
				return "v", nil
			})
			if v != "v" || err != nil {
				t.Errorf("Do = %q, %v", v, err)
			}
			if led {
				lead.Add(1)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond) // let the herd pile up
	close(release)
	wg.Wait()
	if runs.Load() != 1 || lead.Load() != 1 {
		t.Errorf("runs = %d, leaders = %d, want 1 and 1", runs.Load(), lead.Load())
	}
}

// The caller that starts the work must not own it: when that client hangs up,
// the others still get their result.
func TestDoSurvivesTheLeaderLeaving(t *testing.T) {
	var g Group
	started, release := make(chan struct{}), make(chan struct{})
	leaderCtx, hangUp := context.WithCancel(context.Background())

	leader := make(chan error, 1)
	go func() {
		_, _, err := Do(leaderCtx, &g, "k", func(ctx context.Context) (int, error) {
			close(started)
			<-release
			return 42, ctx.Err()
		})
		leader <- err
	}()
	<-started

	waiter := make(chan error, 1)
	go func() {
		v, _, err := Do(context.Background(), &g, "k", func(context.Context) (int, error) {
			return 0, errors.New("a second call ran instead of joining the first")
		})
		if err == nil && v != 42 {
			err = errors.New("wrong value")
		}
		waiter <- err
	}()
	time.Sleep(20 * time.Millisecond)

	hangUp()
	if err := <-leader; !errors.Is(err, context.Canceled) {
		t.Errorf("leader error = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-waiter; err != nil {
		t.Errorf("waiter error = %v, want the shared result", err)
	}
}

// Bare singleflight re-panics on its own goroutine, which no middleware can
// recover: this test would crash the test binary rather than fail.
func TestDoTurnsAPanicIntoAnError(t *testing.T) {
	var g Group
	_, _, err := Do(context.Background(), &g, "k", func(context.Context) (int, error) {
		panic("bad upstream data")
	})
	var pe *PanicError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a *PanicError", err)
	}
	if pe.Value != "bad upstream data" || len(pe.Stack) == 0 {
		t.Errorf("PanicError = %v with %d bytes of stack", pe.Value, len(pe.Stack))
	}
	// The key is usable again afterwards.
	if v, _, err := Do(context.Background(), &g, "k", func(context.Context) (int, error) { return 7, nil }); v != 7 || err != nil {
		t.Errorf("Do after a panic = %d, %v", v, err)
	}
}

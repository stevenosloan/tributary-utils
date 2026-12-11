package httpx

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

func TestParallelLimit(t *testing.T) {
	const limit = 3
	started := make(chan struct{}, 10)
	gate := make(chan struct{})
	// running and peak catch a limit that's ignored, even when the extra
	// workers start too late for the check below.
	var running, peak atomic.Int32
	fns := make([]func(context.Context) error, 10)
	for i := range fns {
		fns[i] = func(context.Context) error {
			n := running.Add(1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			started <- struct{}{}
			<-gate
			running.Add(-1)
			return nil
		}
	}
	done := make(chan error, 1)
	go func() { done <- Parallel(context.Background(), limit, fns...) }()

	// The first `limit` workers start and block on the gate; no further
	// worker can start until one finishes.
	for range limit {
		<-started
	}
	select {
	case <-started:
		t.Fatalf("more than %d workers running at once", limit)
	default:
	}

	close(gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if p := peak.Load(); p > limit {
		t.Errorf("peak concurrency %d, want <= %d", p, limit)
	}
	if n := len(started); n != len(fns)-limit {
		t.Errorf("%d workers started after the gate opened, want %d", n, len(fns)-limit)
	}
}

func TestParallelFirstError(t *testing.T) {
	boom := errors.New("boom")
	err := Parallel(context.Background(), 0,
		func(context.Context) error { return boom },
		func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
	)
	if err != boom {
		t.Fatalf("got %v, want boom", err)
	}
}

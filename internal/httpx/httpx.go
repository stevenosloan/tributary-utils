// Package httpx holds the concurrency and text helpers shared by the packages
// in this module.
package httpx

import (
	"context"
	"sync"
)

// Parallel runs fns concurrently, at most limit at a time (no limit if
// limit <= 0), and returns the first error. That error cancels the others, so
// their resulting context errors are not reported.
func Parallel(ctx context.Context, limit int, fns ...func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if limit <= 0 {
		limit = len(fns)
	}
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
		sem   = make(chan struct{}, limit)
	)
	for _, fn := range fns {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := fn(ctx); err != nil {
				once.Do(func() { first = err; cancel() })
			}
		})
	}
	wg.Wait()
	return first
}

// Truncate shortens s to n bytes, marking the cut.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

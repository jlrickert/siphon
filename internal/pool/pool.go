// Package pool runs a list of jobs on a bounded number of workers.
package pool

import (
	"context"
	"sync"
)

// Run calls fn for every item, at most workers at a time, in item order as
// workers come free. With stopOnError, the first error cancels the context
// passed to fn and no further item is started; items never started are
// reported to skipped (which may be nil). Run returns when every started call
// has returned. fn and skipped must be safe to call from several goroutines.
func Run[T any](ctx context.Context, workers int, items []T, stopOnError bool, fn func(context.Context, T) error, skipped func(T)) {
	if workers < 1 {
		workers = 1
	}
	if workers > len(items) {
		workers = len(items)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	queue := make(chan T)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for item := range queue {
				if ctx.Err() != nil {
					if skipped != nil {
						skipped(item)
					}
					continue
				}
				if err := fn(ctx, item); err != nil && stopOnError {
					cancel()
				}
			}
		})
	}
	for _, item := range items {
		queue <- item
	}
	close(queue)
	wg.Wait()
}

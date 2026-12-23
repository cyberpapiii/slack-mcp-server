package handler

import (
	"context"
	"sync"
)

// fanOutWorkers bounds the Slack reads one tool call runs at once when it
// fetches a thread or channel per unread item. Plug runs up to max_concurrent
// tool calls at once (4 in the local config), so several fan-outs can be in
// flight. The session's pacing lanes bound the total and honor Retry-After;
// only some methods also have a rate.
const fanOutWorkers = 4

// fetchInOrder runs fetch for indexes 0..n-1 on at most fanOutWorkers
// goroutines and returns the values and errors in index order. Once ctx is
// done, unstarted indexes get ctx.Err() without calling fetch. done, when
// non-nil, is called after each fetch with the number finished so far, never
// concurrently.
//
// Callers convert the results after it returns, on one goroutine: only the
// Slack round trips run in parallel.
func fetchInOrder[T any](ctx context.Context, n int, fetch func(context.Context, int) (T, error), done func(finished int)) ([]T, []error) {
	vals := make([]T, n)
	errs := make([]error, n)
	indexes := make(chan int)
	var mu sync.Mutex
	finished := 0
	var wg sync.WaitGroup
	for range min(fanOutWorkers, n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indexes {
				if err := ctx.Err(); err != nil {
					errs[i] = err
				} else {
					vals[i], errs[i] = fetch(ctx, i)
				}
				mu.Lock()
				finished++
				if done != nil {
					done(finished)
				}
				mu.Unlock()
			}
		}()
	}
	for i := range n {
		indexes <- i
	}
	close(indexes)
	wg.Wait()
	return vals, errs
}

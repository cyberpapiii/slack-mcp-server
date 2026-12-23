package handler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnitFetchInOrderKeepsIndexOrderWhenLaterFetchesFinishFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const n = 6
		vals, errs := fetchInOrder(context.Background(), n, func(_ context.Context, i int) (int, error) {
			// Force a later result to arrive before the first.
			time.Sleep(time.Duration(n-i) * 10 * time.Millisecond)
			if i == 2 {
				return 0, errors.New("boom")
			}
			return i * 10, nil
		}, nil)

		assert.Equal(t, []int{0, 10, 0, 30, 40, 50}, vals)
		require.Len(t, errs, n)
		for i, err := range errs {
			if i == 2 {
				assert.EqualError(t, err, "boom")
			} else {
				assert.NoError(t, err, "index %d", i)
			}
		}
	})
}

func TestUnitFetchInOrderRunsConcurrentlyWithinTheWorkerBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var inFlight, peak atomic.Int32

		fetchInOrder(context.Background(), 2*fanOutWorkers, func(context.Context, int) (struct{}, error) {
			now := inFlight.Add(1)
			for {
				old := peak.Load()
				if now <= old || peak.CompareAndSwap(old, now) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			inFlight.Add(-1)
			return struct{}{}, nil
		}, nil)

		assert.Equal(t, int32(fanOutWorkers), peak.Load(), "never more than the worker bound in flight, and the bound is used")
	})
}

func TestUnitFetchInOrderReportsProgressOneAtATime(t *testing.T) {
	var calls []int
	fetchInOrder(context.Background(), 5, func(context.Context, int) (int, error) {
		return 0, nil
	}, func(finished int) {
		// Unsynchronized append: the race detector fails the test if done
		// is ever called concurrently.
		calls = append(calls, finished)
	})
	assert.Equal(t, []int{1, 2, 3, 4, 5}, calls)
}

func TestUnitFetchInOrderSkipsFetchesAfterCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var fetched atomic.Int32
		_, errs := fetchInOrder(ctx, 3*fanOutWorkers, func(context.Context, int) (int, error) {
			fetched.Add(1)
			time.Sleep(time.Second)
			cancel()
			return 0, nil
		}, nil)

		assert.Equal(t, int32(fanOutWorkers), fetched.Load(), "only the fetches in flight at the cancel ran")
		for _, err := range errs[fanOutWorkers:] {
			assert.ErrorIs(t, err, context.Canceled)
		}
	})
}

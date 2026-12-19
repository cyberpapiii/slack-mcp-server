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
		vals, errs := fetchInOrder(context.Background(), n, 4, func(_ context.Context, i int) (int, error) {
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

		fetchInOrder(context.Background(), 8, 4, func(context.Context, int) (struct{}, error) {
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

		assert.Equal(t, int32(4), peak.Load(), "never more than the worker bound in flight, and the bound is used")
	})
}

func TestUnitFetchInOrderReportsProgressOneAtATime(t *testing.T) {
	var calls []int
	fetchInOrder(context.Background(), 5, 3, func(context.Context, int) (int, error) {
		return 0, nil
	}, func(finished int) {
		// Unsynchronized append: the race detector fails the test if done
		// is ever called concurrently.
		calls = append(calls, finished)
	})
	assert.Equal(t, []int{1, 2, 3, 4, 5}, calls)
}

func TestUnitFetchInOrderSkipsFetchesAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var fetched atomic.Int32
	_, errs := fetchInOrder(ctx, 10, 1, func(context.Context, int) (int, error) {
		if fetched.Add(1) == 2 {
			cancel()
		}
		return 0, nil
	}, nil)

	assert.Equal(t, int32(2), fetched.Load())
	for _, err := range errs[2:] {
		assert.ErrorIs(t, err, context.Canceled)
	}
}

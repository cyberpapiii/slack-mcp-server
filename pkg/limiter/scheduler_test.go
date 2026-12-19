package limiter

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMethodCooldownAndWriteSafety(t *testing.T) {
	p := Pacing{"search.messages": NewLane(nil), "conversations.history": NewLane(nil)}
	ctx := context.Background()
	_, err := retry(ctx, p["search.messages"], 0, nil, func() (int, error) { return 0, rateLimited(time.Second) })
	require.Error(t, err)
	short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	called := 0
	run := func() (int, error) { called++; return 1, nil }
	_, err = Paced(short, p, "search.messages", nil, run)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, called)
	_, err = Paced(ctx, p, "conversations.history", nil, run)
	require.NoError(t, err)
	require.Equal(t, 1, called)
	for _, method := range []string{"saved.add", "activity.markRead", "drafts.create", "unknown"} {
		called = 0
		_, err = Paced(ctx, p, method, nil, func() (int, error) { called++; return 0, rateLimited(0) })
		require.Error(t, err)
		require.Equal(t, 1, called)
	}
}

func TestMethodConcurrencyBound(t *testing.T) {
	p := Pacing{"search.messages": NewLane(nil)}
	var active, peak atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = Paced(context.Background(), p, "search.messages", nil, func() (int, error) {
				n := active.Add(1)
				defer active.Add(-1)
				for prev := peak.Load(); prev < n; prev = peak.Load() {
					if peak.CompareAndSwap(prev, n) {
						break
					}
				}
				time.Sleep(2 * time.Millisecond)
				return 0, nil
			})
		}()
	}
	wg.Wait()
	require.LessOrEqual(t, peak.Load(), int32(4))
}

func TestHistoryScanHasNoFixedDelay(t *testing.T) {
	p := SlackPacing()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for range 100 {
		if _, err := Paced(ctx, p, "conversations.history", nil, func() (int, error) { return 1, nil }); err != nil {
			t.Fatal(err)
		}
	}
}

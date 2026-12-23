package limiter

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every read runs its burst at once and then holds its sustained rate, on a
// bucket no other method spends.
func TestSlackPacingRates(t *testing.T) {
	for method, want := range map[string]struct {
		burst int
		every time.Duration
	}{
		"conversations.list":       {3, 3 * time.Second},
		"conversations.replies":    {8, 1200 * time.Millisecond},
		"search.messages":          {10, 3 * time.Second},
		"assistant.search.context": {10, 3 * time.Second},
		"im.list":                  {5, 300 * time.Millisecond},
		"search.modules.channels":  {5, 300 * time.Millisecond},
		"saved.list":               {4, 1200 * time.Millisecond},
	} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pacing := SlackPacing()
				for other := range pacing {
					if other != method {
						for range 3 {
							_, err := Paced(t.Context(), pacing, other, nil, script().call)
							require.NoError(t, err)
						}
					}
				}
				s := script()
				for range want.burst + 2 {
					_, err := Paced(t.Context(), pacing, method, nil, s.call)
					require.NoError(t, err)
				}
				for _, at := range s.calls[:want.burst] {
					assert.Zero(t, at)
				}
				// The token arithmetic is floating point, so allow it a rounding error.
				assert.InDelta(t, want.every, s.calls[want.burst], float64(time.Microsecond))
				assert.InDelta(t, 2*want.every, s.calls[want.burst+1], float64(time.Microsecond))
			})
		})
	}
}

func TestSlackPacingDoesNotDelayUnbucketedReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pacing, s := SlackPacing(), script()
		for range 100 {
			_, err := Paced(t.Context(), pacing, "conversations.history", nil, s.call)
			require.NoError(t, err)
		}
		assert.Zero(t, time.Since(s.start))
	})
}

// Slack's Retry-After holds back every caller of the same method, and only
// that method.
func TestARateLimitCoolsDownItsMethodAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pacing := SlackPacing()
		s := script(rateLimited(7*time.Second), rateLimited(7*time.Second), rateLimited(7*time.Second))
		_, err := Paced(t.Context(), pacing, "client.counts", nil, s.call)
		require.Error(t, err)

		other := script()
		_, err = Paced(t.Context(), pacing, "conversations.history", nil, other.call)
		require.NoError(t, err)
		assert.Equal(t, []time.Duration{0}, other.calls)

		same := script()
		_, err = Paced(t.Context(), pacing, "client.counts", nil, same.call)
		require.NoError(t, err)
		assert.Equal(t, []time.Duration{7 * time.Second}, same.calls)
	})
}

func TestALaneRunsFourCallsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pacing := SlackPacing()
		var active, peak atomic.Int32
		var wg sync.WaitGroup
		start := time.Now()
		for range 32 {
			wg.Go(func() {
				_, _ = Paced(t.Context(), pacing, "conversations.history", nil, func() (int, error) {
					n := active.Add(1)
					defer active.Add(-1)
					for prev := peak.Load(); prev < n && !peak.CompareAndSwap(prev, n); prev = peak.Load() {
					}
					time.Sleep(time.Second)
					return 0, nil
				})
			})
		}
		wg.Wait()
		assert.Equal(t, int32(4), peak.Load())
		assert.Equal(t, 8*time.Second, time.Since(start))
	})
}

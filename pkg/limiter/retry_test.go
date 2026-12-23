package limiter

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRead  = "search.messages"
	testWrite = "chat.postMessage"
)

func rateLimited(after time.Duration) error {
	return &slack.RateLimitedError{RetryAfter: after}
}

// scripted answers each call with the next error, then succeeds, and records
// when each call ran.
type scripted struct {
	start time.Time
	errs  []error
	calls []time.Duration
}

func script(errs ...error) *scripted { return &scripted{start: time.Now(), errs: errs} }

func (s *scripted) call() (string, error) {
	n := len(s.calls)
	s.calls = append(s.calls, time.Since(s.start))
	if n < len(s.errs) {
		return "", s.errs[n]
	}
	return "ok", nil
}

func TestPacedReturnsAnAnswerAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := script()
		result, err := Paced(t.Context(), nil, testRead, nil, s.call)
		require.NoError(t, err)
		assert.Equal(t, "ok", result)
		assert.Equal(t, []time.Duration{0}, s.calls)
	})
}

func TestPacedRetriesAReadAfterSlacksRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := script(rateLimited(7*time.Second), rateLimited(2*time.Second))
		result, err := Paced(t.Context(), SlackPacing(), testRead, nil, s.call)
		require.NoError(t, err)
		assert.Equal(t, "ok", result)
		assert.Equal(t, []time.Duration{0, 7 * time.Second, 9 * time.Second}, s.calls)
	})
}

func TestPacedReturnsTheRateLimitOnceRetriesAreSpent(t *testing.T) {
	for method, attempts := range map[string]int{
		testRead: 1 + Retries, testWrite: 1,
		"saved.add": 1, "activity.markRead": 1, "drafts.create": 1, "unknown": 1,
	} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limited := rateLimited(time.Second)
				s := script(limited, limited, limited, limited)
				_, err := Paced(t.Context(), SlackPacing(), method, nil, s.call)
				var re *slack.RateLimitedError
				assert.ErrorAs(t, err, &re)
				assert.Len(t, s.calls, attempts)
			})
		})
	}
}

func TestPacedDoesNotRetryAnotherError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := script(assert.AnError)
		_, err := Paced(t.Context(), nil, testRead, nil, s.call)
		assert.Equal(t, assert.AnError, err)
		assert.Len(t, s.calls, 1)
	})
}

func TestPacedStopsWaitingWhenTheContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		s := script(rateLimited(5 * time.Second))
		_, err := Paced(ctx, nil, testRead, nil, s.call)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, time.Second, time.Since(s.start), "the wait ends with the context, not with Retry-After")
		assert.Len(t, s.calls, 1)
	})
}

func TestRetryAfter(t *testing.T) {
	wait, limited := RetryAfter(errors.Join(errors.New("ctx"), &slack.RateLimitedError{RetryAfter: 2 * time.Second}))
	assert.True(t, limited)
	assert.Equal(t, 2*time.Second, wait)

	wait, limited = RetryAfter(errors.New("boom"))
	assert.False(t, limited)
	assert.Zero(t, wait)
}

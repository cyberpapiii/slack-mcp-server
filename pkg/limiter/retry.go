package limiter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/telemetry"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

// CallWithRetry calls fn, waiting on rl before each attempt, and retries up to
// maxRetries times when fn returns a Slack rate limit, after the Retry-After
// Slack sent. Any other error returns at once. A nil rl does not pace, for
// calls that only want the retry. A non-nil logger records retries.
func CallWithRetry[T any](ctx context.Context, rl *rate.Limiter, maxRetries int, logger *zap.Logger, fn func() (T, error)) (T, error) {
	return retry(ctx, NewLane(rl), maxRetries, logger, fn)
}

func (l *Lane) wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		delay := time.Until(l.until)
		l.mu.Unlock()
		if delay <= 0 {
			return ctx.Err()
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (l *Lane) acquire(ctx context.Context) error {
	if err := l.wait(ctx); err != nil {
		return err
	}
	if l.bucket != nil {
		if err := l.bucket.Wait(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("rate limiter: %w", err)
		}
	}
	// A different request may have received a 429 while this one waited.
	return l.wait(ctx)
}

func attempt[T any](ctx context.Context, l *Lane, n int, fn func() (T, error)) (T, error) {
	start := time.Now()
	select {
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	case l.slots <- struct{}{}:
	}
	defer func() { <-l.slots }()
	err := l.acquire(ctx)
	telemetry.Wait(ctx, time.Since(start))
	if err != nil {
		var zero T
		return zero, err
	}
	if n > 0 {
		telemetry.Retry(ctx)
	}
	telemetry.Attempt(ctx)
	result, err := fn()
	if delay, ok := RetryAfter(err); ok {
		until := time.Now().Add(delay)
		l.mu.Lock()
		if until.After(l.until) {
			l.until = until
		}
		l.mu.Unlock()
	}
	return result, err
}

func retry[T any](ctx context.Context, l *Lane, maxRetries int, logger *zap.Logger, fn func() (T, error)) (T, error) {
	if l == nil {
		l = NewLane(nil)
	}
	for n := 0; ; n++ {
		result, err := attempt(ctx, l, n, fn)
		delay, limited := RetryAfter(err)
		if !limited || n >= maxRetries {
			return result, err
		}
		if logger != nil {
			logger.Info("Slack call rate limited, waiting", zap.Duration("delay", delay))
		}
	}
}

func RetryAfter(err error) (time.Duration, bool) {
	var limited *slack.RateLimitedError
	if errors.As(err, &limited) {
		return limited.RetryAfter, true
	}
	return 0, false
}

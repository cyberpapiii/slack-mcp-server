package provider

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Slack-go can keep retrying users.list until its context ends.
type hangingUsersClient struct {
	SlackAPI
	calls   int
	stopped []error
}

func (c *hangingUsersClient) GetUsersContext(ctx context.Context, _ ...slack.GetUsersOption) ([]slack.User, error) {
	c.calls++
	<-ctx.Done()
	c.stopped = append(c.stopped, ctx.Err())
	return nil, ctx.Err()
}

func TestUnitBackgroundRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &hangingUsersClient{}
		ap := newRevalidateProvider(t, client)
		ap.ctx, ap.cancel = context.WithCancel(t.Context())
		defer ap.Close()
		writeCacheFile(ap.usersCachePath, []slack.User{{ID: "X1"}}, time.Now().Add(-25*time.Hour), zap.NewNop())
		require.NoError(t, ap.usersCacheSpec().load(t.Context()))
		require.True(t, ap.UsersCacheReady())
		require.Contains(t, ap.currentUsers().Users, "X1")
		synctest.Wait()
		require.Equal(t, 1, client.calls)
		require.NoError(t, ap.usersCacheSpec().load(t.Context()))
		synctest.Wait()
		require.Equal(t, 1, client.calls, "stale reads share a fetch")
		time.Sleep(backgroundRefreshTimeout)
		synctest.Wait()
		require.Equal(t, []error{context.DeadlineExceeded}, client.stopped)
		require.NoError(t, ap.usersCacheSpec().load(t.Context()))
		synctest.Wait()
		require.Equal(t, 2, client.calls, "a timed-out refresh can be retried")
		ap.Close()
		synctest.Wait()
		require.Equal(t, []error{context.DeadlineExceeded, context.Canceled}, client.stopped)
	})
}

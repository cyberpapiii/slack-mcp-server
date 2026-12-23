package provider

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/provider/edge"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestUnitRefreshFlightWaitersShareLeaderError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var flight refreshFlight
		boom := errors.New("boom")
		release := make(chan struct{})
		var calls atomic.Int32
		fetch := func(context.Context) error {
			calls.Add(1)
			<-release
			return boom
		}
		const callers = 4
		results := make(chan error, callers)
		for range callers {
			go func() { results <- flight.do(t.Context(), fetch) }()
		}
		synctest.Wait()
		close(release)
		for range callers {
			require.ErrorIs(t, <-results, boom)
		}
		assert.Equal(t, int32(1), calls.Load(), "overlapping callers must share one fetch")
	})
}

func TestUnitRefreshFlightWaiterHonorsOwnContext(t *testing.T) {
	var flight refreshFlight
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	go func() {
		_ = flight.do(context.Background(), func(context.Context) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := flight.do(ctx, func(context.Context) error { return nil })
	assert.ErrorIs(t, err, context.Canceled)
}

func TestUnitSearchUsersInCacheOrderIsDeterministic(t *testing.T) {
	var users []slack.User
	for _, id := range []string{"U9", "U3", "U7", "U1", "U5", "U8", "U2", "U6", "U4"} {
		users = append(users, slack.User{ID: id, Name: "same-" + id})
	}
	ap := newTestApiProvider(nil, newUsersCache(users))
	ap.usersReady.Store(true)

	first, err := ap.searchUsersInCache("same", 3)
	require.NoError(t, err)
	require.Len(t, first, 3)
	assert.Equal(t, []string{"U1", "U2", "U3"}, []string{first[0].ID, first[1].ID, first[2].ID})

	for i := 0; i < 20; i++ {
		again, err := ap.searchUsersInCache("same", 3)
		require.NoError(t, err)
		assert.Equal(t, first, again, "same query must truncate the same way every call")
	}
}

func TestUnitSearchUsersInCacheMatchesEveryFieldCaseInsensitively(t *testing.T) {
	users := []slack.User{
		{ID: "U1", Name: "literal[.*", RealName: "Jörg Example", Profile: slack.UserProfile{DisplayName: "Display Name", Email: "PERSON@EXAMPLE.COM"}},
		{ID: "U2", Name: "deleted-match", Deleted: true},
	}
	ap := newTestApiProvider(nil, newUsersCache(users))
	ap.usersReady.Store(true)

	for _, query := range []string{"literal[.*", "JÖRG", "display name", "person@example.com"} {
		results, err := ap.searchUsersInCache(query, 10)
		require.NoError(t, err)
		require.Len(t, results, 1, query)
		assert.Equal(t, "U1", results[0].ID)
	}
	results, err := ap.searchUsersInCache("deleted-match", 10)
	require.NoError(t, err)
	assert.Empty(t, results)

	folded := newTestApiProvider(nil, newUsersCache([]slack.User{{ID: "U3", Name: "ſymbol Kelvin"}}))
	folded.usersReady.Store(true)
	for _, query := range []string{"symbol", "kelvin"} {
		results, err := folded.searchUsersInCache(query, 10)
		require.NoError(t, err)
		require.Len(t, results, 1, query)
	}
}

func BenchmarkSearchUsersInCache(b *testing.B) {
	users := make([]slack.User, 2000)
	for i := range users {
		users[i] = slack.User{
			ID:       fmt.Sprintf("U%08d", i),
			Name:     fmt.Sprintf("person-%04d", i),
			RealName: fmt.Sprintf("Person Number %04d", i),
			Profile: slack.UserProfile{
				DisplayName: fmt.Sprintf("Teammate %04d", i),
				Email:       fmt.Sprintf("person-%04d@example.com", i),
			},
		}
	}
	ap := newTestApiProvider(nil, newUsersCache(users))
	ap.usersReady.Store(true)

	for _, query := range []string{"person-1999", "PERSON NUMBER 1999", "example.com", "missing"} {
		b.Run(query, func(b *testing.B) {
			for b.Loop() {
				_, _ = ap.searchUsersInCache(query, 100)
			}
		})
	}
}

func TestUnitManagedOAuthRefreshLoopStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &MCPSlackClient{logger: zap.NewNop()}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := false
		go func() {
			c.runManagedOAuthRefresh(ctx)
			stopped = true
		}()
		cancel()
		synctest.Wait()
		require.True(t, stopped)
	})
}

func TestUnitBrowserCallWithoutBrowserSession(t *testing.T) {
	c := &MCPSlackClient{logger: zap.NewNop(), mode: ModeUserOAuth}
	c.initBrowserState()
	require.False(t, c.browserFeaturesAvailable())

	called := false
	_, err := browserCall(c, "activity.feed", func(*edge.Client) (int, error) {
		called = true
		return 1, nil
	})
	require.ErrorIs(t, err, ErrBrowserSessionUnavailable)
	assert.Contains(t, err.Error(), "activity.feed")
	assert.False(t, called, "a degraded session must not reach the edge client")

	_, err = c.ActivityFeed(context.Background(), 10)
	assert.ErrorIs(t, err, ErrBrowserSessionUnavailable)
}

func TestUnitRefreshFlightReleasesAfterPanic(t *testing.T) {
	f := &refreshFlight{}
	require.PanicsWithValue(t, "boom", func() {
		_ = f.do(context.Background(), func(context.Context) error { panic("boom") })
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, f.do(ctx, func(context.Context) error { return nil }), "next caller becomes leader")
}

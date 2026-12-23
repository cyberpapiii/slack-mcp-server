package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

// countingCacheClient counts full users and channels fetches.
type countingCacheClient struct {
	SlackAPI

	users    atomic.Int32
	channels atomic.Int32
}

func (c *countingCacheClient) GetUsersContext(context.Context, ...slack.GetUsersOption) ([]slack.User, error) {
	c.users.Add(1)
	return []slack.User{{ID: "U1", Name: "one"}}, nil
}

func (c *countingCacheClient) ClientUserBoot(context.Context) (*edge.ClientUserBootResponse, error) {
	return nil, errors.New("no browser session in this test")
}

func (c *countingCacheClient) GetConversationsContext(context.Context, *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
	c.channels.Add(1)
	return nil, "", nil
}

// writeAgedCache writes a one-entry cache file last modified age ago.
func writeAgedCache(t *testing.T, path string, age time.Duration) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(`[{"id":"X1"}]`), 0o600))
	then := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(path, then, then))
}

func newRevalidateProvider(t *testing.T, client SlackAPI) *ApiProvider {
	t.Helper()
	dir := t.TempDir()
	ap := &ApiProvider{
		api:                      client,
		logger:                   zap.NewNop(),
		ctx:                      context.Background(),
		cacheTTL:                 24 * time.Hour,
		backgroundRefreshTimeout: time.Minute,
		usersCachePath:           filepath.Join(dir, "users.json"),
		channelsCachePath:        filepath.Join(dir, "channels.json"),
	}
	ap.usersSnapshot.Store(newUsersCache(nil))
	ap.channelsSnapshot.Store(newChannelsCache(0))
	return ap
}

func cacheIsExpired(path string, ttl time.Duration) bool {
	expired, _ := cacheExpired(path, ttl)
	return expired
}

func TestUnitCacheExpired(t *testing.T) {
	dir := t.TempDir()
	fresh, old := filepath.Join(dir, "fresh.json"), filepath.Join(dir, "old.json")
	writeAgedCache(t, fresh, time.Hour)
	writeAgedCache(t, old, 25*time.Hour)

	assert.False(t, cacheIsExpired(fresh, 24*time.Hour))
	assert.True(t, cacheIsExpired(old, 24*time.Hour))
	assert.False(t, cacheIsExpired(old, 0), "a TTL of 0 means the cache never expires")
	assert.True(t, cacheIsExpired(filepath.Join(dir, "missing.json"), 24*time.Hour), "a cache never written is due")
}

// A server that runs for days used to keep the users list it loaded at
// startup; now a cache past its TTL is refetched while the server runs.
func TestUnitRevalidateCachesRefetchesOnlyTheStaleCache(t *testing.T) {
	client := &countingCacheClient{}
	ap := newRevalidateProvider(t, client)
	writeAgedCache(t, ap.usersCachePath, 25*time.Hour)
	writeAgedCache(t, ap.channelsCachePath, time.Hour)

	ap.revalidateCaches(context.Background())

	assert.Equal(t, int32(1), client.users.Load(), "users cache is past its TTL")
	assert.Equal(t, int32(0), client.channels.Load(), "channels cache is still fresh")
	assert.False(t, cacheIsExpired(ap.usersCachePath, ap.cacheTTL), "the refetch rewrote the file")
	_, ok := ap.currentUsers().Users["U1"]
	assert.True(t, ok, "the refetched users are live")
}

// usersFirstClient records which cache fetch reached Slack first and answers
// with one user and one DM with that user.
type usersFirstClient struct {
	SlackAPI

	order []string
}

func (c *usersFirstClient) GetUsersContext(context.Context, ...slack.GetUsersOption) ([]slack.User, error) {
	c.order = append(c.order, "users")
	return []slack.User{{ID: "U1", Name: "one"}}, nil
}

func (c *usersFirstClient) ClientUserBoot(context.Context) (*edge.ClientUserBootResponse, error) {
	return nil, errors.New("no browser session in this test")
}

func (c *usersFirstClient) GetConversationsContext(context.Context, *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
	c.order = append(c.order, "channels")
	return []slack.Channel{{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "D1", IsIM: true, User: "U1"}}}}, "", nil
}

func TestUnitCacheLifecycleWarmsUsersBeforeChannelsThenReportsReady(t *testing.T) {
	client := &usersFirstClient{}
	ap := newRevalidateProvider(t, client)
	ready := make(chan struct{})

	ap.runCacheLifecycle(t.Context(), func() { close(ready) })

	select {
	case <-ready:
	default:
		t.Fatal("onReady was not called once both caches loaded")
	}
	assert.Equal(t, []string{"users", "channels"}, client.order)
	assert.Equal(t, "@one", ap.currentChannels().Channels["D1"].Name, "DM names map from the users fetched first")
}

func TestUnitCachedDMUsesCurrentPeerName(t *testing.T) {
	ap := newRevalidateProvider(t, &countingCacheClient{})
	ap.usersSnapshot.Store(newUsersCache([]slack.User{{ID: "U1", Name: "renamed"}}))
	require.NoError(t, os.WriteFile(ap.channelsCachePath, []byte(`[{"id":"D1","im":true,"name":"@old","user":"U1"}]`), 0600))
	require.NoError(t, ap.channelsCacheSpec().load(t.Context()))
	require.True(t, ap.ChannelsCacheReady())
	assert.Equal(t, "D1", ap.currentChannels().ChannelsInv["@renamed"])
	assert.NotContains(t, ap.currentChannels().ChannelsInv, "@old")
}

func TestUnitCacheLifecycleRetriesUntilCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &countingCacheClient{}
		ap := newRevalidateProvider(t, client)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			ap.runCacheLifecycle(ctx, func() { t.Error("empty channels cannot be ready") })
			close(done)
		}()
		synctest.Wait()
		require.Equal(t, int32(1), client.channels.Load())
		for i, delay := range []time.Duration{30 * time.Second, 30 * time.Second, 5 * time.Minute, 5 * time.Minute} {
			time.Sleep(delay - time.Nanosecond)
			synctest.Wait()
			assert.Equal(t, int32(i+1), client.channels.Load())
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			assert.Equal(t, int32(i+2), client.channels.Load())
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("cancel did not interrupt the retry delay")
		}
	})
}

func TestUnitCacheRevalidationLoopRunsOnATimerAndStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &countingCacheClient{}
		ap := newRevalidateProvider(t, client)
		writeAgedCache(t, ap.usersCachePath, 25*time.Hour)
		writeAgedCache(t, ap.channelsCachePath, time.Hour)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go ap.runCacheRevalidation(ctx)
		synctest.Wait()
		assert.Zero(t, client.users.Load())
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, int32(1), client.users.Load())
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		assert.Equal(t, int32(1), client.users.Load(), "later ticks should leave a fresh cache alone")
		cancel()
		synctest.Wait()
		writeAgedCache(t, ap.usersCachePath, 25*time.Hour)
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, int32(1), client.users.Load(), "cancelled loop refreshed a stale cache")
	})
}

// --no-cache and demo credentials mark the caches ready and register the
// cache-dependent tools before StartCaches returns, so the first tools/list
// already lists them.
func TestUnitStartCachesSkipsWarmUpForNoCacheAndDemo(t *testing.T) {
	for name, ap := range map[string]*ApiProvider{
		"no-cache": {logger: zap.NewNop()},
		"demo":     {logger: zap.NewNop(), client: MCPSlackClient{mode: ModeDemo}},
	} {
		t.Run(name, func(t *testing.T) {
			ready := false
			ap.StartCaches(name == "no-cache", func() { ready = true })
			assert.True(t, ready)
			isReady, err := ap.IsReady()
			assert.True(t, isReady)
			assert.NoError(t, err)
		})
	}
}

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

func (c *countingCacheClient) SharedDMUsers(context.Context) ([]string, error) {
	return nil, errors.New("no browser session in this test")
}

func (c *countingCacheClient) GetConversationsContext(context.Context, *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
	c.channels.Add(1)
	return nil, "", nil
}

func newRevalidateProvider(t *testing.T, client SlackAPI) *ApiProvider {
	t.Helper()
	dir := t.TempDir()
	ap := &ApiProvider{
		api:               client,
		logger:            zap.NewNop(),
		ctx:               context.Background(),
		cacheTTL:          24 * time.Hour,
		usersCachePath:    filepath.Join(dir, "users.json"),
		channelsCachePath: filepath.Join(dir, "channels.json"),
	}
	ap.usersSnapshot.Store(newUsersCache(nil))
	ap.channelsSnapshot.Store(newChannelsCache(0))
	return ap
}

func TestUnitFetchTimeExpired(t *testing.T) {
	var fetched fetchTime
	assert.True(t, fetched.expired(24*time.Hour), "a cache never fetched is due")
	for age, want := range map[time.Duration]bool{time.Hour: false, 25 * time.Hour: true, -time.Hour: true} {
		fetched.set(time.Now().Add(-age))
		assert.Equal(t, want, fetched.expired(24*time.Hour), "%s old", age)
		assert.False(t, fetched.expired(0), "a TTL of 0 means the cache never expires")
	}
}

// Loading a cache refetches it only when its data is old. Copying or restoring
// the file gives it a new modification time but not newer contents.
func TestUnitLoadingACacheRefetchesItByTheAgeOfItsData(t *testing.T) {
	for age, want := range map[time.Duration]int32{time.Hour: 0, 25 * time.Hour: 1} {
		synctest.Test(t, func(t *testing.T) {
			client := &countingCacheClient{}
			ap := newRevalidateProvider(t, client)
			fetchedAt := time.Now().Add(-age)
			writeCacheFile(ap.usersCachePath, []slack.User{{ID: "U1"}}, fetchedAt, zap.NewNop())
			writeCacheFile(ap.channelsCachePath, []Channel{{ID: "C1"}}, fetchedAt, zap.NewNop())
			for _, cache := range ap.caches() {
				require.NoError(t, cache.load(t.Context()))
			}
			synctest.Wait()
			assert.Equal(t, want, client.users.Load(), "users, %s old", age)
			assert.Equal(t, want, client.channels.Load(), "channels, %s old", age)
		})
	}
}

// A cache file from before fetched_at is dated by its modification time.
func TestUnitABareListCacheFileIsDatedByItsModificationTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.json")
	require.NoError(t, os.WriteFile(path, []byte(`[{"id":"U1"}]`), 0o600))
	then := time.Now().Add(-25 * time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, then, then))
	file, ok := loadCacheFile[slack.User](path, zap.NewNop())
	require.True(t, ok)
	assert.Len(t, file.Items, 1)
	assert.True(t, then.Equal(file.FetchedAt))
}

// A server that runs for days used to keep the users list it loaded at
// startup; now a cache past its TTL is refetched while the server runs.
func TestUnitRevalidateCachesRefetchesOnlyTheStaleCache(t *testing.T) {
	client := &countingCacheClient{}
	ap := newRevalidateProvider(t, client)
	ap.usersFetched.set(time.Now().Add(-25 * time.Hour))
	ap.channelsFetched.set(time.Now().Add(-time.Hour))

	ap.revalidateCaches(context.Background())

	assert.Equal(t, int32(1), client.users.Load(), "users cache is past its TTL")
	assert.Equal(t, int32(0), client.channels.Load(), "channels cache is still fresh")
	assert.False(t, ap.usersFetched.expired(ap.cacheTTL), "the refetch counts as fresh")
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

func (c *usersFirstClient) SharedDMUsers(context.Context) ([]string, error) {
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
	for _, cache := range ap.caches() {
		assert.False(t, cache.fetched.expired(ap.cacheTTL), "%s were just fetched", cache.what)
	}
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
		ap.usersFetched.set(time.Now().Add(-25 * time.Hour))
		ap.channelsFetched.set(time.Now().Add(-time.Hour))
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
		ap.usersFetched.set(time.Now().Add(-25 * time.Hour))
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

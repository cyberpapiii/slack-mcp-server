package provider

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/oauthcred"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noLock runs fn without the cross-process lock; these tests share no store.
func noLock(_ context.Context, fn func() error) error { return fn() }

// memoryStore is an in-memory oauthcred.Store.
type memoryStore struct {
	mu     sync.Mutex
	record oauthcred.Record
}

func (s *memoryStore) Load(context.Context) (oauthcred.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.record, nil
}

func (s *memoryStore) SaveIfGeneration(_ context.Context, expected uint64, record oauthcred.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.record.Generation != expected {
		return oauthcred.ErrGenerationChanged
	}
	s.record = record
	return nil
}

func (s *memoryStore) Delete(context.Context) error { return nil }

// hookRefresher rotates like Slack, running onRefresh after Slack has
// already consumed the old refresh token.
type hookRefresher struct {
	now       time.Time
	onRefresh func()
}

func (r *hookRefresher) Refresh(context.Context, string) (oauthcred.RefreshResult, error) {
	if r.onRefresh != nil {
		r.onRefresh()
	}
	return oauthcred.RefreshResult{
		AccessToken: "rotated-access", RefreshToken: "rotated-refresh",
		ExpiresAt: r.now.Add(time.Hour), Scopes: []string{"channels:read"},
	}, nil
}

// expiringStore holds a credential inside the refresh window, so the next
// Current rotates it.
func expiringStore(now time.Time) *memoryStore {
	return &memoryStore{record: oauthcred.Record{
		Version: oauthcred.RecordVersion, AccessToken: "old-access", RefreshToken: "old-refresh",
		ExpiresAt: now.Add(2 * time.Minute), Generation: 7, Scopes: []string{"channels:read"},
	}}
}

// refreshingProvider is a provider with a refresh between Slack and the store,
// where it stays until release is closed.
func refreshingProvider(t *testing.T) (ap *ApiProvider, store *memoryStore, release chan struct{}) {
	t.Helper()
	now := time.Now().UTC()
	store, release = expiringStore(now), make(chan struct{})
	ap = alwaysAnswer(`{"ok":false,"error":"invalid_auth"}`).provider(ModeUserOAuth)
	ap.client.oauthManager = oauthcred.NewManager(store, &hookRefresher{now: now, onRefresh: func() { <-release }}, noLock)
	ap.ctx, ap.cancel = context.WithCancel(t.Context())
	ap.startManagedOAuth(ap.client.oauthManager, oauthcred.Record{Generation: 7})
	time.Sleep(time.Minute) // the loop's first tick
	synctest.Wait()
	return ap, store, release
}

// Close waits for a refresh already in flight, so a normal shutdown (Plug
// disabling the server, SIGTERM on stdio) never exits between Slack's answer
// and the Keychain write.
func TestUnitCloseWaitsForAnInFlightOAuthRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ap, store, release := refreshingProvider(t)
		start := time.Now()
		time.AfterFunc(9*time.Second, func() { close(release) })
		ap.Close()
		assert.Equal(t, 9*time.Second, time.Since(start))
		saved, err := store.Load(t.Context())
		require.NoError(t, err)
		require.Equal(t, "rotated-refresh", saved.RefreshToken)
	})
}

func TestUnitCloseDoesNotWaitForeverOnAStuckRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ap, _, release := refreshingProvider(t)
		defer close(release)
		start := time.Now()
		ap.Close()
		assert.Equal(t, 10*time.Second, time.Since(start))
	})
}

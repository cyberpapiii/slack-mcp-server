package provider

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	// warmupFastAttempts is how many warm-up attempts run warmupRetryDelay
	// apart before the retries drop to warmupSlowRetryDelay. They never stop.
	warmupFastAttempts   = 3
	warmupRetryDelay     = 30 * time.Second
	warmupSlowRetryDelay = 5 * time.Minute

	// cacheRevalidateEvery is how often a warm server checks its caches
	// against SLACK_MCP_CACHE_TTL. The TTL (24h by default) decides a
	// refetch; this only bounds how late it can be.
	cacheRevalidateEvery = time.Hour
)

type cacheSpec struct {
	what   string
	path   string
	flight *refreshFlight
	load   func(context.Context) error
	fetch  func(context.Context) error
}

// A usable file is served immediately, even when stale. Disk reads and
// publication are serialized, but the network fetch must run outside the lock.
func cacheFor[T any](ap *ApiProvider, what, path string, mu *sync.Mutex, flight *refreshFlight, publish func([]T), fetch func(context.Context) error) cacheSpec {
	load := func(ctx context.Context) error {
		mu.Lock()
		items, expired, ok := loadCacheFile[T](path, ap.cacheTTL, ap.logger)
		if ok {
			publish(items)
		}
		mu.Unlock()
		if !ok {
			return flight.do(ctx, fetch)
		}
		if expired {
			ap.spawnBackgroundRefresh(flight, what, fetch)
		}
		return nil
	}
	return cacheSpec{what: what, path: path, flight: flight, load: load, fetch: fetch}
}

// caches lists the users cache before the channels cache. DM channel names
// are mapped from the users snapshot, so channels come out right only once
// users are in.
func (ap *ApiProvider) caches() []cacheSpec {
	return []cacheSpec{
		ap.usersCacheSpec(),
		ap.channelsCacheSpec(),
	}
}

// StartCaches warms the users and channels caches in the background,
// retrying until they load, then calls onReady once and keeps them within
// their TTL; Close stops it at any point. With skip, or on demo credentials,
// it marks the caches ready and calls onReady before returning, so name
// lookups need IDs. Call it once whatever onReady registers exists.
func (ap *ApiProvider) StartCaches(skip bool, onReady func()) {
	if !skip && ap.Mode() != ModeDemo {
		go ap.runCacheLifecycle(ap.ctx, onReady)
		return
	}
	ap.SkipCache()
	onReady()
	message := "Demo credentials are set, skip cache warm-up"
	if skip {
		message = "Cache loading disabled via --no-cache flag"
	}
	ap.logger.Info(message, zap.String("context", "console"))
}

func (ap *ApiProvider) runCacheLifecycle(ctx context.Context, onReady func()) {
	for attempt := 1; ctx.Err() == nil; attempt++ {
		ap.warmCaches(ctx)
		ready, err := ap.IsReady()
		if ready {
			onReady()
			ap.startCacheRevalidation(ctx)
			if attempt > 1 {
				ap.logger.Info("Cache warm-up succeeded after retry", zap.String("context", "console"), zap.Int("attempt", attempt))
			} else {
				ap.logger.Info("Slack MCP Server is fully ready", zap.String("context", "console"))
			}
			return
		}

		delay := warmupSlowRetryDelay
		switch {
		case attempt < warmupFastAttempts:
			delay = warmupRetryDelay
			ap.logger.Warn("Cache warm-up incomplete, retrying",
				zap.String("context", "console"),
				zap.Int("attempt", attempt),
				zap.Error(err),
				zap.Duration("next_retry_in", delay),
			)
		case attempt == warmupFastAttempts:
			ap.logger.Error("Cache warm-up failed after retries; cache-dependent tools will not be available until a background retry succeeds",
				zap.String("context", "console"),
				zap.Int("attempts", warmupFastAttempts),
				zap.Duration("slow_retry_every", delay),
				zap.Error(err),
			)
		default:
			ap.logger.Info("Background cache warm-up retry",
				zap.String("context", "console"),
				zap.Int("attempt", attempt),
				zap.Error(err),
			)
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// warmCaches loads each cache once, from its file when usable, under the
// background refresh budget. A failure is logged; the caller retries.
func (ap *ApiProvider) warmCaches(ctx context.Context) {
	for _, c := range ap.caches() {
		ap.logger.Info("Caching "+c.what+" collection...", zap.String("context", "console"))
		loadCtx, cancel := context.WithTimeout(ctx, ap.backgroundRefreshTimeout)
		err := c.load(loadCtx)
		cancel()
		if err != nil {
			ap.logger.Error("Cache warm-up failed; server continues with degraded cache",
				zap.String("context", "console"),
				zap.String("cache", c.what),
				zap.Error(err),
			)
		}
	}
}

// startCacheRevalidation keeps the caches within their TTL for the life of
// the provider.
func (ap *ApiProvider) startCacheRevalidation(ctx context.Context) {
	if ap.cacheTTL <= 0 {
		return
	}
	ap.revalidateOnce.Do(func() {
		go ap.runCacheRevalidation(ctx)
	})
}

func (ap *ApiProvider) runCacheRevalidation(ctx context.Context) {
	ticker := time.NewTicker(cacheRevalidateEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		ap.revalidateCaches(ctx)
	}
}

// revalidateCaches refetches whichever cache is past its TTL, each awaited in
// order. A fetch already in flight is joined, not repeated; a failed one
// keeps the current snapshot and is retried on the next tick.
func (ap *ApiProvider) revalidateCaches(ctx context.Context) {
	for _, c := range ap.caches() {
		if ctx.Err() != nil {
			return
		}
		if expired, _ := cacheExpired(c.path, ap.cacheTTL); !expired {
			continue
		}
		ap.logger.Info("Refreshing cache past its TTL", zap.String("cache", c.what), zap.Duration("ttl", ap.cacheTTL))
		fetchCtx, cancel := context.WithTimeout(ctx, ap.backgroundRefreshTimeout)
		err := c.flight.do(fetchCtx, c.fetch)
		cancel()
		if err != nil {
			ap.logger.Warn("Cache refresh failed, continuing with stale data", zap.String("cache", c.what), zap.Error(err))
		}
	}
}

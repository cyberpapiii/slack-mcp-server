package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

func (ap *ApiProvider) channelsCacheSpec() cacheSpec {
	return cacheFor(ap, "channels", ap.channelsCachePath, &ap.channelsMu, &ap.channelsFlight, func(cached []Channel) {
		// Resolve cached DMs against the latest users, even after a rename.
		users := ap.currentUsers().Users
		snapshot := newChannelsCache(len(cached))
		for _, ch := range cached {
			if ch.IsIM {
				ch = withIMPeer(ch, users)
			}
			snapshot.add(ch)
		}
		ap.channelsSnapshot.Store(snapshot)
		ap.channelsReady.Store(true)
	}, ap.fetchAndStoreChannels)
}

func (ap *ApiProvider) RefreshChannels(ctx context.Context) error {
	return ap.channelsCacheSpec().load(ctx)
}

// ForceRefreshChannels bypasses cache; rate-limited by minRefreshInterval (ErrRefreshRateLimited).
func (ap *ApiProvider) ForceRefreshChannels(ctx context.Context) error {
	if ap.minRefreshInterval > 0 {
		ap.channelsMu.Lock()
		sinceLast := time.Since(ap.lastForcedChannelsRefresh)
		if sinceLast < ap.minRefreshInterval {
			ap.channelsMu.Unlock()
			ap.logger.Debug("Skipping forced channels refresh, within rate limit",
				zap.Duration("since_last", sinceLast),
				zap.Duration("min_interval", ap.minRefreshInterval))
			return ErrRefreshRateLimited
		}
		ap.lastForcedChannelsRefresh = time.Now()
		ap.channelsMu.Unlock()
	}

	ap.logger.Info("Force refreshing channels cache")
	return ap.channelsFlight.do(ctx, ap.fetchAndStoreChannels)
}

func (ap *ApiProvider) fetchAndStoreChannels(ctx context.Context) error {
	channels, err := ap.getChannelsMultiType(ctx, AllChanTypes)

	// Prefer the real fetch error over a misleading "zero channels" when page 1
	// fails. The existing snapshot stays in service either way; the error still
	// reaches the caller, which would otherwise report a channel the refresh
	// never saw as not found.
	if err != nil {
		if ap.channelsReady.Load() {
			return fmt.Errorf("channel fetch incomplete after %d channels; keeping the existing cache: %w", len(channels), err)
		}
		return fmt.Errorf("channel fetch incomplete and no existing cache is available: %w", err)
	}

	if len(channels) == 0 {
		if ap.channelsReady.Load() {
			ap.logger.Warn("API returned zero channels, keeping existing cache")
			return nil
		}
		return errors.New("API returned zero channels and no existing cache is available")
	}

	snapshot := newChannelsCache(len(channels))
	for _, ch := range channels {
		snapshot.add(ch)
	}
	ap.channelsSnapshot.Store(snapshot)
	writeCacheFile(ap.channelsCachePath, channels, ap.logger)
	ap.channelsReady.Store(true)

	return nil
}

// Partial pages returned on error — callers must not treat that as a complete list.
func (ap *ApiProvider) getChannelsMultiType(ctx context.Context, channelTypes []string) ([]Channel, error) {
	params := &slack.GetConversationsParameters{
		Types:           channelTypes,
		Limit:           999,
		ExcludeArchived: true,
	}

	var chans []Channel

	usersMap := ap.currentUsers().Users
	for {
		// The client paces conversations.list on Tier2 and retries a 429;
		// faster budgets caused 429 truncations.
		pageChannels, cursor, err := ap.api.GetConversationsContext(ctx, params)
		ap.logger.Debug("Fetched channels",
			zap.Strings("channelTypes", channelTypes),
			zap.Int("count", len(pageChannels)),
		)
		if err != nil {
			ap.logger.Error("Failed to fetch channels, returning partial result",
				zap.Strings("channelTypes", channelTypes),
				zap.Int("collectedSoFar", len(chans)),
				zap.Error(err))
			return chans, err
		}

		for _, channel := range pageChannels {
			chans = append(chans, MapChannelFromSlack(channel, usersMap))
		}

		if cursor == "" {
			break
		}

		params.Cursor = cursor
	}
	return chans, nil
}

// UpsertChannel writes one conversation Slack just returned (opened, joined,
// created, renamed, retopiced) into the channels snapshot without a full
// refetch, so it resolves by ID and current name at once and a renamed
// channel's old name stops resolving. Write responses omit num_members, so a
// zero count keeps the cached one.
func (ap *ApiProvider) UpsertChannel(channel *slack.Channel) {
	if channel == nil || channel.ID == "" {
		return
	}
	mapped := MapChannelFromSlack(*channel, ap.currentUsers().Users)
	ap.editChannels(func(c *ChannelsCache) {
		if old, ok := c.Channels[mapped.ID]; ok && mapped.MemberCount == 0 {
			mapped.MemberCount = old.MemberCount
		}
		c.remove(mapped.ID)
		c.add(mapped)
	})
}

// forgetChannel drops a conversation conversations.list no longer returns:
// an archived channel, or a private channel or group DM the user left.
func (ap *ApiProvider) forgetChannel(id string) {
	ap.editChannels(func(c *ChannelsCache) { c.remove(id) })
}

// editChannels publishes edit applied to a copy of the channels snapshot.
func (ap *ApiProvider) editChannels(edit func(*ChannelsCache)) {
	for {
		old := ap.channelsSnapshot.Load()
		next := newChannelsCache(len(old.Channels) + 1)
		for id, ch := range old.Channels {
			next.Channels[id] = ch
		}
		for name, id := range old.ChannelsInv {
			next.ChannelsInv[name] = id
		}
		edit(next)
		if ap.channelsSnapshot.CompareAndSwap(old, next) {
			return
		}
	}
}

func (ap *ApiProvider) currentChannels() *ChannelsCache {
	return ap.channelsSnapshot.Load()
}

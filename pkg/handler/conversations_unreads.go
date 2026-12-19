package handler

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/text"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

type unreadsParams struct {
	includeMessages       bool
	channelTypes          string
	maxChannels           int
	maxMessagesPerChannel int
	mentionsOnly          bool
	includeMuted          bool
	mutedChannels         map[string]bool // populated at runtime from Slack prefs
	mutedUnavailable      bool            // true when browser-session preferences could not be fetched
}

func sendProgress(ctx context.Context, request mcp.CallToolRequest, current, total int, message string) {
	if request.Params.Meta == nil || request.Params.Meta.ProgressToken == nil {
		return
	}
	srv := server.ServerFromContext(ctx)
	if srv == nil {
		return
	}

	srv.SendNotificationToClient(ctx, "notifications/progress", map[string]any{
		"progressToken": request.Params.Meta.ProgressToken,
		"progress":      float64(current),
		"total":         float64(total),
		"message":       message,
	})
}

// UnreadChannel is one summary row of conversations_unreads. LastRead is the
// oldest bound for a conversations_history follow-up; conversations_mark
// needs no timestamp, so Latest is not carried.
type UnreadChannel struct {
	ChannelID   string `csv:"Channel" json:"channel_id"`
	ChannelName string `csv:"Name" json:"channel_name"`
	ChannelType string `csv:"Type" json:"channel_type"` // "dm", "group_dm", "partner", "internal"
	UnreadCount int    `csv:"UnreadCount" json:"unread_count"`
	LastRead    string `csv:"LastRead" json:"last_read"`
}

func (ch *ConversationsHandler) ConversationsUnreadsHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := ch.parseParamsToolUnreads(request)
	if err != nil {
		ch.logger.Debug("Failed to parse unreads params", zap.Error(err))
		return nil, err
	}

	mode, err := ch.settings.outputMode(request)
	if err != nil {
		return nil, err
	}
	var mutedChannels map[string]bool
	var mutedErr error
	var wg sync.WaitGroup
	if !params.includeMuted {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mutedChannels, mutedErr = ch.api.GetMutedChannels(ctx)
		}()
	}
	counts, err := ch.api.ClientCounts(ctx)
	wg.Wait()

	if !params.includeMuted {
		if mutedErr != nil {
			ch.logger.Warn("Failed to fetch muted channels, proceeding without mute filter", zap.Error(mutedErr))
			params.mutedUnavailable = true
		} else if len(mutedChannels) > 0 {
			params.mutedChannels = mutedChannels
			ch.logger.Debug("Loaded muted channels", zap.Int("count", len(mutedChannels)))
		}
	}

	if err != nil {
		ch.logger.Debug("ClientCounts failed", zap.Error(err))
		return nil, fmt.Errorf("get Slack unread state: %w", err)
	}

	return ch.processClientCountsResponse(ctx, request, params, counts, mode)
}

func (ch *ConversationsHandler) processClientCountsResponse(ctx context.Context, request mcp.CallToolRequest, params *unreadsParams, counts provider.UnreadCounts, mode text.OutputMode) (*mcp.CallToolResult, error) {
	ch.logger.Debug("Got counts data",
		zap.Int("channels", len(counts.Channels)),
		zap.Int("mpims", len(counts.MPIMs)),
		zap.Int("ims", len(counts.IMs)))

	unreadChannels, dropped := ch.collectUnreadChannels(params, counts, ch.api.Directory())

	ch.logger.Debug("Found unread channels", zap.Int("count", len(unreadChannels)))

	coverage := unreadsCoverage{mutedUnavailable: params.mutedUnavailable, maxChannels: params.maxChannels, dropped: dropped}

	if !params.includeMessages {
		if !ch.backfillUnreadCounts(ctx, request, ch.api, unreadChannels) {
			return nil, ctx.Err()
		}
		// Rows carry their own Name column, so no "#channels:" legend.
		return csvResult("", coverage.meta(), &unreadChannels)
	}

	histories, errs := fetchUnreadHistories(ctx, ch.api, unreadChannels, params.maxMessagesPerChannel,
		func(c UnreadChannel) bool { return c.LastRead == "" },
		func(finished int) {
			sendProgress(ctx, request, finished, len(unreadChannels), fmt.Sprintf("Fetching messages: %d of %d channels", finished, len(unreadChannels)))
		})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var raw []slack.Message
	for i := range unreadChannels {
		if unreadChannels[i].LastRead == "" {
			// No bound: unbounded history would mislead. Same conservative 1
			// as the summary/backfill path.
			unreadChannels[i].UnreadCount = unreadCountFromHistory(unreadChannels[i].UnreadCount, 0, nil)
			coverage.unbounded = append(coverage.unbounded, unreadChannels[i].ChannelID)
			continue
		}
		if err := errs[i]; err != nil {
			ch.logger.Warn("Failed to get history for channel",
				zap.String("channel", unreadChannels[i].ChannelID),
				zap.Error(err))
			// Failed fetch must not render 0 unread when HasUnreads was true.
			unreadChannels[i].UnreadCount = unreadCountFromHistory(unreadChannels[i].UnreadCount, 0, err)
			coverage.failed = append(coverage.failed, unreadChannels[i].ChannelID)
			continue
		}
		history := histories[i]

		// Zero-row window still reports ≥1 when HasUnreads was true.
		unreadChannels[i].UnreadCount = unreadCountFromHistory(unreadChannels[i].UnreadCount, len(history.Messages), nil)

		if history.HasMore || history.ResponseMetaData.NextCursor != "" {
			coverage.truncated = append(coverage.truncated, unreadChannels[i].ChannelID)
		}
		raw = collectMessages(raw, unreadChannels[i].ChannelID, history.Messages)
	}

	allMessages := ch.messages.rows(ctx, raw, "", false, mode)
	ch.logger.Debug("Fetched unread messages", zap.Int("total", len(allMessages)))

	return marshalMessagesToCSV(allMessages, ch.messages.render(mode, coverage.meta()))
}

// unreadsCoverage records why a conversations_unreads page may under-report
// and renders that as the result's partial meta.
type unreadsCoverage struct {
	mutedUnavailable bool
	maxChannels      int
	dropped          int // unread channels cut by max_channels
	truncated        []string
	failed           []string // channels whose history fetch failed
	unbounded        []string // channels with no last_read, so no history window
}

func (c unreadsCoverage) meta() ResultMeta {
	var reasons []string
	if c.mutedUnavailable {
		reasons = append(reasons, "muted-channel preferences unavailable")
	}
	if c.dropped > 0 {
		reasons = append(reasons, fmt.Sprintf("max_channels=%d reached, %d more unread channels not listed", c.maxChannels, c.dropped))
	}
	if len(c.truncated) > 0 {
		reasons = append(reasons, "more history available for "+strings.Join(c.truncated, " "))
	}
	if len(c.failed) > 0 {
		reasons = append(reasons, "history fetch failed for "+strings.Join(c.failed, " "))
	}
	if len(c.unbounded) > 0 {
		reasons = append(reasons, "no last-read bound for "+strings.Join(c.unbounded, " ")+" (messages not fetched)")
	}
	reason := strings.Join(reasons, "; ")
	return SlackResultMeta("", reason != "", reason)
}

func unreadCountFromHistory(current, msgCount int, fetchErr error) int {
	if fetchErr != nil {
		if current == 0 {
			return 1
		}
		return current
	}
	if msgCount == 0 {
		if current > 0 {
			return current
		}
		return 1
	}
	return msgCount
}

type historyFetcher interface {
	GetConversationHistoryContext(ctx context.Context, params *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error)
}

// fetchUnreadHistories reads each channel's messages newer than its LastRead,
// fanOutWorkers at a time; the client paces and retries. Channels skip selects get a
// nil history and a nil error. Results are in channel order.
func fetchUnreadHistories(ctx context.Context, api historyFetcher, channels []UnreadChannel, limit int, skip func(UnreadChannel) bool, done func(finished int)) ([]*slack.GetConversationHistoryResponse, []error) {
	return fetchInOrder(ctx, len(channels), fanOutWorkers, func(ctx context.Context, i int) (*slack.GetConversationHistoryResponse, error) {
		c := channels[i]
		if skip(c) {
			return nil, nil
		}
		return api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
			ChannelID: c.ChannelID,
			Oldest:    c.LastRead,
			Limit:     limit,
			Inclusive: false,
		})
	}, done)
}

// backfillUnreadCounts fills in UnreadCount for channels that client.counts
// reported as unread with MentionCount==0, for the summary output; with
// include_messages the message fetch sets the counts instead. It mutates
// unreadChannels in place and reports false if the context was cancelled
// mid-flight.
func (ch *ConversationsHandler) backfillUnreadCounts(ctx context.Context, request mcp.CallToolRequest, api historyFetcher, unreadChannels []UnreadChannel) bool {
	// client.counts gives HasUnreads without a count when MentionCount==0;
	// history since LastRead is used because conversations.info omits unread_count for xoxc/xoxd.
	const backfillLimit = 20
	histories, errs := fetchUnreadHistories(ctx, api, unreadChannels, backfillLimit,
		func(c UnreadChannel) bool { return c.UnreadCount > 0 || c.LastRead == "" },
		func(finished int) {
			sendProgress(ctx, request, finished, len(unreadChannels), fmt.Sprintf("Backfilling unread counts: %d of %d channels", finished, len(unreadChannels)))
		})
	if ctx.Err() != nil {
		return false
	}
	backfilled := 0
	for i := range unreadChannels {
		switch {
		case unreadChannels[i].UnreadCount > 0:
			continue // already counted (mentions)
		case unreadChannels[i].LastRead == "":
			// No last-read bound: skip the unbounded history query and
			// report 1, since HasUnreads was true.
			unreadChannels[i].UnreadCount = 1
			backfilled++
		case errs[i] != nil:
			ch.logger.Debug("Failed to backfill unread count",
				zap.String("channel", unreadChannels[i].ChannelID),
				zap.Error(errs[i]))
			// Same conservative 1 as the include_messages path.
			unreadChannels[i].UnreadCount = unreadCountFromHistory(unreadChannels[i].UnreadCount, 0, errs[i])
		default:
			unreadChannels[i].UnreadCount = unreadCountFromHistory(unreadChannels[i].UnreadCount, len(histories[i].Messages), nil)
			backfilled++
		}
	}
	if backfilled > 0 {
		ch.logger.Debug("Backfilled unread counts via conversations.history",
			zap.Int("backfilled", backfilled))
	}
	return true
}

// collectUnreadChannels turns a client.counts snapshot into the sorted, limited
// list of unread channels plus the count cut by max_channels. Pure: no API
// calls. The caller supplies the cache lookups.
func (ch *ConversationsHandler) collectUnreadChannels(params *unreadsParams, counts provider.UnreadCounts, dir *provider.Directory) ([]UnreadChannel, int) {
	var unreadChannels []UnreadChannel
	sections := []struct {
		snapshots []provider.ConversationUnread
		category  string
	}{
		{counts.Channels, provider.CategoryInternal},
		{counts.MPIMs, provider.CategoryGroupDM},
		{counts.IMs, provider.CategoryDM},
	}
	for _, section := range sections {
		for _, snap := range section.snapshots {
			if !snap.HasUnreads || params.mutedChannels[snap.ID] || (params.mentionsOnly && snap.MentionCount == 0) {
				continue
			}
			category := section.category
			if cached, err := dir.ChannelByRef(snap.ID); err == nil {
				category = cached.Category()
			}
			if params.channelTypes != allCategories && category != params.channelTypes {
				continue
			}
			unreadChannels = append(unreadChannels, UnreadChannel{
				ChannelID:   snap.ID,
				ChannelName: unreadChannelName(dir, snap.ID),
				ChannelType: category,
				UnreadCount: snap.MentionCount,
				LastRead:    snap.LastRead,
			})
		}
	}

	ch.sortChannelsByPriority(unreadChannels)

	dropped := 0
	if len(unreadChannels) > params.maxChannels {
		dropped = len(unreadChannels) - params.maxChannels
		unreadChannels = unreadChannels[:params.maxChannels]
	}

	return unreadChannels, dropped
}

func unreadChannelName(dir *provider.Directory, id string) string {
	if label := dir.ChannelLabel(id); label != "" {
		return label
	}
	return id
}

const (
	defaultUnreadsMaxChannels        = 50
	defaultUnreadsMessagesPerChannel = 10
)

func (ch *ConversationsHandler) sortChannelsByPriority(channels []UnreadChannel) {
	rank := func(channelType string) int {
		if p := slices.Index(provider.Categories, channelType); p >= 0 {
			return p
		}
		return len(provider.Categories)
	}

	sort.SliceStable(channels, func(i, j int) bool {
		pi, pj := rank(channels[i].ChannelType), rank(channels[j].ChannelType)
		if pi != pj {
			return pi < pj
		}
		if channels[i].UnreadCount != channels[j].UnreadCount {
			return channels[i].UnreadCount > channels[j].UnreadCount
		}
		return channels[i].ChannelID < channels[j].ChannelID
	})
}

func (ch *ConversationsHandler) parseParamsToolUnreads(request mcp.CallToolRequest) (*unreadsParams, error) {
	maxChannels := positiveInt(request, "max_channels", defaultUnreadsMaxChannels)
	maxMessagesPerChannel := positiveInt(request, "max_messages_per_channel", defaultUnreadsMessagesPerChannel)
	if maxChannels > 100 || maxMessagesPerChannel > 50 {
		return nil, invalidArguments("max_channels must not exceed 100 and max_messages_per_channel must not exceed 50")
	}

	channelTypes, err := parseChoice("channel_types", request.GetString("channel_types", ""), categoryFilters, allCategories)
	if err != nil {
		return nil, err
	}

	return &unreadsParams{
		includeMessages:       request.GetBool("include_messages", true),
		channelTypes:          channelTypes,
		maxChannels:           maxChannels,
		maxMessagesPerChannel: maxMessagesPerChannel,
		mentionsOnly:          request.GetBool("mentions_only", false),
		includeMuted:          request.GetBool("include_muted", false),
	}, nil
}

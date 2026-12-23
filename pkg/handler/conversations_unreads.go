package handler

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/text"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

// UnreadsAPI is the Slack side of conversations_unreads.
type UnreadsAPI interface {
	Directory() *provider.Directory
	ClientCounts(ctx context.Context) (provider.UnreadCounts, error)
	GetMutedChannels(ctx context.Context) (map[string]bool, error)
	historyFetcher
}

type UnreadsHandler struct {
	api      UnreadsAPI
	messages MessagePipeline
	logger   *zap.Logger
	settings Settings
}

func NewUnreadsHandler(api UnreadsAPI, messages MessagePipeline, logger *zap.Logger, settings Settings) *UnreadsHandler {
	return &UnreadsHandler{api: api, messages: messages, logger: logger, settings: settings}
}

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
	ChannelID   string `csv:"Channel"`
	ChannelName string `csv:"Name"`
	ChannelType string `csv:"Type"` // "dm", "group_dm", "partner", "internal"
	UnreadCount int    `csv:"UnreadCount"`
	LastRead    string `csv:"LastRead"`
}

func (h *UnreadsHandler) ConversationsUnreadsHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := parseParamsToolUnreads(request)
	if err != nil {
		h.logger.Debug("Failed to parse unreads params", zap.Error(err))
		return nil, err
	}

	mode, err := h.settings.outputMode(request)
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
			mutedChannels, mutedErr = h.api.GetMutedChannels(ctx)
		}()
	}
	counts, err := h.api.ClientCounts(ctx)
	wg.Wait()

	if !params.includeMuted {
		if mutedErr != nil {
			h.logger.Warn("Failed to fetch muted channels, proceeding without mute filter", zap.Error(mutedErr))
			params.mutedUnavailable = true
		} else if len(mutedChannels) > 0 {
			params.mutedChannels = mutedChannels
			h.logger.Debug("Loaded muted channels", zap.Int("count", len(mutedChannels)))
		}
	}

	if err != nil {
		h.logger.Debug("ClientCounts failed", zap.Error(err))
		return nil, fmt.Errorf("get Slack unread state: %w", err)
	}

	return h.processClientCountsResponse(ctx, request, params, counts, mode)
}

func (h *UnreadsHandler) processClientCountsResponse(ctx context.Context, request mcp.CallToolRequest, params *unreadsParams, counts provider.UnreadCounts, mode text.OutputMode) (*mcp.CallToolResult, error) {
	h.logger.Debug("Got counts data",
		zap.Int("channels", len(counts.Channels)),
		zap.Int("mpims", len(counts.MPIMs)),
		zap.Int("ims", len(counts.IMs)))

	unreadChannels, dropped := collectUnreadChannels(params, counts, h.api.Directory())

	h.logger.Debug("Found unread channels", zap.Int("count", len(unreadChannels)))

	coverage := unreadsCoverage{mutedUnavailable: params.mutedUnavailable, maxChannels: params.maxChannels, dropped: dropped}

	if !params.includeMessages {
		if !h.backfillUnreadCounts(ctx, request, unreadChannels) {
			return nil, ctx.Err()
		}
		// Rows carry their own Name column, so no "#channels:" legend.
		return csvResult("", coverage.meta(), &unreadChannels)
	}

	histories, errs := h.fetchUnreadHistories(ctx, unreadChannels, params.maxMessagesPerChannel,
		func(c UnreadChannel) bool { return c.LastRead == "" },
		func(finished int) {
			sendProgress(ctx, request, finished, len(unreadChannels), fmt.Sprintf("Fetching messages: %d of %d channels", finished, len(unreadChannels)))
		})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	var raw []slack.Message
	for i, channel := range unreadChannels {
		if channel.LastRead == "" {
			coverage.unbounded = append(coverage.unbounded, channel.ChannelID)
			continue
		}
		if err := errs[i]; err != nil {
			h.logger.Warn("Failed to get history for channel",
				zap.String("channel", channel.ChannelID),
				zap.Error(err))
			coverage.failed = append(coverage.failed, channel.ChannelID)
			continue
		}
		history := histories[i]
		if history.HasMore || history.ResponseMetaData.NextCursor != "" {
			coverage.truncated = append(coverage.truncated, channel.ChannelID)
		}
		raw = collectMessages(raw, channel.ChannelID, history.Messages)
	}

	allMessages := h.messages.rows(ctx, raw, "", false, mode)
	h.logger.Debug("Fetched unread messages", zap.Int("total", len(allMessages)))

	return marshalMessagesToCSV(allMessages, h.messages.render(mode, coverage.meta()))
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
	return SlackResultMeta("", reasons...)
}

// fetchUnreadHistories reads each channel's messages newer than its LastRead,
// in channel order. Channels skip selects get a nil history and a nil error.
func (h *UnreadsHandler) fetchUnreadHistories(ctx context.Context, channels []UnreadChannel, limit int, skip func(UnreadChannel) bool, done func(finished int)) ([]*slack.GetConversationHistoryResponse, []error) {
	return fetchInOrder(ctx, len(channels), func(ctx context.Context, i int) (*slack.GetConversationHistoryResponse, error) {
		c := channels[i]
		if skip(c) {
			return nil, nil
		}
		return h.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
			ChannelID: c.ChannelID,
			Oldest:    c.LastRead,
			Limit:     limit,
			Inclusive: false,
		})
	}, done)
}

// backfillUnreadCounts sets UnreadCount for the channels client.counts reports
// as unread without a mention count, from their history since LastRead:
// conversations.info omits unread_count for browser tokens. A channel whose
// history cannot be read, or shows nothing, counts 1, since Slack says it has
// unreads. It reports false if the context ended first.
func (h *UnreadsHandler) backfillUnreadCounts(ctx context.Context, request mcp.CallToolRequest, unreadChannels []UnreadChannel) bool {
	const backfillLimit = 20
	histories, errs := h.fetchUnreadHistories(ctx, unreadChannels, backfillLimit,
		func(c UnreadChannel) bool { return c.UnreadCount > 0 || c.LastRead == "" },
		func(finished int) {
			sendProgress(ctx, request, finished, len(unreadChannels), fmt.Sprintf("Backfilling unread counts: %d of %d channels", finished, len(unreadChannels)))
		})
	if ctx.Err() != nil {
		return false
	}
	for i := range unreadChannels {
		if unreadChannels[i].UnreadCount > 0 {
			continue
		}
		unreadChannels[i].UnreadCount = 1
		if errs[i] != nil {
			h.logger.Debug("Failed to backfill unread count",
				zap.String("channel", unreadChannels[i].ChannelID),
				zap.Error(errs[i]))
		} else if histories[i] != nil {
			unreadChannels[i].UnreadCount = max(1, len(histories[i].Messages))
		}
	}
	return true
}

// collectUnreadChannels turns a client.counts snapshot into the sorted, limited
// list of unread channels plus the count cut by max_channels.
func collectUnreadChannels(params *unreadsParams, counts provider.UnreadCounts, dir *provider.Directory) ([]UnreadChannel, int) {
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

	sortChannelsByPriority(unreadChannels)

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
	maxUnreadsMaxChannels            = 100
	defaultUnreadsMessagesPerChannel = 10
	maxUnreadsMessagesPerChannel     = 50
)

func sortChannelsByPriority(channels []UnreadChannel) {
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

func parseParamsToolUnreads(request mcp.CallToolRequest) (*unreadsParams, error) {
	maxChannels := positiveInt(request, "max_channels", defaultUnreadsMaxChannels)
	maxMessagesPerChannel := positiveInt(request, "max_messages_per_channel", defaultUnreadsMessagesPerChannel)
	if maxChannels > maxUnreadsMaxChannels || maxMessagesPerChannel > maxUnreadsMessagesPerChannel {
		return nil, invalidArguments(fmt.Sprintf("max_channels must not exceed %d and max_messages_per_channel must not exceed %d", maxUnreadsMaxChannels, maxUnreadsMessagesPerChannel))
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

func (h *UnreadsHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.ConversationsUnreads, Run: h.ConversationsUnreadsHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Get unread messages per channel and DM, prioritized DMs, group DMs, partner channels, then internal channels. For thread replies and @mentions use activity_unreads. Needs a Slack browser session (xoxc/xoxd)."),
			mcp.WithBoolean("include_messages",
				mcp.Description("If true (default), returns the actual unread messages. If false, returns only a summary of channels with unreads."),
				mcp.DefaultBool(true),
			),
			mcp.WithString("channel_types",
				mcp.Description(fmt.Sprintf("Filter by channel type: '%s' (default), '%s' (direct messages), '%s' (group DMs), '%s' (ext-* channels), '%s' (other channels).",
					allCategories, provider.CategoryDM, provider.CategoryGroupDM, provider.CategoryPartner, provider.CategoryInternal)),
				mcp.DefaultString(allCategories),
			),
			mcp.WithNumber("max_channels",
				mcp.Description(fmt.Sprintf("Maximum number of channels to fetch unreads from (up to %d). Default is %d.", maxUnreadsMaxChannels, defaultUnreadsMaxChannels)),
				mcp.DefaultNumber(defaultUnreadsMaxChannels),
			),
			mcp.WithNumber("max_messages_per_channel",
				mcp.Description(fmt.Sprintf("Maximum messages to fetch per channel (up to %d). Default is %d.", maxUnreadsMessagesPerChannel, defaultUnreadsMessagesPerChannel)),
				mcp.DefaultNumber(defaultUnreadsMessagesPerChannel),
			),
			mcp.WithBoolean("mentions_only",
				mcp.Description("If true, only returns channels where you have @mentions. Default is false."),
				mcp.DefaultBool(false),
			),
			mcp.WithBoolean("include_muted",
				mcp.Description("If true, includes muted channels in results. Default is false (muted channels are excluded, matching Slack app behavior)."),
				mcp.DefaultBool(false),
			),
			detailOption(),
		}},
	}
}

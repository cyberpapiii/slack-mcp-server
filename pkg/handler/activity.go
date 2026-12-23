package handler

import (
	"context"
	"fmt"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

// ActivityItem is one unread activity-feed entry. MsgID is the oldest unread
// message (the mention itself, or the first unread reply of a thread);
// FeedTs, Key and Type are the activity_mark_read arguments.
type ActivityItem struct {
	Type        string `csv:"Type"`
	ChannelID   string `csv:"Channel"`
	MinUnreadTs string `csv:"MsgID"`
	ThreadTs    string `csv:"ThreadTs"`
	UnreadCount int    `csv:"UnreadCount"`
	FeedTs      string `csv:"FeedTs"`
	Key         string `csv:"Key"`
}

const (
	// activityFeedMaxLimit is the largest page activity.feed accepts. Above it
	// Slack answers invalid_arguments instead of a shorter page.
	activityFeedMaxLimit = 50

	defaultActivityLimit             = 30
	defaultActivityMessagesPerThread = 10
	maxActivityMessagesPerThread     = 50
)

// ActivityAPI is the Slack side of the activity_* tools.
type ActivityAPI interface {
	ActivityFeed(ctx context.Context, limit int) ([]provider.ActivityEntry, error)
	ActivityMarkRead(ctx context.Context, itemType, feedTs, key string) error
	GetConversationRepliesContext(ctx context.Context, params *slack.GetConversationRepliesParameters) ([]slack.Message, bool, string, error)
}

type ActivityHandler struct {
	api      ActivityAPI
	messages MessagePipeline
	logger   *zap.Logger
	settings Settings
}

func NewActivityHandler(api ActivityAPI, messages MessagePipeline, logger *zap.Logger, settings Settings) *ActivityHandler {
	return &ActivityHandler{api: api, messages: messages, logger: logger, settings: settings}
}

func (item ActivityItem) channel() string { return item.ChannelID }

func (h *ActivityHandler) ActivityUnreadsHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	includeMessages := request.GetBool("include_messages", true)
	maxMsgsPerThread := positiveInt(request, "max_messages_per_thread", defaultActivityMessagesPerThread)
	if maxMsgsPerThread > maxActivityMessagesPerThread {
		return nil, invalidArguments(fmt.Sprintf("max_messages_per_thread must not exceed %d", maxActivityMessagesPerThread))
	}
	limit := pageLimit(request, defaultActivityLimit, activityFeedMaxLimit)

	mode, err := h.settings.outputMode(request)
	if err != nil {
		return nil, err
	}

	feed, err := h.api.ActivityFeed(ctx, limit)
	if err != nil {
		h.logger.Debug("ActivityFeed failed", zap.Error(err))
		return nil, fmt.Errorf("failed to get activity feed: %w", err)
	}

	var items []ActivityItem
	for _, entry := range feed {
		if !entry.Unread {
			continue
		}
		items = append(items, ActivityItem{
			Type:        entry.Type,
			ChannelID:   entry.ChannelID,
			MinUnreadTs: entry.MinUnreadTs,
			ThreadTs:    entry.ThreadTs,
			UnreadCount: entry.UnreadCount,
			FeedTs:      entry.FeedTs,
			Key:         entry.Key,
		})
	}

	h.logger.Debug("Filtered unread activity items", zap.Int("count", len(items)))

	if !includeMessages {
		return itemRows(items, h.messages.channelLabel, slackMeta())
	}

	// Each item fetches its unread messages: a thread's replies from the first
	// unread one, or the single message a top-level mention points at.
	type fetchKey struct {
		ChannelID string
		Ts        string
	}
	type fetch struct {
		ChannelID string
		ThreadTs  string
		Oldest    string
		Limit     int
		Thread    bool
	}
	seen := make(map[fetchKey]bool)
	var threads []fetch
	for _, ai := range items {
		f := fetch{ChannelID: ai.ChannelID, ThreadTs: ai.ThreadTs, Oldest: ai.MinUnreadTs, Limit: maxMsgsPerThread, Thread: ai.ThreadTs != ""}
		if ai.ThreadTs == "" {
			if ai.MinUnreadTs == "" {
				continue
			}
			f.ThreadTs, f.Limit = ai.MinUnreadTs, 1
		}
		key := fetchKey{f.ChannelID, f.ThreadTs}
		if seen[key] {
			continue
		}
		seen[key] = true
		threads = append(threads, f)
	}

	truncated := make([]bool, len(threads))
	replies, errs := fetchInOrder(ctx, len(threads), func(ctx context.Context, i int) ([]slack.Message, error) {
		t := threads[i]
		msgs, more, cursor, err := h.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
			ChannelID: t.ChannelID,
			Timestamp: t.ThreadTs,
			Oldest:    t.Oldest,
			Limit:     t.Limit,
			Inclusive: true,
		})
		truncated[i] = t.Thread && (more || cursor != "" || len(msgs) > t.Limit)
		if len(msgs) > t.Limit {
			msgs = msgs[:t.Limit]
		}
		return msgs, err
	}, nil)

	var raw []slack.Message
	limited := 0
	failedThreads := 0
	stoppedEarly := false
	for i, t := range threads {
		if err := errs[i]; err != nil {
			if ctx.Err() != nil {
				stoppedEarly = true
				continue
			}
			h.logger.Warn("Failed to get thread replies",
				zap.String("channel", t.ChannelID),
				zap.String("thread_ts", t.ThreadTs),
				zap.Error(err))
			failedThreads++
			continue
		}
		if truncated[i] {
			limited++
		}
		raw = collectMessages(raw, t.ChannelID, replies[i])
	}

	allMessages := h.messages.rows(ctx, raw, "", false, mode)
	var partial []string
	switch {
	case stoppedEarly:
		partial = append(partial, "activity message fetch stopped before all threads were attempted")
	case failedThreads > 0:
		partial = append(partial, fmt.Sprintf("%d activity threads could not be fetched", failedThreads))
	case len(allMessages) == 0 && len(items) > 0:
		partial = append(partial, "activity messages could not be fetched; summary rows only")
	}
	if limited > 0 {
		partial = append(partial, fmt.Sprintf("%d threads have additional replies", limited)+
			h.messages.availability.toolHint(capability.ConversationsReplies, "; use %s", ""))
	}
	meta := SlackResultMeta("", partial...)

	if len(allMessages) == 0 {
		return itemRows(items, h.messages.channelLabel, meta)
	}

	opts := h.messages.render(mode, meta)
	opts.sections = []csvSection{{name: "activity_items", rows: &items}}
	return marshalMessagesToCSV(allMessages, opts)
}

func (h *ActivityHandler) ActivityMarkReadHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	key := request.GetString("key", "")
	feedTs := request.GetString("feed_ts", "")
	itemType := request.GetString("type", "")

	if key == "" || feedTs == "" || itemType == "" {
		return nil, invalidArguments("key, feed_ts, and type are all required parameters")
	}

	err := h.api.ActivityMarkRead(ctx, itemType, feedTs, key)
	if err != nil {
		h.logger.Debug("ActivityMarkRead failed",
			zap.String("key", key),
			zap.String("feed_ts", feedTs),
			zap.String("type", itemType),
			zap.Error(err))
		return nil, fmt.Errorf("failed to mark activity as read: %w", err)
	}

	fallback := fmt.Sprintf("Successfully marked activity item as read (key=%s)", key)
	return NewStructuredResult(ActionData{Action: "mark_activity_read", Status: "marked", ActivityKey: key, MessageID: feedTs}, slackMeta(), fallback), nil
}

func (h *ActivityHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.ActivityUnreads, Run: h.ActivityUnreadsHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Get unread Activity items (thread replies and @mentions), as in Slack's Activity panel Unreads tab. Returns CSV: with include_messages=true the message rows come first, then an `#activity_items:` line and an item table (Type,Channel,MsgID,ThreadTs,UnreadCount,FeedTs,Key) whose Key, FeedTs and Type feed activity_mark_read. For unread channel messages use conversations_unreads. Needs a Slack browser session (xoxc/xoxd)."),
			mcp.WithBoolean("include_messages",
				mcp.Description("If true (default), fetches unread reply messages per thread. If false, returns summary only."),
				mcp.DefaultBool(true),
			),
			mcp.WithNumber("max_messages_per_thread",
				mcp.Description(fmt.Sprintf("Max messages (up to %d) to fetch per thread when include_messages is true. Default is %d.", maxActivityMessagesPerThread, defaultActivityMessagesPerThread)),
				mcp.DefaultNumber(defaultActivityMessagesPerThread),
			),
			mcp.WithNumber("limit",
				mcp.Description(fmt.Sprintf("Max Activity items to return, 1 to %d; larger values return %d. Default is %d.", activityFeedMaxLimit, activityFeedMaxLimit, defaultActivityLimit)),
				mcp.DefaultNumber(defaultActivityLimit),
			),
			detailOption(),
		}},
		{Name: capability.ActivityMarkRead, Run: h.ActivityMarkReadHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Mark an Activity item as read. Use the Key, FeedTs and Type values from the activity_unreads item table."),
			mcp.WithString("key",
				mcp.Description("Key column from activity_unreads, e.g. 'thread_v2-C092WJP9Z38-1772545632.256259'."),
				mcp.Required(),
			),
			mcp.WithString("feed_ts",
				mcp.Description("FeedTs column from activity_unreads."),
				mcp.Required(),
			),
			mcp.WithString("type",
				mcp.Description("Type column from activity_unreads: thread_v2, at_user, at_user_group, at_channel, at_everyone."),
				mcp.Required(),
			),
		}},
	}
}

package handler

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/text"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

type historyFetcher interface {
	GetConversationHistoryContext(ctx context.Context, params *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error)
}

// HistoryAPI is the Slack side of conversations_history,
// conversations_replies and conversations_get_message.
type HistoryAPI interface {
	historyFetcher
	GetConversationRepliesContext(ctx context.Context, params *slack.GetConversationRepliesParameters) ([]slack.Message, bool, string, error)
}

type HistoryHandler struct {
	api      HistoryAPI
	messages MessagePipeline
	logger   *zap.Logger
	settings Settings
}

func NewHistoryHandler(api HistoryAPI, messages MessagePipeline, logger *zap.Logger, settings Settings) *HistoryHandler {
	return &HistoryHandler{api: api, messages: messages, logger: logger, settings: settings}
}

const (
	defaultConversationsNumericLimit = 50
	maxConversationsNumericLimit     = 1000
	// timeRangePageSize is the page size of a duration limit such as 7d.
	timeRangePageSize = 100
	// maxMessagesPerFetch is the most timestamps one conversations_get_message
	// call takes.
	maxMessagesPerFetch = 20
)

type conversationParams struct {
	mode     text.OutputMode
	channel  string
	limit    int
	oldest   string
	latest   string
	cursor   string
	activity bool
	budget   int
	delta    bool
}

func (h *HistoryHandler) ConversationsGetMessageHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	timestamp := request.GetString("timestamp", "")
	if timestamp == "" {
		return nil, invalidArguments("timestamp is required")
	}
	mode, err := h.settings.outputMode(request)
	if err != nil {
		return nil, err
	}
	channel, err := h.messages.requiredChannel(ctx, request)
	if err != nil {
		return nil, err
	}

	if strings.Contains(timestamp, ",") {
		return h.getMessages(ctx, channel, timestamp, mode)
	}
	msg, err := h.messages.message(ctx, channel, timestamp)
	if err != nil {
		return nil, err
	}

	messages := h.messages.rows(ctx, []slack.Message{msg}, channel, true, mode)
	return marshalMessagesToCSV(messages, h.messages.render(mode, slackMeta()))
}

var slackTimestamp = regexp.MustCompile(`^[0-9]{10}\.[0-9]{6}$`)

func (h *HistoryHandler) getMessages(ctx context.Context, channel, raw string, mode text.OutputMode) (*mcp.CallToolResult, error) {
	timestamps := strings.SplitN(raw, ",", maxMessagesPerFetch+1)
	if len(timestamps) > maxMessagesPerFetch {
		return nil, invalidArguments(fmt.Sprintf("at most %d timestamps per call", maxMessagesPerFetch))
	}
	for i, ts := range timestamps {
		timestamps[i] = strings.TrimSpace(ts)
		if !slackTimestamp.MatchString(timestamps[i]) {
			return nil, invalidArguments("timestamps must be in format 1234567890.123456")
		}
	}
	msgs, errs := fetchInOrder(ctx, len(timestamps), func(ctx context.Context, i int) (slack.Message, error) {
		return h.messages.message(ctx, channel, timestamps[i])
	}, nil)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	failed := 0
	for i, err := range errs {
		if err != nil {
			failed++
			msgs[i] = slack.Message{Msg: slack.Msg{Timestamp: timestamps[i], Text: unavailablePlaceholder(err)}}
		}
	}
	meta := slackMeta()
	if failed > 0 {
		meta = SlackResultMeta("", fmt.Sprintf("%d of %d requested messages unavailable", failed, len(msgs)))
	}
	return marshalMessagesToCSV(h.messages.rows(ctx, msgs, channel, true, mode), h.messages.render(mode, meta))
}

func (h *HistoryHandler) ConversationsHistoryHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := h.parseParamsToolConversations(ctx, request)
	if err != nil {
		h.logger.Debug("Failed to parse history params", zap.Error(err))
		return nil, err
	}
	history, err := h.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
		ChannelID: params.channel,
		Limit:     params.limit,
		Oldest:    params.oldest,
		Latest:    params.latest,
		Cursor:    params.cursor,
	})
	if err != nil {
		return nil, err
	}
	return h.conversationPage(ctx, params, history.Messages, history.HasMore, history.ResponseMetaData.NextCursor)
}

func (h *HistoryHandler) ConversationsRepliesHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := h.parseParamsToolConversations(ctx, request)
	if err != nil {
		h.logger.Debug("Failed to parse replies params", zap.Error(err))
		return nil, err
	}
	threadTs := request.GetString("thread_ts", "")
	if threadTs == "" {
		h.logger.Debug("thread_ts not provided for replies")
		return nil, invalidArguments("thread_ts must be a string")
	}

	repliesParams := slack.GetConversationRepliesParameters{
		ChannelID: params.channel,
		Timestamp: threadTs,
		Limit:     params.limit,
		Oldest:    params.oldest,
		Latest:    params.latest,
		Cursor:    params.cursor,
	}
	replies, hasMore, nextCursor, err := h.api.GetConversationRepliesContext(ctx, &repliesParams)
	if err != nil {
		h.logger.Debug("GetConversationRepliesContext failed", zap.Error(err))
		return nil, err
	}

	return h.conversationPage(ctx, params, replies, hasMore, nextCursor)
}

func (h *HistoryHandler) conversationPage(ctx context.Context, params *conversationParams, page []slack.Message, hasMore bool, nextCursor string) (*mcp.CallToolResult, error) {
	if params.delta {
		// Slack may include the thread parent outside the requested range.
		// Do not mutate a shared provider response.
		filtered := make([]slack.Message, 0, len(page))
		for _, m := range page {
			if m.Timestamp > params.oldest && (params.latest == "" || m.Timestamp < params.latest) {
				filtered = append(filtered, m)
			}
		}
		page = filtered
	}
	messages := h.messages.rows(ctx, page, params.channel, params.activity, params.mode)
	if !hasMore && !params.delta {
		nextCursor = ""
	}
	meta := SlackResultMeta(nextCursor)
	if hasMore && nextCursor == "" {
		meta = SlackResultMeta("", "Slack indicated more messages without a cursor; narrow the timestamp window")
	}
	return boundedMessages(messages, h.messages.render(params.mode, meta), params.budget)
}

func (h *HistoryHandler) parseParamsToolConversations(ctx context.Context, request mcp.CallToolRequest) (*conversationParams, error) {
	params := &conversationParams{cursor: request.GetString("cursor", ""), activity: request.GetBool("include_activity_messages", false)}
	var err error
	// A cursor carries its own position and takes precedence over any limit.
	if params.cursor == "" {
		limit := request.GetString("limit", "")
		if limit != "" && strings.ContainsRune("hdwm", rune(limit[len(limit)-1])) {
			params.limit, params.oldest, params.latest, err = limitByExpression(limit, time.Now())
		} else {
			params.limit, err = limitByNumeric(limit)
		}
		if err != nil {
			return nil, err
		}
	}
	params.budget, err = outputBudget(request)
	if err != nil {
		return nil, err
	}
	since, before := request.GetString("since_ts", ""), request.GetString("before_ts", "")
	for _, key := range []string{"since_ts", "before_ts"} {
		if _, provided := request.GetArguments()[key]; provided && !slackTimestamp.MatchString(request.GetString(key, "")) {
			return nil, invalidArguments(key + " must be a Slack timestamp string in format 1234567890.123456")
		}
	}
	if since != "" || before != "" {
		if params.oldest != "" || (before != "" && before <= since) {
			return nil, invalidArguments("use numeric limit and exclusive bounds in format 1234567890.123456 with since_ts before before_ts")
		}
		params.oldest, params.latest, params.delta = since, before, true
	}
	params.channel, err = h.messages.requiredChannel(ctx, request)
	if err != nil {
		return nil, err
	}
	params.mode, err = h.settings.outputMode(request)
	if err != nil {
		return nil, err
	}
	return params, nil
}

func limitByNumeric(limit string) (int, error) {
	if limit == "" {
		return defaultConversationsNumericLimit, nil
	}
	n, err := strconv.Atoi(limit)
	if err != nil {
		return 0, invalidArguments(fmt.Sprintf("invalid limit %q: use a number of messages (e.g. 50) or a time range such as 6h, 1d, 1w, or 1m", limit))
	}
	if n < 1 || n > maxConversationsNumericLimit {
		return 0, invalidArguments(fmt.Sprintf("numeric limit must be between 1 and %d", maxConversationsNumericLimit))
	}
	return n, nil
}

func limitByExpression(limit string, now time.Time) (slackLimit int, oldest, latest string, err error) {
	if len(limit) < 2 {
		return 0, "", "", invalidArguments(fmt.Sprintf("invalid duration limit %q: too short", limit))
	}
	suffix := limit[len(limit)-1]
	numStr := limit[:len(limit)-1]
	n, err := strconv.Atoi(numStr)
	if err != nil || n <= 0 || n > 1000000 {
		return 0, "", "", invalidArguments(fmt.Sprintf("invalid duration limit %q: must be an integer from 1 to 1000000 followed by 'h', 'd', 'w', or 'm'", limit))
	}
	loc := now.Location()
	startOfToday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	var oldestTime time.Time
	switch suffix {
	case 'h':
		// Hours are a rolling window. The day-based ranges snap to local midnight.
		oldestTime = now.Add(-time.Duration(n) * time.Hour)
	case 'd':
		oldestTime = startOfToday.AddDate(0, 0, -n+1)
	case 'w':
		oldestTime = startOfToday.AddDate(0, 0, -n*7+1)
	case 'm':
		oldestTime = startOfToday.AddDate(0, -n, 0)
	default:
		return 0, "", "", invalidArguments(fmt.Sprintf("invalid duration limit %q: must end in 'h', 'd', 'w', or 'm'", limit))
	}
	latest = fmt.Sprintf("%d.000000", now.Unix())
	oldest = fmt.Sprintf("%d.000000", oldestTime.Unix())
	return timeRangePageSize, oldest, latest, nil
}

func (h *HistoryHandler) Tools() []ToolDef {
	channel := channelOption()
	activity := mcp.WithBoolean("include_activity_messages", mcp.Description("If true, include activity messages such as 'channel_join' or 'channel_leave'. Default is false."), mcp.DefaultBool(false))
	cursor := cursorOption()
	since := mcp.WithString("since_ts", mcp.Description("Exclusive lower Slack timestamp (1234567890.123456). New messages only, not edits or deletions. Repeat bounds with cursor. Use numeric limit."))
	before := mcp.WithString("before_ts", mcp.Description("Exclusive upper Slack timestamp (1234567890.123456). Repeat bounds with cursor. Use numeric limit."))
	budget := budgetOption()
	return []ToolDef{
		{Name: capability.ConversationsHistory, Run: h.ConversationsHistoryHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Fetch messages from a channel or DM by channel_id. Returns CSV; a #next_cursor line means more messages exist."),
			channel,
			activity,
			cursor, since, before, budget,
			mcp.WithString("limit",
				mcp.DefaultString(fmt.Sprint(defaultConversationsNumericLimit)),
				mcp.Description(fmt.Sprintf("How much history to fetch: a number of messages (1–%d, default %d) or a time range ('6h' for the last 6 hours, '1d' for 1 day, '1w' for 1 week, '30d', '90d' which is the free-tier history limit). Ignored when 'cursor' is set.", maxConversationsNumericLimit, defaultConversationsNumericLimit)),
			),
			detailOption(),
		}},
		{Name: capability.ConversationsReplies, Run: h.ConversationsRepliesHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Fetch a thread's messages by channel_id and thread_ts. Returns CSV; a #next_cursor line means more messages exist."),
			channel,
			mcp.WithString("thread_ts",
				mcp.Required(),
				mcp.Description("Timestamp of the thread's parent message, or of any message in the thread, in format 1234567890.123456."),
			),
			activity,
			cursor, since, before, budget,
			mcp.WithString("limit",
				mcp.DefaultString(fmt.Sprint(defaultConversationsNumericLimit)),
				mcp.Description(fmt.Sprintf("How many replies to fetch: a number of messages (1–%d, default %d) or a time range ('6h' for the last 6 hours, '1d' for 1 day, '30d', '90d' which is the free-tier history limit). Ignored when 'cursor' is set.", maxConversationsNumericLimit, defaultConversationsNumericLimit)),
			),
			detailOption(),
		}},
		{Name: capability.ConversationsGetMessage, Run: h.ConversationsGetMessageHandler, Options: []mcp.ToolOption{
			mcp.WithDescription(fmt.Sprintf("Fetch one message or up to %d from one channel, in request order. Use the MsgID column from any compact CSV output as the timestamp, for example to re-fetch a message with detail: 'full' after an attachment-truncation receipt. Returns the same CSV format as conversations_history.", maxMessagesPerFetch)),
			channel,
			mcp.WithString("timestamp",
				mcp.Required(),
				mcp.Description(fmt.Sprintf("Exact timestamp, e.g. 1234567890.123456, or up to %d comma-separated timestamps.", maxMessagesPerFetch)),
			),
			detailOption(),
		}},
	}
}

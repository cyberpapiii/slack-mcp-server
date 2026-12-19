package handler

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/text"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

const defaultConversationsNumericLimit = 50

type conversationParams struct {
	mode     text.OutputMode
	channel  string
	limit    int
	oldest   string
	latest   string
	cursor   string
	activity bool
}

func (ch *ConversationsHandler) ConversationsGetMessageHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	rawChannel := request.GetString("channel_id", "")
	if rawChannel == "" {
		return nil, invalidArguments("channel_id is required")
	}
	timestamp := request.GetString("timestamp", "")
	if timestamp == "" {
		return nil, invalidArguments("timestamp is required")
	}
	mode, err := ch.settings.outputMode(request)
	if err != nil {
		return nil, err
	}
	channel, err := ch.messages.channelID(ctx, rawChannel)
	if err != nil {
		ch.logger.Debug("Channel not found", zap.String("channel", rawChannel), zap.Error(err))
		return nil, err
	}

	msg, err := ch.messages.message(ctx, channel, timestamp)
	if err != nil {
		return nil, err
	}

	messages := ch.messages.rows(ctx, []slack.Message{msg}, channel, true, mode)
	return marshalMessagesToCSV(messages, ch.messages.render(mode, slackMeta()))
}

func (ch *ConversationsHandler) ConversationsHistoryHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := ch.parseParamsToolConversations(ctx, request)
	if err != nil {
		ch.logger.Debug("Failed to parse history params", zap.Error(err))
		return nil, err
	}
	history, err := ch.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
		ChannelID: params.channel,
		Limit:     params.limit,
		Oldest:    params.oldest,
		Latest:    params.latest,
		Cursor:    params.cursor,
	})
	if err != nil {
		return nil, err
	}
	return ch.conversationPage(ctx, params, history.Messages, history.HasMore, history.ResponseMetaData.NextCursor)
}

func (ch *ConversationsHandler) ConversationsRepliesHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := ch.parseParamsToolConversations(ctx, request)
	if err != nil {
		ch.logger.Debug("Failed to parse replies params", zap.Error(err))
		return nil, err
	}
	threadTs := request.GetString("thread_ts", "")
	if threadTs == "" {
		ch.logger.Debug("thread_ts not provided for replies", zap.String("thread_ts", threadTs))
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
	replies, hasMore, nextCursor, err := ch.api.GetConversationRepliesContext(ctx, &repliesParams)
	if err != nil {
		ch.logger.Debug("GetConversationRepliesContext failed", zap.Error(err))
		return nil, err
	}

	return ch.conversationPage(ctx, params, replies, hasMore, nextCursor)
}

func (ch *ConversationsHandler) conversationPage(ctx context.Context, params *conversationParams, page []slack.Message, hasMore bool, nextCursor string) (*mcp.CallToolResult, error) {
	messages := ch.messages.rows(ctx, page, params.channel, params.activity, params.mode)
	if !hasMore {
		nextCursor = ""
	}
	return marshalMessagesToCSV(messages, ch.messages.render(params.mode, SlackResultMeta(nextCursor, false, "")))
}

func (ch *ConversationsHandler) parseParamsToolConversations(ctx context.Context, request mcp.CallToolRequest) (*conversationParams, error) {
	channel := request.GetString("channel_id", "")
	if channel == "" {
		ch.logger.Debug("channel_id missing in conversations params")
		return nil, invalidArguments("channel_id must be a string")
	}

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
	params.channel, err = ch.messages.channelID(ctx, channel)
	if err != nil {
		return nil, err
	}
	params.mode, err = ch.settings.outputMode(request)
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
	return n, nil
}

func limitByExpression(limit string, now time.Time) (slackLimit int, oldest, latest string, err error) {
	if len(limit) < 2 {
		return 0, "", "", invalidArguments(fmt.Sprintf("invalid duration limit %q: too short", limit))
	}
	suffix := limit[len(limit)-1]
	numStr := limit[:len(limit)-1]
	n, err := strconv.Atoi(numStr)
	if err != nil || n <= 0 {
		return 0, "", "", invalidArguments(fmt.Sprintf("invalid duration limit %q: must be a positive integer followed by 'h', 'd', 'w', or 'm'", limit))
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
	return 100, oldest, latest, nil
}

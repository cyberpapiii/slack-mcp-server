package handler

import (
	"context"
	"fmt"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

// MembershipAPI is the Slack side of conversations_open, _join, _leave and
// _mark.
type MembershipAPI interface {
	Directory() *provider.Directory
	// Join, leave and open keep the channels cache current.
	JoinConversation(ctx context.Context, channelID string) (*slack.Channel, error)
	LeaveConversation(ctx context.Context, channelID string) (notInChannel bool, err error)
	OpenConversation(ctx context.Context, params *slack.OpenConversationParameters) (*slack.Channel, error)
	historyFetcher
	MarkConversationContext(ctx context.Context, channel, ts string) error
}

type MembershipHandler struct {
	api          MembershipAPI
	messages     MessagePipeline
	logger       *zap.Logger
	availability Availability
}

func NewMembershipHandler(api MembershipAPI, messages MessagePipeline, logger *zap.Logger, availability Availability) *MembershipHandler {
	return &MembershipHandler{api: api, messages: messages, logger: logger, availability: availability}
}

func (h *MembershipHandler) ConversationsMarkHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	channel, err := h.messages.requiredChannel(ctx, request)
	if err != nil {
		return nil, err
	}

	ts := request.GetString("timestamp", "")
	if ts == "" {
		// No explicit ts: mark the channel read up to its newest message.
		historyParams := slack.GetConversationHistoryParameters{
			ChannelID: channel,
			Limit:     1,
		}
		history, err := h.api.GetConversationHistoryContext(ctx, &historyParams)
		if err != nil {
			h.logger.Debug("Failed to get latest message", zap.Error(err))
			return nil, readError(fmt.Errorf("failed to get latest message: %w", err))
		}
		if len(history.Messages) > 0 {
			ts = history.Messages[0].Timestamp
		} else {
			return NewStructuredResult(ActionData{Action: "mark_read", Status: "no_messages", ChannelID: channel}, slackMeta(), "No messages to mark as read"), nil
		}
	}

	err = h.api.MarkConversationContext(ctx, channel, ts)
	if err != nil {
		h.logger.Debug("Failed to mark conversation", zap.Error(err))
		return nil, fmt.Errorf("failed to mark conversation as read: %w", err)
	}

	fallback := fmt.Sprintf("Marked %s as read up to %s", channel, ts)
	return NewStructuredResult(ActionData{Action: "mark_read", Status: "marked", ChannelID: channel, MessageID: ts}, slackMeta(), fallback), nil
}

func (h *MembershipHandler) ConversationsLeaveHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	channel, err := h.messages.requiredChannel(ctx, request)
	if err != nil {
		return nil, err
	}

	notInChannel, err := h.api.LeaveConversation(ctx, channel)
	if err != nil {
		h.logger.Debug("Failed to leave conversation", zap.Error(err))
		return nil, fmt.Errorf("failed to leave conversation: %w", err)
	}

	if notInChannel {
		return mcp.NewToolResultText(fmt.Sprintf("Not a member of %s", channel)), nil
	}

	return mcp.NewToolResultText(fmt.Sprintf("Successfully left %s", channel)), nil
}

func (h *MembershipHandler) ConversationsJoinHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	channel, err := h.messages.requiredChannel(ctx, request)
	if err != nil {
		return nil, err
	}

	_, err = h.api.JoinConversation(ctx, channel)
	if err != nil {
		h.logger.Debug("Failed to join conversation", zap.Error(err))
		return nil, fmt.Errorf("failed to join conversation: %w", err)
	}

	return mcp.NewToolResultText(fmt.Sprintf("Successfully joined %s", channel)), nil
}

func (h *MembershipHandler) parseParamsToolOpenConversation(request mcp.CallToolRequest) ([]string, error) {
	usersStr := request.GetString("users", "")
	if usersStr == "" {
		return nil, invalidArguments("users must be a comma-separated string of user IDs or @usernames")
	}

	var userIDs []string
	for _, user := range strings.Split(usersStr, ",") {
		user = strings.TrimSpace(user)
		if user == "" {
			continue
		}
		if id, _ := provider.ParseUserRef(user); id != "" {
			userIDs = append(userIDs, id)
			continue
		}
		u, err := h.api.Directory().UserByRef(user)
		if err != nil {
			return nil, cacheMiss(user, err, h.availability.userNotFound)
		}
		userIDs = append(userIDs, u.ID)
	}

	if len(userIDs) == 0 {
		return nil, invalidArguments("no valid users provided")
	}

	return userIDs, nil
}

func (h *MembershipHandler) ConversationsOpenHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	userIDs, err := h.parseParamsToolOpenConversation(request)
	if err != nil {
		h.logger.Debug("Failed to parse open-conversation params", zap.Error(err))
		return nil, err
	}

	params := &slack.OpenConversationParameters{
		Users:    userIDs,
		ReturnIM: true,
	}

	channel, err := h.api.OpenConversation(ctx, params)
	if err != nil {
		h.logger.Debug("Slack OpenConversation failed", zap.Error(err))
		return nil, err
	}

	return mcp.NewToolResultText(fmt.Sprintf("Successfully opened conversation. Channel ID: %s", channel.Conversation.ID)), nil
}

func (h *MembershipHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.ConversationsOpen, Run: h.ConversationsOpenHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Open a direct message (DM) or multi-person direct message (MPIM) with one or more users. Returns the channel ID of the opened conversation."),
			mcp.WithString("users",
				mcp.Required(),
				mcp.Description("Comma-separated list of user IDs or @usernames to open a DM with. Example: U12345678, @username"),
			),
		}},
		{Name: capability.ConversationsMark, Run: h.ConversationsMarkHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Mark a channel or DM as read. If no timestamp is provided, marks all messages as read."),
			channelOption(),
			mcp.WithString("timestamp",
				mcp.Description("Message timestamp (e.g. 1712345678.123456) to mark read up to; omit to mark everything read."),
			),
		}},
		{Name: capability.ConversationsLeave, Run: h.ConversationsLeaveHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Leave a channel, group conversation, or DM. Cannot leave the #general channel."),
			channelOption(),
		}},
		{Name: capability.ConversationsJoin, Run: h.ConversationsJoinHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Join a public channel. Use channels_list or channels_me to find channel IDs."),
			mcp.WithString("channel_id",
				mcp.Required(),
				mcp.Description("Channel ID in format Cxxxxxxxxxx, or a channel name starting with # (e.g. #general)."),
			),
		}},
	}
}

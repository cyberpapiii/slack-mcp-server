package handler

import (
	"context"
	"fmt"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
)

// ReactionsAPI is the Slack side of the reactions_* and pins_* tools.
type ReactionsAPI interface {
	AddReactionContext(ctx context.Context, name string, item slack.ItemRef) error
	RemoveReactionContext(ctx context.Context, name string, item slack.ItemRef) error
	AddPinContext(ctx context.Context, channelID string, item slack.ItemRef) error
	RemovePinContext(ctx context.Context, channelID string, item slack.ItemRef) error
}

type ReactionsHandler struct {
	api      ReactionsAPI
	messages MessagePipeline
	settings Settings
}

func NewReactionsHandler(api ReactionsAPI, messages MessagePipeline, settings Settings) *ReactionsHandler {
	return &ReactionsHandler{api: api, messages: messages, settings: settings}
}

type reactionRow struct {
	Emoji string `csv:"Emoji"`
	Count int    `csv:"Count"`
	Users string `csv:"Users"`
}

func (h *ReactionsHandler) ReactionsAddHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	item, emoji, err := h.reactionTarget(ctx, capability.ReactionsAdd, request)
	if err != nil {
		return nil, err
	}
	if err := h.api.AddReactionContext(ctx, emoji, item); err != nil {
		return nil, err
	}
	fallback := fmt.Sprintf("Successfully added :%s: reaction to message %s in channel %s", emoji, item.Timestamp, item.Channel)
	return NewStructuredResult(ActionData{Action: "add_reaction", Status: "added", ChannelID: item.Channel, MessageID: item.Timestamp}, slackMeta(), fallback), nil
}

func (h *ReactionsHandler) ReactionsRemoveHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	item, emoji, err := h.reactionTarget(ctx, capability.ReactionsRemove, request)
	if err != nil {
		return nil, err
	}
	if err := h.api.RemoveReactionContext(ctx, emoji, item); err != nil {
		return nil, err
	}
	fallback := fmt.Sprintf("Successfully removed :%s: reaction from message %s in channel %s", emoji, item.Timestamp, item.Channel)
	return NewStructuredResult(ActionData{Action: "remove_reaction", Status: "removed", ChannelID: item.Channel, MessageID: item.Timestamp}, slackMeta(), fallback), nil
}

// pins.add and pins.remove take the channel as their own argument and read
// only the timestamp from the item.
func (h *ReactionsHandler) PinsAddHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	channel, timestamp, err := h.writeTarget(ctx, capability.PinsAdd, request)
	if err != nil {
		return nil, err
	}
	if err := h.api.AddPinContext(ctx, channel, slack.ItemRef{Timestamp: timestamp}); err != nil && !isSlackError(err, "already_pinned") {
		return nil, err
	}
	fallback := fmt.Sprintf("Pinned message %s in channel %s", timestamp, channel)
	return NewStructuredResult(ActionData{Action: "pin", Status: "pinned", ChannelID: channel, MessageID: timestamp}, slackMeta(), fallback), nil
}

func (h *ReactionsHandler) PinsRemoveHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	channel, timestamp, err := h.writeTarget(ctx, capability.PinsRemove, request)
	if err != nil {
		return nil, err
	}
	if err := h.api.RemovePinContext(ctx, channel, slack.ItemRef{Timestamp: timestamp}); err != nil && !isSlackError(err, "no_pin") {
		return nil, err
	}
	fallback := fmt.Sprintf("Unpinned message %s in channel %s", timestamp, channel)
	return NewStructuredResult(ActionData{Action: "unpin", Status: "unpinned", ChannelID: channel, MessageID: timestamp}, slackMeta(), fallback), nil
}

// Reading the message includes reactions without requiring reactions:read.
func (h *ReactionsHandler) ReactionsGetHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	channel, timestamp, err := h.messageTarget(ctx, request)
	if err != nil {
		return nil, err
	}
	msg, err := h.messages.message(ctx, channel, timestamp)
	if err != nil {
		return nil, err
	}

	rows := make([]reactionRow, 0, len(msg.Reactions))
	for _, r := range msg.Reactions {
		rows = append(rows, reactionRow{
			Emoji: r.Name,
			Count: r.Count,
			Users: strings.Join(r.Users, ";"),
		})
	}

	return csvResult("", slackMeta(), &rows)
}

func (h *ReactionsHandler) reactionTarget(ctx context.Context, tool string, request mcp.CallToolRequest) (slack.ItemRef, string, error) {
	channel, timestamp, err := h.writeTarget(ctx, tool, request)
	if err != nil {
		return slack.ItemRef{}, "", err
	}
	emoji := strings.Trim(request.GetString("emoji", ""), ":")
	if emoji == "" {
		return slack.ItemRef{}, "", invalidArguments("emoji is required")
	}
	return slack.ItemRef{Channel: channel, Timestamp: timestamp}, emoji, nil
}

// writeTarget is messageTarget for a tool with a channel allowlist.
func (h *ReactionsHandler) writeTarget(ctx context.Context, tool string, request mcp.CallToolRequest) (string, string, error) {
	channel, timestamp, err := h.messageTarget(ctx, request)
	if err != nil {
		return "", "", err
	}
	return channel, timestamp, h.settings.requireChannel(tool, channel)
}

// messageTarget reads the channel_id and timestamp of the message a tool acts
// on, resolving a channel name.
func (h *ReactionsHandler) messageTarget(ctx context.Context, request mcp.CallToolRequest) (string, string, error) {
	channel, err := h.messages.requiredChannel(ctx, request)
	if err != nil {
		return "", "", err
	}
	timestamp := request.GetString("timestamp", "")
	if timestamp == "" {
		return "", "", invalidArguments("timestamp is required")
	}
	return channel, timestamp, nil
}

func (h *ReactionsHandler) Tools() []ToolDef {
	channel := channelOption()
	emoji := mcp.WithString("emoji", mcp.Required(), mcp.Description("Emoji name without colons, e.g. 'thumbsup', 'heart', 'rocket'."))
	return []ToolDef{
		{Name: capability.ReactionsGet, Run: h.ReactionsGetHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Get detailed reaction data for a specific message, including which users reacted with each emoji. Returns CSV with Emoji, Count, and Users (semicolon-separated user IDs) columns."),
			channel,
			mcp.WithString("timestamp",
				mcp.Required(),
				mcp.Description("Timestamp of the message to get reactions for, in format 1234567890.123456."),
			),
		}},
		{Name: capability.ReactionsAdd, Run: h.ReactionsAddHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Add an emoji reaction to a message."),
			channel,
			mcp.WithString("timestamp",
				mcp.Required(),
				mcp.Description("Timestamp of the message to add reaction to, in format 1234567890.123456."),
			),
			emoji,
		}},
		{Name: capability.ReactionsRemove, Run: h.ReactionsRemoveHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Remove an emoji reaction from a message."),
			channel,
			mcp.WithString("timestamp",
				mcp.Required(),
				mcp.Description("Timestamp of the message to remove reaction from, in format 1234567890.123456."),
			),
			emoji,
		}},
		{Name: capability.PinsAdd, Run: h.PinsAddHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Pin a message to its channel. Pinning a message that is already pinned succeeds."),
			channel,
			mcp.WithString("timestamp", mcp.Required(), mcp.Description("Timestamp of the message to pin, in format 1234567890.123456.")),
		}},
		{Name: capability.PinsRemove, Run: h.PinsRemoveHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Unpin a message from its channel. Unpinning a message that is not pinned succeeds."),
			channel,
			mcp.WithString("timestamp", mcp.Required(), mcp.Description("Timestamp of the message to unpin, in format 1234567890.123456.")),
		}},
	}
}

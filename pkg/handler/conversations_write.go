package handler

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	slackGoUtil "github.com/takara2314/slack-go-util"
	"go.uber.org/zap"
)

// PostingAPI is the Slack side of conversations_add_message and
// conversations_draft_message.
type PostingAPI interface {
	Identity() provider.ProviderIdentity
	PostMessageContext(ctx context.Context, channelID string, options ...slack.MsgOption) (string, string, error)
	MarkConversationContext(ctx context.Context, channel, ts string) error
}

type PostingHandler struct {
	api          PostingAPI
	messages     MessagePipeline
	logger       *zap.Logger
	settings     Settings
	availability Availability
}

func NewPostingHandler(api PostingAPI, messages MessagePipeline, logger *zap.Logger, settings Settings, availability Availability) *PostingHandler {
	return &PostingHandler{api: api, messages: messages, logger: logger, settings: settings, availability: availability}
}

type addMessageParams struct {
	channel     string
	threadTs    string
	text        string
	contentType string
	blocks      []slack.Block
}

func formatThreadTs(threadTs string) string {
	if threadTs == "" {
		return "(top-level message)"
	}
	return threadTs
}

func (h *PostingHandler) ConversationsAddMessageHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := h.parseParamsToolAddMessage(ctx, request)
	if err != nil {
		h.logger.Debug("Failed to parse add-message params", zap.Error(err))
		return nil, err
	}

	var options []slack.MsgOption
	if params.threadTs != "" {
		options = append(options, slack.MsgOptionTS(params.threadTs))
	}
	if params.blocks != nil {
		// Text alongside blocks is notification/fallback only.
		options = append(options, slack.MsgOptionBlocks(params.blocks...))
		if params.text != "" {
			options = append(options, slack.MsgOptionText(params.text, false))
		}
	} else {
		options = append(options, h.messageBody(params).options...)
	}

	options = append(options, h.settings.unfurlOptions(params.text, params.blocks, h.logger)...)

	h.logger.Debug("Posting Slack message",
		zap.String("channel", params.channel),
		zap.String("thread_ts", params.threadTs),
		zap.String("content_type", params.contentType),
	)
	respChannel, respTimestamp, err := h.api.PostMessageContext(ctx, params.channel, options...)
	if err != nil {
		h.logger.Debug("Slack PostMessageContext failed", zap.Error(err))
		return nil, err
	}

	posted := fmt.Sprintf("Successfully posted message to channel %s (ts=%s)", respChannel, respTimestamp)
	if params.threadTs != "" {
		posted = fmt.Sprintf("Successfully posted message to channel %s in thread %s (ts=%s)", respChannel, params.threadTs, respTimestamp)
	}
	// The message is already posted, so a failed mark is reported, not
	// returned as an error a caller would retry into a duplicate post. A bot
	// has no read state to mark.
	if h.settings.MarkAfterPost && h.api.Identity().IsUser() {
		if err := h.api.MarkConversationContext(ctx, params.channel, respTimestamp); err != nil {
			h.logger.Debug("Slack MarkConversationContext failed", zap.Error(err))
			posted += fmt.Sprintf(". Warning: marking the channel read failed: %v", err)
		}
	}
	return mcp.NewToolResultText(posted), nil
}

// ConversationsDraftMessageHandler validates and formats a message without sending.
func (h *PostingHandler) ConversationsDraftMessageHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if request.GetString("text", "") == "" {
		return nil, invalidArguments("text is required and must not be empty")
	}
	params, err := h.parseMessageParams(ctx, request)
	if err != nil {
		h.logger.Debug("Failed to parse draft-message params", zap.Error(err))
		return nil, err
	}

	formatStatus := h.messageBody(params).format

	sendability := h.sendStatus(params.channel)

	// Labeled sections avoid delimiter ambiguity when message text looks similar.
	preview := fmt.Sprintf("[Draft message preview]\n"+
		"Channel: %s\n"+
		"Thread: %s\n"+
		"Format: %s\n"+
		"Send status: %s\n\n"+
		"[Message text]\n"+
		"%s\n\n"+
		"[End of draft]%s",
		params.channel,
		formatThreadTs(params.threadTs),
		formatStatus,
		sendability,
		params.text,
		h.availability.toolHint(capability.ConversationsAddMessage, "\nTo send this message, use %s with the same parameters.", ""),
	)

	return mcp.NewToolResultText(preview), nil
}

// messageBody is how a message's text goes to Slack, and how the draft
// preview names it: Block Kit blocks for markdown, plain text when the
// content type is plain or the markdown does not parse.
type messageBody struct {
	options []slack.MsgOption
	format  string
}

func (h *PostingHandler) messageBody(params *addMessageParams) messageBody {
	plain := []slack.MsgOption{slack.MsgOptionDisableMarkdown(), slack.MsgOptionText(params.text, false)}
	if params.contentType == "text/plain" {
		return messageBody{options: plain, format: "plain_text"}
	}
	blocks, err := slackGoUtil.ConvertMarkdownTextToBlocks(params.text)
	if err != nil {
		h.logger.Warn("Markdown parsing error", zap.Error(err))
		return messageBody{options: plain, format: "plain_text (markdown parse failed, will send as plain text)"}
	}
	return messageBody{options: []slack.MsgOption{slack.MsgOptionBlocks(blocks...)}, format: fmt.Sprintf("markdown (%d block(s))", len(blocks))}
}

// parseMessageParams reads what conversations_add_message and
// conversations_draft_message share: the destination, thread, text and
// content type.
func (h *PostingHandler) parseMessageParams(ctx context.Context, request mcp.CallToolRequest) (*addMessageParams, error) {
	if err := signpostFileParam(request, h.availability); err != nil {
		return nil, err
	}

	channel, err := h.messages.requiredChannel(ctx, request)
	if err != nil {
		return nil, err
	}

	threadTs := request.GetString("thread_ts", "")
	if threadTs != "" && !validSlackTimestamp(threadTs) {
		return nil, invalidArguments("thread_ts must be a valid timestamp in format 1234567890.123456")
	}

	contentType := request.GetString("content_type", "text/markdown")
	if contentType != "text/plain" && contentType != "text/markdown" {
		return nil, invalidArguments("content_type must be either 'text/plain' or 'text/markdown'")
	}

	return &addMessageParams{
		channel:     channel,
		threadTs:    threadTs,
		text:        request.GetString("text", ""),
		contentType: contentType,
	}, nil
}

func (h *PostingHandler) parseParamsToolAddMessage(ctx context.Context, request mcp.CallToolRequest) (*addMessageParams, error) {
	params, err := h.parseMessageParams(ctx, request)
	if err != nil {
		return nil, err
	}
	if err := h.settings.requireChannel(capability.ConversationsAddMessage, params.channel); err != nil {
		return nil, err
	}

	// blocks arrives as a JSON string or, parsed by the MCP SDK, as a raw array.
	if rawBlocks, ok := request.GetArguments()["blocks"]; ok && rawBlocks != nil {
		var blocksJSON []byte
		switch v := rawBlocks.(type) {
		case string:
			if v != "" {
				blocksJSON = []byte(v)
			}
		default:
			blocksJSON, err = json.Marshal(v)
			if err != nil {
				return nil, invalidBlocks(err)
			}
		}
		if blocksJSON != nil {
			var slackBlocks slack.Blocks
			if err := json.Unmarshal(blocksJSON, &slackBlocks); err != nil {
				return nil, invalidBlocks(err)
			}
			params.blocks = slackBlocks.BlockSet
		}
	}

	if params.text == "" && params.blocks == nil {
		return nil, invalidArguments("either text or blocks must be provided")
	}
	return params, nil
}

func invalidBlocks(err error) error {
	return &ToolError{Code: codeInvalidArguments, Message: "blocks must be valid Slack Block Kit JSON: " + err.Error(), Cause: err}
}

// sendStatus reports whether conversations_add_message would accept a
// message to the given channel, for the conversations_draft_message preview.
func (h *PostingHandler) sendStatus(channel string) string {
	if !h.availability.servesName(capability.ConversationsAddMessage) {
		return "not available"
	}
	if h.settings.requireChannel(capability.ConversationsAddMessage, channel) != nil {
		return "not available for this channel"
	}
	return "available"
}

func (h *PostingHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.ConversationsAddMessage, Run: h.ConversationsAddMessageHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Post a text-only message to a channel or DM by channel_id. Pass thread_ts to reply in a thread. This tool cannot attach files; to post a message with a file, use files_upload with channel_id and initial_comment instead."),
			channelOption(),
			mcp.WithString("thread_ts",
				mcp.Description("Timestamp of an existing message, in format 1234567890.123456, identifying the thread to reply in. Omit to post to the channel itself."),
			),
			mcp.WithString("text",
				mcp.Description("Message text in specified content_type format. Example: 'Hello, world!' for text/plain or '# Hello, world!' for text/markdown."),
			),
			mcp.WithString("content_type",
				mcp.DefaultString("text/markdown"),
				mcp.Description("Content type of the message. Default is 'text/markdown'. Allowed values: 'text/markdown', 'text/plain'. Ignored when blocks is provided."),
			),
			mcp.WithString("blocks",
				mcp.Description("Raw Slack Block Kit JSON array for rich message formatting (rich_text lists, code blocks, etc.). When provided, this takes precedence over text/content_type for rendering. The text parameter becomes the notification fallback text."),
			),
		}},
		{Name: capability.ConversationsDraftMessage, Run: h.ConversationsDraftMessageHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Preview how a message would render and whether it could be sent; nothing is saved or sent. Send it with conversations_add_message, or with files_upload if it needs a file attached; to save a Slack draft use drafts_create."),
			channelOption(),
			mcp.WithString("thread_ts",
				mcp.Description("Timestamp of an existing message, in format 1234567890.123456, identifying the thread the draft replies to. Omit to draft for the channel itself."),
			),
			mcp.WithString("text",
				mcp.Required(),
				mcp.Description("Message text in specified content_type format. Example: 'Hello, world!' for text/plain or '# Hello, world!' for text/markdown."),
			),
			mcp.WithString("content_type",
				mcp.DefaultString("text/markdown"),
				mcp.Description("Content type of the message. Default is 'text/markdown'. Allowed values: 'text/markdown', 'text/plain'."),
			),
		}},
	}
}

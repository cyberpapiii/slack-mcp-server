package handler

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
)

const maxSemanticResults = 20

type SemanticSearchHandler struct {
	api    SemanticSearchAPI
	labels Labels
}

type SemanticSearchAPI interface {
	SearchSemantic(context.Context, provider.SemanticSearchRequest) (provider.SemanticSearchPage, error)
}

func NewSemanticSearchHandler(api SemanticSearchAPI, labels Labels) *SemanticSearchHandler {
	return &SemanticSearchHandler{api: api, labels: labels}
}

// semanticMessageRow mirrors the history row shape so message hits read like
// conversations_history output. Slack returns author IDs only, hence UserID
// rather than a resolved User column. semanticFileRow extends it when the
// page can contain file hits; FileID feeds attachment_get_data.
type semanticMessageRow struct {
	UserID  string `csv:"UserID"`
	Channel string `csv:"Channel"`
	Text    string `csv:"Text"`
	Time    string `csv:"Time"`
	MsgID   string `csv:"MsgID"`
}

type semanticFileRow struct {
	Type     string `csv:"Type"`
	UserID   string `csv:"UserID"`
	Channel  string `csv:"Channel"`
	Text     string `csv:"Text"`
	Time     string `csv:"Time"`
	MsgID    string `csv:"MsgID"`
	FileID   string `csv:"FileID"`
	Title    string `csv:"Title"`
	FileType string `csv:"FileType"`
}

func semanticSearchResult(page provider.SemanticSearchPage, includeFiles bool, channelName func(string) string) (*mcp.CallToolResult, error) {
	channelIDs := make([]string, len(page.Items))
	for i, item := range page.Items {
		channelIDs[i] = item.ChannelID
		includeFiles = includeFiles || item.Kind == "file"
	}
	legend := channelsLegend(channelIDs, channelName)
	meta := SlackResultMeta(page.NextCursor)
	if !includeFiles {
		rows := make([]semanticMessageRow, len(page.Items))
		for i, item := range page.Items {
			rows[i] = semanticMessageRow{UserID: item.AuthorUserID, Channel: item.ChannelID, Text: item.Content, Time: slackTsText(item.MessageTS), MsgID: item.MessageTS}
		}
		return csvResult(legend, meta, &rows)
	}
	rows := make([]semanticFileRow, len(page.Items))
	for i, item := range page.Items {
		rows[i] = semanticFileRow{Type: item.Kind, UserID: item.AuthorUserID, Channel: item.ChannelID, Text: item.Content, Time: slackTsText(item.MessageTS), MsgID: item.MessageTS, FileID: item.FileID, Title: item.Title, FileType: item.FileType}
	}
	return csvResult(legend, meta, &rows)
}

func (h *SemanticSearchHandler) Search(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input provider.SemanticSearchRequest
	if err := decodeArguments(request, &input); err != nil {
		return nil, err
	}
	input.Query = strings.TrimSpace(input.Query)
	if input.Query == "" {
		return nil, invalidArguments("query is required")
	}
	if input.Limit == 0 {
		input.Limit = maxSemanticResults
	}
	if input.Limit < 1 || input.Limit > maxSemanticResults {
		return nil, invalidArguments(fmt.Sprintf("limit must be between 1 and %d", maxSemanticResults))
	}
	for _, contentType := range input.ContentTypes {
		if contentType != "messages" && contentType != "files" {
			return nil, invalidArguments("content_types supports only messages and files")
		}
	}
	page, err := h.api.SearchSemantic(ctx, input)
	if err != nil {
		return nil, err
	}
	return semanticSearchResult(page, slices.Contains(input.ContentTypes, "files"), h.labels.ChannelLabel)
}

func (h *SemanticSearchHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.SearchSemantic, Run: h.Search, Options: []mcp.ToolOption{
			mcp.WithDescription("Semantic (meaning-based) search over messages and files; use for natural-language questions when exact keywords are unknown. For keyword, from:, in:, or date-filtered search use conversations_search_messages. Only works when Slack Real-time Search is enabled for the app."),
			mcp.WithString("query", mcp.Required(), mcp.Description("Natural-language search query or question.")),
			mcp.WithArray("content_types", mcp.Items(map[string]any{"type": "string", "enum": []string{"messages", "files"}}), mcp.Description("Result kinds to include; defaults to messages only.")),
			mcp.WithArray("channel_types", mcp.Items(map[string]any{"type": "string"}), mcp.Description("Channel kinds to search: public_channel, private_channel, mpim, im; defaults to public_channel.")),
			mcp.WithString("context_channel_id", mcp.Description("Channel ID (Cxxxxxxxxxx) Slack uses to scope or bias results when applicable.")),
			cursorOption(),
			mcp.WithBoolean("include_bots", mcp.Description("Include messages authored by bots; defaults to false.")),
			mcp.WithNumber("limit", mcp.Description(fmt.Sprintf("Maximum results per page, 1 to %d; defaults to %d.", maxSemanticResults, maxSemanticResults))),
		}},
	}
}

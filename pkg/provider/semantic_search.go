package provider

import (
	"context"
	"net/url"
	"strconv"

	"github.com/korotovsky/slack-mcp-server/pkg/slackhttp"
	"github.com/slack-go/slack"
)

type SemanticSearchRequest struct {
	Query            string   `json:"query"`
	ContentTypes     []string `json:"content_types,omitempty"`
	ChannelTypes     []string `json:"channel_types,omitempty"`
	ContextChannelID string   `json:"context_channel_id,omitempty"`
	Cursor           string   `json:"cursor,omitempty"`
	IncludeBots      bool     `json:"include_bots,omitempty"`
	Limit            int      `json:"limit,omitempty"`
}

type SemanticSearchItem struct {
	Kind         string `json:"kind"`
	AuthorUserID string `json:"author_user_id,omitempty"`
	TeamID       string `json:"team_id,omitempty"`
	ChannelID    string `json:"channel_id,omitempty"`
	MessageTS    string `json:"message_ts,omitempty"`
	Content      string `json:"content"`
	IsAuthorBot  bool   `json:"is_author_bot,omitempty"`
	Permalink    string `json:"permalink,omitempty"`
	FileID       string `json:"file_id,omitempty"`
	Title        string `json:"title,omitempty"`
	FileType     string `json:"file_type,omitempty"`
}

type SemanticSearchPage struct {
	Items      []SemanticSearchItem `json:"items"`
	NextCursor string               `json:"next_cursor,omitempty"`
}

// SearchSemantic calls assistant.search.context, which slack-go does not wrap.
func (c *WebClient) SearchSemantic(ctx context.Context, params SemanticSearchRequest) (SemanticSearchPage, error) {
	page, err := c.searchSemantic(ctx, params)
	if err != nil {
		return SemanticSearchPage{}, wrapSlack("semantic search", err)
	}
	return page, nil
}

func (c *WebClient) searchSemantic(ctx context.Context, params SemanticSearchRequest) (SemanticSearchPage, error) {
	form := url.Values{"query": {params.Query}}
	for _, value := range params.ChannelTypes {
		form.Add("channel_types", value)
	}
	for _, value := range params.ContentTypes {
		form.Add("content_types", value)
	}
	if params.ContextChannelID != "" {
		form.Set("context_channel_id", params.ContextChannelID)
	}
	if params.Cursor != "" {
		form.Set("cursor", params.Cursor)
	}
	if params.IncludeBots {
		form.Set("include_bots", "true")
	}
	if params.Limit > 0 {
		form.Set("limit", strconv.Itoa(params.Limit))
	}
	return c.client.semantic.do(ctx, c, "assistant.search.context", form.Encode(), func(ctx context.Context, _ *slack.Client) (SemanticSearchPage, error) {
		return c.semanticPage(ctx, form)
	})
}

func (c *WebClient) semanticPage(ctx context.Context, form url.Values) (SemanticSearchPage, error) {
	body, err := c.post(ctx, slackhttp.Request{
		URL:  c.client.apiBase() + "assistant.search.context",
		Form: form,
	})
	if err != nil {
		return SemanticSearchPage{}, err
	}
	var payload struct {
		Results struct {
			Messages []struct {
				AuthorUserID string `json:"author_user_id"`
				TeamID       string `json:"team_id"`
				ChannelID    string `json:"channel_id"`
				MessageTS    string `json:"message_ts"`
				Content      string `json:"content"`
				IsAuthorBot  bool   `json:"is_author_bot"`
				Permalink    string `json:"permalink"`
			} `json:"messages"`
			Files []struct {
				UploaderUserID string `json:"uploader_user_id"`
				AuthorUserID   string `json:"author_user_id"`
				TeamID         string `json:"team_id"`
				FileID         string `json:"file_id"`
				Title          string `json:"title"`
				FileType       string `json:"file_type"`
				Content        string `json:"content"`
				Permalink      string `json:"permalink"`
			} `json:"files"`
		} `json:"results"`
		ResponseMetadata struct {
			NextCursor string `json:"next_cursor"`
		} `json:"response_metadata"`
	}
	if err := slackhttp.Decode(body, &payload); err != nil {
		return SemanticSearchPage{}, err
	}
	page := SemanticSearchPage{NextCursor: payload.ResponseMetadata.NextCursor, Items: make([]SemanticSearchItem, 0, len(payload.Results.Messages)+len(payload.Results.Files))}
	for _, item := range payload.Results.Messages {
		page.Items = append(page.Items, SemanticSearchItem{Kind: "message", AuthorUserID: item.AuthorUserID, TeamID: item.TeamID, ChannelID: item.ChannelID, MessageTS: item.MessageTS, Content: item.Content, IsAuthorBot: item.IsAuthorBot, Permalink: item.Permalink})
	}
	for _, item := range payload.Results.Files {
		author := item.AuthorUserID
		if author == "" {
			author = item.UploaderUserID
		}
		page.Items = append(page.Items, SemanticSearchItem{Kind: "file", AuthorUserID: author, TeamID: item.TeamID, FileID: item.FileID, Title: item.Title, FileType: item.FileType, Content: item.Content, Permalink: item.Permalink})
	}
	return page, nil
}

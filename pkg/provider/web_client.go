package provider

import (
	"bytes"
	"context"
	"io"

	"github.com/korotovsky/slack-mcp-server/pkg/limiter"
	"github.com/korotovsky/slack-mcp-server/pkg/slackhttp"
	"github.com/slack-go/slack"
)

// WebClient is the Slack Web API surface this server calls, bound to whichever
// *slack.Client is current rather than to one instant's copy of it.
//
// Managed OAuth rotation replaces the underlying client instead of mutating it,
// so a caller holding a *slack.Client holds the access token that client was
// built with, and fails with token_expired once it expires. Every method here
// resolves the client at call time, so storing a *WebClient for the life of
// the process is safe.
// Identical concurrent history, replies and search reads share one paced
// request per session and client generation.
//
// The hand-built calls slack-go does not wrap (users.profile.set,
// canvases.getContent, assistant.search.context) live here too, reading the
// current token the same way.
type WebClient struct {
	client *MCPSlackClient
}

func (c *WebClient) resolve() *slack.Client {
	return c.client.standardSlackClient()
}

func (c *WebClient) token() string {
	token, _ := c.client.token.Load().(string)
	return token
}

// post sends a hand-built call with the current token through the primary
// HTTP client, for the methods slack-go does not wrap.
func (c *WebClient) post(ctx context.Context, req slackhttp.Request) ([]byte, error) {
	req.Token = c.token()
	return slackhttp.Post(ctx, c.client.httpClient, req)
}

func (c *WebClient) GetConversationHistoryContext(ctx context.Context, params *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error) {
	input := *params
	return c.client.history.do(ctx, c, "conversations.history", input, func(ctx context.Context, client *slack.Client) (*slack.GetConversationHistoryResponse, error) {
		return client.GetConversationHistoryContext(ctx, &input)
	})
}

// pacedRead runs a read that is retried after a rate limit but not shared
// between callers. Each attempt uses the client current at that moment.
func pacedRead[T any](ctx context.Context, c *WebClient, method string, call func(*slack.Client) (T, error)) (T, error) {
	return limiter.Paced(ctx, c.client.pacing, method, nil, func() (T, error) { return call(c.resolve()) })
}

// page is one page of a listing and the cursor of the next.
type page[T any] struct {
	items []T
	next  string
}

type repliesPage struct {
	Messages []slack.Message
	HasMore  bool
	Cursor   string
}

func (c *WebClient) GetConversationRepliesContext(ctx context.Context, params *slack.GetConversationRepliesParameters) ([]slack.Message, bool, string, error) {
	input := *params
	page, err := c.client.replies.do(ctx, c, "conversations.replies", input, func(ctx context.Context, client *slack.Client) (repliesPage, error) {
		messages, hasMore, cursor, err := client.GetConversationRepliesContext(ctx, &input)
		return repliesPage{messages, hasMore, cursor}, err
	})
	return page.Messages, page.HasMore, page.Cursor, err
}

func (c *WebClient) GetConversationInfoContext(ctx context.Context, input *slack.GetConversationInfoInput) (*slack.Channel, error) {
	return pacedRead(ctx, c, "conversations.info", func(client *slack.Client) (*slack.Channel, error) {
		return client.GetConversationInfoContext(ctx, input)
	})
}

func (c *WebClient) GetConversationsForUserContext(ctx context.Context, params *slack.GetConversationsForUserParameters) ([]slack.Channel, string, error) {
	p, err := pacedRead(ctx, c, "users.conversations", func(client *slack.Client) (page[slack.Channel], error) {
		items, next, err := client.GetConversationsForUserContext(ctx, params)
		return page[slack.Channel]{items, next}, err
	})
	return p.items, p.next, err
}

func (c *WebClient) MarkConversationContext(ctx context.Context, channel, ts string) error {
	return c.resolve().MarkConversationContext(ctx, channel, ts)
}

func (c *WebClient) JoinConversationContext(ctx context.Context, channelID string) (*slack.Channel, string, []string, error) {
	return c.resolve().JoinConversationContext(ctx, channelID)
}

func (c *WebClient) OpenConversationContext(ctx context.Context, params *slack.OpenConversationParameters) (*slack.Channel, bool, bool, error) {
	return c.resolve().OpenConversationContext(ctx, params)
}

func (c *WebClient) RenameConversationContext(ctx context.Context, channelID, name string) (*slack.Channel, error) {
	return c.resolve().RenameConversationContext(ctx, channelID, name)
}

func (c *WebClient) SetTopicOfConversationContext(ctx context.Context, channelID, topic string) (*slack.Channel, error) {
	return c.resolve().SetTopicOfConversationContext(ctx, channelID, topic)
}

func (c *WebClient) SetPurposeOfConversationContext(ctx context.Context, channelID, purpose string) (*slack.Channel, error) {
	return c.resolve().SetPurposeOfConversationContext(ctx, channelID, purpose)
}

func (c *WebClient) ArchiveConversationContext(ctx context.Context, channelID string) error {
	return c.resolve().ArchiveConversationContext(ctx, channelID)
}

func (c *WebClient) PostMessageContext(ctx context.Context, channelID string, options ...slack.MsgOption) (string, string, error) {
	return c.resolve().PostMessageContext(ctx, channelID, options...)
}

func (c *WebClient) UpdateMessageContext(ctx context.Context, channelID, timestamp string, options ...slack.MsgOption) (string, string, string, error) {
	return c.resolve().UpdateMessageContext(ctx, channelID, timestamp, options...)
}

func (c *WebClient) DeleteMessageContext(ctx context.Context, channelID, timestamp string) (string, string, error) {
	return c.resolve().DeleteMessageContext(ctx, channelID, timestamp)
}

func (c *WebClient) ScheduleMessageContext(ctx context.Context, channelID, postAt string, options ...slack.MsgOption) (string, string, error) {
	return c.resolve().ScheduleMessageContext(ctx, channelID, postAt, options...)
}

func (c *WebClient) AddReactionContext(ctx context.Context, name string, item slack.ItemRef) error {
	return c.resolve().AddReactionContext(ctx, name, item)
}

func (c *WebClient) RemoveReactionContext(ctx context.Context, name string, item slack.ItemRef) error {
	return c.resolve().RemoveReactionContext(ctx, name, item)
}

func (c *WebClient) AddPinContext(ctx context.Context, channelID string, item slack.ItemRef) error {
	return c.resolve().AddPinContext(ctx, channelID, item)
}

func (c *WebClient) RemovePinContext(ctx context.Context, channelID string, item slack.ItemRef) error {
	return c.resolve().RemovePinContext(ctx, channelID, item)
}

type keywordQuery struct {
	query  string
	params slack.SearchParameters
}

func (c *WebClient) SearchContext(ctx context.Context, query string, params slack.SearchParameters) (*slack.SearchMessages, error) {
	return c.client.keyword.do(ctx, c, "search.messages", keywordQuery{query, params}, func(ctx context.Context, client *slack.Client) (*slack.SearchMessages, error) {
		return client.SearchMessagesContext(ctx, query, params)
	})
}

func (c *WebClient) GetFilesContext(ctx context.Context, params slack.GetFilesParameters) ([]slack.File, *slack.Paging, error) {
	type filesPage struct {
		files  []slack.File
		paging *slack.Paging
	}
	p, err := pacedRead(ctx, c, "files.list", func(client *slack.Client) (filesPage, error) {
		files, paging, err := client.GetFilesContext(ctx, params)
		return filesPage{files, paging}, err
	})
	return p.files, p.paging, err
}

func (c *WebClient) GetFileInfoContext(ctx context.Context, fileID string, count, page int) (*slack.File, []slack.Comment, *slack.Paging, error) {
	type fileInfo struct {
		file     *slack.File
		comments []slack.Comment
		paging   *slack.Paging
	}
	info, err := pacedRead(ctx, c, "files.info", func(client *slack.Client) (fileInfo, error) {
		file, comments, paging, err := client.GetFileInfoContext(ctx, fileID, count, page)
		return fileInfo{file, comments, paging}, err
	})
	return info.file, info.comments, info.paging, err
}

func (c *WebClient) GetFileContext(ctx context.Context, downloadURL string, writer io.Writer) error {
	return c.resolve().GetFileContext(ctx, downloadURL, writer)
}

func (c *WebClient) GetUploadURLExternalContext(ctx context.Context, params slack.GetUploadURLExternalParameters) (*slack.GetUploadURLExternalResponse, error) {
	return c.resolve().GetUploadURLExternalContext(ctx, params)
}

func (c *WebClient) CompleteUploadExternalContext(ctx context.Context, params slack.CompleteUploadExternalParameters) (*slack.CompleteUploadExternalResponse, error) {
	return c.resolve().CompleteUploadExternalContext(ctx, params)
}

func (c *WebClient) UploadExternalBytes(ctx context.Context, uploadURL, filename string, data []byte) error {
	return c.resolve().UploadToURL(ctx, slack.UploadToURLParameters{
		UploadURL: uploadURL,
		Filename:  filename,
		Reader:    bytes.NewReader(data),
	})
}

func (c *WebClient) GetUserGroupsContext(ctx context.Context, options ...slack.GetUserGroupsOption) ([]slack.UserGroup, error) {
	return pacedRead(ctx, c, "usergroups.list", func(client *slack.Client) ([]slack.UserGroup, error) {
		return client.GetUserGroupsContext(ctx, options...)
	})
}

func (c *WebClient) GetUserGroupMembersContext(ctx context.Context, usergroupID string, options ...slack.GetUserGroupMembersOption) ([]string, error) {
	return pacedRead(ctx, c, "usergroups.users.list", func(client *slack.Client) ([]string, error) {
		return client.GetUserGroupMembersContext(ctx, usergroupID, options...)
	})
}

func (c *WebClient) CreateUserGroupContext(ctx context.Context, group slack.UserGroup, options ...slack.CreateUserGroupOption) (slack.UserGroup, error) {
	return c.resolve().CreateUserGroupContext(ctx, group, options...)
}

func (c *WebClient) UpdateUserGroupContext(ctx context.Context, usergroupID string, options ...slack.UpdateUserGroupsOption) (slack.UserGroup, error) {
	return c.resolve().UpdateUserGroupContext(ctx, usergroupID, options...)
}

func (c *WebClient) UpdateUserGroupMembersContext(ctx context.Context, usergroupID, members string, options ...slack.UpdateUserGroupMembersOption) (slack.UserGroup, error) {
	return c.resolve().UpdateUserGroupMembersContext(ctx, usergroupID, members, options...)
}

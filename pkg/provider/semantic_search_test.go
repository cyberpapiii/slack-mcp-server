package provider

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/limiter"
	"github.com/korotovsky/slack-mcp-server/pkg/telemetry"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnitSearchSemanticCallsAssistantSearchContext(t *testing.T) {
	fake := alwaysAnswer(`{"ok":true,"results":{"messages":[{"channel_id":"C1","message_ts":"1.2","content":"launch plan"}],"files":[{"file_id":"F1","uploader_user_id":"U1","content":"launch brief"}]},"response_metadata":{"next_cursor":"next"}}`)
	page, err := fake.webClient().SearchSemantic(t.Context(), SemanticSearchRequest{Query: "launch", ContentTypes: []string{"messages", "files"}, Limit: 10})
	require.NoError(t, err)
	call := fake.only(t)
	assert.Equal(t, "https://example.slack.com/api/assistant.search.context", call.URL)
	assert.Equal(t, []string{"messages", "files"}, call.Form["content_types"])
	assert.Equal(t, "10", call.Form.Get("limit"))
	assert.Equal(t, "xoxp-test", call.Form.Get("token"))
	assert.Equal(t, "next", page.NextCursor)
	require.Len(t, page.Items, 2)
	assert.Equal(t, "launch plan", page.Items[0].Content)
	assert.Equal(t, "F1", page.Items[1].FileID)
	assert.Equal(t, "U1", page.Items[1].AuthorUserID, "a file's uploader stands in for a missing author")

	_, err = alwaysAnswer(`{"ok":false,"error":"missing_scope"}`).webClient().SearchSemantic(t.Context(), SemanticSearchRequest{Query: "launch"})
	var slackErr slack.SlackErrorResponse
	require.ErrorAs(t, err, &slackErr)
	assert.Equal(t, "missing_scope", slackErr.Err)
	assert.ErrorContains(t, err, "Slack semantic search failed")
}

// Each attempt reads the token again, so a retry after a rotation carries the
// new one.
func TestUnitSearchSemanticRetriesWithTheCurrentToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c *WebClient
		fake := newFakeSlack(func(call slackCall) *http.Response {
			if call.Form.Get("token") == "xoxp-test" {
				c.client.token.Store("xoxp-rotated")
				return respondRateLimited("3")
			}
			return respond(http.StatusOK, `{"ok":true,"results":{"messages":[{"content":"success"}]}}`)
		})
		c = fake.webClient()
		c.client.pacing = limiter.SlackPacing()

		ctx, stats := telemetry.Start(t.Context())
		page, err := c.SearchSemantic(ctx, SemanticSearchRequest{Query: "example"})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		assert.Equal(t, "success", page.Items[0].Content)
		assert.EqualValues(t, 2, stats.Attempts.Load())
		assert.EqualValues(t, 1, stats.Retries.Load())
		calls := fake.recorded()
		require.Len(t, calls, 2)
		assert.Equal(t, "xoxp-rotated", calls[1].Form.Get("token"))
		assert.Equal(t, 3*time.Second, calls[1].At.Sub(calls[0].At))
	})
}

// Keyword and semantic search use different pagination and nesting. Compare
// only the addressable message, never assume result rankings or permissions
// match.
func TestKeywordAndSemanticMessageIdentity(t *testing.T) {
	c := newFakeSlack(func(call slackCall) *http.Response {
		if call.Method == "search.messages" {
			return respond(http.StatusOK, `{"ok":true,"messages":{"pagination":{"page_count":3},"matches":[{"channel":{"id":"C1"},"ts":"1700000000.000001","user":"U1","text":"hello"}]}}`)
		}
		return respond(http.StatusOK, `{"ok":true,"results":{"messages":[{"channel_id":"C1","message_ts":"1700000000.000001","author_user_id":"U1","content":"hello"}]},"response_metadata":{"next_cursor":"next"}}`)
	}).webClient()
	kw, err := c.SearchContext(t.Context(), "hello", slack.SearchParameters{Page: 1, Count: 5})
	require.NoError(t, err)
	require.Len(t, kw.Matches, 1)
	require.Equal(t, 3, kw.Pagination.PageCount)
	semantic, err := c.SearchSemantic(t.Context(), SemanticSearchRequest{Query: "hello"})
	require.NoError(t, err)
	require.Equal(t, "next", semantic.NextCursor)
	require.Len(t, semantic.Items, 1)
	a, b := kw.Matches[0], semantic.Items[0]
	require.Equal(t, []string{a.Channel.ID, a.Timestamp, a.User, a.Text}, []string{b.ChannelID, b.MessageTS, b.AuthorUserID, b.Content})
}

package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"
)

// The two APIs use different pagination and nesting. Compare only the
// addressable message, never assume result rankings or permissions match.
func TestKeywordAndSemanticMessageIdentity(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("query") != "hello" {
			t.Error("missing query")
		}
		switch r.URL.Path {
		case "/api/search.messages":
			fmt.Fprint(w, `{"ok":true,"messages":{"pagination":{"page_count":3},"matches":[{"channel":{"id":"C1"},"ts":"1700000000.000001","user":"U1","text":"hello"}]}}`)
		case "/api/assistant.search.context":
			fmt.Fprint(w, `{"ok":true,"results":{"messages":[{"channel_id":"C1","message_ts":"1700000000.000001","author_user_id":"U1","content":"hello"}]},"response_metadata":{"next_cursor":"next"}}`)
		default:
			t.Errorf("unexpected API %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	c := &WebClient{client: &MCPSlackClient{slackClient: slack.New("test", slack.OptionAPIURL(fake.URL+"/api/")), httpClient: fake.Client(), authResponse: slack.AuthTestResponse{URL: fake.URL}}}
	kw, _, err := c.SearchContext(t.Context(), "hello", slack.SearchParameters{Page: 1, Count: 5})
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

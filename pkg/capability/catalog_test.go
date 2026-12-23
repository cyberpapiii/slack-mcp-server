package capability

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToolNamesAreUniqueAndTitled(t *testing.T) {
	seen := map[string]bool{}
	for _, tool := range Tools() {
		assert.NotEmpty(t, tool.Name)
		assert.NotEmpty(t, tool.Title, "tool %q has no title", tool.Name)
		assert.False(t, seen[tool.Name], "duplicate tool %q", tool.Name)
		seen[tool.Name] = true
	}
	assert.Len(t, Names(), len(Tools()))
	assert.True(t, slices.IsSorted(Names()))
}

func TestLookup(t *testing.T) {
	tool, ok := Lookup("conversations_history")
	require.True(t, ok)
	assert.Equal(t, "Get Conversation History", tool.Title)
	assert.True(t, tool.ReadOnly)

	_, ok = Lookup("no_such_tool")
	assert.False(t, ok)
}

func TestDailyPowerIsTheReadOnlySubset(t *testing.T) {
	daily := DailyPowerNames()
	require.NotEmpty(t, daily)
	all := Names()
	for _, name := range daily {
		assert.Contains(t, all, name)
		tool, ok := Lookup(name)
		require.True(t, ok)
		assert.True(t, tool.ReadOnly, "daily-power tool %q must be read-only", name)
	}
	assert.Less(t, len(daily), len(all))
	for _, forbidden := range []string{"conversations_add_message", "conversations_draft_message", "conversations_search_messages", "files_list", "users_search"} {
		assert.NotContains(t, daily, forbidden)
	}
}

func TestBrowserNames(t *testing.T) {
	assert.Equal(t, []string{
		"activity_mark_read",
		"activity_unreads",
		"conversations_unreads",
		"drafts_create",
		"drafts_delete",
		"drafts_get",
		"drafts_list",
		"drafts_update",
		"saved_add",
		"saved_clear_completed",
		"saved_delete",
		"saved_list",
		"saved_update",
	}, BrowserNames())
	for _, name := range BrowserNames() {
		tool, _ := Lookup(name)
		assert.Empty(t, tool.Scopes, "browser-session tool %q needs no OAuth scope", name)
	}
}

func TestOAuthScopesForToolsDedupsAndSorts(t *testing.T) {
	scopes := OAuthScopesForTools([]string{"conversations_history", "conversations_replies", "channels_list", "no_such_tool"})
	assert.Equal(t, []string{
		"channels:history", "channels:read",
		"groups:history", "groups:read",
		"im:history", "im:read",
		"mpim:history", "mpim:read",
		"users:read",
	}, scopes)
	assert.Equal(t, []string{"channels:read", "groups:read", "im:read", "mpim:read", "users:read"}, OAuthScopesForTools(nil), "the cache warm-up scopes are always needed")
}

func TestPresets(t *testing.T) {
	daily, err := presetTools("daily-power")
	require.NoError(t, err)
	assert.Equal(t, DailyPowerNames(), daily)

	legacy, err := presetTools("legacy-full")
	require.NoError(t, err)
	assert.Equal(t, Names(), legacy)

	_, err = presetTools("unknown")
	assert.ErrorContains(t, err, "unknown tool preset")
}

func TestValidateNamesEveryUnknownTool(t *testing.T) {
	require.NoError(t, validate(nil))
	require.NoError(t, validate(Names()))

	err := validate([]string{ChannelsList, "invalid_tool", "channel_list"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid_tool, channel_list")
	assert.NotContains(t, err.Error(), "invalid tool name(s): channels_list")
}

type creds struct{ user, oauth, browser bool }

func (c creds) UserToken() bool      { return c.user }
func (c creds) UserOAuth() bool      { return c.oauth }
func (c creds) BrowserSession() bool { return c.browser }

func TestRequirementTable(t *testing.T) {
	bot := creds{}
	assert.True(t, AnyToken.Met(bot))
	for r, missing := range map[Requirement]string{
		UserToken: "user_token_required", UserOAuth: "user_oauth_required", BrowserSession: "browser_session_required",
	} {
		assert.False(t, r.Met(bot), missing)
		assert.Equal(t, missing, r.Missing())
	}
	assert.True(t, UserOAuth.Met(creds{oauth: true}))
	assert.Empty(t, AnyToken.Missing())
	assert.True(t, BrowserSession.Degrades())
	assert.False(t, UserOAuth.Degrades())
}

func TestCacheReadyNames(t *testing.T) {
	assert.Equal(t, []string{
		"activity_mark_read",
		"activity_unreads",
		"channels_list",
		"channels_me",
		"channels_starred",
		"conversations_unreads",
	}, CacheReadyNames())
}

func TestCatalogCopiesCannotChangeScopes(t *testing.T) {
	rows := Tools()
	for i, row := range rows {
		if row.Name != ConversationsHistory {
			continue
		}
		rows[i].Name = "changed"
		rows[i].Scopes[0] = "changed"
	}
	tool, ok := Lookup(ConversationsHistory)
	require.True(t, ok)
	require.Contains(t, tool.Scopes, "channels:history")
	tool.Scopes[0] = "changed"
	assert.Contains(t, OAuthScopesForTools([]string{ConversationsHistory}), "channels:history")
}

// The login asks for exactly the scopes the rows name, so a row without any
// must be one that calls no scoped Slack method.
func TestOnlyKnownToolsNeedNoScope(t *testing.T) {
	assert.Equal(t, []string{ConversationsDraftMessage, ScheduledMessagesList, SlackAuthStatus},
		names(func(tool Tool) bool { return tool.Requires != BrowserSession && len(tool.Scopes) == 0 }))
}

// The approval gate binds a token to a user, so it refuses a bot.
func TestApprovalToolsRequireAUser(t *testing.T) {
	assert.Empty(t, names(func(tool Tool) bool { return tool.Approval && tool.Requires == AnyToken }))
}

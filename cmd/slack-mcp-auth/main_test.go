package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/oauthcred"
	"github.com/korotovsky/slack-mcp-server/pkg/slackhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildAuthorizationURLUsesUserScopesAndPKCE(t *testing.T) {
	t.Cleanup(slackhttp.SetGovSlack(false))
	authorization, err := oauthcred.NewPKCE(defaultRedirectURI)
	require.NoError(t, err)

	raw, err := buildAuthorizationURL("client-id", "T1", []string{"channels:read", "chat:write"}, authorization)
	require.NoError(t, err)
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	query := parsed.Query()
	assert.Equal(t, "https", parsed.Scheme)
	assert.Equal(t, "slack.com", parsed.Host)
	assert.Equal(t, "/oauth/v2/authorize", parsed.Path)
	assert.Equal(t, "client-id", query.Get("client_id"))
	assert.Equal(t, "T1", query.Get("team"))
	assert.Equal(t, "channels:read,chat:write", query.Get("user_scope"))
	assert.Empty(t, query.Get("scope"))
	assert.Equal(t, authorization.State, query.Get("state"))
	assert.Equal(t, authorization.Challenge, query.Get("code_challenge"))
	assert.Equal(t, "S256", query.Get("code_challenge_method"))
	assert.Equal(t, defaultRedirectURI, query.Get("redirect_uri"))
}

func TestCustomOAuthScopesContainLocalPowerUserScopes(t *testing.T) {
	scopes, err := toolSelection{preset: "legacy-full"}.scopes()
	require.NoError(t, err)
	for _, scope := range []string{
		"channels:history", "channels:read", "channels:write", "chat:write",
		"dnd:read", "dnd:write", "files:read", "groups:history", "groups:read",
		"groups:write", "im:history", "im:read", "im:write", "lists:read",
		"lists:write", "mpim:history", "mpim:read", "mpim:write",
		"reactions:write", "search:read", "stars:read", "usergroups:read",
		"usergroups:write", "users:read",
		"files:write", "emoji:read", "users.profile:read", "users.profile:write",
		"canvases:read", "canvases:write", "search:read.files", "search:read.public", "search:read.private",
		"search:read.im", "search:read.mpim", "search:read.users", "channels:write.invites", "groups:write.invites",
	} {
		assert.Contains(t, scopes, scope)
	}
	assert.NotContains(t, scopes, "channels:join")
	assert.NotContains(t, scopes, "channels:manage")
	assert.NotContains(t, scopes, "reactions:read", "reactions_get reads through conversations.replies")
}

func TestDailyPowerOAuthScopesExcludeHiddenWrites(t *testing.T) {
	scopes, err := toolSelection{preset: "daily-power"}.scopes()
	require.NoError(t, err)
	assert.Contains(t, scopes, "channels:history")
	assert.Contains(t, scopes, "channels:read")
	assert.Contains(t, scopes, "dnd:read")
	assert.Contains(t, scopes, "groups:read")
	assert.Contains(t, scopes, "users:read")
	assert.Contains(t, scopes, "lists:read")
	assert.NotContains(t, scopes, "chat:write")
	assert.NotContains(t, scopes, "dnd:write")
	assert.NotContains(t, scopes, "lists:write")
}

func TestLoginScopesFollowTheEnabledTools(t *testing.T) {
	t.Setenv(capability.EnvEnabledTools, "dnd_set_snooze")
	t.Setenv(capability.EnvToolPreset, "")
	parse := func(args ...string) []string {
		options, err := parseLoginOptions(args)
		require.NoError(t, err)
		scopes, err := options.tools.scopes()
		require.NoError(t, err)
		return scopes
	}

	assert.Contains(t, parse(), "dnd:write", "$SLACK_MCP_ENABLED_TOOLS is the default")
	assert.NotContains(t, parse(), "chat:write")
	assert.Contains(t, parse("--enabled-tools", "conversations_add_message"), "chat:write")
	legacy := parse("--preset", "legacy-full")
	assert.Contains(t, legacy, "chat:write", "an explicit --preset replaces the inherited list")
	assert.Contains(t, legacy, "dnd:write")

	options, err := parseLoginOptions([]string{"--enabled-tools", "no_such_tool"})
	require.NoError(t, err)
	_, err = options.tools.scopes()
	assert.ErrorContains(t, err, "no_such_tool")
}

func TestLoginRequiresExpectedIdentity(t *testing.T) {
	t.Setenv("SLACK_MCP_OAUTH_CLIENT_ID", "client-id")
	t.Setenv("SLACK_MCP_OAUTH_TEAM_ID", "")
	t.Setenv("SLACK_MCP_OAUTH_USER_ID", "")
	err := runLogin([]string{"--no-open"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "team and user IDs")
}

func TestCallbackRejectsWrongStateWithoutConsumingLogin(t *testing.T) {
	results := make(chan callbackResult, 1)
	server := callbackServer(results, "expected")
	request := httptest.NewRequest(http.MethodGet, "/oauth/callback?code=secret&state=wrong", nil)
	response := httptest.NewRecorder()

	server.Handler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusBadRequest, response.Code)
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	assert.Empty(t, results)
}

func TestCallbackAcceptsOnlyOneValidRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		results := make(chan callbackResult, 1)
		server := callbackServer(results, "expected")
		firstDone := make(chan struct{})
		go func() {
			request := httptest.NewRequest(http.MethodGet, "/oauth/callback?code=first&state=expected", nil)
			response := httptest.NewRecorder()
			server.Handler.ServeHTTP(response, request)
			assert.Equal(t, http.StatusOK, response.Code)
			close(firstDone)
		}()
		synctest.Wait()
		require.Len(t, results, 1)
		result := <-results

		request := httptest.NewRequest(http.MethodGet, "/oauth/callback?code=second&state=expected", nil)
		response := httptest.NewRecorder()
		server.Handler.ServeHTTP(response, request)
		assert.Equal(t, http.StatusConflict, response.Code)
		result.done <- nil

		synctest.Wait()
		select {
		case <-firstDone:
		default:
			t.Fatal("first callback did not finish")
		}
	})
}

func TestBuildAuthorizationURLFollowsGovSlack(t *testing.T) {
	t.Cleanup(slackhttp.SetGovSlack(true))
	authorization, err := oauthcred.NewPKCE(defaultRedirectURI)
	require.NoError(t, err)
	raw, err := buildAuthorizationURL("client-id", "", nil, authorization)
	require.NoError(t, err)
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	assert.Equal(t, "slack-gov.com", parsed.Host)
}

package provider

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// starredClient is a user OAuth client whose Web API answers stars.list with
// C_STAR and whose browser session answers client.userBoot with boot.
func starredClient(boot string) *MCPSlackClient {
	return newFakeSlack(func(call slackCall) *http.Response {
		if call.Method == "client.userBoot" {
			return respond(http.StatusOK, boot)
		}
		return respond(http.StatusOK, `{"ok":true,"items":[{"type":"channel","channel":"C_STAR"}]}`)
	}).client(ModeUserOAuthBrowser)
}

func TestUnitStarredChannelsComeFromAHealthyBrowserSessionBesideOAuth(t *testing.T) {
	c := starredClient(`{"ok":true,"starred":["C_BOOT"]}`)
	ids, err := c.GetStarredChannelIDs(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"C_BOOT"}, ids)

	c.degradeBrowserSession(errors.New("invalid_auth"))
	ids, err = c.GetStarredChannelIDs(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"C_STAR"}, ids, "a degraded session falls back to OAuth")
}

func TestUnitStarredChannelsFallBackToOAuthWhenTheCallFindsTheSessionDead(t *testing.T) {
	c := starredClient(`{"ok":false,"error":"invalid_auth"}`)
	ids, err := c.GetStarredChannelIDs(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"C_STAR"}, ids)
	assert.False(t, c.browserFeaturesAvailable())
}

func TestUnitPrefersBrowserByMode(t *testing.T) {
	for mode, want := range map[CredentialMode]bool{
		ModeBot: false, ModeUserOAuth: false, ModeDemo: false,
		ModeBrowser: true, ModeUserOAuthBrowser: true,
	} {
		assert.Equal(t, want, alwaysAnswer(`{"ok":true}`).client(mode).prefersBrowser(), "mode %d", mode)
	}
}

// Mute state is browser-only. Without a preferred session the read answers
// nil, unknown, and never reaches Slack.
func TestUnitMutedChannelsNeedAPreferredBrowserSession(t *testing.T) {
	fake := alwaysAnswer(`{"ok":true}`)
	degraded := fake.client(ModeUserOAuthBrowser)
	degraded.degradeBrowserSession(errors.New("invalid_auth"))
	for _, c := range []*MCPSlackClient{degraded, fake.client(ModeUserOAuth)} {
		muted, err := c.GetMutedChannels(t.Context())
		require.NoError(t, err)
		assert.Nil(t, muted)
	}
	assert.Empty(t, fake.recorded())
}

// stars.list mixes channels with starred messages, so a page may hold no
// channel at all.
func TestUnitStarredChannelsWalkEveryPage(t *testing.T) {
	c := newFakeSlack(func(call slackCall) *http.Response {
		if call.Form.Get("cursor") == "" {
			return respond(http.StatusOK, `{"ok":true,"items":[{"type":"message","channel":"C_MSG"}],"response_metadata":{"next_cursor":"p2"}}`)
		}
		return respond(http.StatusOK, `{"ok":true,"items":[{"type":"channel","channel":"C_STAR"}]}`)
	}).client(ModeUserOAuth)
	ids, err := c.GetStarredChannelIDs(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"C_STAR"}, ids)
}

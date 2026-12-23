package provider

import (
	"net/http"
	"testing"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A drafts failure reaches the tool with Slack's error code.
func TestUnitDraftsErrorCarriesSlackCode(t *testing.T) {
	drafts := alwaysAnswer(`{"ok":false,"error":"channel_not_found"}`).provider(ModeUserOAuthBrowser).Drafts()
	_, err := drafts.ListDrafts(t.Context(), "", 10)
	var slackErr slack.SlackErrorResponse
	require.ErrorAs(t, err, &slackErr)
	assert.Equal(t, "channel_not_found", slackErr.Err)
}

// Drafts used to capture the edge client once at startup, so a session the
// re-probe restored never reached them.
func TestUnitDraftsFollowARecoveredBrowserSession(t *testing.T) {
	ap := alwaysAnswer(`{"ok":false,"error":"invalid_auth"}`).provider(ModeUserOAuthBrowser)
	drafts := ap.Drafts()

	_, err := drafts.ListDrafts(t.Context(), "", 10)
	require.ErrorIs(t, err, ErrBrowserSessionUnavailable, "dead auth degrades the session")
	require.False(t, ap.BrowserFeaturesAvailable())

	recovered := newFakeSlack(func(slackCall) *http.Response {
		return respond(http.StatusOK, `{"ok":true,"drafts":[{"id":"Dr1","destinations":[{"channel_id":"C1"}]}]}`)
	})
	ap.client.useBrowserEdge(recovered.edge())
	page, err := drafts.ListDrafts(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, page.Drafts, 1)
	assert.Equal(t, "C1", page.Drafts[0].ChannelID)
}

// drafts.update needs the draft's current timestamp, so it lists first.
func TestUnitDraftUpdateMarksAFailedFirstRead(t *testing.T) {
	drafts := alwaysAnswer(`{"ok":false,"error":"internal_error"}`).provider(ModeUserOAuthBrowser).Drafts()
	_, err := drafts.UpdateDraft(t.Context(), Draft{ID: "Dr1"})
	assert.ErrorIs(t, err, ErrNothingWritten)

	drafts = newFakeSlack(func(call slackCall) *http.Response {
		if call.Method == "drafts.list" {
			return respond(http.StatusOK, `{"ok":true,"drafts":[{"id":"Dr1"}]}`)
		}
		return respond(http.StatusOK, `{"ok":false,"error":"internal_error"}`)
	}).provider(ModeUserOAuthBrowser).Drafts()
	_, err = drafts.UpdateDraft(t.Context(), Draft{ID: "Dr1"})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNothingWritten)
}

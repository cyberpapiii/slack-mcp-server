package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/korotovsky/slack-mcp-server/pkg/oauthcred"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestIsBrowserSessionAuthError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"invalid_auth", slack.SlackErrorResponse{Err: "invalid_auth"}, true},
		{"not_authed", slack.SlackErrorResponse{Err: "not_authed"}, true},
		{"code as plain text", errors.New("invalid_auth"), false},
		{"edge api error code", slack.SlackErrorResponse{Err: "token_revoked"}, true},
		{"wrapped edge api error", fmt.Errorf("saved.list: %w: [ERROR] detail", slack.SlackErrorResponse{Err: "invalid_auth"}), true},
		{"edge api non-auth code", slack.SlackErrorResponse{Err: "ratelimited"}, false},
		{"http 401", slack.StatusCodeError{Code: 401}, true},
		{"http 500", slack.StatusCodeError{Code: 500}, false},
		{"slack error response", slack.SlackErrorResponse{Err: "account_inactive"}, true},
		{"prose mentioning session", errors.New("session expired"), false},
		{"own degraded error", ErrBrowserSessionUnavailable, false},
		{"generic error", errors.New("timeout"), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isBrowserSessionAuthError(tt.err))
		})
	}
}

// The degradation message reaches osascript as an argv element, never
// interpolated into the AppleScript source, so a reason carrying quotes or
// backslashes cannot inject script.
func TestUnitOsascriptNotificationArgs(t *testing.T) {
	t.Run("the reason is passed verbatim outside the script", func(t *testing.T) {
		reason := `has "quotes" and \backslashes\ and ` + "`backticks`"
		args := osascriptNotificationArgs(reason)
		plain := osascriptNotificationArgs("plain")

		require.Len(t, args, 3)
		assert.Equal(t, "-e", args[0])
		assert.Equal(t, plain[1], args[1], "the script must not vary with the reason")
		assert.NotContains(t, args[1], "quotes")
		assert.Equal(t, reason, args[2], "reason must appear verbatim, with no escaping")
	})

	t.Run("long reason is truncated on a rune boundary", func(t *testing.T) {
		// Place a multi-byte rune (3 bytes in UTF-8) straddling byte offset
		// 200: 199 ASCII bytes then "世" spans bytes 199-201. A naive
		// byte-slice truncation at 200 bytes would split that rune and
		// produce invalid UTF-8; []rune truncation at 200 runes must not.
		reason := strings.Repeat("a", 199) + "世" + strings.Repeat("b", 300)
		message := osascriptNotificationArgs(reason)[2]

		assert.True(t, utf8.ValidString(message), "truncated message must be valid UTF-8")
		assert.Equal(t, strings.Repeat("a", 199)+"世"+"…", message)
	})
}

// Each transition to degraded is news once, however many calls find the session
// dead.
func TestUnitBrowserDegradationNotifiesOncePerTransition(t *testing.T) {
	c := alwaysAnswer(`{"ok":true}`).client(ModeUserOAuthBrowser)
	c.authTest = authTestAs("T1", "U1")
	var notified []string
	c.notifyDegraded = func(reason string, _ *zap.Logger) { notified = append(notified, reason) }

	c.degradeBrowserSession(errors.New("invalid_auth"))
	c.degradeBrowserSession(errors.New("not_authed"))
	assert.False(t, c.browserFeaturesAvailable())
	assert.Equal(t, "invalid_auth", c.browserDegradedReason())
	assert.Equal(t, []string{"invalid_auth"}, notified)

	require.NoError(t, c.reprobeBrowser(t.Context(), envBrowser))
	c.degradeBrowserSession(errors.New("token_revoked"))
	assert.Equal(t, []string{"invalid_auth", "token_revoked"}, notified, "a fresh degradation after a recovery is news again")
	assert.Equal(t, "token_revoked", c.browserDegradedReason())
}

func TestManagedOAuthRefreshReplacesRuntimeClient(t *testing.T) {
	now := time.Now().UTC()
	oldClient := slack.New("old")
	store := &memoryStore{record: oauthcred.Record{
		Version: oauthcred.RecordVersion, AccessToken: "old", RefreshToken: "refresh",
		ExpiresAt: now.Add(time.Minute), Generation: 3, TeamID: "T1", UserID: "U1",
	}}
	manager := oauthcred.NewManager(store, &hookRefresher{now: now}, noLock)
	fake := alwaysAnswer(`{"ok":true,"team_id":"T1","user_id":"U1"}`)
	c := fake.client(ModeUserOAuth)
	c.slackClient, c.oauthManager = oldClient, manager
	c.oauthGeneration.Store(3)

	require.NoError(t, c.refreshManagedOAuthOnce(context.Background()))
	assert.NotSame(t, oldClient, c.standardSlackClient())
	assert.Empty(t, fake.recorded(), "the manager already checked the rotated token")
	_, err := c.standardSlackClient().AuthTestContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "rotated-access", fake.only(t).Form.Get("token"), "the replacement client carries the rotated token")
	assert.Equal(t, "rotated-access", (&WebClient{client: c}).token())
	assert.Equal(t, uint64(4), c.oauthGeneration.Load())
	assert.Equal(t, "live", c.oauthRuntimeState.Load())
}

func TestUnitManagedOAuthRefreshRefusesAnotherUsersLogin(t *testing.T) {
	store := &memoryStore{record: oauthcred.Record{
		Version: oauthcred.RecordVersion, AccessToken: "theirs", RefreshToken: "refresh",
		ExpiresAt: time.Now().Add(time.Hour), Generation: 4, TeamID: "T1", UserID: "U2",
	}}
	c := alwaysAnswer(`{"ok":true}`).client(ModeUserOAuth)
	c.oauthManager = oauthcred.NewManager(store, nil, noLock)
	before := c.standardSlackClient()

	require.ErrorContains(t, c.refreshManagedOAuthOnce(t.Context()), "restart the server")
	assert.Same(t, before, c.standardSlackClient())
	assert.Equal(t, "degraded", c.oauthRuntimeState.Load())
}

func TestManagedOAuthRefreshIntervalHonorsBoundedRetryAfter(t *testing.T) {
	assert.Equal(t, time.Minute, managedOAuthRefreshInterval(nil))
	assert.Equal(t, 3*time.Minute, managedOAuthRefreshInterval(
		fmt.Errorf("refresh failed: %w", &slack.RateLimitedError{RetryAfter: 3 * time.Minute}),
	))
	assert.Equal(t, 15*time.Minute, managedOAuthRefreshInterval(
		&slack.RateLimitedError{RetryAfter: time.Hour},
	))
}

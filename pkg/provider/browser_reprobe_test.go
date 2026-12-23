package provider

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/slackcreds"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

var envBrowser = browserSource{xoxc: "xoxc-browser", xoxd: "xoxd-browser"}

// degradedBrowserClient is an OAuth client for user U1 whose attached browser
// session has degraded; probe answers the re-probe's auth.test.
func degradedBrowserClient(t *testing.T, probe authTestFunc) *MCPSlackClient {
	t.Helper()
	c := alwaysAnswer(`{"ok":true}`).client(ModeUserOAuthBrowser)
	c.authTest = probe
	c.degradeBrowserSession(errors.New("invalid_auth"))
	require.False(t, c.browserFeaturesAvailable())
	return c
}

func TestUnitBrowserReprobeRecoversADegradedSession(t *testing.T) {
	c := degradedBrowserClient(t, authTestAs("T1", "U1"))

	require.NoError(t, c.reprobeBrowser(t.Context(), envBrowser))
	assert.True(t, c.browserFeaturesAvailable())
	assert.Empty(t, c.browserDegradedReason())
}

func TestUnitBrowserReprobeKeepsTheSessionDegradedWhileTheCredentialFails(t *testing.T) {
	c := degradedBrowserClient(t, func(context.Context, slackcreds.Value, *zap.Logger) (*http.Client, *slack.AuthTestResponse, error) {
		return nil, nil, errors.New("still dead")
	})

	assert.ErrorContains(t, c.reprobeBrowser(t.Context(), envBrowser), "still dead")
	assert.False(t, c.browserFeaturesAvailable())
	assert.Equal(t, "invalid_auth", c.browserDegradedReason())
}

func TestUnitBrowserReprobeRefusesAnotherUsersSession(t *testing.T) {
	c := degradedBrowserClient(t, authTestAs("T1", "U2"))

	assert.ErrorContains(t, c.reprobeBrowser(t.Context(), envBrowser), "identity mismatch")
	assert.False(t, c.browserFeaturesAvailable())
}

func TestUnitBrowserReprobeLoopRetriesUntilRecoveredAndStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var probes []time.Duration
		c := degradedBrowserClient(t, func(ctx context.Context, creds slackcreds.Value, logger *zap.Logger) (*http.Client, *slack.AuthTestResponse, error) {
			probes = append(probes, time.Since(start))
			if len(probes) < 3 {
				return nil, nil, errors.New("invalid_auth")
			}
			return authTestAs("T1", "U1")(ctx, creds, logger)
		})
		ctx, cancel := context.WithCancel(t.Context())
		stopped := false
		go func() {
			c.runBrowserReprobe(ctx, envBrowser)
			stopped = true
		}()

		time.Sleep(time.Hour)
		synctest.Wait()
		assert.True(t, c.browserFeaturesAvailable())
		assert.Equal(t, []time.Duration{5 * time.Minute, 10 * time.Minute, 15 * time.Minute}, probes, "a healthy session is not probed")

		cancel()
		synctest.Wait()
		assert.True(t, stopped)
	})
}

func TestUnitBrowserThatFailsToLoadRegistersADegradedSession(t *testing.T) {
	ap := alwaysAnswer(`{"ok":true}`).provider(ModeUserOAuthBrowser)
	ap.ctx = t.Context()
	ap.startBrowserBesideOAuth(envBrowser, slackcreds.Value{}, errors.New("item not found"))

	assert.True(t, capability.BrowserSession.Met(ap), "browser tools register and explain the failure")
	assert.False(t, ap.BrowserFeaturesAvailable())
	assert.Contains(t, ap.BrowserDegradedReason(), "item not found")
}

// The re-probe may swap in a working session while a call is out on the dead
// one. That call's refusal says nothing about the new session.
func TestUnitACallOvertakenByARecoveryLeavesTheNewSessionActive(t *testing.T) {
	recovered := alwaysAnswer(`{"ok":true,"saved_items":[]}`)
	var c *MCPSlackClient
	c = newFakeSlack(func(slackCall) *http.Response {
		c.useBrowserEdge(recovered.edge())
		return respond(http.StatusOK, `{"ok":false,"error":"invalid_auth"}`)
	}).client(ModeUserOAuthBrowser)

	_, err := c.SavedList(t.Context(), "saved", 5, "")
	require.NoError(t, err, "the call runs again on the recovered session")
	assert.True(t, c.browserFeaturesAvailable())
	assert.Len(t, recovered.recorded(), 1)
}

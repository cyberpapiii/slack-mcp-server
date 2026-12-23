package provider

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/keychain/keychaintest"
	"github.com/korotovsky/slack-mcp-server/pkg/oauthcred"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// testEnvironment has an empty Keychain and an auth.test that always answers
// as T1/U1.
func testEnvironment() (environment, *keychaintest.Fake) {
	store := keychaintest.New()
	return environment{
		keychain:   store,
		oauthStore: func(string) (oauthcred.Store, error) { return failingOAuthStore{}, nil },
		authTest:   authTestAs("T1", "U1"),
	}, store
}

type failingOAuthStore struct{ oauthcred.Store }

func (failingOAuthStore) Load(context.Context) (oauthcred.Record, error) {
	return oauthcred.Record{}, errors.New("OAuth credential not found")
}

func startProvider(t *testing.T, creds CredentialConfig, env environment) (*ApiProvider, error) {
	t.Helper()
	ap, err := newFromCredentials(creds, env, zap.NewNop())
	if err == nil {
		t.Cleanup(ap.Close)
	}
	return ap, err
}

func TestDemoCredentialsBuildFullClient(t *testing.T) {
	for name, creds := range map[string]CredentialConfig{
		"xoxp":      {XOXP: "demo"},
		"xoxc_xoxd": {XOXC: "demo", XOXD: "demo"},
	} {
		t.Run(name, func(t *testing.T) {
			env, _ := testEnvironment()
			ap, err := startProvider(t, creds, env)
			require.NoError(t, err)

			assert.Equal(t, "TEAM123456", ap.Identity().TeamID)
			assert.Equal(t, ModeDemo, ap.Mode())
			for _, requirement := range []capability.Requirement{capability.UserToken, capability.UserOAuth, capability.BrowserSession} {
				assert.True(t, requirement.Met(ap), "demo registers every tool")
			}
		})
	}
}

func TestUnitFailedManagedOAuthFallsBackToBrowserSession(t *testing.T) {
	env, _ := testEnvironment()
	ap, err := startProvider(t, CredentialConfig{OAuthKeychainAccount: "a", XOXC: "xoxc-1", XOXD: "xoxd-1"}, env)
	require.NoError(t, err, "a dead OAuth login must not take the browser session down with it")

	assert.Equal(t, ModeBrowser, ap.Mode())
	status := ap.OAuthCredentialStatus()
	assert.Equal(t, "unavailable", status.State)
	assert.Contains(t, status.Reason, "slack-mcp-auth login --replace")
}

func TestUnitFailedManagedOAuthStaysFatalWithoutBrowserSession(t *testing.T) {
	env, _ := testEnvironment()
	for name, creds := range map[string]CredentialConfig{
		"nothing else":        {OAuthKeychainAccount: "a"},
		"a bot token as well": {OAuthKeychainAccount: "a", XOXB: "xoxb-1", XOXC: "xoxc-1", XOXD: "xoxd-1"},
	} {
		_, err := startProvider(t, creds, env)
		require.ErrorContains(t, err, "load managed OAuth credential", name)
	}
}

func TestUnitABrowserKeychainFailureDegradesOnlyBesideOAuth(t *testing.T) {
	env, store := testEnvironment()
	store.ReadErr = errors.New("locked")
	creds := CredentialConfig{XOXP: "xoxp-1", XOXC: "xoxc-stale", XOXD: "xoxd-stale", BrowserKeychainAccount: browserAccount}
	ap, err := startProvider(t, creds, env)
	require.NoError(t, err)
	assert.Equal(t, ModeUserOAuthBrowser, ap.Mode())
	assert.False(t, ap.BrowserFeaturesAvailable(), "the environment's tokens do not stand in for the Keychain item")
	assert.Contains(t, ap.BrowserDegradedReason(), "access denied or Keychain unavailable")

	creds.XOXP = ""
	_, err = startProvider(t, creds, env)
	assert.ErrorContains(t, err, "load browser credential and no OAuth fallback is configured")
}

func TestUnitABotTokenSetupLeavesTheBrowserCredentialAlone(t *testing.T) {
	env, store := testEnvironment()
	store.ReadErr = errors.New("locked")
	core, logs := observer.New(zap.WarnLevel)
	ap, err := newFromCredentials(CredentialConfig{XOXB: "xoxb-1", BrowserKeychainAccount: browserAccount}, env, zap.New(core))
	require.NoError(t, err)
	t.Cleanup(ap.Close)
	assert.Equal(t, ModeBot, ap.Mode())
	assert.Empty(t, logs.All(), "nothing tried to read the browser item")
}

func TestUnitTheBrowserSessionAttachesBesideOAuthAtStartup(t *testing.T) {
	env, store := testEnvironment()
	putBrowserItem(store, `{"version":1,"xoxc":"xoxc-1","xoxd":"xoxd-1"}`)
	ap, err := startProvider(t, CredentialConfig{XOXP: "xoxp-1", BrowserKeychainAccount: browserAccount}, env)
	require.NoError(t, err)
	assert.True(t, ap.BrowserFeaturesAvailable())
}

func TestUnitAuthFailureNamesNetworkProblems(t *testing.T) {
	network := fmt.Errorf("auth.test: %w", &url.Error{Op: "Post", URL: "https://slack.com/api/auth.test", Err: errors.New("no route to host")})
	assert.ErrorContains(t, authFailure("tokens are invalid", network), "could not reach Slack")
	assert.NotContains(t, authFailure("tokens are invalid", network).Error(), "tokens are invalid")

	assert.ErrorContains(t, authFailure("tokens are invalid", errors.New("invalid_auth")), "authentication failed: tokens are invalid")
}

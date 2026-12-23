package provider

import (
	"errors"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/keychain/keychaintest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const browserAccount = "workspace-user"

func putBrowserItem(store *keychaintest.Fake, item string) {
	store.Items[keychaintest.Key(browserKeychainService, browserAccount)] = []byte(item)
}

func TestUnitBrowserSourceLoadsTheKeychainItem(t *testing.T) {
	store := keychaintest.New()
	// Items written by earlier versions carry the identity too.
	putBrowserItem(store, `{"version":1,"xoxc":"sentinel-xoxc","xoxd":"sentinel-xoxd","team_id":"T1","user_id":"U1"}`)
	source := browserSource{account: browserAccount, xoxc: "stale", xoxd: "stale", keychain: store}

	loaded, err := source.load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "sentinel-xoxc", loaded.SlackToken(), "the Keychain item wins over the environment")
}

func TestUnitBrowserSourceUsesTheEnvironmentWithoutAnAccount(t *testing.T) {
	loaded, err := browserSource{xoxc: "xoxc-env", xoxd: "xoxd-env"}.load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "xoxc-env", loaded.SlackToken())
}

func TestUnitBrowserSourceLoadErrors(t *testing.T) {
	store := keychaintest.New()
	source := browserSource{account: browserAccount, xoxc: "stale", xoxd: "stale", keychain: store}

	_, err := source.load(t.Context())
	assert.EqualError(t, err, "browser credential not found in macOS Keychain")

	putBrowserItem(store, `{"version":1,"xoxc":""}`)
	_, err = source.load(t.Context())
	assert.EqualError(t, err, "browser credential in macOS Keychain is corrupt")

	store.ReadErr = errors.New("sentinel-secret")
	_, err = source.load(t.Context())
	assert.EqualError(t, err, "browser credential lookup in macOS Keychain failed: access denied or Keychain unavailable",
		"the Keychain's own error may carry item data")
}

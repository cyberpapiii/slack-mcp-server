package main

import (
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/stretchr/testify/assert"
)

type startupState struct{ provider.CredentialMode }

func (startupState) UsersCacheReady() bool          { return false }
func (startupState) ChannelsCacheReady() bool       { return false }
func (startupState) BrowserFeaturesAvailable() bool { return false }

func TestMissingOAuthScopesForServedTools(t *testing.T) {
	enabled := []string{capability.DNDGet, capability.ConversationsMark}
	granted := []string{"channels:read", "groups:read", "im:read", "mpim:read", "users:read"}

	required := []string{"channels:write", "dnd:read", "groups:write", "im:write", "mpim:write"}
	assert.Equal(t, required, missingOAuthScopes(startupState{provider.ModeUserOAuth}, enabled, granted))
	assert.Empty(t, missingOAuthScopes(startupState{provider.ModeBot}, enabled, granted), "a bot serves neither, so needs no scope for them")
	assert.Empty(t, missingOAuthScopes(startupState{provider.ModeUserOAuth}, enabled, append(granted, required...)))
}

package handler

import (
	"context"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
)

// AuthStatusSource is what slack_auth_status reports on.
type AuthStatusSource interface {
	UsersCacheReady() bool
	ChannelsCacheReady() bool
	BrowserFeaturesAvailable() bool
	BrowserDegradedReason() string
	BrowserCredentialSource() string
	Mode() provider.CredentialMode
	Identity() provider.ProviderIdentity
	OAuthCredentialStatus() provider.OAuthCredentialStatus
}

type AuthStatusHandler struct {
	source       AuthStatusSource
	availability Availability
}

func NewAuthStatusHandler(source AuthStatusSource, availability Availability) *AuthStatusHandler {
	return &AuthStatusHandler{source: source, availability: availability}
}

type AuthStatusData struct {
	ProviderIdentity         provider.ProviderIdentity      `json:"provider_identity"`
	OAuthCredential          provider.OAuthCredentialStatus `json:"oauth_credential"`
	CapabilityAvailability   map[string]string              `json:"capability_availability"`
	UsersCacheReady          bool                           `json:"users_cache_ready"`
	ChannelsCacheReady       bool                           `json:"channels_cache_ready"`
	CacheFullyReady          bool                           `json:"cache_fully_ready"`
	BrowserFeaturesAvailable bool                           `json:"browser_features_available"`
	BrowserCredentialSource  string                         `json:"browser_credential_source"`
	BrowserDegradedReason    string                         `json:"browser_degraded_reason,omitempty"`
	IsOAuth                  bool                           `json:"is_oauth"`
	IsBotToken               bool                           `json:"is_bot_token"`
	BrowserOnlyTools         []string                       `json:"browser_only_tools"`
	BrowserOnlyToolsBlocked  bool                           `json:"browser_only_tools_blocked"`
	Summary                  string                         `json:"summary"`
}

func (h *AuthStatusHandler) Handler(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	usersReady := h.source.UsersCacheReady()
	channelsReady := h.source.ChannelsCacheReady()
	browserOK := h.source.BrowserFeaturesAvailable()
	degradedReason := h.source.BrowserDegradedReason()
	mode := h.source.Mode()

	tools := capability.Tools()
	availability := make(map[string]string, len(tools))
	for _, tool := range tools {
		availability[tool.Name] = h.availability.State(tool)
	}

	payload := AuthStatusData{
		ProviderIdentity:         h.source.Identity(),
		OAuthCredential:          h.source.OAuthCredentialStatus(),
		CapabilityAvailability:   availability,
		UsersCacheReady:          usersReady,
		ChannelsCacheReady:       channelsReady,
		CacheFullyReady:          usersReady && channelsReady,
		BrowserFeaturesAvailable: browserOK,
		BrowserCredentialSource:  h.source.BrowserCredentialSource(),
		BrowserDegradedReason:    degradedReason,
		IsOAuth:                  mode.OAuth(),
		IsBotToken:               mode == provider.ModeBot,
		BrowserOnlyTools:         capability.BrowserNames(),
		BrowserOnlyToolsBlocked:  !browserOK && degradedReason != "",
		Summary:                  buildAuthSummary(usersReady, channelsReady, browserOK, degradedReason, mode.BrowserRecovers()),
	}

	if payload.OAuthCredential.Reason != "" && payload.OAuthCredential.State == provider.OAuthStateUnavailable {
		payload.Summary += " OAuth is unavailable: " + payload.OAuthCredential.Reason + "."
	}

	return NewStructuredResult(payload, SystemResultMeta(), fallbackJSON(payload)), nil
}

func buildAuthSummary(usersReady, channelsReady, browserOK bool, degradedReason string, browserRecovers bool) string {
	var parts []string

	if usersReady && channelsReady {
		parts = append(parts, "User and channel caches are ready.")
	} else {
		if !usersReady {
			parts = append(parts, "Users cache is still loading or failed.")
		}
		if !channelsReady {
			parts = append(parts, "Channels cache is still loading or failed.")
		}
		parts = append(parts, "Cache-dependent tools ("+strings.Join(capability.CacheReadyNames(), ", ")+") are unavailable until caches warm; the server keeps retrying in the background and registers them automatically on success.")
	}

	switch {
	case browserOK:
		parts = append(parts, "Browser session auth is healthy for the browser-session tools.")
	case degradedReason != "" && browserRecovers:
		parts = append(parts, "Browser session auth is degraded: "+degradedReason+". Refresh Slack in your browser or the browser Keychain item; the server retries every "+provider.BrowserReprobeEvery()+" and recovers without a restart.")
	case degradedReason != "":
		parts = append(parts, "Browser session auth is degraded: "+degradedReason+". Refresh Slack in your browser and restart Plug.")
	default:
		parts = append(parts, "Browser-only tools require xoxc/xoxd browser session tokens.")
	}

	return strings.Join(parts, " ")
}

func (h *AuthStatusHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.SlackAuthStatus, Run: h.Handler, Options: []mcp.ToolOption{
			mcp.WithOutputSchema[AuthStatusResult](),
			mcp.WithDescription("Report Slack auth, cache readiness, and browser-session health. Use before activity or saved tools when auth may have expired."),
		}},
	}
}

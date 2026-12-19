package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/handler"
	"github.com/korotovsky/slack-mcp-server/pkg/oauthcred"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/server"
	"github.com/korotovsky/slack-mcp-server/pkg/server/auth"
	"go.uber.org/zap"
)

const (
	transportList  = auth.TransportStdio + ", " + auth.TransportSSE + ", " + auth.TransportHTTP
	transportUsage = "Transport type (" + transportList + ")"
)

func main() {
	var transport string
	var enabledToolsFlag string
	var toolPreset string
	var noCache bool
	var checkKeychain, checkKeychainNoUI bool
	flag.StringVar(&transport, "t", auth.TransportStdio, transportUsage)
	flag.StringVar(&transport, "transport", auth.TransportStdio, transportUsage)
	flag.StringVar(&enabledToolsFlag, "e", "", "Comma-separated list of enabled tools (overrides tool preset)")
	flag.StringVar(&enabledToolsFlag, "enabled-tools", "", "Comma-separated list of enabled tools (overrides tool preset)")
	flag.StringVar(&toolPreset, "tool-preset", "", "Tool preset: "+capability.PresetHelp())
	flag.BoolVar(&noCache, "no-cache", false, "Skip user/channel cache loading on startup for faster initialization. Lookups by #channel-name or @username will not work; use channel/user IDs instead.")
	flag.BoolVar(&checkKeychain, "check-keychain", false, "Read the Keychain items named by SLACK_MCP_OAUTH_KEYCHAIN_ACCOUNT and SLACK_MCP_BROWSER_KEYCHAIN_ACCOUNT, then exit. make deploy-local uses it to collect the macOS access approval before Plug starts the binary.")
	flag.BoolVar(&checkKeychainNoUI, "check-keychain-no-ui", false, "Check Keychain access without prompting and exit.")
	flag.Parse()

	if checkKeychain || checkKeychainNoUI {
		os.Exit(runKeychainCheck(checkKeychainNoUI))
	}

	logger, err := newLogger(transport)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to build logger: %v\n", err)
		os.Exit(1)
	}
	defer logger.Sync()

	enabledTools, err := capability.Select(enabledToolsFlag, toolPreset, os.Getenv)
	if err != nil {
		fatal(logger, "error in SLACK_MCP_ENABLED_TOOLS / SLACK_MCP_TOOL_PRESET", err)
	}

	settings, err := handler.SettingsFromEnv(os.Getenv)
	if err != nil {
		fatal(logger, "invalid handler configuration", err)
	}
	for _, w := range settings.Warnings {
		logger.Warn(w, zap.String("context", "console"))
	}
	warnRemovedGateVars(logger)

	p, err := provider.New(logger)
	if err != nil {
		fatal(logger, "Failed to initialize Slack provider", err)
	}
	defer p.Close()
	s := server.NewMCPServer(p, transport, logger, enabledTools, settings, server.LogParamsFromEnv(os.Getenv))
	logStartupAuthStatus(p, logger)
	warnMissingOAuthScopes(p, enabledTools, logger)

	p.StartCaches(noCache, s.RegisterCacheDependentTools)

	if ready, _ := p.IsReady(); !ready {
		logger.Info("Slack MCP Server is still warming up caches, serving immediately",
			zap.String("context", "console"),
		)
	}

	switch transport {
	case auth.TransportStdio:
		if err := s.ServeStdio(); err != nil {
			fatal(logger, "Server error", err)
		}
	case auth.TransportSSE, auth.TransportHTTP:
		if err := auth.RequireAPIKeyOrOptOut(logger); err != nil {
			fatal(logger, "Server error", err)
		}
		host, port := listenHostPort()
		addr := host + ":" + port
		var srv interface{ Start(string) error }
		path := ""
		if transport == auth.TransportSSE {
			srv = s.ServeSSE(addr)
			path = "/sse"
		} else {
			srv = s.ServeHTTP(addr)
		}
		logger.Info(
			fmt.Sprintf("%s server listening on %s%s", strings.ToUpper(transport), addr, path),
			zap.String("context", "console"),
			zap.String("host", host),
			zap.String("port", port),
		)
		if err := srv.Start(addr); err != nil {
			fatal(logger, "Server error", err)
		}
	default:
		logger.Fatal("Invalid transport type",
			zap.String("context", "console"),
			zap.String("transport", transport),
			zap.String("allowed", transportList),
		)
	}
}

// logStartupAuthStatus warns when the browser session failed at startup. Only a
// session beside OAuth can start degraded, and its re-probe recovers it
// without a restart.
func logStartupAuthStatus(p *provider.ApiProvider, logger *zap.Logger) {
	if reason := p.BrowserDegradedReason(); reason != "" && !p.BrowserFeaturesAvailable() {
		logger.Warn("Browser session auth degraded: browser-session tools fail until the browser credential works again; the server retries every "+provider.BrowserReprobeEvery(),
			zap.String("context", "console"),
			zap.Strings("tools", capability.BrowserNames()),
			zap.String("reason", reason),
		)
	}
}

func fatal(logger *zap.Logger, msg string, err error) {
	logger.Fatal(msg, zap.String("context", "console"), zap.Error(err))
}

// warnMissingOAuthScopes warns when the managed OAuth login was granted fewer
// scopes than the served tools need: those tools fail with missing_scope
// until slack-mcp-auth logs in again for the same tool list.
func warnMissingOAuthScopes(p *provider.ApiProvider, enabled []string, logger *zap.Logger) {
	granted, ok := p.ManagedOAuthScopes()
	if !ok {
		return
	}
	if missing := missingOAuthScopes(p, enabled, granted); len(missing) > 0 {
		logger.Warn("The stored OAuth login lacks scopes enabled tools need; run slack-mcp-auth login --replace with the same SLACK_MCP_ENABLED_TOOLS, then restart",
			zap.String("context", "console"),
			zap.Strings("missing_scopes", missing),
		)
	}
}

func missingOAuthScopes(state handler.RuntimeState, enabled, granted []string) []string {
	availability := handler.NewAvailability(enabled, state)
	var served []string
	for _, name := range enabled {
		if tool, ok := capability.Lookup(name); ok && availability.Served(tool) {
			served = append(served, name)
		}
	}
	return oauthcred.MissingScopes(capability.OAuthScopesForTools(served), granted)
}

// warnRemovedGateVars flags SLACK_MCP_*_TOOL variables left over from the
// per-tool boolean gates, which are ignored now that the enabled-tools list is
// the single switch.
func warnRemovedGateVars(logger *zap.Logger) {
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, "SLACK_MCP_") || !strings.HasSuffix(name, "_TOOL") {
			continue
		}
		if slices.Contains(capability.ChannelAllowlists(), name) {
			continue
		}
		logger.Warn(name+" is ignored; tools are enabled only via SLACK_MCP_ENABLED_TOOLS or SLACK_MCP_TOOL_PRESET",
			zap.String("context", "console"),
		)
	}
}

func listenHostPort() (host, port string) {
	host = os.Getenv("SLACK_MCP_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	port = os.Getenv("SLACK_MCP_PORT")
	if port == "" {
		port = "13080"
	}
	return host, port
}

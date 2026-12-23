package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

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

func main() { os.Exit(run()) }

// run is the whole server. It returns the exit code instead of exiting, so the
// provider closes and the log is flushed on every way out.
func run() int {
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
		return runKeychainCheck(checkKeychainNoUI)
	}

	logger, err := newLogger(transport)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to build logger: %v\n", err)
		return 1
	}
	defer logger.Sync()
	fail := func(msg string, err error) int {
		logger.Error(msg, zap.Error(err))
		return 1
	}

	access := auth.AccessFromEnv(transport)
	switch transport {
	case auth.TransportStdio:
	case auth.TransportSSE, auth.TransportHTTP:
		if err := access.RequireAPIKeyOrOptOut(logger); err != nil {
			return fail("Server error", err)
		}
	default:
		return fail("Invalid transport type", fmt.Errorf("%q is not one of %s", transport, transportList))
	}

	enabledTools, err := capability.Select(enabledToolsFlag, toolPreset, os.Getenv)
	if err != nil {
		return fail("error in "+capability.EnvEnabledTools+" / "+capability.EnvToolPreset, err)
	}

	settings, err := handler.SettingsFromEnv(os.Getenv)
	if err != nil {
		return fail("invalid handler configuration", err)
	}
	for _, w := range settings.Warnings {
		logger.Warn(w)
	}
	warnRemovedGateVars(logger)

	p, err := provider.New(logger)
	if err != nil {
		return fail("Failed to initialize Slack provider", err)
	}
	defer p.Close()
	s, err := server.NewMCPServer(p, access, logger, enabledTools, settings, server.LogParamsFromEnv(os.Getenv))
	if err != nil {
		return fail("Failed to create the MCP server", err)
	}
	logStartupAuthStatus(p, logger)
	warnMissingOAuthScopes(p, enabledTools, logger)

	p.StartCaches(noCache, s.RegisterCacheDependentTools)

	if ready, _ := p.IsReady(); !ready {
		logger.Info("Slack MCP Server is still warming up caches, serving immediately")
	}

	if transport == auth.TransportStdio {
		err = s.ServeStdio()
	} else {
		err = serveNetwork(s, transport, logger)
	}
	if err != nil {
		return fail("Server error", err)
	}
	return 0
}

// serveNetwork serves sse or http until SIGTERM or SIGINT. A second signal
// kills the process at once.
func serveNetwork(s *server.MCPServer, transport string, logger *zap.Logger) error {
	host, port := listenHostPort()
	addr := host + ":" + port
	var srv server.NetworkServer
	path := ""
	if transport == auth.TransportSSE {
		srv = s.ServeSSE(addr)
		path = "/sse"
	} else {
		srv = s.ServeHTTP(addr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	logger.Info(
		fmt.Sprintf("%s server listening on %s%s", strings.ToUpper(transport), addr, path),
		zap.String("host", host),
		zap.String("port", port),
	)
	return s.Listen(ctx, srv, addr)
}

// logStartupAuthStatus warns when the browser session failed at startup. Only a
// session beside OAuth can start degraded, and its re-probe recovers it
// without a restart.
func logStartupAuthStatus(p *provider.ApiProvider, logger *zap.Logger) {
	if reason := p.BrowserDegradedReason(); reason != "" && !p.BrowserFeaturesAvailable() {
		logger.Warn("Browser session auth degraded: browser-session tools fail until the browser credential works again; the server retries every "+provider.BrowserReprobeEvery(),
			zap.Strings("tools", capability.BrowserNames()),
			zap.String("reason", reason),
		)
	}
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
		logger.Warn("The stored OAuth login lacks scopes enabled tools need; run slack-mcp-auth login --replace with the same "+capability.EnvEnabledTools+", then restart",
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
		logger.Warn(name + " is ignored; tools are enabled only via " + capability.EnvEnabledTools + " or " + capability.EnvToolPreset)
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

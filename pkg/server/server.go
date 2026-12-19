package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/handler"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/server/auth"
	"github.com/korotovsky/slack-mcp-server/pkg/version"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"
)

type MCPServer struct {
	server *server.MCPServer
	logger *zap.Logger

	// cacheTools register once the users and channels caches are warm, with
	// the directory resources that read the same caches.
	cacheTools     []server.ServerTool
	resources      []server.ServerResource
	cacheToolsOnce sync.Once
}

// LogParamsFromEnv reads SLACK_MCP_LOG_PARAMS: "debug" logs argument counts only.
func LogParamsFromEnv(getenv func(string) string) bool {
	return strings.EqualFold(getenv("SLACK_MCP_LOG_PARAMS"), "debug")
}

// NewMCPServer registers every enabled tool whose credential requirement the
// provider meets. Tools the capability table marks CacheReady wait for
// RegisterCacheDependentTools.
func NewMCPServer(provider *provider.ApiProvider, transport string, logger *zap.Logger, enabledTools []string, settings handler.Settings, logParams bool) *MCPServer {
	serverOpts := append([]server.ServerOption{
		server.WithLogging(),
		server.WithToolCapabilities(true),
		server.WithResourceCapabilities(false, true),
		server.WithCacheHints(0, mcp.CacheScopePrivate),
		server.WithResourceHandlerMiddleware(auth.BuildResourceMiddleware(transport, logger)),
	}, toolHandlerOptions(transport, logger, logParams)...)
	s := server.NewMCPServer("Slack MCP Server", version.Version, serverOpts...)

	ws, err := workspaceName(provider.WorkspaceURL())
	if err != nil {
		logger.Fatal("Failed to parse workspace from URL",
			zap.String("context", "console"),
			zap.String("url", provider.WorkspaceURL()),
			zap.Error(err),
		)
	}

	ms := &MCPServer{server: s, logger: logger}
	availability := handler.NewAvailability(enabledTools, provider)
	families := buildHandlers(ws, provider, logger, availability, settings)
	for _, def := range families.tools {
		spec, ok := capability.Lookup(def.Name)
		if !ok {
			panic(fmt.Sprintf("tool %q is not in the capability table", def.Name))
		}
		if !availability.Served(spec) {
			continue
		}
		tool := mcpTool(spec, def.Options)
		run := def.Run
		if spec.Requires.Degrades() {
			run = requireBrowserSession(provider, spec.Name, run)
		}
		if spec.CacheReady {
			ms.cacheTools = append(ms.cacheTools, server.ServerTool{Tool: tool, Handler: run})
			continue
		}
		s.AddTool(tool, run)
	}
	ms.resources = families.resources
	return ms
}

// workspaceName is the workspace's subdomain in its Slack URL
// (https://acme.slack.com/ is "acme"), the host of the resource URIs.
func workspaceName(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	parts := strings.Split(u.Hostname(), ".")
	if len(parts) < 3 {
		return "", fmt.Errorf("invalid Slack URL: %q", rawURL)
	}
	return parts[0], nil
}

// mcpTool builds the advertised tool from its capability row. A read-only
// tool is never destructive and always idempotent.
func mcpTool(spec capability.Tool, options []mcp.ToolOption) mcp.Tool {
	options = append(options,
		mcp.WithTitleAnnotation(spec.Title),
		mcp.WithReadOnlyHintAnnotation(spec.ReadOnly),
		mcp.WithDestructiveHintAnnotation(spec.Destructive && !spec.ReadOnly),
		mcp.WithIdempotentHintAnnotation(spec.Idempotent || spec.ReadOnly),
		mcp.WithOpenWorldHintAnnotation(true),
	)
	return mcp.NewTool(spec.Name, options...)
}

// RegisterCacheDependentTools registers the tools and resources that read the
// users and channels caches. Called after cache warm-up completes; mcp-go
// sends notifications/tools/list_changed to connected clients.
func (s *MCPServer) RegisterCacheDependentTools() {
	s.cacheToolsOnce.Do(func() {
		s.server.AddTools(s.cacheTools...)
		s.server.AddResources(s.resources...)
		s.logger.Info("Cache-dependent tools and resources registered",
			zap.String("context", "console"),
		)
	})
}

func (s *MCPServer) startLogger() *zap.Logger {
	return s.logger.With(
		zap.String("version", version.Version),
		zap.String("build_time", version.BuildTime),
		zap.String("commit_hash", version.CommitHash),
	)
}

func (s *MCPServer) ServeSSE(addr string) *server.SSEServer {
	s.startLogger().Info("Creating SSE server",
		zap.String("context", "console"),
		zap.String("address", addr),
	)
	return server.NewSSEServer(s.server,
		server.WithBaseURL(fmt.Sprintf("http://%s", addr)),
		server.WithSSEContextFunc(auth.AuthFromRequest),
	)
}

func (s *MCPServer) ServeHTTP(addr string) *server.StreamableHTTPServer {
	s.startLogger().Info("Creating HTTP server",
		zap.String("context", "console"),
		zap.String("address", addr),
	)
	httpServer := &http.Server{ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second}
	transport := server.NewStreamableHTTPServer(s.server,
		server.WithStreamableHTTPServer(httpServer),
		server.WithEndpointPath("/mcp"),
		server.WithHTTPContextFunc(auth.AuthFromRequest),
	)
	mux := http.NewServeMux()
	mux.Handle("/mcp", auth.ProtectHTTP(transport, s.logger))
	httpServer.Handler = mux
	return transport
}

func (s *MCPServer) ServeStdio() error {
	s.startLogger().Info("Starting STDIO server")
	return stdioExitErr(s.logger, server.ServeStdio(s.server))
}

// stdioExitErr maps a signalled shutdown to a clean exit. mcp-go cancels its
// context on SIGTERM/SIGINT, so Listen returns context.Canceled every time
// Plug stops the server; reporting that as an error made main exit 1 through
// logger.Fatal and skip the provider's deferred Close.
func stdioExitErr(logger *zap.Logger, err error) error {
	if errors.Is(err, context.Canceled) {
		logger.Info("STDIO server stopped by signal")
		return nil
	}
	if err != nil {
		logger.Error("STDIO server error", zap.Error(err))
	}
	return err
}

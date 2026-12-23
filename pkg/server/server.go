package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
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
	access auth.Access
	logger *zap.Logger

	// cacheTools register once the users and channels caches are warm, with
	// the directory resources that read the same caches.
	cacheTools     []server.ServerTool
	resources      []server.ServerResource
	cacheToolsOnce sync.Once

	// running counts the tool calls being handled.
	running atomic.Int64
}

// LogParamsFromEnv reads SLACK_MCP_LOG_PARAMS: "debug" logs argument counts only.
func LogParamsFromEnv(getenv func(string) string) bool {
	return strings.EqualFold(getenv("SLACK_MCP_LOG_PARAMS"), "debug")
}

// NewMCPServer registers every enabled tool whose credential requirement the
// provider meets. Tools the capability table marks CacheReady wait for
// RegisterCacheDependentTools.
func NewMCPServer(provider *provider.ApiProvider, access auth.Access, logger *zap.Logger, enabledTools []string, settings handler.Settings, logParams bool) (*MCPServer, error) {
	ws, err := workspaceName(provider.WorkspaceURL())
	if err != nil {
		return nil, fmt.Errorf("parse workspace from URL: %w", err)
	}

	ms := &MCPServer{access: access, logger: logger}
	serverOpts := append([]server.ServerOption{
		server.WithLogging(),
		server.WithToolCapabilities(true),
		server.WithResourceCapabilities(false, true),
		server.WithCacheHints(0, mcp.CacheScopePrivate),
		server.WithToolHandlerMiddleware(ms.countRunning),
		server.WithResourceHandlerMiddleware(access.ResourceMiddleware(logger)),
	}, toolHandlerOptions(access, logger, logParams)...)
	s := server.NewMCPServer("Slack MCP Server", version.Version, serverOpts...)

	ms.server = s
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
	return ms, nil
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
		s.logger.Info("Cache-dependent tools and resources registered")
	})
}

func (s *MCPServer) startLogger() *zap.Logger {
	return s.logger.With(
		zap.String("version", version.Version),
		zap.String("build_time", version.BuildTime),
		zap.String("commit_hash", version.CommitHash),
	)
}

// sseServer waits for running tool calls before it shuts down: mcp-go closes
// the streams first, which cancels every call they carry. A streamable HTTP
// call needs no help, its request stays open until it ends.
type sseServer struct {
	*server.SSEServer
	running *atomic.Int64
}

func (s sseServer) Shutdown(ctx context.Context) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for s.running.Load() > 0 && ctx.Err() == nil {
		select {
		case <-tick.C:
		case <-ctx.Done():
		}
	}
	return s.SSEServer.Shutdown(ctx)
}

func (s *MCPServer) ServeSSE(addr string) NetworkServer {
	s.startLogger().Info("Creating SSE server", zap.String("address", addr))
	httpServer := newHTTPServer()
	transport := server.NewSSEServer(s.server,
		server.WithHTTPServer(httpServer),
		server.WithBaseURL(fmt.Sprintf("http://%s", addr)),
		server.WithSSEContextFunc(auth.AuthFromRequest),
	)
	guarded := s.access.ProtectHTTP(transport, s.logger)
	mux := http.NewServeMux()
	mux.Handle(transport.CompleteSsePath(), guarded)
	mux.Handle(transport.CompleteMessagePath(), guarded)
	httpServer.Handler = mux
	return sseServer{transport, &s.running}
}

func newHTTPServer() *http.Server {
	return &http.Server{ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second}
}

func (s *MCPServer) ServeHTTP(addr string) *server.StreamableHTTPServer {
	s.startLogger().Info("Creating HTTP server", zap.String("address", addr))
	httpServer := newHTTPServer()
	transport := server.NewStreamableHTTPServer(s.server,
		server.WithStreamableHTTPServer(httpServer),
		server.WithEndpointPath("/mcp"),
		server.WithHTTPContextFunc(auth.AuthFromRequest),
	)
	mux := http.NewServeMux()
	mux.Handle("/mcp", s.access.ProtectHTTP(transport, s.logger))
	httpServer.Handler = mux
	return transport
}

func (s *MCPServer) countRunning(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		s.running.Add(1)
		defer s.running.Add(-1)
		return next(ctx, request)
	}
}

// NetworkServer is what ServeSSE and ServeHTTP build.
type NetworkServer interface {
	Start(addr string) error
	Shutdown(ctx context.Context) error
}

// shutdownGrace bounds how long a stopping network server waits for the calls
// in flight.
const shutdownGrace = 5 * time.Second

// Listen serves srv on addr until it fails or ctx ends. Ending ctx is a clean
// stop: calls in flight get shutdownGrace to finish.
func (s *MCPServer) Listen(ctx context.Context, srv NetworkServer, addr string) error {
	failed := make(chan error, 1)
	go func() { failed <- srv.Start(addr) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	s.logger.Info("Server stopping")
	graceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(graceCtx); err != nil {
		s.logger.Warn("Server stopped with calls still running", zap.Error(err))
	}
	return nil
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
	return err
}

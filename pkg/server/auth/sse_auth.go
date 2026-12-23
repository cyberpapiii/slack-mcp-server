package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"
)

// The transports the server runs on. Only stdio skips authentication.
const (
	TransportStdio = "stdio"
	TransportSSE   = "sse"
	TransportHTTP  = "http"
)

type authKey struct{}

// Access decides who may call the server. The environment is read once, by
// AccessFromEnv; the middlewares and the HTTP endpoint share the result.
type Access struct {
	transport string
	apiKey    string
	// deprecatedKey is set when apiKey came from SLACK_MCP_SSE_API_KEY.
	deprecatedKey bool
	// allowUnauthenticated is SLACK_MCP_ALLOW_UNAUTHENTICATED=true, exact
	// match only (docs); do not widen to IsTruthy.
	allowUnauthenticated bool
}

func AccessFromEnv(transport string) Access {
	a := Access{
		transport:            transport,
		apiKey:               os.Getenv("SLACK_MCP_API_KEY"),
		allowUnauthenticated: os.Getenv("SLACK_MCP_ALLOW_UNAUTHENTICATED") == "true",
	}
	if a.apiKey == "" {
		a.apiKey = os.Getenv("SLACK_MCP_SSE_API_KEY")
		a.deprecatedKey = a.apiKey != ""
	}
	return a
}

// RequireAPIKeyOrOptOut returns an error if no API key is configured for a
// network transport and the operator has not explicitly opted out via
// SLACK_MCP_ALLOW_UNAUTHENTICATED=true.
func (a Access) RequireAPIKeyOrOptOut(logger *zap.Logger) error {
	if a.apiKey != "" {
		if a.deprecatedKey {
			logger.Warn("SLACK_MCP_SSE_API_KEY is deprecated, please use SLACK_MCP_API_KEY")
		}
		return nil
	}

	if a.allowUnauthenticated {
		logger.Warn("serving WITHOUT authentication: every client that can reach this server gets full Slack access")
		return nil
	}

	return errors.New("no API key configured: set SLACK_MCP_API_KEY (or deprecated SLACK_MCP_SSE_API_KEY), or explicitly opt out with SLACK_MCP_ALLOW_UNAUTHENTICATED=true")
}

func constantTimeEqualAPIKey(configured, provided string) bool {
	// Hash first so ConstantTimeCompare always runs on equal-length digests
	// (raw compare leaks length via early exit when sizes differ).
	sumA := sha256.Sum256([]byte(configured))
	sumB := sha256.Sum256([]byte(provided))
	return subtle.ConstantTimeCompare(sumA[:], sumB[:]) == 1
}

var errUnauthorized = errors.New("unauthorized")

// authenticate checks the token AuthFromRequest put in ctx.
func (a Access) authenticate(ctx context.Context, logger *zap.Logger) error {
	if a.apiKey == "" {
		if a.allowUnauthenticated {
			return nil
		}
		logger.Warn("No API key configured and unauthenticated access not opted in")
		return errUnauthorized
	}

	provided, _ := ctx.Value(authKey{}).(string)
	if provided == "" {
		logger.Warn("Missing auth token in context")
		return errUnauthorized
	}
	if !constantTimeEqualAPIKey(a.apiKey, strings.TrimPrefix(provided, "Bearer ")) {
		logger.Warn("Invalid auth token provided")
		return errUnauthorized
	}
	logger.Debug("Auth token validated successfully")
	return nil
}

// AuthFromRequest carries the request's Authorization header in ctx for the
// tool and resource middlewares to check.
func AuthFromRequest(ctx context.Context, r *http.Request) context.Context {
	return context.WithValue(ctx, authKey{}, r.Header.Get("Authorization"))
}

// ToolMiddleware checks the key before every tool call, except on stdio.
func (a Access) ToolMiddleware(logger *zap.Logger) server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		if a.transport == TransportStdio {
			return next
		}
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if err := a.authenticate(ctx, logger); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}
	}
}

// ResourceMiddleware checks the key before every resource read, except on stdio.
func (a Access) ResourceMiddleware(logger *zap.Logger) server.ResourceHandlerMiddleware {
	return func(next server.ResourceHandlerFunc) server.ResourceHandlerFunc {
		if a.transport == TransportStdio {
			return next
		}
		return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			if err := a.authenticate(ctx, logger); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}
	}
}

// ProtectHTTP guards discovery and session management as well as tool calls.
// This endpoint is for native agents. Browser origins have no allowlist.
func (a Access) ProtectHTTP(next http.Handler, logger *zap.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Origin")) != 0 {
			http.Error(w, "origin forbidden", http.StatusForbidden)
			return
		}
		if a.authenticate(AuthFromRequest(r.Context(), r), logger) != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="slack-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

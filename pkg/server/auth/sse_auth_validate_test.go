package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestUnitToolAccess(t *testing.T) {
	for _, tc := range []struct {
		name, transport, key, legacy, optOut, header string
		allow                                        bool
	}{
		{"fails closed", "http", "", "", "", "", false},
		{"explicit opt out", "http", "", "", "true", "", true},
		{"missing token", "http", "secret", "", "", "", false},
		{"bearer", "http", "secret", "", "", "Bearer secret", true},
		{"raw key", "http", "secret", "", "", "secret", true},
		{"short token", "sse", "secret", "", "", "Bearer secre", false},
		{"long token", "sse", "secret", "", "", "Bearer secrets", false},
		{"wrong token", "sse", "secret", "", "", "Bearer secred", false},
		{"key overrides opt out", "sse", "secret", "", "true", "", false},
		{"fallback", "sse", "", "old", "", "Bearer old", true},
		{"primary wins", "sse", "secret", "old", "", "Bearer old", false},
		{"stdio", "stdio", "secret", "", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SLACK_MCP_API_KEY", tc.key)
			t.Setenv("SLACK_MCP_SSE_API_KEY", tc.legacy)
			t.Setenv("SLACK_MCP_ALLOW_UNAUTHENTICATED", tc.optOut)
			called := false
			guarded := AccessFromEnv(tc.transport).ToolMiddleware(zap.NewNop())(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				called = true
				return nil, nil
			})
			_, err := guarded(withToken(tc.header), mcp.CallToolRequest{})
			assert.Equal(t, tc.allow, called)
			if tc.allow {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, "unauthorized")
			}
		})
	}
}

func TestUnitFailedAuthLogsOnce(t *testing.T) {
	t.Setenv("SLACK_MCP_API_KEY", "")
	t.Setenv("SLACK_MCP_SSE_API_KEY", "my-secret")
	t.Setenv("SLACK_MCP_ALLOW_UNAUTHENTICATED", "")

	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)

	next := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) { return nil, nil }
	ctx := withToken("Bearer wrong")
	_, err := AccessFromEnv("sse").ToolMiddleware(logger)(next)(ctx, mcp.CallToolRequest{})
	require.EqualError(t, err, "unauthorized")

	var warns, errs int
	for _, e := range logs.All() {
		switch e.Level {
		case zapcore.WarnLevel:
			warns++
		case zapcore.ErrorLevel:
			errs++
		}
	}
	require.Equal(t, 1, warns, "one warn naming the reason: %v", logs.All())
	assert.Equal(t, 0, errs, "a client's bad token is not a server error")
	assert.Equal(t, "Invalid auth token provided", logs.FilterLevelExact(zapcore.WarnLevel).All()[0].Message, "the deprecated-key warning stays at startup, not per request")
}

// The HTTP endpoint checks the key itself, before discovery and sessions.
func TestUnitHTTPEndpointAccess(t *testing.T) {
	for _, tc := range []struct {
		name, key, optOut, header, origin string
		want                              int
	}{
		{"no key configured", "", "", "", "", http.StatusUnauthorized},
		{"explicit opt out", "", "true", "", "", http.StatusOK},
		{"missing token", "secret", "", "", "", http.StatusUnauthorized},
		{"wrong token", "secret", "", "Bearer wrong", "", http.StatusUnauthorized},
		{"bearer", "secret", "", "Bearer secret", "", http.StatusOK},
		{"browser origin with the key", "secret", "", "Bearer secret", "https://example.invalid", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SLACK_MCP_API_KEY", tc.key)
			t.Setenv("SLACK_MCP_SSE_API_KEY", "")
			t.Setenv("SLACK_MCP_ALLOW_UNAUTHENTICATED", tc.optOut)
			guarded := AccessFromEnv(TransportHTTP).ProtectHTTP(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), zap.NewNop())
			request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			if tc.header != "" {
				request.Header.Set("Authorization", tc.header)
			}
			if tc.origin != "" {
				request.Header.Set("Origin", tc.origin)
			}
			response := httptest.NewRecorder()
			guarded.ServeHTTP(response, request)
			assert.Equal(t, tc.want, response.Code)
			if tc.want == http.StatusUnauthorized {
				assert.Contains(t, response.Header().Get("WWW-Authenticate"), "Bearer")
			}
		})
	}
}

func withToken(header string) context.Context {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("Authorization", header)
	return AuthFromRequest(req.Context(), req)
}

func TestUnitAccessReadsTheKeyOnce(t *testing.T) {
	t.Setenv("SLACK_MCP_API_KEY", "my-secret")
	t.Setenv("SLACK_MCP_ALLOW_UNAUTHENTICATED", "")
	next := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) { return nil, nil }
	guarded := AccessFromEnv("http").ToolMiddleware(zap.NewNop())(next)

	t.Setenv("SLACK_MCP_API_KEY", "changed")
	_, err := guarded(withToken("Bearer my-secret"), mcp.CallToolRequest{})
	require.NoError(t, err)
}

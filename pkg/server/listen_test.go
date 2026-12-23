package server

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/server/auth"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().String()
}

// An sse server guards its stream and its message endpoint as the http one
// does, and stops cleanly with a client still attached.
func TestUnitSSEIsGuardedAndStopsCleanly(t *testing.T) {
	t.Setenv("SLACK_MCP_API_KEY", "fixture-key")
	s := newDemoServer(t, []string{capability.SlackAuthStatus})
	s.access = auth.AccessFromEnv(auth.TransportSSE)
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- s.Listen(ctx, s.ServeSSE(addr), addr) }()

	send := func(method, path, key, origin string) *http.Response {
		req, err := http.NewRequest(method, "http://"+addr+path, nil)
		require.NoError(t, err)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { response.Body.Close() })
		return response
	}
	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			conn.Close()
		}
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)

	assert.Equal(t, http.StatusUnauthorized, send(http.MethodGet, "/sse", "", "").StatusCode)
	assert.Equal(t, http.StatusUnauthorized, send(http.MethodPost, "/message?sessionId=x", "wrong", "").StatusCode)
	assert.Equal(t, http.StatusForbidden, send(http.MethodGet, "/sse", "fixture-key", "https://example.invalid").StatusCode)

	stream := send(http.MethodGet, "/sse", "fixture-key", "")
	require.Equal(t, http.StatusOK, stream.StatusCode)
	line, err := bufio.NewReader(stream.Body).ReadString('\n')
	require.NoError(t, err)
	assert.Contains(t, line, "endpoint", "the guard passes the stream through as it is written")

	cancel()
	select {
	case err := <-stopped:
		assert.NoError(t, err)
	case <-time.After(shutdownGrace):
		t.Fatal("an open stream held the shutdown")
	}
}

func TestUnitListenReportsAnAddressInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	s := newDemoServer(t, []string{capability.SlackAuthStatus})
	assert.Error(t, s.Listen(t.Context(), s.ServeSSE(l.Addr().String()), l.Addr().String()))
}

// mcp-go cancels an sse call when its stream closes. A stop during a post must
// not leave the message sent and its caller told nothing.
func TestUnitSSEShutdownWaitsForARunningCall(t *testing.T) {
	s := newDemoServer(t, nil)
	started, release := make(chan struct{}), make(chan struct{})
	s.server.AddTool(mcp.NewTool("slow"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(started)
		<-release
		return mcp.NewToolResultText("done"), nil
	})
	go s.server.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`))
	<-started

	stopped := make(chan error, 1)
	go func() { stopped <- s.ServeSSE("127.0.0.1:0").Shutdown(t.Context()) }()
	select {
	case <-stopped:
		t.Fatal("stopped with a call running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	assert.NoError(t, <-stopped)
}

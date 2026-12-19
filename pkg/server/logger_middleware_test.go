package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/handler"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func runLoggerMiddleware(t *testing.T, logParams bool) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.InfoLevel)
	handler := buildLoggerMiddleware(zap.New(core), logParams)(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	req := mcp.CallToolRequest{}
	req.Params.Name = "conversations_replies"
	_, err := handler(context.Background(), req)
	assert.NoError(t, err)
	return logs
}

// One Info line per call: "Request finished" carries the tool, duration and
// error flag, so a separate "Request received" line only doubles the volume.
func TestUnitLoggerMiddlewareOneInfoLinePerCall(t *testing.T) {
	logs := runLoggerMiddleware(t, false)
	if assert.Equal(t, 1, logs.Len()) {
		entry := logs.All()[0]
		assert.Equal(t, "Request finished", entry.Message)
		assert.EqualValues(t, 2, entry.ContextMap()["content_bytes"])
		assert.Equal(t, "conversations_replies", entry.ContextMap()["tool"])
	}
}

func TestUnitLoggerMiddlewareNeverLogsArguments(t *testing.T) {
	logs := runLoggerMiddleware(t, true)
	received := logs.FilterMessage("Request received").All()
	if assert.Len(t, received, 1) {
		assert.NotContains(t, received[0].ContextMap(), "params")
		assert.Contains(t, received[0].ContextMap(), "argument_count")
	}
}

// A failed call's code rides on its one Info line, so the log shows why a
// call failed without a second line per failure.
func TestUnitLoggerMiddlewareRecordsTheErrorCode(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	h := buildLoggerMiddleware(zap.New(core), false)(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return handler.NewTypedErrorResult(&handler.ToolError{Code: "channel_not_found", Message: "no such channel"}), nil
	})
	req := mcp.CallToolRequest{}
	req.Params.Name = "conversations_history"
	_, err := h(context.Background(), req)
	assert.NoError(t, err)
	if assert.Equal(t, 1, logs.Len()) {
		fields := logs.All()[0].ContextMap()
		assert.Equal(t, true, fields["is_error"])
		assert.Equal(t, "channel_not_found", fields["error_code"])
	}
}

// A call the client cancelled is not a server problem.
func TestUnitErrorRecoveryMiddlewareKeepsCancellationOutOfTheLog(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	h := buildErrorRecoveryMiddleware(zap.New(core))(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, fmt.Errorf("fetch history: %w", context.Canceled)
	})
	res, err := h(context.Background(), mcp.CallToolRequest{})
	assert.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Equal(t, 0, logs.Len())
}

func TestAmbiguousWriteOutcomes(t *testing.T) {
	for _, tc := range []struct{ tool, action, want string }{
		{"messages_delete", "prepare", "network_error"},
		{"messages_delete", "execute", "outcome_unknown"},
		{"conversations_add_message", "prepare", "outcome_unknown"},
		{"channels_list", "", "network_error"},
	} {
		var req mcp.CallToolRequest
		req.Params.Name = tc.tool
		req.Params.Arguments = map[string]any{"action": tc.action}
		run := buildErrorRecoveryMiddleware(zap.NewNop())(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return nil, context.DeadlineExceeded
		})
		result, err := run(t.Context(), req)
		assert.NoError(t, err)
		assert.Equal(t, tc.want, handler.ErrorCode(result), tc.tool)
	}
}

package server

import (
	"context"
	"errors"
	"github.com/korotovsky/slack-mcp-server/pkg/telemetry"
	"strings"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/handler"
	"github.com/korotovsky/slack-mcp-server/pkg/server/auth"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"
)

// toolHandlerOptions is the middleware stack every tool call runs through.
// mcp-go wraps middlewares in reverse registration order. Auth stays outermost
// so API-key failures remain protocol errors; WithRecovery sits innermost so a
// panic becomes an error that errorRecovery turns into an isError tool result
// instead of a JSON-RPC -32603.
func toolHandlerOptions(transport string, logger *zap.Logger, logParams bool) []server.ServerOption {
	return []server.ServerOption{
		server.WithToolHandlerMiddleware(auth.BuildMiddleware(transport, logger)),
		server.WithToolHandlerMiddleware(buildLoggerMiddleware(logger, logParams)),
		server.WithToolHandlerMiddleware(buildErrorRecoveryMiddleware(logger)),
		server.WithRecovery(),
	}
}

// buildErrorRecoveryMiddleware converts tool handler errors into MCP tool results
// with isError=true, allowing LLMs to see the error and retry with different parameters.
// Without this, errors become JSON-RPC -32603 protocol errors that crash MCP clients.
func buildErrorRecoveryMiddleware(logger *zap.Logger) server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			res, err := next(ctx, req)
			if err != nil {
				// A read-only tool cannot have changed Slack state, so its
				// failures are safe to retry; a write's may not be.
				meta, _ := capability.Lookup(req.Params.Name)
				mutation := !meta.ReadOnly
				// Only these handlers validate action before dispatch. An arbitrary
				// action on another write must never make a retry look safe.
				switch req.Params.Name {
				case capability.ChannelsArchive, capability.ScheduledMessageCancel, capability.DraftsDelete, capability.MessagesDelete, capability.ListsItemDelete:
					mutation = strings.TrimSpace(req.GetString("action", "")) != "prepare"
				}
				err = handler.TypeError(err, mutation)
				// A *handler.ToolError is an expected, typed outcome (bad
				// arguments, permission, rate limit, cancellation); anything
				// else is a defect worth a warning. "Request finished" carries
				// the code either way.
				var typed *handler.ToolError
				level := logger.Warn
				if errors.As(err, &typed) {
					level = logger.Debug
				}
				level("Tool call returned error, converting to isError tool result",
					zap.String("tool", req.Params.Name),
					zap.Bool("typed", typed != nil),
				)
				return handler.NewTypedErrorResult(err), nil
			}
			return res, nil
		}
	}
}

func buildLoggerMiddleware(logger *zap.Logger, logParams bool) server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			ctx, stats := telemetry.Start(ctx)
			if logParams {
				logger.Info("Request received", zap.String("tool", req.Params.Name), zap.Int("argument_count", len(req.GetArguments())))
			} else {
				logger.Debug("Request received", zap.String("tool", req.Params.Name))
			}

			startTime := time.Now()
			res, err := next(ctx, req)

			size := 0
			if res != nil {
				for _, block := range res.Content {
					switch v := block.(type) {
					case mcp.TextContent:
						size += len(v.Text)
					case mcp.ImageContent:
						size += len(v.Data)
					}
				}
			}
			fields := []zap.Field{
				zap.Int("content_bytes", size), zap.Int64("paced_attempts", stats.Attempts.Load()), zap.Int64("retries", stats.Retries.Load()), zap.Int64("joined", stats.Joined.Load()), zap.Duration("queue_wait", time.Duration(stats.WaitNS.Load())),
				zap.String("tool", req.Params.Name),
				zap.Duration("duration", time.Since(startTime)),
				zap.Bool("is_error", err != nil || (res != nil && res.IsError)),
			}
			if code := handler.ErrorCode(res); code != "" {
				fields = append(fields, zap.String("error_code", code))
			}
			logger.Info("Request finished", fields...)
			return res, err
		}
	}
}

package handler

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestUnitSearchSortValidation(t *testing.T) {
	ch := &ConversationsHandler{logger: zap.NewNop()}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"search_query": "hello", "sort": "bogus"}
	_, err := ch.parseParamsToolSearch(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sort")
}

// Search schema DefaultNumber(100) / 1..100 range: parser must default and clamp to match.
func TestUnitParseParamsToolSearchLimit(t *testing.T) {
	ch := &ConversationsHandler{logger: zap.NewNop()}

	tests := []struct {
		name string
		args map[string]any
		want int
	}{
		{"absent limit uses schema default", map[string]any{"search_query": "hello"}, 100},
		{"explicit zero uses schema default", map[string]any{"search_query": "hello", "limit": 0}, 100},
		{"negative uses schema default", map[string]any{"search_query": "hello", "limit": -5}, 100},
		{"above max clamps to 100", map[string]any{"search_query": "hello", "limit": 500}, 100},
		{"in-range value passes through", map[string]any{"search_query": "hello", "limit": 50}, 50},
		{"max value passes through", map[string]any{"search_query": "hello", "limit": 100}, 100},
		{"json float encoding clamps too", map[string]any{"search_query": "hello", "limit": float64(500)}, 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := mcp.CallToolRequest{}
			req.Params.Arguments = tt.args

			params, err := ch.parseParamsToolSearch(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, tt.want, params.limit)
		})
	}
}

func TestUnitHistoryCursorOverridesLimit(t *testing.T) {
	tests := []struct {
		name       string
		args       map[string]any
		wantLimit  int
		wantWindow bool
	}{
		{
			name:       "duration limit with cursor is ignored",
			args:       map[string]any{"channel_id": "C1234567890", "limit": "1d", "cursor": "abc"},
			wantLimit:  0,
			wantWindow: false,
		},
		{
			name:       "duration limit without cursor sets the window",
			args:       map[string]any{"channel_id": "C1234567890", "limit": "1d"},
			wantLimit:  100,
			wantWindow: true,
		},
		{
			name:       "numeric limit with cursor is ignored (existing behavior)",
			args:       map[string]any{"channel_id": "C1234567890", "limit": "50", "cursor": "abc"},
			wantLimit:  0,
			wantWindow: false,
		},
		{
			name:       "numeric limit without cursor is honored",
			args:       map[string]any{"channel_id": "C1234567890", "limit": "50"},
			wantLimit:  50,
			wantWindow: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := mcp.CallToolRequest{}
			req.Params.Arguments = tt.args

			var params *slack.GetConversationHistoryParameters
			api := &fakeSlack{history: func(p *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error) {
				params = p
				return &slack.GetConversationHistoryResponse{}, nil
			}}
			ch := NewConversationsHandler(api, api.pipeline(), zap.NewNop(), Settings{}, Availability{})
			_, err := ch.ConversationsHistoryHandler(context.Background(), req)
			require.NoError(t, err)
			require.NotNil(t, params)
			assert.Equal(t, req.GetString("cursor", ""), params.Cursor)
			assert.Equal(t, tt.wantLimit, params.Limit)
			if tt.wantWindow {
				assert.NotEmpty(t, params.Oldest)
				assert.NotEmpty(t, params.Latest)
			} else {
				assert.Empty(t, params.Oldest)
				assert.Empty(t, params.Latest)
			}
		})
	}
}

func TestUnitConversationsGetMessageParamValidation(t *testing.T) {
	ch := &ConversationsHandler{logger: zap.NewNop()}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"timestamp": "1234567890.123456"}
	_, err := ch.ConversationsGetMessageHandler(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "channel_id")
	req = mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"channel_id": "C0123456789"}
	_, err = ch.ConversationsGetMessageHandler(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timestamp")
	req = mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"channel_id": "C0123456789", "timestamp": "1234567890.123456", "detail": "bogus"}
	_, err = ch.ConversationsGetMessageHandler(context.Background(), req)
	require.Error(t, err)
}

// get_message and reactions_get answer a missing message the same way.
func TestUnitMissingMessageIsNotFound(t *testing.T) {
	slackFake := &fakeSlack{}
	ch := NewConversationsHandler(slackFake, slackFake.pipeline(), zap.NewNop(), Settings{}, Availability{})
	for name, run := range map[string]func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error){
		"get_message":   ch.ConversationsGetMessageHandler,
		"reactions_get": ch.ReactionsGetHandler,
	} {
		_, err := run(context.Background(), toolRequest(map[string]any{"channel_id": "C0123456789", "timestamp": "1234567890.123456"}))
		var typed *ToolError
		require.ErrorAs(t, err, &typed, name)
		assert.Equal(t, "not_found", typed.Code, name)
		assert.Contains(t, typed.Message, "no message at timestamp 1234567890.123456", name)
	}
}

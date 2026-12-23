package handler

import (
	"context"
	"testing"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestUnitParseChoicesRejectsUnknownValues(t *testing.T) {
	allowed := []string{"im", "mpim", "public_channel"}
	got, err := parseChoices("channel_types", " im, public_channel,im,", allowed, []string{"mpim"})
	require.NoError(t, err)
	assert.Equal(t, []string{"im", "public_channel"}, got)

	got, err = parseChoices("channel_types", "", allowed, []string{"mpim"})
	require.NoError(t, err)
	assert.Equal(t, []string{"mpim"}, got)

	_, err = parseChoices("channel_types", "im,channels", allowed, nil)
	var typed *ToolError
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, "invalid_arguments", typed.Code)
	assert.Contains(t, typed.Message, `"channels"`)

	one, err := parseChoice("sort", "", []string{"popularity"}, "popularity")
	require.NoError(t, err)
	assert.Equal(t, "popularity", one)
	_, err = parseChoice("sort", "name", []string{"popularity"}, "popularity")
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, "invalid_arguments", typed.Code)
}

func TestUnitSignpostFileParam(t *testing.T) {
	tests := []struct {
		name      string
		args      map[string]any
		signposts bool
	}{
		{"plain text message passes", map[string]any{"channel_id": "C1", "text": "hi"}, false},
		{"payload is not file-shaped", map[string]any{"channel_id": "C1", "payload": "hi"}, false},
		{"blocks pass", map[string]any{"channel_id": "C1", "blocks": "[]"}, false},
		{"unknown non-file param is left alone", map[string]any{"channel_id": "C1", "reply_broadcast": true}, false},
		{"file_path", map[string]any{"channel_id": "C1", "file_path": "/tmp/a.png"}, true},
		{"files", map[string]any{"channel_id": "C1", "files": []any{"F1"}}, true},
		{"attachments", map[string]any{"channel_id": "C1", "attachments": "[]"}, true},
		{"attachment_ids", map[string]any{"channel_id": "C1", "attachment_ids": "F1"}, true},
		{"upload", map[string]any{"channel_id": "C1", "upload": "x"}, true},
		{"image_url", map[string]any{"channel_id": "C1", "image_url": "http://x"}, true},
		{"screenshot", map[string]any{"channel_id": "C1", "screenshot": "x"}, true},
		{"mixed case is matched", map[string]any{"channel_id": "C1", "FilePath": "/tmp/a.png"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := mcp.CallToolRequest{}
			req.Params.Arguments = tt.args

			err := signpostFileParam(req, servedTools(capability.FilesUpload))
			if !tt.signposts {
				assert.Nil(t, err)
				return
			}
			require.NotNil(t, err)
			assert.Equal(t, "invalid_arguments", err.Code)
			assert.Contains(t, err.Message, "files_upload", "the error must name the tool, it is the only pointer a deferred-tool client gets")
			assert.Contains(t, err.Message, "initial_comment")

			unserved := signpostFileParam(req, servedTools())
			require.NotNil(t, unserved)
			assert.NotContains(t, unserved.Message, "files_upload", "a server without files_upload must not point at it")
		})
	}
}

func TestUnitDecodeArgumentsRejectsUnknownFieldsAsInvalidArguments(t *testing.T) {
	var out struct {
		Name string `json:"name"`
	}
	err := decodeArguments(toolRequest(map[string]any{"nmae": "x"}), &out)
	var typed *ToolError
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, "invalid_arguments", typed.Code)
	assert.Contains(t, typed.Message, "nmae")
}

func TestUnitUnixSecondsRefusesWhatIsNotATime(t *testing.T) {
	for _, value := range []any{"tomorrow", "", "2026-01-01", 1.5, -1.0, true, 1772521200000.0} {
		_, _, err := unixSeconds(toolRequest(map[string]any{"date_due": value}), "date_due")
		var typed *ToolError
		require.ErrorAs(t, err, &typed, "%v", value)
		assert.Equal(t, codeInvalidArguments, typed.Code)
	}
	for value, want := range map[any]int64{0.0: 0, "0": 0, 1772521200.0: 1772521200, "1772521200": 1772521200} {
		got, provided, err := unixSeconds(toolRequest(map[string]any{"date_due": value}), "date_due")
		require.NoError(t, err, "%v", value)
		assert.True(t, provided)
		assert.Equal(t, want, got)
	}
	_, provided, err := unixSeconds(toolRequest(map[string]any{}), "date_due")
	require.NoError(t, err)
	assert.False(t, provided)
}

// Every tool that takes a message timestamp refuses a malformed one before it
// reaches Slack: the handlers here have no API behind them.
func TestUnitToolsRefuseAMalformedTimestamp(t *testing.T) {
	pipeline := (&fakeSlack{}).pipeline()
	history := NewHistoryHandler(nil, pipeline, zap.NewNop(), Settings{})
	membership := NewMembershipHandler(nil, pipeline, zap.NewNop())
	reactions := &ReactionsHandler{messages: pipeline}
	saved := NewSavedHandler(nil, pipeline, zap.NewNop(), Settings{})
	files := &MessageFilesHandler{logger: zap.NewNop()}
	drafts := &DraftsHandler{}
	posting := NewPostingHandler(nil, pipeline, zap.NewNop(), Settings{})
	for name, tc := range map[string]struct {
		run func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
		arg string
	}{
		"conversations_get_message": {history.ConversationsGetMessageHandler, "timestamp"},
		"conversations_replies":     {history.ConversationsRepliesHandler, "thread_ts"},
		"conversations_mark":        {membership.ConversationsMarkHandler, "timestamp"},
		"reactions_get":             {reactions.ReactionsGetHandler, "timestamp"},
		"pins_add":                  {reactions.PinsAddHandler, "timestamp"},
		"saved_add":                 {saved.SavedAddHandler, "timestamp"},
		"saved_update":              {saved.SavedUpdateHandler, "timestamp"},
		"saved_delete":              {saved.SavedDeleteHandler, "timestamp"},
		"messages_update":           {files.MessagesUpdate, "timestamp"},
		"messages_delete":           {files.MessagesDelete, "timestamp"},
		"drafts_create":             {drafts.Create, "thread_ts"},
		"conversations_add_message": {posting.ConversationsAddMessageHandler, "thread_ts"},
		"files_upload":              {files.FilesUpload, "thread_ts"},
		"messages_schedule":         {files.MessagesSchedule, "thread_ts"},
	} {
		args := map[string]any{"channel_id": "C1234567890", tc.arg: "1712345678"}
		switch name {
		case "messages_update", "drafts_create", "conversations_add_message":
			args["text"] = "hi"
		case "files_upload":
			args["filename"], args["content"] = "a.txt", "hi"
		case "messages_schedule":
			args["text"], args["post_at"] = "hi", time.Now().Add(time.Hour).Format(time.RFC3339)
		}
		_, err := tc.run(t.Context(), toolRequest(args))
		assert.EqualError(t, err, tc.arg+" must be a Slack timestamp in format 1234567890.123456", name)

		// Read as absent, a number would post outside the thread or mark the
		// whole channel read.
		args[tc.arg] = 1712345678.000001
		_, err = tc.run(t.Context(), toolRequest(args))
		assert.ErrorContains(t, err, tc.arg, name)
	}
	_, err := history.ConversationsRepliesHandler(t.Context(), toolRequest(map[string]any{"channel_id": "C1234567890"}))
	assert.EqualError(t, err, "thread_ts is required")
}

package handler

import (
	"context"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeCanvasAPI struct {
	created provider.CanvasCreateRequest
	updated provider.CanvasUpdateRequest
	doc     provider.CanvasDocument
	err     error
}

func (f *fakeCanvasAPI) CreateCanvas(_ context.Context, request provider.CanvasCreateRequest) (string, error) {
	f.created = request
	return "F1", f.err
}
func (f *fakeCanvasAPI) ReadCanvas(context.Context, provider.CanvasReadRequest) (provider.CanvasDocument, error) {
	return f.doc, f.err
}
func (f *fakeCanvasAPI) UpdateCanvas(_ context.Context, request provider.CanvasUpdateRequest) error {
	f.updated = request
	return f.err
}

func TestCanvasHandlersValidateAndReturnPartialRead(t *testing.T) {
	api := &fakeCanvasAPI{doc: provider.CanvasDocument{CanvasID: "F1", Preview: "preview", Limitation: "metadata only"}}
	handler := NewCanvasHandler(api)

	created, err := served(handler.Create(context.Background(), toolRequest(map[string]any{"title": "Plan", "markdown": "# Plan"})))
	require.NoError(t, err)
	assert.False(t, created.IsError)
	assert.Equal(t, provider.CanvasCreateRequest{Title: "Plan", Markdown: "# Plan"}, api.created)
	assert.Equal(t, "F1", created.StructuredContent.(ToolResult[CanvasMutationData]).Data.CanvasID)

	read, err := served(handler.Read(context.Background(), toolRequest(map[string]any{"canvas_id": "F1"})))
	require.NoError(t, err)
	readResult := read.StructuredContent.(ToolResult[provider.CanvasDocument])
	assert.True(t, readResult.Meta.Partial)
	assert.Equal(t, "metadata only", readResult.Meta.PartialReason)

	replaced, err := served(handler.Update(context.Background(), toolRequest(map[string]any{"canvas_id": "F1", "changes": []any{map[string]any{"operation": "replace", "markdown": "x"}}})))
	require.NoError(t, err)
	assert.False(t, replaced.IsError)
	assert.Equal(t, provider.CanvasUpdateRequest{CanvasID: "F1", Changes: []provider.CanvasChange{{Operation: "replace", Markdown: "x"}}}, api.updated)

	invalid, err := served(handler.Update(context.Background(), toolRequest(map[string]any{"canvas_id": "F1", "changes": []any{map[string]any{"operation": "insert_before", "markdown": "x"}}})))
	require.NoError(t, err)
	assert.True(t, invalid.IsError)
	assert.Equal(t, "invalid_arguments", invalid.StructuredContent.(ToolResult[struct{}]).Error.Code)
}

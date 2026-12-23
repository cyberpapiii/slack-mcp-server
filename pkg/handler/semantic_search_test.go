package handler

import (
	"context"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSemanticAPI struct {
	request provider.SemanticSearchRequest
	items   []provider.SemanticSearchItem
}

func (f *fakeSemanticAPI) SearchSemantic(_ context.Context, request provider.SemanticSearchRequest) (provider.SemanticSearchPage, error) {
	f.request = request
	return provider.SemanticSearchPage{Items: f.items, NextCursor: "next"}, nil
}

func TestSemanticSearchHandlerSupportsMessageAndFileFilters(t *testing.T) {
	api := &fakeSemanticAPI{items: []provider.SemanticSearchItem{
		{Kind: "message", AuthorUserID: "U1", ChannelID: "C1", MessageTS: "1723456789.000200", Content: "launch plan draft"},
		{Kind: "file", AuthorUserID: "U2", FileID: "F1", Title: "Launch plan", FileType: "canvas", Content: "plan, v2"},
	}}
	handler := NewSemanticSearchHandler(api, mapLabels{channels: map[string]string{"C1": "#launch"}})
	result, err := served(handler.Search(context.Background(), toolRequest(map[string]any{"query": "launch plan", "content_types": []any{"messages", "files"}})))
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Equal(t, 20, api.request.Limit)
	assert.Nil(t, result.StructuredContent)
	assert.Equal(t, "#channels: C1=#launch\n#next_cursor: next\n"+
		"Type,UserID,Channel,Text,Time,MsgID,FileID,Title,FileType\n"+
		"message,U1,C1,launch plan draft,2024-08-12T09:59:49Z,1723456789.000200,,,\n"+
		"file,U2,,\"plan, v2\",,,F1,Launch plan,canvas\n", ResultText(result))

	invalid, err := served(handler.Search(context.Background(), toolRequest(map[string]any{"query": "x", "content_types": []any{"canvases"}})))
	require.NoError(t, err)
	assert.True(t, invalid.IsError)
}

func TestSemanticSearchMessagesOnlyUsesHistoryShapedColumns(t *testing.T) {
	api := &fakeSemanticAPI{items: []provider.SemanticSearchItem{
		{Kind: "message", AuthorUserID: "U1", ChannelID: "C1", MessageTS: "1723456789.000200", Content: "match"},
	}}
	handler := NewSemanticSearchHandler(api, mapLabels{})
	result, err := served(handler.Search(context.Background(), toolRequest(map[string]any{"query": "match", "content_types": []any{"messages"}})))
	require.NoError(t, err)
	assert.Nil(t, result.StructuredContent)
	assert.Equal(t, "#next_cursor: next\nUserID,Channel,Text,Time,MsgID\nU1,C1,match,2024-08-12T09:59:49Z,1723456789.000200\n", ResultText(result))
}

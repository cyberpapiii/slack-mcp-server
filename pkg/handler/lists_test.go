package handler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/approval"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeListsAPI struct {
	item        provider.ListItem
	page        provider.ListItemsPage
	getItemErr  error
	deleteErr   error
	deleteCalls int
	createCalls int
}

func (f *fakeListsAPI) CreateList(_ context.Context, request provider.CreateListRequest) (string, provider.ListMetadata, error) {
	f.createCalls++
	return "F1", provider.ListMetadata{ID: "F1", Name: request.Name}, nil
}
func (f *fakeListsAPI) UpdateList(context.Context, provider.UpdateListRequest) error { return nil }
func (f *fakeListsAPI) CreateItem(_ context.Context, request provider.CreateListItemRequest) (provider.ListItem, error) {
	return provider.ListItem{ID: "Rec1", ListID: request.ListID, Fields: request.InitialFields}, nil
}
func (f *fakeListsAPI) UpdateItems(context.Context, provider.UpdateListItemsRequest) error {
	return nil
}
func (f *fakeListsAPI) GetItem(context.Context, string, string) (provider.ListItem, error) {
	return f.item, f.getItemErr
}
func (f *fakeListsAPI) ListItems(context.Context, provider.ListItemsRequest) (provider.ListItemsPage, error) {
	return f.page, nil
}
func (f *fakeListsAPI) DeleteItem(context.Context, string, string) error {
	f.deleteCalls++
	return f.deleteErr
}

func TestUnitListsHandlerReturnsTypedPagination(t *testing.T) {
	api := &fakeListsAPI{page: provider.ListItemsPage{
		Items:      []provider.ListItem{{ID: "Rec1", ListID: "F1", Fields: []provider.ListFieldValue{}}},
		NextCursor: "next",
	}}
	handler := NewListsHandler(api, userIdentity)
	result, err := served(handler.ListItems(context.Background(), toolRequest(map[string]any{"list_id": "F1", "limit": 25})))
	require.NoError(t, err)
	structured, ok := result.StructuredContent.(ToolResult[provider.ListItemsPage])
	require.True(t, ok)
	require.NotNil(t, structured.Data)
	assert.Equal(t, "next", structured.Meta.NextCursor)
	assert.Equal(t, "Rec1", structured.Data.Items[0].ID)
	fallback := ResultText(result)
	assert.Contains(t, fallback, `"id":"Rec1"`)
	assert.Contains(t, fallback, `"list_id":"F1"`)
	assert.Contains(t, fallback, `"next_cursor":"next"`)
}

func TestUnitListsDeleteRequiresFreshExactPreview(t *testing.T) {
	item := provider.ListItem{
		ID: "Rec1", ListID: "F1", UpdatedTimestamp: "100.1",
		Fields: []provider.ListFieldValue{{ColumnID: "Col1", Text: "Before"}},
	}
	api := &fakeListsAPI{item: item}
	handler := NewListsHandler(api, userIdentity)

	prepared, err := served(handler.DeleteItem(context.Background(), toolRequest(map[string]any{"action": "prepare", "list_id": "F1", "item_id": "Rec1"})))
	require.NoError(t, err)
	preparedResult := prepared.StructuredContent.(ToolResult[ListItemDeleteData])
	require.NotNil(t, preparedResult.Data)
	assert.Equal(t, "Before", preparedResult.Data.Item.Fields[0].Text)

	executed, err := served(handler.DeleteItem(context.Background(), toolRequest(map[string]any{"action": "execute", "approval_token": preparedResult.Data.ApprovalToken, "list_id": "F1", "item_id": "Rec1"})))
	require.NoError(t, err)
	assert.False(t, executed.IsError)
	assert.Equal(t, 1, api.deleteCalls)

	replayed, err := served(handler.DeleteItem(context.Background(), toolRequest(map[string]any{"action": "execute", "approval_token": preparedResult.Data.ApprovalToken, "list_id": "F1", "item_id": "Rec1"})))
	require.NoError(t, err)
	assert.True(t, replayed.IsError)
	assert.Equal(t, 1, api.deleteCalls)
}

func TestUnitListsDeleteRejectsChangedOrExpiredStateWithoutMutation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		item := provider.ListItem{ID: "Rec1", ListID: "F1", UpdatedTimestamp: "100.1", Fields: []provider.ListFieldValue{{ColumnID: "Col1", Text: "Before"}}}
		api := &fakeListsAPI{item: item}
		handler := NewListsHandler(api, userIdentity)
		prepared, err := handler.DeleteItem(context.Background(), toolRequest(map[string]any{"action": "prepare", "list_id": "F1", "item_id": "Rec1"}))
		require.NoError(t, err)
		token := prepared.StructuredContent.(ToolResult[ListItemDeleteData]).Data.ApprovalToken
		api.item.Fields[0].Text = "Changed"
		conflict, err := served(handler.DeleteItem(context.Background(), toolRequest(map[string]any{"action": "execute", "approval_token": token, "list_id": "F1", "item_id": "Rec1"})))
		require.NoError(t, err)
		assert.True(t, conflict.IsError)
		assert.Contains(t, ResultText(conflict), "does not match")
		assert.Zero(t, api.deleteCalls)

		api.item.Fields[0].Text = "Before"
		prepared, err = handler.DeleteItem(context.Background(), toolRequest(map[string]any{"action": "prepare", "list_id": "F1", "item_id": "Rec1"}))
		require.NoError(t, err)
		token = prepared.StructuredContent.(ToolResult[ListItemDeleteData]).Data.ApprovalToken
		time.Sleep(approval.TTL)
		expired, err := served(handler.DeleteItem(context.Background(), toolRequest(map[string]any{"action": "execute", "approval_token": token, "list_id": "F1", "item_id": "Rec1"})))
		require.NoError(t, err)
		assert.True(t, expired.IsError)
		assert.Contains(t, ResultText(expired), "expired")
		assert.Zero(t, api.deleteCalls)
	})
}

func TestUnitListsDeleteDoesNotRetryMutation(t *testing.T) {
	api := &fakeListsAPI{
		item:      provider.ListItem{ID: "Rec1", ListID: "F1", UpdatedTimestamp: "100.1", Fields: []provider.ListFieldValue{}},
		deleteErr: &slack.RateLimitedError{RetryAfter: 5 * time.Second},
	}
	handler := NewListsHandler(api, userIdentity)
	prepared, err := handler.DeleteItem(context.Background(), toolRequest(map[string]any{"action": "prepare", "list_id": "F1", "item_id": "Rec1"}))
	require.NoError(t, err)
	token := prepared.StructuredContent.(ToolResult[ListItemDeleteData]).Data.ApprovalToken

	result, err := served(handler.DeleteItem(context.Background(), toolRequest(map[string]any{"action": "execute", "approval_token": token, "list_id": "F1", "item_id": "Rec1"})))
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Equal(t, 1, api.deleteCalls)
	assert.Equal(t, "rate_limited", ErrorCode(result))
}

func TestUnitListsHandlerRejectsInvalidArgumentsBeforeAPI(t *testing.T) {
	api := &fakeListsAPI{}
	handler := NewListsHandler(api, userIdentity)
	for _, args := range []map[string]any{{"name": ""}, {"name": "Tasks", "schema": "bad"}, {"name": "Tasks", "nmae": "x"}} {
		result, err := served(handler.CreateList(context.Background(), toolRequest(args)))
		require.NoError(t, err)
		assert.Equal(t, "invalid_arguments", ErrorCode(result), "%v", args)
	}
	assert.Zero(t, api.createCalls)
}

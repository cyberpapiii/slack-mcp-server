package handler

import (
	"context"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDraftsAPI struct {
	draft      provider.Draft
	nextCursor string
	deletedID  string
}

func (f *fakeDraftsAPI) ListDrafts(context.Context, string, int) (provider.DraftPage, error) {
	return provider.DraftPage{Drafts: []provider.Draft{f.draft}, NextCursor: f.nextCursor}, nil
}
func (f *fakeDraftsAPI) GetDraft(context.Context, string) (provider.Draft, error) {
	return f.draft, nil
}
func (f *fakeDraftsAPI) CreateDraft(context.Context, provider.Draft) (provider.Draft, error) {
	return f.draft, nil
}
func (f *fakeDraftsAPI) UpdateDraft(context.Context, provider.Draft) (provider.Draft, error) {
	return f.draft, nil
}
func (f *fakeDraftsAPI) DeleteDraft(_ context.Context, id, _ string) error {
	f.deletedID = id
	return nil
}

func TestDraftsListReturnsCSVWithChannelsLegendAndNextCursor(t *testing.T) {
	api := &fakeDraftsAPI{
		draft:      provider.Draft{ID: "D1", ChannelID: "C1", ThreadTS: "1723456789.000100", Text: "hello, world", UpdatedTS: "1723456789.000200"},
		nextCursor: "page2",
	}
	handler := NewDraftsHandler(api, mapLabels{channels: map[string]string{"C1": "#general"}}, nil)
	result, err := served(handler.List(context.Background(), toolRequest(map[string]any{"limit": 20})))
	require.NoError(t, err)
	assert.Nil(t, result.StructuredContent)
	assert.Equal(t, "#channels: C1=#general\n#next_cursor: page2\nDraftID,Channel,ThreadTs,Updated,Text\nD1,C1,1723456789.000100,2024-08-12T09:59:49Z,\"hello, world\"\n", ResultText(result))
}

func TestDraftsListWithoutChannelResolverOmitsLegend(t *testing.T) {
	api := &fakeDraftsAPI{draft: provider.Draft{ID: "D1", ChannelID: "C1", Text: "draft"}}
	handler := NewDraftsHandler(api, mapLabels{}, nil)
	result, err := served(handler.List(context.Background(), toolRequest(map[string]any{})))
	require.NoError(t, err)
	assert.Equal(t, "DraftID,Channel,ThreadTs,Updated,Text\nD1,C1,,,draft\n", ResultText(result))
}

func TestDraftDeleteRequiresBoundOneUseApproval(t *testing.T) {
	api := &fakeDraftsAPI{draft: provider.Draft{ID: "D1", ChannelID: "C1", Text: "draft"}}
	handler := NewDraftsHandler(api, mapLabels{}, func() provider.ProviderIdentity {
		return provider.ProviderIdentity{TeamID: "T1", UserID: "U1", ActorType: "user"}
	})

	prepared, err := served(handler.Delete(context.Background(), toolRequest(map[string]any{"action": "prepare", "draft_id": "D1"})))
	require.NoError(t, err)
	preparedData := prepared.StructuredContent.(ToolResult[DraftMutationData]).Data
	require.NotEmpty(t, preparedData.ApprovalToken)
	assert.Empty(t, api.deletedID)

	executed, err := served(handler.Delete(context.Background(), toolRequest(map[string]any{"action": "execute", "draft_id": "D1", "approval_token": preparedData.ApprovalToken})))
	require.NoError(t, err)
	assert.False(t, executed.IsError)
	assert.Equal(t, "D1", api.deletedID)

	replayed, err := served(handler.Delete(context.Background(), toolRequest(map[string]any{"action": "execute", "draft_id": "D1", "approval_token": preparedData.ApprovalToken})))
	require.NoError(t, err)
	assert.True(t, replayed.IsError)
	assert.Equal(t, "approval_invalid", replayed.StructuredContent.(ToolResult[struct{}]).Error.Code)
}

func TestUnitDraftWritesRejectUndeclaredFields(t *testing.T) {
	h := &DraftsHandler{api: &fakeDraftsAPI{}}
	args := map[string]any{"id": "Dr1", "channel_id": "C1", "text": "hi", "updated_ts": "1712345678.000001"}
	_, err := h.Update(t.Context(), toolRequest(args))
	assert.ErrorContains(t, err, `unknown field "updated_ts"`)

	delete(args, "updated_ts")
	_, err = h.Update(t.Context(), toolRequest(args))
	require.NoError(t, err)
	_, err = h.Create(t.Context(), toolRequest(args))
	assert.ErrorContains(t, err, `unknown field "id"`)
}

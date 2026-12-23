package handler

import (
	"context"
	"fmt"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/text"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	defaultDraftsLimit = 50
	maxDraftsLimit     = 100
)

type DraftsHandler struct {
	api       provider.DraftsAPI
	approvals approvalGate
	labels    Labels
}

func NewDraftsHandler(api provider.DraftsAPI, labels Labels, identity func() provider.ProviderIdentity) *DraftsHandler {
	return &DraftsHandler{api: renderedDrafts{api}, labels: labels, approvals: newApprovalGate(identity)}
}

// renderedDrafts fills each draft Slack returns with its blocks rendered as
// text, so every drafts tool shows the same text.
type renderedDrafts struct{ provider.DraftsAPI }

func renderDraft(draft provider.Draft) provider.Draft {
	if len(draft.Blocks.BlockSet) > 0 {
		draft.Text = text.BlocksToText(draft.Blocks)
	}
	return draft
}

func (r renderedDrafts) ListDrafts(ctx context.Context, cursor string, limit int) (provider.DraftPage, error) {
	page, err := r.DraftsAPI.ListDrafts(ctx, cursor, limit)
	for i := range page.Drafts {
		page.Drafts[i] = renderDraft(page.Drafts[i])
	}
	return page, err
}

func (r renderedDrafts) GetDraft(ctx context.Context, id string) (provider.Draft, error) {
	draft, err := r.DraftsAPI.GetDraft(ctx, id)
	return renderDraft(draft), err
}

func (r renderedDrafts) CreateDraft(ctx context.Context, draft provider.Draft) (provider.Draft, error) {
	created, err := r.DraftsAPI.CreateDraft(ctx, draft)
	return renderDraft(created), err
}

func (r renderedDrafts) UpdateDraft(ctx context.Context, draft provider.Draft) (provider.Draft, error) {
	updated, err := r.DraftsAPI.UpdateDraft(ctx, draft)
	return renderDraft(updated), err
}

type DraftMutationData struct {
	ApprovalPhase
	Status string          `json:"status"`
	Draft  *provider.Draft `json:"draft,omitempty"`
}

type DraftMutationResult = ToolResult[DraftMutationData]

// DraftRow is one drafts_list CSV row. DraftID feeds drafts_get, drafts_update,
// and drafts_delete; the handlers re-read the draft's update stamp themselves.
type DraftRow struct {
	DraftID  string `csv:"DraftID"`
	Channel  string `csv:"Channel"`
	ThreadTs string `csv:"ThreadTs"`
	Updated  string `csv:"Updated"`
	Text     string `csv:"Text"`
}

func (h *DraftsHandler) List(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	limit := pageLimit(request, defaultDraftsLimit, maxDraftsLimit)
	page, err := h.api.ListDrafts(ctx, strings.TrimSpace(request.GetString("cursor", "")), limit)
	if err != nil {
		return nil, err
	}
	rows := make([]DraftRow, len(page.Drafts))
	channelIDs := make([]string, len(page.Drafts))
	for i, draft := range page.Drafts {
		rows[i] = DraftRow{DraftID: draft.ID, Channel: draft.ChannelID, ThreadTs: draft.ThreadTS, Updated: slackTsText(draft.UpdatedTS), Text: draft.Text}
		channelIDs[i] = draft.ChannelID
	}
	return csvResult(channelsLegend(channelIDs, h.labels.ChannelLabel), SlackResultMeta(page.NextCursor), &rows)
}

func (h *DraftsHandler) Get(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id := strings.TrimSpace(request.GetString("draft_id", ""))
	if id == "" {
		return nil, invalidArguments("draft_id is required")
	}
	draft, err := h.api.GetDraft(ctx, id)
	if err != nil {
		return nil, err
	}
	return NewStructuredResult(draft, slackMeta(), fallbackJSON(draft)), nil
}

func (h *DraftsHandler) Create(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var arguments draftArguments
	if err := decodeArguments(request, &arguments); err != nil {
		return nil, err
	}
	draft, err := arguments.draft()
	if err != nil {
		return nil, err
	}
	created, err := h.api.CreateDraft(ctx, draft)
	if err != nil {
		return nil, err
	}
	data := DraftMutationData{ApprovalPhase: ApprovalPhase{Phase: "executed"}, Status: "created", Draft: &created}
	return NewStructuredResult(data, slackMeta(), fallbackJSON(data)), nil
}

func (h *DraftsHandler) Update(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var arguments struct {
		ID string `json:"id"`
		draftArguments
	}
	if err := decodeArguments(request, &arguments); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(arguments.ID)
	if id == "" {
		return nil, invalidArguments("id is required")
	}
	draft, err := arguments.draft()
	if err != nil {
		return nil, err
	}
	draft.ID = id
	updated, err := h.api.UpdateDraft(ctx, draft)
	if err != nil {
		return nil, err
	}
	data := DraftMutationData{ApprovalPhase: ApprovalPhase{Phase: "executed"}, Status: "updated", Draft: &updated}
	return NewStructuredResult(data, slackMeta(), fallbackJSON(data)), nil
}

func (h *DraftsHandler) Delete(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id := strings.TrimSpace(request.GetString("draft_id", ""))
	if id == "" {
		return nil, invalidArguments("draft_id is required")
	}
	prepare, err := approvalAction(request)
	if err != nil {
		return nil, err
	}
	current, err := h.api.GetDraft(ctx, id)
	if err != nil {
		return nil, readError(err)
	}
	arguments := struct {
		DraftID string `json:"draft_id"`
	}{current.ID}
	phase, err := h.approvals.check(request, capability.DraftsDelete, prepare, arguments, current)
	if err != nil {
		return nil, err
	}
	if phase.Prepared() {
		data := DraftMutationData{ApprovalPhase: phase, Status: "awaiting_confirmation", Draft: &current}
		return NewStructuredResult(data, slackMeta(), fallbackJSON(data)), nil
	}
	if err := h.api.DeleteDraft(ctx, id, current.UpdatedTS); err != nil {
		return nil, err
	}
	data := DraftMutationData{ApprovalPhase: phase, Status: "deleted", Draft: &current}
	return NewStructuredResult(data, slackMeta(), fallbackJSON(data)), nil
}

// draftArguments are what drafts_create and drafts_update share.
type draftArguments struct {
	ChannelID string `json:"channel_id"`
	Text      string `json:"text"`
	ThreadTS  string `json:"thread_ts"`
}

func (a draftArguments) draft() (provider.Draft, error) {
	draft := provider.Draft{ChannelID: strings.TrimSpace(a.ChannelID), ThreadTS: strings.TrimSpace(a.ThreadTS), Text: a.Text}
	if draft.ChannelID == "" || strings.TrimSpace(draft.Text) == "" {
		return provider.Draft{}, invalidArguments("channel_id and text are required")
	}
	if draft.ThreadTS != "" {
		if err := checkTimestamp("thread_ts", draft.ThreadTS); err != nil {
			return provider.Draft{}, err
		}
	}
	return draft, nil
}

func (h *DraftsHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.DraftsList, Run: h.List, Options: []mcp.ToolOption{
			mcp.WithDescription("List persisted Slack drafts from the authenticated browser session."),
			cursorOption(),
			mcp.WithNumber("limit", mcp.Description(fmt.Sprintf("Maximum drafts per page, 1 to %d; defaults to %d.", maxDraftsLimit, defaultDraftsLimit))),
		}},
		{Name: capability.DraftsGet, Run: h.Get, Options: []mcp.ToolOption{
			mcp.WithDescription("Read one persisted Slack draft."),
			mcp.WithString("draft_id", mcp.Required(), mcp.Description("Draft ID as returned by drafts_list or drafts_create.")),
		}},
		{Name: capability.DraftsCreate, Run: h.Create, Options: []mcp.ToolOption{
			mcp.WithDescription("Create a persisted Slack draft without sending it."),
			mcp.WithString("channel_id", mcp.Required(), mcp.Description("Destination channel or DM ID (Cxxxxxxxxxx or Dxxxxxxxxxx); names are not resolved.")),
			mcp.WithString("text", mcp.Required(), mcp.Description("Draft message text; required and non-empty.")),
			mcp.WithString("thread_ts", mcp.Description("Parent message timestamp (e.g. 1712345678.123456) to draft a thread reply.")),
		}},
		{Name: capability.DraftsUpdate, Run: h.Update, Options: []mcp.ToolOption{
			mcp.WithDescription("Update a persisted Slack draft without sending it."),
			mcp.WithString("id", mcp.Required(), mcp.Description("ID of the draft to update, as returned by drafts_list or drafts_create.")),
			mcp.WithString("channel_id", mcp.Required(), mcp.Description("Destination channel or DM ID (Cxxxxxxxxxx or Dxxxxxxxxxx); names are not resolved.")),
			mcp.WithString("text", mcp.Required(), mcp.Description("Replacement draft text; required and non-empty.")),
			mcp.WithString("thread_ts", mcp.Description("Parent message timestamp (e.g. 1712345678.123456) to target a thread; omit for a top-level draft.")),
		}},
		{Name: capability.DraftsDelete, Run: h.Delete, Options: append([]mcp.ToolOption{
			mcp.WithOutputSchema[DraftMutationResult](),
			mcp.WithDescription("Preview or delete a persisted Slack draft."),
		}, approvalOptions(
			mcp.WithString("draft_id", mcp.Required(), mcp.Description("ID of the draft to delete, as returned by drafts_list.")),
		)...)},
	}
}

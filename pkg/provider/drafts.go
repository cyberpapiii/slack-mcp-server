package provider

import (
	"context"

	"github.com/korotovsky/slack-mcp-server/pkg/provider/edge"
	"github.com/slack-go/slack"
)

// Draft is a Slack draft. Blocks is the content as Slack stores it, set on
// drafts read back from Slack; Text is what CreateDraft and UpdateDraft send.
type Draft struct {
	ID        string       `json:"id"`
	ChannelID string       `json:"channel_id"`
	ThreadTS  string       `json:"thread_ts,omitempty"`
	Text      string       `json:"text"`
	Blocks    slack.Blocks `json:"-"`
	UpdatedTS string       `json:"updated_ts,omitempty"`
}

type DraftPage struct {
	Drafts     []Draft `json:"drafts"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

type DraftsAPI interface {
	ListDrafts(context.Context, string, int) (DraftPage, error)
	GetDraft(context.Context, string) (Draft, error)
	CreateDraft(context.Context, Draft) (Draft, error)
	UpdateDraft(context.Context, Draft) (Draft, error)
	DeleteDraft(context.Context, string, string) error
}

// BrowserDraftsProvider reaches Slack drafts through the browser session.
type BrowserDraftsProvider struct{ client *MCPSlackClient }

func (ap *ApiProvider) Drafts() DraftsAPI {
	return &BrowserDraftsProvider{client: &ap.client}
}

type draftsListPage struct {
	drafts []edge.Draft
	next   string
}

func (p *BrowserDraftsProvider) list(ctx context.Context, limit int, activeOnly bool, cursor string) ([]edge.Draft, string, error) {
	page, err := browserCall(p.client, "drafts.list", func(session *edge.Client) (draftsListPage, error) {
		drafts, next, err := session.DraftsList(ctx, limit, activeOnly, cursor)
		return draftsListPage{drafts: drafts, next: next}, err
	})
	return page.drafts, page.next, err
}

func (p *BrowserDraftsProvider) ListDrafts(ctx context.Context, cursor string, limit int) (DraftPage, error) {
	drafts, next, err := p.list(ctx, limit, true, cursor)
	if err != nil {
		return DraftPage{}, wrapSlack("draft list", err)
	}
	page := DraftPage{Drafts: make([]Draft, len(drafts)), NextCursor: next}
	for i := range drafts {
		page.Drafts[i] = providerDraft(drafts[i])
	}
	return page, nil
}

func (p *BrowserDraftsProvider) GetDraft(ctx context.Context, id string) (Draft, error) {
	cursor := ""
	seen := map[string]bool{}
	for page := 0; page < 100; page++ {
		drafts, next, err := p.list(ctx, 100, false, cursor)
		if err != nil {
			return Draft{}, wrapSlack("draft read", err)
		}
		for _, draft := range drafts {
			if draft.ID == id {
				return providerDraft(draft), nil
			}
		}
		if next == "" || seen[next] {
			break
		}
		seen[next] = true
		cursor = next
	}
	return Draft{}, slack.SlackErrorResponse{Err: "draft_not_found"}
}

func (p *BrowserDraftsProvider) CreateDraft(ctx context.Context, draft Draft) (Draft, error) {
	created, err := browserCall(p.client, "drafts.create", func(session *edge.Client) (edge.Draft, error) {
		return session.DraftCreate(ctx, draft.ChannelID, draft.ThreadTS, draft.Text)
	})
	if err != nil {
		return Draft{}, wrapSlack("draft create", err)
	}
	return providerDraft(created), nil
}

func (p *BrowserDraftsProvider) UpdateDraft(ctx context.Context, draft Draft) (Draft, error) {
	current, err := p.GetDraft(ctx, draft.ID)
	if err != nil {
		return Draft{}, readBeforeWrite{err}
	}
	updated, err := browserCall(p.client, "drafts.update", func(session *edge.Client) (edge.Draft, error) {
		return session.DraftUpdate(ctx, draft.ID, current.UpdatedTS, draft.ChannelID, draft.ThreadTS, draft.Text)
	})
	if err != nil {
		return Draft{}, wrapSlack("draft update", err)
	}
	return providerDraft(updated), nil
}

func (p *BrowserDraftsProvider) DeleteDraft(ctx context.Context, id, expectedUpdatedTS string) error {
	err := browserDo(p.client, "drafts.delete", func(session *edge.Client) error {
		return session.DraftDelete(ctx, id, expectedUpdatedTS)
	})
	return wrapSlack("draft delete", err)
}

func providerDraft(draft edge.Draft) Draft {
	result := Draft{ID: draft.ID, UpdatedTS: draft.LastUpdatedTS, Blocks: draft.Blocks}
	if len(draft.Destinations) != 0 {
		result.ChannelID = draft.Destinations[0].ChannelID
		result.ThreadTS = draft.Destinations[0].ThreadTS
	}
	return result
}

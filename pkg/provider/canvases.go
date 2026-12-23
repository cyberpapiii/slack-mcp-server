package provider

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/slackhttp"
	"github.com/slack-go/slack"
)

type CanvasCreateRequest struct {
	Title    string `json:"title,omitempty"`
	Markdown string `json:"markdown,omitempty"`
}

type CanvasUpdateRequest struct {
	CanvasID string         `json:"canvas_id"`
	Changes  []CanvasChange `json:"changes"`
}

type CanvasChange struct {
	Operation string `json:"operation"`
	SectionID string `json:"section_id,omitempty"`
	Markdown  string `json:"markdown"`
}

type CanvasReadRequest struct {
	CanvasID     string   `json:"canvas_id"`
	SectionTypes []string `json:"section_types,omitempty"`
	ContainsText string   `json:"contains_text,omitempty"`
	// ContentFormat is markdown (the default), html, or none for metadata only.
	ContentFormat string `json:"content_format,omitempty"`
}

// CanvasDocument carries the whole canvas in Content when canvases.getContent
// answered. That method rejects browser-session tokens, so a read without user
// OAuth falls back to Preview, which is only files.info preview data and is
// never labelled as a full export.
type CanvasDocument struct {
	CanvasID             string   `json:"canvas_id"`
	Title                string   `json:"title,omitempty"`
	Filetype             string   `json:"filetype,omitempty"`
	Mimetype             string   `json:"mimetype,omitempty"`
	Permalink            string   `json:"permalink,omitempty"`
	Preview              string   `json:"preview,omitempty"`
	Content              string   `json:"content,omitempty"`
	ContentFormat        string   `json:"content_format,omitempty"`
	SectionIDs           []string `json:"section_ids,omitempty"`
	FullContentAvailable bool     `json:"full_content_available"`
	Limitation           string   `json:"limitation,omitempty"`
}

type CanvasAPI interface {
	CreateCanvas(context.Context, CanvasCreateRequest) (string, error)
	ReadCanvas(context.Context, CanvasReadRequest) (CanvasDocument, error)
	UpdateCanvas(context.Context, CanvasUpdateRequest) error
}

var _ canvasSlackAPI = (*WebClient)(nil)

type canvasSlackAPI interface {
	CreateCanvasContext(context.Context, string, slack.DocumentContent) (string, error)
	EditCanvasContext(context.Context, slack.EditCanvasParams) error
	LookupCanvasSectionsContext(context.Context, slack.LookupCanvasSectionsParams) ([]slack.CanvasSection, error)
	GetFileInfoContext(context.Context, string, int, int) (*slack.File, []slack.Comment, *slack.Paging, error)
	GetCanvasContentContext(ctx context.Context, canvasID, format string) (string, error)
}

type CanvasProvider struct{ client canvasSlackAPI }

func newCanvasProvider(client canvasSlackAPI) *CanvasProvider { return &CanvasProvider{client: client} }

func (ap *ApiProvider) Canvases() *CanvasProvider {
	return newCanvasProvider(ap.WebAPI())
}

func (p *CanvasProvider) CreateCanvas(ctx context.Context, request CanvasCreateRequest) (string, error) {
	id, err := p.client.CreateCanvasContext(ctx, request.Title, slack.DocumentContent{Type: "markdown", Markdown: request.Markdown})
	return id, wrapSlack("canvas create", err)
}

func (p *CanvasProvider) ReadCanvas(ctx context.Context, request CanvasReadRequest) (CanvasDocument, error) {
	file, _, _, err := p.client.GetFileInfoContext(ctx, request.CanvasID, 0, 0)
	if err != nil {
		return CanvasDocument{}, wrapSlack("canvas metadata read", err)
	}
	if file == nil {
		return CanvasDocument{}, errors.New("canvas metadata read: Slack returned no file")
	}
	preview := strings.TrimSpace(file.PreviewPlainText)
	if preview == "" {
		preview = strings.TrimSpace(file.PlainText)
	}
	if preview == "" {
		preview = strings.TrimSpace(file.Preview)
	}
	document := CanvasDocument{
		CanvasID: request.CanvasID, Title: file.Title, Filetype: file.Filetype,
		Mimetype: file.Mimetype, Permalink: file.Permalink, Preview: preview,
	}
	if format := request.ContentFormat; format != "none" {
		if format == "" {
			format = "markdown"
		}
		content, contentErr := p.client.GetCanvasContentContext(ctx, request.CanvasID, format)
		switch {
		case contentErr == nil:
			document.Content, document.ContentFormat, document.FullContentAvailable = content, format, true
		case canvasContentRefused(contentErr):
			document.Limitation = "full canvas content unavailable (" + contentErr.Error() + "); preview and matching section IDs only"
		default:
			return CanvasDocument{}, wrapSlack("canvas content read", contentErr)
		}
	}
	if len(request.SectionTypes) != 0 || request.ContainsText != "" {
		sections, lookupErr := p.client.LookupCanvasSectionsContext(ctx, slack.LookupCanvasSectionsParams{
			CanvasID: request.CanvasID,
			Criteria: slack.LookupCanvasSectionsCriteria{SectionTypes: request.SectionTypes, ContainsText: request.ContainsText},
		})
		if lookupErr != nil {
			return CanvasDocument{}, wrapSlack("canvas section lookup", lookupErr)
		}
		document.SectionIDs = make([]string, len(sections))
		for i, section := range sections {
			document.SectionIDs[i] = section.ID
		}
	}
	return document, nil
}

// canvasContentRefused reports whether canvases.getContent refused the token
// itself: a browser-session token, or a user token without the scope. The
// preview still answers then; any other failure is the read failing.
func canvasContentRefused(err error) bool {
	var slackErr slack.SlackErrorResponse
	if !errors.As(err, &slackErr) {
		return false
	}
	switch slackErr.Err {
	case "not_allowed_token_type", "missing_scope":
		return true
	default:
		return false
	}
}

func (p *CanvasProvider) UpdateCanvas(ctx context.Context, request CanvasUpdateRequest) error {
	changes := make([]slack.CanvasChange, len(request.Changes))
	for i, change := range request.Changes {
		changes[i] = slack.CanvasChange{
			Operation: change.Operation, SectionID: change.SectionID,
			DocumentContent: slack.DocumentContent{Type: "markdown", Markdown: change.Markdown},
		}
	}
	err := p.client.EditCanvasContext(ctx, slack.EditCanvasParams{CanvasID: request.CanvasID, Changes: changes})
	return wrapSlack("canvas update", err)
}

func (c *WebClient) CreateCanvasContext(ctx context.Context, title string, content slack.DocumentContent) (string, error) {
	return c.resolve().CreateCanvasContext(ctx, title, content)
}

func (c *WebClient) EditCanvasContext(ctx context.Context, params slack.EditCanvasParams) error {
	return c.resolve().EditCanvasContext(ctx, params)
}

// GetCanvasContentContext calls canvases.getContent, which slack-go does not wrap
// yet. Slack answers not_allowed_token_type to a browser-session token.
func (c *WebClient) GetCanvasContentContext(ctx context.Context, canvasID, format string) (string, error) {
	body, err := pacedRead(ctx, c, "canvases.getContent", func(*slack.Client) ([]byte, error) {
		return c.post(ctx, slackhttp.Request{
			URL:  c.client.apiBase() + "canvases.getContent",
			Form: url.Values{"canvas_id": {canvasID}, "content_type": {format}},
		})
	})
	if err != nil {
		return "", err
	}
	var payload struct {
		Content string `json:"content"`
	}
	if err := slackhttp.Decode(body, &payload); err != nil {
		var slackErr slack.SlackErrorResponse
		if errors.As(err, &slackErr) {
			return "", err
		}
		return "", fmt.Errorf("decode canvases.getContent response: %w", err)
	}
	return payload.Content, nil
}

func (c *WebClient) LookupCanvasSectionsContext(ctx context.Context, params slack.LookupCanvasSectionsParams) ([]slack.CanvasSection, error) {
	return pacedRead(ctx, c, "canvases.sections.lookup", func(client *slack.Client) ([]slack.CanvasSection, error) {
		return client.LookupCanvasSectionsContext(ctx, params)
	})
}

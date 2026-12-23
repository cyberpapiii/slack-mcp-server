package provider

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeCanvasSlack struct {
	content        string
	contentErr     error
	contentFormat  string
	contentCalls   int
	createdTitle   string
	createdContent slack.DocumentContent
	edit           slack.EditCanvasParams
	lookup         slack.LookupCanvasSectionsParams
	file           *slack.File
	err            error
}

func (f *fakeCanvasSlack) CreateCanvasContext(_ context.Context, title string, content slack.DocumentContent) (string, error) {
	f.createdTitle, f.createdContent = title, content
	return "F123", f.err
}
func (f *fakeCanvasSlack) EditCanvasContext(_ context.Context, params slack.EditCanvasParams) error {
	f.edit = params
	return f.err
}
func (f *fakeCanvasSlack) LookupCanvasSectionsContext(_ context.Context, params slack.LookupCanvasSectionsParams) ([]slack.CanvasSection, error) {
	f.lookup = params
	return []slack.CanvasSection{{ID: "S1"}}, f.err
}
func (f *fakeCanvasSlack) GetCanvasContentContext(_ context.Context, _, format string) (string, error) {
	f.contentFormat = format
	f.contentCalls++
	return f.content, f.contentErr
}
func (f *fakeCanvasSlack) GetFileInfoContext(context.Context, string, int, int) (*slack.File, []slack.Comment, *slack.Paging, error) {
	return f.file, nil, nil, f.err
}

func TestCanvasProviderUsesPublicCanvasAPIsTruthfully(t *testing.T) {
	fake := &fakeCanvasSlack{file: &slack.File{ID: "F123", Title: "Plan", Filetype: "quip", PreviewPlainText: "preview", Permalink: "https://example.slack.com/docs/F123"}}
	service := NewCanvasProvider(fake)

	id, err := service.CreateCanvas(context.Background(), CanvasCreateRequest{Title: "Plan", Markdown: "# Plan"})
	require.NoError(t, err)
	assert.Equal(t, "F123", id)
	assert.Equal(t, "markdown", fake.createdContent.Type)

	fake.content = "# Plan\nAll of it"
	document, err := service.ReadCanvas(context.Background(), CanvasReadRequest{CanvasID: "F123", ContainsText: "decision"})
	require.NoError(t, err)
	assert.True(t, document.FullContentAvailable)
	assert.Equal(t, "# Plan\nAll of it", document.Content)
	assert.Equal(t, "markdown", document.ContentFormat)
	assert.Equal(t, "preview", document.Preview)
	assert.Equal(t, []string{"S1"}, document.SectionIDs)
	assert.Empty(t, document.Limitation)

	fake.contentErr = slack.SlackErrorResponse{Err: "not_allowed_token_type"}
	document, err = service.ReadCanvas(context.Background(), CanvasReadRequest{CanvasID: "F123"})
	require.NoError(t, err)
	assert.False(t, document.FullContentAvailable)
	assert.Empty(t, document.Content)
	assert.Equal(t, "preview", document.Preview)
	assert.Contains(t, document.Limitation, "not_allowed_token_type")

	for _, failure := range []error{&slack.RateLimitedError{RetryAfter: time.Second}, errors.New("connection reset"), slack.SlackErrorResponse{Err: "canvas_not_found"}} {
		fake.contentErr = failure
		_, err = service.ReadCanvas(context.Background(), CanvasReadRequest{CanvasID: "F123"})
		require.ErrorContains(t, err, failure.Error(), "only a token refusal falls back to the preview")
	}
	fake.contentErr = nil

	fake.contentCalls = 0
	document, err = service.ReadCanvas(context.Background(), CanvasReadRequest{CanvasID: "F123", ContentFormat: "none"})
	require.NoError(t, err)
	assert.Zero(t, fake.contentCalls)
	assert.Empty(t, document.Limitation)

	_, err = service.ReadCanvas(context.Background(), CanvasReadRequest{CanvasID: "F123", ContentFormat: "html"})
	require.NoError(t, err)
	assert.Equal(t, "html", fake.contentFormat)

	err = service.UpdateCanvas(context.Background(), CanvasUpdateRequest{CanvasID: "F123", Changes: []CanvasChange{{Operation: "replace", SectionID: "S1", Markdown: "new"}}})
	require.NoError(t, err)
	assert.Equal(t, "F123", fake.edit.CanvasID)
	assert.Equal(t, "replace", fake.edit.Changes[0].Operation)
}

func TestUnitGetCanvasContentCallsSlackAndReportsItsError(t *testing.T) {
	fake := alwaysAnswer(`{"ok":true,"content":"# Plan"}`)
	content, err := fake.webClient().GetCanvasContentContext(t.Context(), "F1", "html")
	require.NoError(t, err)
	assert.Equal(t, "# Plan", content)
	call := fake.only(t)
	assert.Equal(t, "https://example.slack.com/api/canvases.getContent", call.URL)
	assert.Equal(t, "xoxp-test", call.Form.Get("token"))
	assert.Equal(t, "F1", call.Form.Get("canvas_id"))
	assert.Equal(t, "html", call.Form.Get("content_type"))

	_, err = alwaysAnswer(`{"ok":false,"error":"canvas_not_found"}`).webClient().GetCanvasContentContext(t.Context(), "F1", "markdown")
	assert.ErrorContains(t, err, "canvas_not_found")
}

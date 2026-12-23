package handler

import (
	"context"
	"slices"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
)

type CanvasHandler struct {
	api provider.CanvasAPI
}

func NewCanvasHandler(api provider.CanvasAPI) *CanvasHandler {
	return &CanvasHandler{api: api}
}

type CanvasMutationData struct {
	CanvasID string `json:"canvas_id"`
	Status   string `json:"status"`
}

func (h *CanvasHandler) Create(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input provider.CanvasCreateRequest
	if err := decodeArguments(request, &input); err != nil {
		return nil, err
	}
	input.Title = strings.TrimSpace(input.Title)
	if input.Title == "" && strings.TrimSpace(input.Markdown) == "" {
		return nil, invalidArguments("title or markdown is required")
	}
	id, err := h.api.CreateCanvas(ctx, input)
	if err != nil {
		return nil, err
	}
	data := CanvasMutationData{CanvasID: id, Status: "created"}
	return NewStructuredResult(data, slackMeta(), fallbackJSON(data)), nil
}

func (h *CanvasHandler) Read(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input provider.CanvasReadRequest
	if err := decodeArguments(request, &input); err != nil {
		return nil, err
	}
	input.CanvasID = strings.TrimSpace(input.CanvasID)
	input.ContainsText = strings.TrimSpace(input.ContainsText)
	if input.CanvasID == "" {
		return nil, invalidArguments("canvas_id is required")
	}
	switch input.ContentFormat {
	case "", "markdown", "html", "none":
	default:
		return nil, invalidArguments("content_format must be markdown, html, or none")
	}
	document, err := h.api.ReadCanvas(ctx, input)
	if err != nil {
		return nil, err
	}
	return NewStructuredResult(document, SlackResultMeta("", document.Limitation), fallbackJSON(document)), nil
}

var canvasOperations = []string{"insert_at_start", "insert_at_end", "insert_before", "insert_after", "replace"}

func (h *CanvasHandler) Update(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input provider.CanvasUpdateRequest
	if err := decodeArguments(request, &input); err != nil {
		return nil, err
	}
	input.CanvasID = strings.TrimSpace(input.CanvasID)
	if input.CanvasID == "" || len(input.Changes) != 1 {
		return nil, invalidArguments("canvas_id and exactly one change are required; Slack accepts one canvas edit per call")
	}
	change := &input.Changes[0]
	change.Operation = strings.TrimSpace(change.Operation)
	change.SectionID = strings.TrimSpace(change.SectionID)
	if !slices.Contains(canvasOperations, change.Operation) {
		return nil, invalidArguments("changes[0].operation is unsupported")
	}
	if (change.Operation == "insert_before" || change.Operation == "insert_after") && change.SectionID == "" {
		return nil, invalidArguments("changes[0].section_id is required for " + change.Operation)
	}
	if strings.TrimSpace(change.Markdown) == "" {
		return nil, invalidArguments("changes[0].markdown is required for " + change.Operation)
	}
	if err := h.api.UpdateCanvas(ctx, input); err != nil {
		return nil, err
	}
	data := CanvasMutationData{CanvasID: input.CanvasID, Status: "updated"}
	return NewStructuredResult(data, slackMeta(), fallbackJSON(data)), nil
}

func (h *CanvasHandler) Tools() []ToolDef {
	change := map[string]any{"type": "object", "required": []string{"operation", "markdown"}, "properties": map[string]any{"operation": map[string]any{"type": "string", "enum": canvasOperations}, "section_id": map[string]any{"type": "string"}, "markdown": map[string]any{"type": "string"}}, "additionalProperties": false}
	return []ToolDef{
		{Name: capability.CanvasesCreate, Run: h.Create, Options: []mcp.ToolOption{
			mcp.WithDescription("Create a Slack canvas from Markdown."),
			mcp.WithString("title", mcp.Description("Canvas title; at least one of title or markdown is required.")),
			mcp.WithString("markdown", mcp.Description("Initial canvas body in Slack-flavored Markdown; at least one of title or markdown is required.")),
		}},
		{Name: capability.CanvasesRead, Run: h.Read, Options: []mcp.ToolOption{
			mcp.WithDescription("Read a canvas: its full content plus metadata and matching section IDs. Full content needs user OAuth; without it the result carries a preview and says why."),
			mcp.WithString("canvas_id", mcp.Required(), mcp.Description("Canvas ID, a Slack file ID starting with F (e.g. F1234567890).")),
			mcp.WithArray("section_types", mcp.Items(map[string]any{"type": "string"}), mcp.Description("Section types to look up, e.g. h1, h2, h3, list, table, any_header; returns matching section IDs.")),
			mcp.WithString("contains_text", mcp.Description("Return IDs of sections whose text contains this string; combinable with section_types.")),
			mcp.WithString("content_format", mcp.Enum("markdown", "html", "none"), mcp.Description("Format of the full content: markdown (default), html, or none for metadata only.")),
		}},
		{Name: capability.CanvasesUpdate, Run: h.Update, Options: []mcp.ToolOption{
			mcp.WithDescription("Apply exactly one Markdown edit to a Slack canvas."),
			mcp.WithString("canvas_id", mcp.Required(), mcp.Description("Canvas ID, a Slack file ID starting with F (e.g. F1234567890).")),
			mcp.WithArray("changes", mcp.Required(), mcp.MinItems(1), mcp.MaxItems(1), mcp.Items(change), mcp.Description("Exactly one edit object with operation, markdown, and section_id (needed for insert_before and insert_after).")),
		}},
	}
}

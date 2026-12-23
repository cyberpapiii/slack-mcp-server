package handler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/text"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

// SavedItemRow is one item on the To-dos or Saved list. For a message, Channel
// and MsgID identify it, since Slack's item_id is the channel ID. Custom to-dos
// and files have neither and carry ItemID instead.
type SavedItemRow struct {
	ChannelID   string `csv:"Channel"`
	Ts          string `csv:"MsgID"`
	DateCreated string `csv:"DateCreated"`
	DateDue     string `csv:"DateDue"`
	State       string `csv:"State"`
	Type        string `csv:"Type"`
	TodoState   string `csv:"TodoState"`
	ItemID      string `csv:"ItemID"`
	Text        string `csv:"Text"`
}

func newSavedItemRow(item provider.SavedItem) SavedItemRow {
	row := SavedItemRow{
		ChannelID:   item.Channel(),
		Ts:          item.Ts,
		DateCreated: unixTimeText(item.DateCreated),
		DateDue:     unixTimeText(item.DateDue),
		State:       item.State,
		Type:        item.Type,
		TodoState:   item.TodoState,
		Text:        text.BlocksToText(item.Description),
	}
	if !item.IsMessage() {
		row.ItemID = item.ID
	}
	return row
}

func (item SavedItemRow) channel() string { return item.ChannelID }

const (
	defaultSavedLimit = 50
	maxSavedItems     = 250
	maxSavedPages     = 20
	maxSavedHydration = 50
	// maxSavedPageSize is the largest page saved_list asks saved.list for.
	maxSavedPageSize = 50
)

// SavedAPI is the Slack side of the saved_* tools.
type SavedAPI interface {
	SavedList(ctx context.Context, filter string, limit int, cursor string) (provider.SavedPage, error)
	SavedUpdate(ctx context.Context, update provider.SavedUpdate) error
	SavedAdd(ctx context.Context, add provider.SavedAdd) (provider.SavedItem, error)
	SavedDelete(ctx context.Context, ref provider.SavedRef) error
	SavedClearCompleted(ctx context.Context) error
}

type SavedHandler struct {
	api      SavedAPI
	messages MessagePipeline
	logger   *zap.Logger
	settings Settings
}

func NewSavedHandler(api SavedAPI, messages MessagePipeline, logger *zap.Logger, settings Settings) *SavedHandler {
	return &SavedHandler{api: api, messages: messages, logger: logger, settings: settings}
}

func (h *SavedHandler) SavedListHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	filter, err := parseChoice("filter", request.GetString("filter", ""), savedFilters, savedFilters[0])
	if err != nil {
		return nil, err
	}
	limit := pageLimit(request, defaultSavedLimit, maxSavedItems)
	includeMessages := request.GetBool("include_messages", true)

	mode, err := h.settings.outputMode(request)
	if err != nil {
		return nil, err
	}

	return h.listSaved(ctx, filter, limit, request.GetString("cursor", ""), includeMessages, mode)
}

// listSaved walks saved.list pages and, with includeMessages, fetches each
// saved message. When the call's context ends partway, the rows already
// listed are returned marked partial instead of being discarded.
func (h *SavedHandler) listSaved(ctx context.Context, filter string, limit int, cursor string, includeMessages bool, mode text.OutputMode) (*mcp.CallToolResult, error) {
	cursor, skip, err := decodeSavedCursor(cursor)
	if err != nil {
		return nil, err
	}
	var allItems []SavedItemRow
	var allMessages []Message
	nextCursor := ""
	seen := make(map[string]bool)
	hydrated, skipped := 0, 0
	// stopErr is set once the walk has to stop early. The rest of the page in
	// hand is still listed, without messages, so nextCursor stays a valid
	// resume point.
	var stopErr error
	var partial []string

pages:
	for len(allItems) < limit && stopErr == nil {
		if cursor != "" {
			if err := ctx.Err(); err != nil {
				stopErr = err
				break
			}
		}

		if len(seen) == maxSavedPages {
			partial = append(partial, "saved page limit reached; continue with cursor")
			break
		}
		seen[cursor] = true
		pageSize := min(limit-len(allItems), maxSavedPageSize)
		if filter == savedFilter {
			// Most of a page can be to-dos, which are dropped below.
			pageSize = maxSavedPageSize
		}
		resp, err := h.api.SavedList(ctx, filter, pageSize, cursor)
		if err != nil {
			if len(allItems) > 0 && ctx.Err() != nil {
				stopErr = err
				break
			}
			h.logger.Debug("SavedList failed", zap.Error(err))
			return nil, fmt.Errorf("failed to list saved items: %w", err)
		}
		if len(resp.Items) > pageSize {
			return nil, fmt.Errorf("saved.list exceeded the requested page size; retry with a larger limit")
		}
		nextCursor = resp.NextCursor

		for i, item := range resp.Items {
			if i < skip || !onList(item, filter) {
				continue
			}
			if len(allItems) == limit {
				nextCursor = encodeSavedCursor(cursor, i)
				break pages
			}
			allItems = append(allItems, newSavedItemRow(item))

			if !includeMessages || stopErr != nil || !item.IsMessage() {
				continue
			}
			if err := ctx.Err(); err != nil {
				stopErr = err
				continue
			}
			if hydrated >= maxSavedHydration {
				skipped++
				continue
			}
			hydrated++
			msgs, err := h.savedItemMessages(ctx, item, mode)
			if err != nil {
				stopErr = err
				continue
			}
			allMessages = append(allMessages, msgs...)
		}

		skip = 0
		if resp.NextCursor == "" {
			break
		}
		if seen[resp.NextCursor] {
			nextCursor = ""
			partial = append(partial, "saved.list repeated a cursor; pagination stopped")
			break
		}
		cursor = resp.NextCursor
	}

	if len(allItems) == 0 {
		if stopErr != nil {
			return nil, stopErr
		}
		if len(partial) > 0 && nextCursor == "" {
			return nil, errors.New(partial[0])
		}
	}
	if stopErr != nil {
		h.logger.Warn(capability.SavedList+" stopped early; returning the items listed so far", zap.Int("items", len(allItems)), zap.Error(stopErr))
		partial = append(partial, capability.SavedList+" stopped before the walk finished")
		if includeMessages {
			partial = append(partial, "some rows have no message")
		}
	}
	if skipped > 0 {
		partial = append(partial, fmt.Sprintf("%d messages beyond the fetch limit", skipped)+
			h.messages.availability.toolHint(capability.ConversationsGetMessage, "; use %s with Channel and MsgID", ""))
	}
	meta := SlackResultMeta(nextCursor, partial...)

	if includeMessages && len(allMessages) > 0 {
		opts := h.messages.render(mode, meta)
		opts.sections = []csvSection{{name: "saved_items", rows: &allItems}}
		return marshalMessagesToCSV(allMessages, opts)
	}

	return itemRows(allItems, h.messages.channelLabel, meta)
}

// savedItemMessages fetches one saved message. A Slack failure is logged and
// becomes a placeholder row; an error is returned only when ctx is done, so
// the caller can stop instead of filling the output with placeholders.
func (h *SavedHandler) savedItemMessages(ctx context.Context, item provider.SavedItem, mode text.OutputMode) ([]Message, error) {
	channel := item.Channel()
	msg, err := h.messages.message(ctx, channel, item.Ts)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	placeholder := func(text string) []Message {
		return []Message{{MsgID: item.Ts, Channel: channel, Text: text, Time: unixTimeText(item.DateCreated)}}
	}
	if provider.IsMessageNotFound(err) {
		return placeholder("[saved item: message not found in channel history]"), nil
	}
	if err != nil {
		h.logger.Warn("Failed to fetch saved message",
			zap.String("channel", channel),
			zap.String("ts", item.Ts),
			zap.Error(err))
		return placeholder(unavailablePlaceholder(err)), nil
	}
	return h.messages.rows(ctx, []slack.Message{msg}, channel, true, mode), nil
}

// parseSavedTarget names one existing item: a message by channel and
// timestamp, a custom to-do (Sa...) or a file (F...) by its item ID.
func parseSavedTarget(request mcp.CallToolRequest) (provider.SavedRef, error) {
	channelID := request.GetString("channel_id", "")
	itemID := request.GetString("item_id", "")
	ts, err := optionalTimestamp(request, "timestamp")
	if err != nil {
		return provider.SavedRef{}, err
	}
	switch {
	case itemID != "" && (channelID != "" || ts != ""):
		return provider.SavedRef{}, invalidArguments("pass either channel_id and timestamp, or item_id, not both")
	case itemID != "" && provider.ClassifyID(itemID) == provider.IDReminder:
		return provider.SavedRef{Type: provider.SavedReminder, ID: itemID}, nil
	case itemID != "" && provider.ClassifyID(itemID) == provider.IDFile:
		return provider.SavedRef{Type: provider.SavedFile, ID: itemID}, nil
	case itemID != "":
		return provider.SavedRef{}, invalidArguments(fmt.Sprintf("item_id %q is not a custom to-do (Sa...) or a file (F...)", itemID))
	case channelID == "" || ts == "":
		return provider.SavedRef{}, invalidArguments("channel_id and timestamp are required for a message; use item_id for a custom to-do or a file")
	}
	return provider.SavedRef{Type: provider.SavedMessage, ID: channelID, Ts: ts}, nil
}

// savedDateDue returns the date_due argument as Slack's form value, or "" when it
// was not passed. 0 clears a due date, so absent and zero must stay distinct.
func savedDateDue(request mcp.CallToolRequest) (string, error) {
	due, provided, err := unixSeconds(request, "date_due")
	if err != nil || !provided {
		return "", err
	}
	return strconv.FormatInt(due, 10), nil
}

const savedFilter = "saved"

// savedFilters are the lists saved.list serves, the default first.
var savedFilters = []string{savedFilter, "todo", "completed", "archived"}

// onList reports whether an item saved.list returned belongs to the list asked
// for. Slack's "saved" filter dates from Later and answers everything in
// progress, open to-dos included; only todo_state tells the two apart. It is
// empty on a workspace that does not have To-dos yet.
func onList(item provider.SavedItem, filter string) bool {
	return filter != savedFilter || item.TodoState == "" || item.TodoState == "saved"
}

// A Slack cursor resumes at a page. When the limit is reached inside one,
// saved_list hands out its own cursor: that page's, plus the items to skip.
const savedCursorPrefix = "skip:"

func encodeSavedCursor(pageCursor string, skip int) string {
	return encodeCursor(savedCursorPrefix + strconv.Itoa(skip) + ":" + pageCursor)
}

func decodeSavedCursor(cursor string) (pageCursor string, skip int, err error) {
	value, err := decodeCursor(cursor)
	rest, ours := strings.CutPrefix(value, savedCursorPrefix)
	if err != nil || !ours {
		return cursor, 0, nil
	}
	count, pageCursor, ok := strings.Cut(rest, ":")
	skip, err = strconv.Atoi(count)
	if !ok || err != nil || skip < 0 {
		return "", 0, invalidCursor(cursor)
	}
	return pageCursor, skip, nil
}

var savedTodoStates = []string{"to_do", "saved"}

func validSavedTodoState(state string) bool {
	return state == "" || slices.Contains(savedTodoStates, state)
}

func parseSavedUpdateParams(request mcp.CallToolRequest) (provider.SavedUpdate, error) {
	target, err := parseSavedTarget(request)
	if err != nil {
		return provider.SavedUpdate{}, err
	}
	dateDue, err := savedDateDue(request)
	if err != nil {
		return provider.SavedUpdate{}, err
	}
	params := provider.SavedUpdate{
		SavedRef:  target,
		Mark:      request.GetString("mark", ""),
		TodoState: request.GetString("todo_state", ""),
		DateDue:   dateDue,
	}
	if params.Mark != "" && params.Mark != "completed" && params.Mark != "uncompleted" {
		return provider.SavedUpdate{}, invalidArguments(fmt.Sprintf("mark must be completed or uncompleted, got %q", params.Mark))
	}
	if !validSavedTodoState(params.TodoState) {
		return provider.SavedUpdate{}, invalidArguments(fmt.Sprintf("todo_state must be to_do or saved, got %q", params.TodoState))
	}
	if params.Mark == "" && params.TodoState == "" && params.DateDue == "" {
		return provider.SavedUpdate{}, invalidArguments("at least one of mark, todo_state or date_due must be provided")
	}
	// Without a state, Slack files a reopened item under Saved. It was completed
	// from To-dos, so that is where it goes back to.
	if params.Mark == "uncompleted" && params.TodoState == "" {
		params.TodoState = "to_do"
	}
	return params, nil
}

func (h *SavedHandler) SavedUpdateHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := parseSavedUpdateParams(request)
	if err != nil {
		return nil, err
	}

	if err := h.api.SavedUpdate(ctx, params); err != nil {
		h.logger.Debug("SavedUpdate failed", zap.String("item_id", params.ID), zap.String("ts", params.Ts), zap.Error(err))
		return nil, fmt.Errorf("failed to update saved item: %w", err)
	}

	fallback := fmt.Sprintf("Successfully updated saved item (item_id=%s, ts=%s)", params.ID, params.Ts)
	return NewStructuredResult(savedActionData("update_saved_item", "updated", params.SavedRef), slackMeta(), fallback), nil
}

// parseSavedAddParams builds saved.add arguments from exactly one of text, a
// message (channel_id and timestamp) or file_id. A new item goes to To-dos unless
// todo_state says otherwise.
func parseSavedAddParams(request mcp.CallToolRequest) (provider.SavedAdd, error) {
	body := strings.TrimSpace(request.GetString("text", ""))
	channelID := request.GetString("channel_id", "")
	fileID := request.GetString("file_id", "")
	ts, err := optionalTimestamp(request, "timestamp")
	if err != nil {
		return provider.SavedAdd{}, err
	}
	dateDue, err := savedDateDue(request)
	if err != nil {
		return provider.SavedAdd{}, err
	}

	params := provider.SavedAdd{TodoState: request.GetString("todo_state", ""), DateDue: dateDue}
	if params.TodoState == "" {
		params.TodoState = "to_do"
	}
	if !validSavedTodoState(params.TodoState) {
		return provider.SavedAdd{}, invalidArguments(fmt.Sprintf("todo_state must be to_do or saved, got %q", params.TodoState))
	}
	switch {
	case body != "" && channelID == "" && ts == "" && fileID == "":
		params.SavedRef, params.Text = provider.SavedRef{Type: provider.SavedReminder}, body
	case body == "" && channelID != "" && ts != "" && fileID == "":
		params.SavedRef = provider.SavedRef{Type: provider.SavedMessage, ID: channelID, Ts: ts}
	case body == "" && channelID == "" && ts == "" && fileID != "":
		params.SavedRef = provider.SavedRef{Type: provider.SavedFile, ID: fileID}
	default:
		return provider.SavedAdd{}, invalidArguments("pass exactly one of: text, channel_id with timestamp, or file_id")
	}
	return params, nil
}

func (h *SavedHandler) SavedAddHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := parseSavedAddParams(request)
	if err != nil {
		return nil, err
	}

	item, err := h.api.SavedAdd(ctx, params)
	if err != nil {
		h.logger.Debug("SavedAdd failed", zap.String("item_type", params.Type), zap.Error(err))
		return nil, fmt.Errorf("failed to add saved item: %w", err)
	}

	fallback := fmt.Sprintf("Successfully added saved item (item_id=%s, ts=%s)", item.ID, item.Ts)
	return NewStructuredResult(savedActionData("add_saved_item", "added", provider.SavedRef{Type: params.Type, ID: item.ID, Ts: params.Ts}), slackMeta(), fallback), nil
}

func (h *SavedHandler) SavedDeleteHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	target, err := parseSavedTarget(request)
	if err != nil {
		return nil, err
	}

	if err := h.api.SavedDelete(ctx, target); err != nil {
		h.logger.Debug("SavedDelete failed", zap.String("item_id", target.ID), zap.String("ts", target.Ts), zap.Error(err))
		return nil, fmt.Errorf("failed to delete saved item: %w", err)
	}

	fallback := fmt.Sprintf("Successfully removed saved item (item_id=%s, ts=%s)", target.ID, target.Ts)
	return NewStructuredResult(savedActionData("delete_saved_item", "deleted", target), slackMeta(), fallback), nil
}

func savedActionData(action, status string, ref provider.SavedRef) ActionData {
	return ActionData{Action: action, Status: status, MessageID: ref.Ts, ItemID: ref.ID, ChannelID: ref.Channel()}
}

func (h *SavedHandler) SavedClearCompletedHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	err := h.api.SavedClearCompleted(ctx)
	if err != nil {
		h.logger.Debug("SavedClearCompleted failed", zap.Error(err))
		return nil, fmt.Errorf("failed to clear completed saved items: %w", err)
	}

	return NewStructuredResult(ActionData{Action: "clear_completed_saved_items", Status: "cleared"}, slackMeta(), "Successfully cleared all completed saved items"), nil
}

func (h *SavedHandler) Tools() []ToolDef {
	savedTargetChannel := mcp.WithString("channel_id", mcp.Description("Channel or DM ID of a message (Channel column in saved_list). Use with timestamp."))
	savedTargetTimestamp := mcp.WithString("timestamp", mcp.Description("Message timestamp (MsgID column in saved_list). Use with channel_id."))
	savedTargetItemID := mcp.WithString("item_id", mcp.Description("ID of a custom to-do (Sa...) or a file (F...), from the ItemID column in saved_list. Use instead of channel_id and timestamp."))
	savedTodoState := func(description string) mcp.ToolOption {
		return mcp.WithString("todo_state", mcp.Enum(savedTodoStates...), mcp.Description(description))
	}

	return []ToolDef{
		{Name: capability.SavedList, Run: h.SavedListHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("List items from Slack's To-dos tab and Saved section. Returns CSV: with include_messages=true the message rows come first, then a `#saved_items:` line and an item table (Channel,MsgID,DateCreated,DateDue,State,Type,TodoState,ItemID,Text). Channel and MsgID identify a message; ItemID identifies a custom to-do or a file. Needs a Slack browser session (xoxc/xoxd)."),
			mcp.WithString("filter",
				mcp.Description("Which list: 'saved' (Saved section, default), 'todo' (To-dos in progress), 'completed' (completed to-dos), 'archived' (empty since Slack moved archived items to Saved)."),
				mcp.Enum(savedFilters...),
				mcp.DefaultString(savedFilters[0]),
			),
			mcp.WithNumber("limit",
				mcp.Description(fmt.Sprintf("Maximum number of items to return from this page (capped at %d). Up to %d messages fetched. Default is %d.", maxSavedItems, maxSavedHydration, defaultSavedLimit)),
				mcp.DefaultNumber(defaultSavedLimit),
			),
			cursorOption(),
			mcp.WithBoolean("include_messages",
				mcp.Description("If true (default), fetches the actual saved message content. If false, returns metadata only."),
				mcp.DefaultBool(true),
			),
			detailOption(),
		}},
		{Name: capability.SavedAdd, Run: h.SavedAddHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Add a to-do or saved item: a custom to-do from text, a message, or a file. Pass exactly one of text, channel_id with timestamp, or file_id. Private to the user; nothing is posted."),
			mcp.WithString("text", mcp.Description("Text of a custom to-do.")),
			mcp.WithString("channel_id", mcp.Description("Channel or DM ID of the message to add. Use with timestamp.")),
			mcp.WithString("timestamp", mcp.Description("Timestamp of the message to add. Use with channel_id.")),
			mcp.WithString("file_id", mcp.Description("ID of the file to add (F...).")),
			savedTodoState("List to add to: to_do (To-dos tab, default) or saved (Saved section)."),
			mcp.WithNumber("date_due", mcp.Description("Unix timestamp for a reminder.")),
		}},
		{Name: capability.SavedUpdate, Run: h.SavedUpdateHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Update a to-do or saved item: complete or reopen it, move it between To-dos and Saved, or set or clear its reminder. Identify it with channel_id and timestamp, or item_id. Moving an item to Saved clears its reminder."),
			savedTargetChannel,
			savedTargetTimestamp,
			savedTargetItemID,
			mcp.WithString("mark",
				mcp.Enum("completed", "uncompleted"),
				mcp.Description("completed marks the item done; uncompleted reopens it."),
			),
			savedTodoState("Move the item: to_do (To-dos tab) or saved (Saved section)."),
			mcp.WithNumber("date_due",
				mcp.Description("Unix timestamp for due date/reminder. Set to 0 to clear."),
			),
		}},
		{Name: capability.SavedDelete, Run: h.SavedDeleteHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Remove one item from To-dos or Saved. A message or file stays where it is; a custom to-do is deleted. Identify it with channel_id and timestamp, or item_id."),
			savedTargetChannel,
			savedTargetTimestamp,
			savedTargetItemID,
		}},
		{Name: capability.SavedClearCompleted, Run: h.SavedClearCompletedHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Clear all completed items from To-dos. This is a bulk operation that removes all items with state='completed'."),
		}},
	}
}

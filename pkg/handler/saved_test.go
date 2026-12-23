package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/text"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const savedItemsHeader = "Channel,MsgID,DateCreated,DateDue,State,Type,TodoState,ItemID,Text"

func savedFixtureItems() []SavedItemRow {
	return []SavedItemRow{
		{
			ChannelID:   "C0AJMCRNH0U",
			Ts:          "1772680334.954409",
			DateCreated: "2026-03-03 12:00",
			DateDue:     "",
			State:       "in_progress",
		},
		{
			ChannelID:   "D0AGSQXLJHG",
			Ts:          "1771941381.234049",
			DateCreated: "2026-02-25 08:30",
			DateDue:     "2026-03-01 15:00",
			State:       "in_progress",
		},
	}
}

func savedFixtureChannelName(id string) string {
	return map[string]string{"C0AJMCRNH0U": "#wg-feast-ui", "D0AGSQXLJHG": "@john"}[id]
}

func TestUnitRenderSavedItems(t *testing.T) {
	t.Run("rows carry the bare channel ID, names go in the legend, cursor in meta", func(t *testing.T) {
		res, err := itemRows(savedFixtureItems(), savedFixtureChannelName, SlackResultMeta("next-page"))
		require.NoError(t, err)
		assert.Nil(t, res.StructuredContent)

		lines := strings.Split(csvResultBody(t, res), "\n")
		assert.Equal(t, "#channels: C0AJMCRNH0U=#wg-feast-ui, D0AGSQXLJHG=@john", lines[0])
		assert.Equal(t, "#next_cursor: next-page", lines[1])
		assert.Equal(t, savedItemsHeader, lines[2])
		assert.Equal(t, "C0AJMCRNH0U,1772680334.954409,2026-03-03 12:00,,in_progress,,,,", lines[3])
		assert.Equal(t, "D0AGSQXLJHG,1771941381.234049,2026-02-25 08:30,2026-03-01 15:00,in_progress,,,,", lines[4])
	})

	t.Run("no items is a header-only CSV", func(t *testing.T) {
		res, err := itemRows([]SavedItemRow(nil), savedFixtureChannelName, slackMeta())
		require.NoError(t, err)
		assert.Equal(t, savedItemsHeader+"\n", csvResultBody(t, res))
	})
}

// saved_list and activity_unreads append their item table after the messages.
func TestUnitMessagesTrailerSection(t *testing.T) {
	savedItems := savedFixtureItems()
	activityItems := activityFixtureItems()
	tests := []struct {
		name     string
		meta     ResultMeta
		metaLine string
		section  csvSection
		header   string
	}{
		{"saved_items", SlackResultMeta("next-page"), "#next_cursor: next-page", csvSection{name: "saved_items", rows: &savedItems}, savedItemsHeader},
		{"activity_items", SlackResultMeta("", "1 activity threads could not be fetched"), "#partial: 1 activity threads could not be fetched", csvSection{name: "activity_items", rows: &activityItems}, activityItemsHeader},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := marshalMessagesToCSV(compactCSVFixtureMessagesN(1), renderOptions{mode: text.ModeStandard, meta: tt.meta, sections: []csvSection{tt.section}})
			require.NoError(t, err)
			assert.Nil(t, res.StructuredContent)

			lines := strings.Split(csvResultBody(t, res), "\n")
			assert.True(t, strings.HasPrefix(lines[0], "#attachments: "), "the fixture message carries a file: %s", lines[0])
			assert.Equal(t, tt.metaLine, lines[1])
			assert.True(t, strings.HasPrefix(lines[2], "User,Channel,"), lines[2])
			assert.Equal(t, "#"+tt.name+":", lines[4])
			assert.Equal(t, tt.header, lines[5])
			assert.Len(t, lines, 9, "two item rows follow the section header; body ends with a newline")
		})
	}
}

func TestUnitUnavailablePlaceholderNamesTheFailure(t *testing.T) {
	assert.Equal(t, "[message content unavailable: channel access denied]", unavailablePlaceholder(slack.SlackErrorResponse{Err: "channel_not_found"}))
	assert.Equal(t, "[message content unavailable: channel access denied]", unavailablePlaceholder(slack.SlackErrorResponse{Err: "missing_scope"}))
	assert.Equal(t, "[message content unavailable: rate_limited]", unavailablePlaceholder(&slack.RateLimitedError{}))
	assert.Equal(t, "[message content unavailable: tool_error]", unavailablePlaceholder(errors.New("boom")))
}

// Schema documents date_due: 0 to clear a due date; explicit zero must differ from absent key.
func TestUnitParseSavedUpdateParams(t *testing.T) {
	message := map[string]any{"channel_id": "C1", "timestamp": "1712345678.000001"}
	with := func(base map[string]any, extra map[string]any) map[string]any {
		merged := map[string]any{}
		for k, v := range base {
			merged[k] = v
		}
		for k, v := range extra {
			merged[k] = v
		}
		return merged
	}
	tests := []struct {
		name    string
		args    map[string]any
		wantErr string
		want    provider.SavedUpdate
	}{
		{
			name: "explicit date_due 0 clears the due date",
			args: with(message, map[string]any{"date_due": 0}),
			want: provider.SavedUpdate{SavedRef: provider.SavedRef{Type: "message", ID: "C1", Ts: "1712345678.000001"}, DateDue: "0"},
		},
		{
			name: "explicit date_due 0 as json float clears the due date",
			args: with(message, map[string]any{"date_due": float64(0)}),
			want: provider.SavedUpdate{SavedRef: provider.SavedRef{Type: "message", ID: "C1", Ts: "1712345678.000001"}, DateDue: "0"},
		},
		{
			name: "mark alone is accepted",
			args: with(message, map[string]any{"mark": "completed"}),
			want: provider.SavedUpdate{SavedRef: provider.SavedRef{Type: "message", ID: "C1", Ts: "1712345678.000001"}, Mark: "completed"},
		},
		{
			name: "date_due alone is accepted",
			args: with(message, map[string]any{"date_due": 1772521200}),
			want: provider.SavedUpdate{SavedRef: provider.SavedRef{Type: "message", ID: "C1", Ts: "1712345678.000001"}, DateDue: "1772521200"},
		},
		{
			name: "todo_state alone moves the item",
			args: with(message, map[string]any{"todo_state": "saved"}),
			want: provider.SavedUpdate{SavedRef: provider.SavedRef{Type: "message", ID: "C1", Ts: "1712345678.000001"}, TodoState: "saved"},
		},
		{
			name: "reopening goes back to To-dos",
			args: with(message, map[string]any{"mark": "uncompleted"}),
			want: provider.SavedUpdate{SavedRef: provider.SavedRef{Type: "message", ID: "C1", Ts: "1712345678.000001"}, Mark: "uncompleted", TodoState: "to_do"},
		},
		{
			name: "reopening keeps an explicit list",
			args: with(message, map[string]any{"mark": "uncompleted", "todo_state": "saved"}),
			want: provider.SavedUpdate{SavedRef: provider.SavedRef{Type: "message", ID: "C1", Ts: "1712345678.000001"}, Mark: "uncompleted", TodoState: "saved"},
		},
		{
			name: "a custom to-do is addressed by item_id",
			args: map[string]any{"item_id": "Sa0CD69VBVKR", "mark": "completed"},
			want: provider.SavedUpdate{SavedRef: provider.SavedRef{Type: "reminder", ID: "Sa0CD69VBVKR"}, Mark: "completed"},
		},
		{
			name: "a file is addressed by item_id",
			args: map[string]any{"item_id": "F123", "todo_state": "to_do"},
			want: provider.SavedUpdate{SavedRef: provider.SavedRef{Type: "file", ID: "F123"}, TodoState: "to_do"},
		},
		{name: "no change is rejected", args: message, wantErr: "at least one of mark, todo_state or date_due"},
		{name: "unknown mark is rejected", args: with(message, map[string]any{"mark": "done"}), wantErr: "mark must be"},
		{name: "unknown todo_state is rejected", args: with(message, map[string]any{"todo_state": "later"}), wantErr: "todo_state must be"},
		{name: "missing channel_id is rejected", args: map[string]any{"timestamp": "1712345678.000001", "mark": "completed"}, wantErr: "channel_id and timestamp are required"},
		{name: "missing ts is rejected", args: map[string]any{"channel_id": "C1", "mark": "completed"}, wantErr: "channel_id and timestamp are required"},
		{name: "both target forms are rejected", args: with(message, map[string]any{"item_id": "Sa1", "mark": "completed"}), wantErr: "not both"},
		{name: "unknown item_id is rejected", args: map[string]any{"item_id": "C1", "mark": "completed"}, wantErr: "not a custom to-do"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := mcp.CallToolRequest{}
			req.Params.Arguments = tt.args

			got, err := parseSavedUpdateParams(req)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestUnitParseSavedAddParams(t *testing.T) {
	parse := func(args map[string]any) (provider.SavedAdd, error) {
		req := mcp.CallToolRequest{}
		req.Params.Arguments = args
		return parseSavedAddParams(req)
	}

	custom, err := parse(map[string]any{"text": "Call Sam", "date_due": 1772521200})
	require.NoError(t, err)
	assert.Equal(t, "reminder", custom.Type)
	assert.Equal(t, "to_do", custom.TodoState, "a new item goes to To-dos by default")
	assert.Equal(t, "1772521200", custom.DateDue)
	assert.Equal(t, "Call Sam", custom.Text)

	message, err := parse(map[string]any{"channel_id": "C1", "timestamp": "1712345678.000001", "todo_state": "saved"})
	require.NoError(t, err)
	assert.Equal(t, provider.SavedAdd{SavedRef: provider.SavedRef{Type: "message", ID: "C1", Ts: "1712345678.000001"}, TodoState: "saved"}, message)

	file, err := parse(map[string]any{"file_id": "F1"})
	require.NoError(t, err)
	assert.Equal(t, provider.SavedAdd{SavedRef: provider.SavedRef{Type: "file", ID: "F1"}, TodoState: "to_do"}, file)

	for _, args := range []map[string]any{
		{},
		{"text": "   "},
		{"channel_id": "C1"},
		{"timestamp": "1712345678.000001"},
		{"text": "x", "file_id": "F1"},
		{"text": "x", "channel_id": "C1", "timestamp": "1712345678.000001"},
		{"channel_id": "C1", "timestamp": "1712345678.000001", "file_id": "F1"},
	} {
		_, err := parse(args)
		assert.ErrorContains(t, err, "exactly one of", "%v", args)
	}
	_, err = parse(map[string]any{"text": "x", "todo_state": "later"})
	assert.ErrorContains(t, err, "todo_state must be")
}

func TestUnitListSavedShowsCustomToDosWithoutFetchingMessages(t *testing.T) {
	var fetched []string
	var body slack.Blocks
	require.NoError(t, json.Unmarshal([]byte(`[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"Call Sam"}]}]}]`), &body))
	page := provider.SavedPage{Items: []provider.SavedItem{
		{SavedRef: provider.SavedRef{ID: "Sa1", Type: "reminder"}, State: "in_progress", TodoState: "to_do", Description: body},
		{SavedRef: provider.SavedRef{ID: "F1", Type: "file"}, State: "in_progress", TodoState: "to_do"},
	}}
	h := newStubSavedHandler([]provider.SavedPage{page}, nil, func(ts string) { fetched = append(fetched, ts) })

	res, err := served(h.listSaved(context.Background(), "todo", 50, "", true, text.ModeStandard))
	require.NoError(t, err)
	assert.Empty(t, fetched, "only a message has history to fetch")

	csvBody := csvResultBody(t, res)
	assert.Contains(t, csvBody, ",,,,in_progress,reminder,to_do,Sa1,Call Sam")
	assert.Contains(t, csvBody, ",,,,in_progress,file,to_do,F1,")
}

// newStubSavedHandler serves one saved.list page per call from pages and
// runs onPage after each. Every saved message exists, with the text
// "saved <ts>"; onFetch runs before each message fetch.
func newStubSavedHandler(pages []provider.SavedPage, onPage func(n int), onFetch func(ts string)) *SavedHandler {
	slackFake := &fakeSlack{savedPages: pages, onSavedPage: onPage, messages: map[[2]string]slack.Message{}}
	for _, page := range pages {
		for _, item := range page.Items {
			if item.IsMessage() {
				slackFake.messages[[2]string{item.Channel(), item.Ts}] = slack.Message{Msg: slack.Msg{Timestamp: item.Ts, Text: "saved " + item.Ts}}
			}
		}
	}
	if onFetch != nil {
		slackFake.onGetMessage = func(_, ts string) { onFetch(ts) }
	}
	return NewSavedHandler(slackFake, slackFake.pipeline(), zap.NewNop(), Settings{})
}

func savedPage(nextCursor string, ts ...string) provider.SavedPage {
	var page provider.SavedPage
	for _, t := range ts {
		page.Items = append(page.Items, provider.SavedItem{SavedRef: provider.SavedRef{ID: "C1", Ts: t}, State: "in_progress"})
	}
	page.NextCursor = nextCursor
	return page
}

func TestUnitSavedListKeepsRowsWhenStoppedBetweenPages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newStubSavedHandler([]provider.SavedPage{savedPage("c2", "1.0", "2.0")}, func(int) { cancel() }, nil)

	res, err := served(h.listSaved(ctx, "saved", 50, "", false, text.ModeStandard))
	require.NoError(t, err)
	require.False(t, res.IsError, "the first page was listed; a stop before page two must not discard it")
	out := ResultText(res)
	assert.Contains(t, out, "#partial: ")
	assert.Contains(t, out, "#next_cursor: c2", "resume from the page that was not fetched")
	assert.Contains(t, out, "C1,1.0,")
	assert.Contains(t, out, "C1,2.0,")
}

func TestUnitSavedListListsTheRestOfThePageWhenStoppedMidPage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The stop lands while 2.0 is being fetched, so that message is dropped.
	h := newStubSavedHandler([]provider.SavedPage{savedPage("c2", "1.0", "2.0", "3.0")}, nil, func(ts string) {
		if ts == "2.0" {
			cancel()
		}
	})

	res, err := served(h.listSaved(ctx, "saved", 50, "", true, text.ModeStandard))
	require.NoError(t, err)
	require.False(t, res.IsError)
	out := ResultText(res)
	assert.Contains(t, out, "#partial: ")
	assert.Contains(t, out, "#next_cursor: c2", "every row of the page is listed, so the cursor still resumes cleanly")
	assert.Contains(t, out, "saved 1.0", "the message fetched before the stop is kept")
	assert.NotContains(t, out, "saved 2.0", "no message fetch after the stop")
	for _, ts := range []string{"1.0", "2.0", "3.0"} {
		assert.Contains(t, out, "C1,"+ts+",", "row %s is listed in #saved_items", ts)
	}
}

func TestUnitSavedListStoppedBeforeAnyRowIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := newStubSavedHandler(nil, nil, nil)

	res, err := served(h.listSaved(ctx, "saved", 50, "c1", false, text.ModeStandard))
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, ResultText(res), "cancelled")
}

func TestUnitSavedListCompleteWalkIsNotPartial(t *testing.T) {
	h := newStubSavedHandler([]provider.SavedPage{savedPage("c2", "1.0"), savedPage("", "2.0")}, nil, nil)

	res, err := served(h.listSaved(context.Background(), "saved", 50, "", true, text.ModeStandard))
	require.NoError(t, err)
	out := ResultText(res)
	assert.NotContains(t, out, "#partial:")
	assert.NotContains(t, out, "#next_cursor:")
	assert.Contains(t, out, "saved 1.0")
	assert.Contains(t, out, "saved 2.0")
}

func TestUnitSavedDateDueThatIsNotATimeDoesNotClearIt(t *testing.T) {
	_, err := parseSavedUpdateParams(toolRequest(map[string]any{"item_id": "Sa1", "date_due": "tomorrow"}))
	assert.ErrorContains(t, err, "date_due must be")
	_, err = parseSavedAddParams(toolRequest(map[string]any{"text": "x", "date_due": "tomorrow"}))
	assert.ErrorContains(t, err, "date_due must be")
}

func TestUnitSavedAddTreatsAnEmptyTodoStateAsTheDefault(t *testing.T) {
	params, err := parseSavedAddParams(toolRequest(map[string]any{"text": "x", "todo_state": ""}))
	require.NoError(t, err)
	assert.Equal(t, "to_do", params.TodoState)
}

func TestUnitSavedListRejectsAnUnknownFilter(t *testing.T) {
	h := newStubSavedHandler(nil, nil, nil)
	_, err := h.SavedListHandler(t.Context(), toolRequest(map[string]any{"filter": "in_progress"}))
	assert.EqualError(t, err, `unsupported filter "in_progress": must be one of saved, todo, completed, archived`)
}

func TestUnitSavedListShowsASavedActivityMessage(t *testing.T) {
	const ts = "1712345678.000001"
	h := newStubSavedHandler([]provider.SavedPage{savedPage("", ts)}, nil, nil)
	fake := h.api.(*fakeSlack)
	fake.messages[[2]string{"C1", ts}] = slack.Message{Msg: slack.Msg{Timestamp: ts, SubType: "channel_topic", Text: "set the channel topic"}}
	result, err := h.SavedListHandler(t.Context(), toolRequest(nil))
	require.NoError(t, err)
	assert.Contains(t, ResultText(result), "set the channel topic")
}

func savedItem(ts, todoState string) provider.SavedItem {
	return provider.SavedItem{SavedRef: provider.SavedRef{ID: "C1", Ts: ts}, State: "in_progress", TodoState: todoState}
}

// Slack's "saved" filter also answers open to-dos.
func TestUnitSavedListLeavesToDosOutOfSaved(t *testing.T) {
	page := provider.SavedPage{Items: []provider.SavedItem{savedItem("1.0", "to_do"), savedItem("2.0", "saved"), savedItem("3.0", "")}}
	list := func(filter string) string {
		res, err := served(newStubSavedHandler([]provider.SavedPage{page}, nil, nil).
			listSaved(t.Context(), filter, 50, "", false, text.ModeStandard))
		require.NoError(t, err)
		return ResultText(res)
	}
	saved := list("saved")
	assert.NotContains(t, saved, "C1,1.0,")
	assert.Contains(t, saved, "C1,2.0,")
	assert.Contains(t, saved, "C1,3.0,", "a workspace without To-dos has no todo_state")
	assert.Contains(t, list("todo"), "C1,1.0,")
}

func TestUnitSavedListResumesInsideAPage(t *testing.T) {
	page := provider.SavedPage{NextCursor: "c3", Items: []provider.SavedItem{
		savedItem("1.0", "saved"), savedItem("2.0", "to_do"), savedItem("3.0", "saved"), savedItem("4.0", "saved"),
	}}
	// Slack serves the same page to both calls: the second resumes inside it.
	h := newStubSavedHandler([]provider.SavedPage{page, page}, nil, nil)
	list := func(cursor string) string {
		res, err := served(h.listSaved(t.Context(), "saved", 2, cursor, false, text.ModeStandard))
		require.NoError(t, err)
		return ResultText(res)
	}

	first := list("c2")
	assert.Contains(t, first, "C1,1.0,")
	assert.Contains(t, first, "C1,3.0,")
	assert.NotContains(t, first, "C1,4.0,")
	cursor := encodeSavedCursor("c2", 3)
	assert.Contains(t, first, "#next_cursor: "+cursor)

	h.api.(*fakeSlack).savedPages = append(h.api.(*fakeSlack).savedPages, provider.SavedPage{})
	second := list(cursor)
	assert.NotContains(t, second, "C1,3.0,")
	assert.Contains(t, second, "C1,4.0,")
	assert.NotContains(t, second, "#next_cursor:")

	pageCursor, skip, err := decodeSavedCursor(cursor)
	require.NoError(t, err)
	assert.Equal(t, "c2", pageCursor)
	assert.Equal(t, 3, skip)
	_, _, err = decodeSavedCursor(encodeCursor("skip:x:c2"))
	assert.ErrorContains(t, err, "invalid cursor")
}

func TestUnitSavedListOffersACursorAfterPagesOfOnlyToDos(t *testing.T) {
	var pages []provider.SavedPage
	for i := range maxSavedPages {
		pages = append(pages, provider.SavedPage{NextCursor: fmt.Sprintf("c%d", i+1), Items: []provider.SavedItem{savedItem("1.0", "to_do")}})
	}
	res, err := served(newStubSavedHandler(pages, nil, nil).listSaved(t.Context(), "saved", 1, "", false, text.ModeStandard))
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.Contains(t, ResultText(res), fmt.Sprintf("#next_cursor: c%d", maxSavedPages))
}

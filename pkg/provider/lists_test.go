package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/slackhttp"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (f *fakeSlack) lists() *ListsClient { return f.provider(ModeUserOAuth).Lists() }

func TestUnitListsClientExactMethodsAndJSON(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		wantJSON string
		response string
		invoke   func(context.Context, *ListsClient) error
	}{
		{
			name: "create list", method: "slackLists.create",
			wantJSON: `{"name":"Sprint","schema":[{"key":"title","name":"Title","type":"text","is_primary_column":true}]}`,
			response: `{"ok":true,"list_id":"F1","list_metadata":{"schema":[{"id":"Col1","key":"title","name":"Title","type":"text"}]}}`,
			invoke: func(ctx context.Context, client *ListsClient) error {
				id, metadata, err := client.CreateList(ctx, CreateListRequest{Name: "Sprint", Schema: []ListColumn{{Key: "title", Name: "Title", Type: "text", IsPrimaryColumn: true}}})
				assert.Equal(t, "F1", id)
				assert.Equal(t, "F1", metadata.ID)
				return err
			},
		},
		{
			name: "update list", method: "slackLists.update",
			wantJSON: `{"id":"F1","name":"Renamed"}`, response: `{"ok":true}`,
			invoke: func(ctx context.Context, client *ListsClient) error {
				return client.UpdateList(ctx, UpdateListRequest{ID: "F1", Name: "Renamed"})
			},
		},
		{
			name: "create item", method: "slackLists.items.create",
			wantJSON: `{"list_id":"F1","initial_fields":[{"column_id":"Col1","select":["doing"]}]}`,
			response: `{"ok":true,"item":{"id":"Rec1","list_id":"F1","fields":[{"column_id":"Col1","select":["doing"]}]}}`,
			invoke: func(ctx context.Context, client *ListsClient) error {
				item, err := client.CreateItem(ctx, CreateListItemRequest{ListID: "F1", InitialFields: []ListFieldValue{{ColumnID: "Col1", Select: stringValues("doing")}}})
				assert.Equal(t, "Rec1", item.ID)
				require.NotNil(t, item.Fields[0].Select)
				assert.Equal(t, []string{"doing"}, *item.Fields[0].Select)
				return err
			},
		},
		{
			name: "update cells", method: "slackLists.items.update",
			wantJSON: `{"list_id":"F1","cells":[{"column_id":"Col1","row_id":"Rec1","date":["2026-08-09"]}]}`,
			response: `{"ok":true}`,
			invoke: func(ctx context.Context, client *ListsClient) error {
				return client.UpdateItems(ctx, UpdateListItemsRequest{ListID: "F1", Cells: []ListFieldValue{{ColumnID: "Col1", RowID: "Rec1", Date: stringValues("2026-08-09")}}})
			},
		},
		{
			name: "item info", method: "slackLists.items.info",
			wantJSON: `{"id":"Rec1","list_id":"F1"}`,
			response: `{"ok":true,"record":{"id":"Rec1","list_id":"F1","fields":[]}}`,
			invoke: func(ctx context.Context, client *ListsClient) error {
				_, err := client.GetItem(ctx, "F1", "Rec1")
				return err
			},
		},
		{
			name: "delete item", method: "slackLists.items.delete",
			wantJSON: `{"id":"Rec1","list_id":"F1"}`, response: `{"ok":true}`,
			invoke: func(ctx context.Context, client *ListsClient) error { return client.DeleteItem(ctx, "F1", "Rec1") },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := alwaysAnswer(test.response)
			require.NoError(t, test.invoke(context.Background(), fake.lists()))
			call := fake.only(t)
			assert.Equal(t, "https://slack.com/api/"+test.method, call.URL)
			assert.Equal(t, "Bearer xoxp-test", call.Header.Get("Authorization"))
			assert.JSONEq(t, test.wantJSON, call.Body)
		})
	}
}

func TestUnitListsItemsPaginationAndFieldRoundTrip(t *testing.T) {
	fake := alwaysAnswer(`{
		"ok":true,
		"items":[{"id":"Rec1","list_id":"F1","updated_timestamp":"123.456","fields":[{"column_id":"ColText","text":"Task","select":["doing"],"user":["U1"],"date":["2026-08-09"]}]}],
		"response_metadata":{"next_cursor":"after"}
	}`)
	archived := false
	page, err := fake.lists().ListItems(context.Background(), ListItemsRequest{ListID: "F1", Limit: 25, Cursor: "next", Archived: &archived})
	require.NoError(t, err)
	assert.JSONEq(t, `{"list_id":"F1","limit":25,"cursor":"next","archived":false}`, fake.only(t).Body)
	assert.Equal(t, "after", page.NextCursor)
	assert.Equal(t, "Task", page.Items[0].Fields[0].Text)
}

func TestUnitListsClientKeepsSlackErrors(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		response   string
		retryAfter string
		slackCode  string
		wait       time.Duration
	}{
		{"Slack error", 200, `{"ok":false,"error":"plan_upgrade_required"}`, "", "plan_upgrade_required", 0},
		{"rate limit", 429, `{"ok":false,"error":"ratelimited"}`, "7", "", 7 * time.Second},
		{"rate limit without header", 429, `{"ok":false,"error":"ratelimited"}`, "", "", 5 * time.Second},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { // retries wait out Retry-After
				fake := newFakeSlack(func(slackCall) *http.Response {
					response := respond(test.status, test.response)
					response.Header.Set("Retry-After", test.retryAfter)
					return response
				})
				_, err := fake.lists().ListItems(context.Background(), ListItemsRequest{ListID: "F1"})
				if test.slackCode != "" {
					var slackErr slack.SlackErrorResponse
					require.ErrorAs(t, err, &slackErr)
					assert.Equal(t, test.slackCode, slackErr.Err)
					return
				}
				var limited *slack.RateLimitedError
				require.ErrorAs(t, err, &limited)
				assert.Equal(t, test.wait, limited.RetryAfter)
			})
		})
	}
}

func TestUnitListsRejectUnsupportedFieldTypeBeforeHTTP(t *testing.T) {
	fake := alwaysAnswer(`{"ok":true}`)
	client := fake.lists()
	_, _, err := client.CreateList(context.Background(), CreateListRequest{
		Name: "Bad", Schema: []ListColumn{{Key: "mystery", Name: "Mystery", Type: "quantum"}},
	})
	var unsupported *UnsupportedListFieldTypeError
	require.ErrorAs(t, err, &unsupported)
	assert.Equal(t, "quantum", unsupported.Type)
	assert.ErrorIs(t, err, ErrInvalidListInput)

	_, err = client.CreateItem(context.Background(), CreateListItemRequest{ListID: "F1", InitialFields: []ListFieldValue{{}}})
	assert.ErrorIs(t, err, ErrInvalidListInput)
	assert.EqualError(t, err, "Slack List field column_id is required")
	assert.Empty(t, fake.recorded())
}

func TestUnitListsOfficialFixtureCompatibility(t *testing.T) {
	fixture := `{"id":"Rec018ALE9718","list_id":"F1234567","date_created":1758744345,"created_by":"W0AB1CDE2","updated_by":"W0AB1CDE2","updated_timestamp":"1758744346","fields":[{"key":"ready","value":true,"checkbox":[true],"column_id":"ColBool"},{"key":"estimate","value":3,"number":[3],"column_id":"ColNumber"},{"key":"empty","value":null,"column_id":"ColEmpty"},{"key":"website","value":"Slack","link":[{"originalUrl":"https://docs.slack.dev/","attachment":null,"displayAsUrl":false,"displayName":"Slack Developer Docs"}],"column_id":"ColLink"}]}`
	var item ListItem
	require.NoError(t, json.Unmarshal([]byte(fixture), &item))
	raw, err := json.Marshal(item)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"updated_timestamp":"1758744346"`)
	assert.JSONEq(t, `true`, string(item.Fields[0].Value))
	assert.JSONEq(t, `3`, string(item.Fields[1].Value))
	assert.Equal(t, "null", string(item.Fields[2].Value))
	require.NotNil(t, item.Fields[3].Link)
	link := (*item.Fields[3].Link)[0]
	assert.Equal(t, "https://docs.slack.dev/", link.OriginalURL)
	require.NotNil(t, link.DisplayAsURL)
	assert.False(t, *link.DisplayAsURL)
	assert.Equal(t, "Slack Developer Docs", link.DisplayName)
}

func TestUnitListsMutationResponseFailuresAreUnreadableReplies(t *testing.T) {
	tests := []struct {
		name   string
		fake   *fakeSlack
		invoke func(*ListsClient) error
	}{
		{
			name: "body read",
			fake: newFakeSlack(func(slackCall) *http.Response {
				return &http.Response{StatusCode: http.StatusOK, Body: readErrorBody{}}
			}),
			invoke: func(client *ListsClient) error {
				return client.UpdateList(context.Background(), UpdateListRequest{ID: "F1", Name: "Renamed"})
			},
		},
		{
			name: "envelope decode",
			fake: alwaysAnswer(`{"ok":true`),
			invoke: func(client *ListsClient) error {
				return client.UpdateList(context.Background(), UpdateListRequest{ID: "F1", Name: "Renamed"})
			},
		},
		{
			name: "result decode",
			fake: alwaysAnswer(`{"ok":true,"item":{"fields":"invalid"}}`),
			invoke: func(client *ListsClient) error {
				_, err := client.CreateItem(context.Background(), CreateListItemRequest{ListID: "F1"})
				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.ErrorIs(t, test.invoke(test.fake.lists()), slackhttp.ErrUnreadableReply)
		})
	}
}

type readErrorBody struct{}

func (readErrorBody) Read([]byte) (int, error) { return 0, fmt.Errorf("fixture read failure") }
func (readErrorBody) Close() error             { return nil }

func stringValues(values ...string) *[]string { return &values }

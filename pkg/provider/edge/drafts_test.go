package edge

import (
	"context"
	"encoding/json"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestDraftBrowserEndpointsUseVerifiedForms(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		body   string
		keys   string
		call   func(*Client) error
		assert func(*testing.T, url.Values)
	}{
		{
			name: "create", path: "/api/drafts.create", body: `{"ok":true,"draft":{"id":"Dr1","last_updated_ts":"1.0000000"}}`,
			keys: "_x_app_name,_x_mode,_x_reason,_x_sonic,blocks,client_msg_id,destinations,file_ids,is_from_composer,token",
			call: func(c *Client) error { _, err := c.DraftCreate(context.Background(), "C1", "", "hello"); return err },
			assert: func(t *testing.T, form url.Values) {
				if form.Get("is_from_composer") != "true" || form.Get("file_ids") != "[]" || uuid.Validate(form.Get("client_msg_id")) != nil {
					t.Fatalf("incomplete create form: %v", form)
				}
				if got := form.Get("blocks"); got != `[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"hello"}]}]}]` {
					t.Fatalf("blocks = %s", got)
				}
				if got := form.Get("destinations"); got != `[{"channel_id":"C1"}]` {
					t.Fatalf("destinations = %s", got)
				}
			},
		},
		{
			name: "update", path: "/api/drafts.update", body: `{"ok":true,"draft":{"id":"Dr1"}}`,
			keys: "_x_app_name,_x_mode,_x_reason,_x_sonic,blocks,client_last_updated_ts,client_msg_id,destinations,draft_id,file_ids,token",
			call: func(c *Client) error {
				_, err := c.DraftUpdate(context.Background(), "Dr1", "123.4", "C1", "9.000001", "edited")
				return err
			},
			assert: func(t *testing.T, form url.Values) {
				if form.Get("draft_id") != "Dr1" || form.Get("client_last_updated_ts") != "123.4000000" {
					t.Fatalf("wrong update binding: %v", form)
				}
				assertDraftJSON(t, form, "destinations", "thread_ts", "9.000001")
			},
		},
		{
			name: "delete", path: "/api/drafts.delete", body: `{"ok":true}`,
			keys: "_x_app_name,_x_mode,_x_reason,_x_sonic,client_last_updated_ts,draft_id,token",
			call: func(c *Client) error { return c.DraftDelete(context.Background(), "Dr1", "123.4") },
			assert: func(t *testing.T, form url.Values) {
				if form.Get("draft_id") != "Dr1" || form.Get("client_last_updated_ts") != "123.4000000" {
					t.Fatalf("wrong delete binding: %v", form)
				}
			},
		},
		{
			name: "list", path: "/api/drafts.list", body: `{"ok":true,"drafts":[{"id":"Dr1"}],"next_ts":"next"}`,
			keys: "_x_app_name,_x_mode,_x_reason,_x_sonic,is_active,limit,next_ts,token",
			call: func(c *Client) error {
				drafts, next, err := c.DraftsList(context.Background(), 25, true, "cursor")
				if err == nil && len(drafts) != 1 {
					t.Fatalf("wrong drafts: %#v", drafts)
				}
				if err == nil && next != "next" {
					t.Fatalf("next = %q", next)
				}
				return err
			},
			assert: func(t *testing.T, form url.Values) {
				if form.Get("limit") != "25" || form.Get("is_active") != "true" || form.Get("next_ts") != "cursor" {
					t.Fatalf("wrong list form: %v", form)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, form := captureForm(t, tc.body)
			if err := tc.call(client); err != nil {
				t.Fatal(err)
			}
			if want := "https://testws.slack.com" + tc.path; form.URL != want {
				t.Fatalf("request URL = %s, want %s", form.URL, want)
			}
			if form.Get("token") != "xoxc-test" || form.Get("_x_mode") != "online" || form.Get("_x_sonic") != "true" ||
				form.Get("_x_app_name") != "client" || form.Get("_x_reason") != "drafts/"+tc.name {
				t.Fatalf("missing browser fields: %v", form.Values)
			}
			if got := strings.Join(slices.Sorted(maps.Keys(form.Values)), ","); got != tc.keys {
				t.Fatalf("form keys = %s, want %s", got, tc.keys)
			}
			tc.assert(t, form.Values)
		})
	}
}

func assertDraftJSON(t *testing.T, form url.Values, field, key, want string) {
	t.Helper()
	var values []map[string]any
	if err := json.Unmarshal([]byte(form.Get(field)), &values); err != nil {
		t.Fatalf("%s JSON: %v", field, err)
	}
	if len(values) == 0 {
		t.Fatalf("%s empty", field)
	}
	if got, _ := values[0][key].(string); got != want {
		t.Fatalf("%s.%s = %q, want %q; raw=%s", field, key, got, want, strings.TrimSpace(form.Get(field)))
	}
}

// A non-positive limit asks for drafts.list's default page, and a blank cursor
// is not sent.
func TestUnitDraftsListOmitsWhatIsNotSet(t *testing.T) {
	client, form := captureForm(t, `{"ok":true,"drafts":[]}`)
	if _, _, err := client.DraftsList(context.Background(), 20, false, "  "); err != nil {
		t.Fatal(err)
	}
	if form.Get("limit") != "20" || form.Has("next_ts") || form.Has("is_active") {
		t.Fatalf("list form = %v", form.Values)
	}
}

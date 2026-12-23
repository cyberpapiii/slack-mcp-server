package provider

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/limiter"
	"github.com/korotovsky/slack-mcp-server/pkg/provider/edge"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// pacedProvider is an Enterprise browser session with the production pacing
// table, the setup that reaches every read.
func pacedProvider(fake *fakeSlack) *ApiProvider {
	ap := fake.provider(ModeBrowser)
	c := &ap.client
	c.isEnterprise = true
	c.pacing = limiter.SlackPacing()
	c.edgeClient.Store(edge.NewWithInfo(&fakeIdentity, "xoxc-test", fake.http(), zap.NewNop(), c.pacing))
	return ap
}

// Every read the clients issue has a row in the pacing table under the name
// Slack knows it by. A typo in the table or at a call site, or a missing row,
// shows up here as a read that gives up on its first rate limit.
func TestUnitEveryReadHasAPacingRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex // the edge channel sources run at once
		attempts := map[string]int{}
		ap := pacedProvider(newFakeSlack(func(call slackCall) *http.Response {
			mu.Lock()
			defer mu.Unlock()
			attempts[call.Method]++
			if attempts[call.Method] <= limiter.Retries {
				return respondRateLimited("1")
			}
			return respond(http.StatusOK, `{"ok":true,"mpims":[{"id":"G1"}]}`)
		}))
		web, api, ctx := ap.WebAPI(), ap.Slack(), t.Context()
		for name, read := range map[string]func() error{
			// Reaches client.userBoot, im.list, search.modules.channels,
			// client.counts, conversations.genericInfo and conversations.list.
			"enterprise channel list": func() error {
				_, _, err := api.GetConversationsContext(ctx, &slack.GetConversationsParameters{})
				return err
			},
			"GetConversationHistoryContext": func() error {
				_, err := web.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{ChannelID: "C1"})
				return err
			},
			"GetConversationRepliesContext": func() error {
				_, _, _, err := web.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{ChannelID: "C1", Timestamp: "1.2"})
				return err
			},
			"SearchContext":           func() error { _, err := web.SearchContext(ctx, "q", slack.SearchParameters{}); return err },
			"SearchSemantic":          func() error { _, err := web.SearchSemantic(ctx, SemanticSearchRequest{Query: "q"}); return err },
			"users search":            func() error { _, err := ap.SearchUsers(ctx, "ann", 5); return err },
			"activity":                func() error { _, err := api.ActivityFeed(ctx, 5); return err },
			"mute state":              func() error { _, err := api.GetMutedChannels(ctx); return err },
			"saved":                   func() error { _, err := api.SavedList(ctx, "saved", 5, ""); return err },
			"drafts":                  func() error { _, err := ap.Drafts().ListDrafts(ctx, "", 5); return err },
			"stars":                   func() error { _, err := ap.client.starredChannelIDs(ctx); return err },
			"lists item":              func() error { _, err := ap.Lists().GetItem(ctx, "F1", "Rec1"); return err },
			"lists items":             func() error { _, err := ap.Lists().ListItems(ctx, ListItemsRequest{ListID: "F1"}); return err },
			"GetCanvasContentContext": func() error { _, err := web.GetCanvasContentContext(ctx, "F1", "markdown"); return err },
			"LookupCanvasSectionsContext": func() error {
				_, err := web.LookupCanvasSectionsContext(ctx, slack.LookupCanvasSectionsParams{CanvasID: "F1"})
				return err
			},
			"ListScheduled": func() error { _, err := web.ListScheduled(ctx, ScheduledListRequest{}); return err },
			"GetConversationInfoContext": func() error {
				_, err := web.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: "C1"})
				return err
			},
			"GetUsersInConversationContext": func() error {
				_, _, err := web.GetUsersInConversationContext(ctx, &slack.GetUsersInConversationParameters{ChannelID: "C1"})
				return err
			},
			"GetConversationsForUserContext": func() error {
				_, _, err := web.GetConversationsForUserContext(ctx, &slack.GetConversationsForUserParameters{})
				return err
			},
			"GetDNDInfoContext":          func() error { _, err := web.GetDNDInfoContext(ctx, nil); return err },
			"GetEmojiContext":            func() error { _, err := web.GetEmojiContext(ctx); return err },
			"GetFileInfoContext":         func() error { _, _, _, err := web.GetFileInfoContext(ctx, "F1", 0, 0); return err },
			"GetFilesContext":            func() error { _, _, err := web.GetFilesContext(ctx, slack.GetFilesParameters{}); return err },
			"GetUserGroupsContext":       func() error { _, err := web.GetUserGroupsContext(ctx); return err },
			"GetUserGroupMembersContext": func() error { _, err := web.GetUserGroupMembersContext(ctx, "S1"); return err },
			"GetUserProfileContext": func() error {
				_, err := web.GetUserProfileContext(ctx, &slack.GetUserProfileParameters{UserID: "U1"})
				return err
			},
		} {
			assert.NoError(t, read(), name)
		}

		assert.Equal(t, slices.Sorted(maps.Keys(limiter.SlackPacing())), slices.Sorted(maps.Keys(attempts)),
			"the reads issued and the pacing table name the same methods")
		for method, n := range attempts {
			assert.Equal(t, 1+limiter.Retries, n, method)
		}
	})
}

func TestUnitWritesAreNotRetried(t *testing.T) {
	fake := newFakeSlack(func(slackCall) *http.Response { return respondRateLimited("1") })
	ap := pacedProvider(fake)
	api, ctx := ap.Slack(), t.Context()
	for name, write := range map[string]func() error{
		"activity.markRead": func() error { return api.ActivityMarkRead(ctx, "thread_v2", "1.2", "k") },
		"slackLists.update": func() error { return ap.Lists().UpdateList(ctx, UpdateListRequest{ID: "F1", Name: "n"}) },
		"saved.delete":      func() error { return api.SavedDelete(ctx, SavedRef{Type: "message", ID: "C1", Ts: "1.2"}) },
		"chat.postMessage": func() error {
			_, _, err := ap.WebAPI().PostMessageContext(ctx, "C1", slack.MsgOptionText("hi", false))
			return err
		},
	} {
		before := len(fake.recorded())
		var limited *slack.RateLimitedError
		require.ErrorAs(t, write(), &limited, name)
		assert.Len(t, fake.recorded(), before+1, name)
	}
}

// The Enterprise merge walks every conversations.list page in one call; each
// page waits on the bucket, not just the first, and carries the caller's
// params.
func TestUnitEnterpriseMergePacesEveryPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pages := 0
		fake := newFakeSlack(func(call slackCall) *http.Response {
			if call.Method != "conversations.list" {
				return respond(http.StatusOK, `{"ok":true}`)
			}
			pages++
			cursor := ""
			if pages < 5 {
				cursor = "page" + string(rune('0'+pages))
			}
			return respond(http.StatusOK, `{"ok":true,"channels":[],"response_metadata":{"next_cursor":"`+cursor+`"}}`)
		})
		_, _, err := pacedProvider(fake).Slack().GetConversationsContext(context.Background(), &slack.GetConversationsParameters{Types: []string{"im"}})
		require.NoError(t, err)

		var at []time.Duration
		var first time.Time
		for _, call := range fake.recorded() {
			if call.Method != "conversations.list" {
				continue
			}
			if first.IsZero() {
				first = call.At
			}
			at = append(at, call.At.Sub(first).Round(time.Millisecond))
			assert.Equal(t, "im", call.Form.Get("types"))
		}
		assert.Equal(t, []time.Duration{0, 0, 0, 3 * time.Second, 6 * time.Second}, at)
	})
}

// A WebClient read is paced only if its method says so, so a new method has to
// be classified here. A read added to paced also belongs in the test above.
func TestUnitEveryWebClientMethodIsPacedOrListed(t *testing.T) {
	paced := []string{
		"GetCanvasContentContext",
		"GetConversationHistoryContext",
		"GetConversationInfoContext",
		"GetConversationRepliesContext",
		"GetConversationsForUserContext",
		"GetDNDInfoContext",
		"GetEmojiContext",
		"GetFileInfoContext",
		"GetFilesContext",
		"GetUserGroupMembersContext",
		"GetUserGroupsContext",
		"GetUserProfileContext",
		"GetUsersInConversationContext",
		"ListScheduled",
		"LookupCanvasSectionsContext",
		"SearchContext",
		"SearchSemantic",
	}
	// GetMessage reads through conversations.replies; GetFileContext streams a
	// file's bytes, which a retry would write twice.
	unpacedReads := []string{"GetFileContext", "GetMessage"}
	writes := []string{
		"AddPinContext",
		"AddReactionContext",
		"ArchiveConversationContext",
		"CancelScheduled",
		"CompleteUploadExternalContext",
		"CreateCanvasContext",
		"CreateConversationContext",
		"CreateUserGroupContext",
		"DeleteMessageContext",
		"EditCanvasContext",
		"EndSnoozeContext",
		"GetUploadURLExternalContext",
		"InviteUsersToConversationContext",
		"JoinConversationContext",
		"MarkConversationContext",
		"OpenConversationContext",
		"PostMessageContext",
		"RemovePinContext",
		"RemoveReactionContext",
		"RenameConversationContext",
		"ScheduleMessageContext",
		"SetPurposeOfConversationContext",
		"SetSnoozeContext",
		"SetTopicOfConversationContext",
		"SetUserCustomStatusContext",
		"UpdateMessageContext",
		"UpdateUserGroupContext",
		"UpdateUserGroupMembersContext",
		"UpdateUserProfileContext",
		"UploadExternalBytes",
	}
	var methods []string
	for method := range reflect.TypeFor[*WebClient]().Methods() {
		methods = append(methods, method.Name)
	}
	assert.ElementsMatch(t, methods, slices.Concat(paced, unpacedReads, writes))
}

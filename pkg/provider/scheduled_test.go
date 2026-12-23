package provider

import (
	"net/http"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduledListUsesSlackScheduledList(t *testing.T) {
	fake := alwaysAnswer(`{"ok":true,"scheduled_messages":[{"id":"Q1","channel_id":"C1","post_at":1786305600,"text":"hello"}],"response_metadata":{"next_cursor":"next"}}`)
	page, err := fake.webClient().ListScheduled(t.Context(), ScheduledListRequest{ChannelID: "C1", Cursor: "cur", Limit: 25})
	require.NoError(t, err)
	call := fake.only(t)
	assert.Equal(t, "chat.scheduledMessages.list", call.Method)
	assert.Equal(t, "C1", call.Form.Get("channel"))
	assert.Equal(t, "cur", call.Form.Get("cursor"))
	assert.Equal(t, "25", call.Form.Get("limit"))
	require.Len(t, page.Messages, 1)
	assert.Equal(t, "Q1", page.Messages[0].ScheduledMessageID)
	assert.Equal(t, time.Unix(1786305600, 0).UTC(), page.Messages[0].PostAt)
	assert.Equal(t, "next", page.NextCursor)
}

func TestScheduledCancelUsesExactSlackMethodAndDoesNotRetryRateLimit(t *testing.T) {
	fake := newFakeSlack(func(slackCall) *http.Response { return respondRateLimited("7") })
	err := fake.webClient().CancelScheduled(t.Context(), "C1", "Q1")
	var limited *slack.RateLimitedError
	require.ErrorAs(t, err, &limited)
	assert.Equal(t, 7*time.Second, limited.RetryAfter)
	call := fake.only(t)
	assert.Equal(t, "chat.deleteScheduledMessage", call.Method)
	assert.Equal(t, "C1", call.Form.Get("channel"))
	assert.Equal(t, "Q1", call.Form.Get("scheduled_message_id"))
}

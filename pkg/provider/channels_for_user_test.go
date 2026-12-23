package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// usersConversations answers users.conversations with as many channels as each
// request asks for, out of total.
func usersConversations(total int) *fakeSlack {
	return newFakeSlack(func(call slackCall) *http.Response {
		limit, _ := strconv.Atoi(call.Form.Get("limit"))
		start, _ := strconv.Atoi(call.Form.Get("cursor"))
		var channels []map[string]any
		for i := start; i < min(start+limit, total); i++ {
			channels = append(channels, map[string]any{"id": fmt.Sprintf("C%03d", i), "name": fmt.Sprintf("c%d", i), "is_channel": true})
		}
		next := ""
		if start+limit < total {
			next = strconv.Itoa(start + limit)
		}
		body, _ := json.Marshal(map[string]any{"ok": true, "channels": channels, "response_metadata": map[string]any{"next_cursor": next}})
		return respond(http.StatusOK, string(body))
	})
}

func requestedLimits(fake *fakeSlack) []string {
	var limits []string
	for _, call := range fake.recorded() {
		limits = append(limits, call.Form.Get("limit"))
	}
	return limits
}

func TestUnitChannelsForUserAsksOnlyForTheRowsStillNeeded(t *testing.T) {
	fake := usersConversations(1000)
	channels, next, err := fake.provider(ModeUserOAuth).ChannelsForUser(t.Context(), []string{"public_channel"}, "", 250)
	require.NoError(t, err)
	assert.Len(t, channels, 250)
	assert.Equal(t, []string{"200", "50"}, requestedLimits(fake), "pages cap at Slack's 200, then ask for the remainder")
	assert.Equal(t, "250", next, "the cursor resumes right after the last channel returned")
	assert.Equal(t, "C249", channels[249].ID)
}

func TestUnitChannelsForUserStopsAtTheLastPage(t *testing.T) {
	fake := usersConversations(30)
	channels, next, err := fake.provider(ModeUserOAuth).ChannelsForUser(t.Context(), []string{"public_channel"}, "", 100)
	require.NoError(t, err)
	assert.Len(t, channels, 30)
	assert.Empty(t, next)
	assert.Equal(t, []string{"100"}, requestedLimits(fake))
}

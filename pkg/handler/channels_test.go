package handler

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestUnitPaginateChannelsInvalidCursor(t *testing.T) {
	channels := []provider.Channel{
		{ID: "C01", Name: "#one"},
		{ID: "C02", Name: "#two"},
	}

	paged, nextCursor, err := paginateChannels(channels, "!!!not-base64!!!", 2)

	require.Error(t, err, "an undecodable cursor must be rejected, not silently restarted")
	assert.Contains(t, err.Error(), "invalid cursor")
	assert.Empty(t, paged, "no rows should be returned for a bad cursor")
	assert.Empty(t, nextCursor, "no next cursor should be handed back for a bad cursor")
}

func TestUnitPaginateChannelsRoundTrip(t *testing.T) {
	channels := []provider.Channel{
		{ID: "C01", Name: "#one"},
		{ID: "C02", Name: "#two"},
		{ID: "C03", Name: "#three"},
		{ID: "C04", Name: "#four"},
		{ID: "C05", Name: "#five"},
	}

	page1, cursor1, err := paginateChannels(channels, "", 2)
	require.NoError(t, err)
	require.Len(t, page1, 2)
	assert.Equal(t, []string{"C01", "C02"}, channelIDs(page1))
	require.NotEmpty(t, cursor1, "more rows remain, so a cursor is expected")

	page2, cursor2, err := paginateChannels(channels, cursor1, 2)
	require.NoError(t, err)
	require.Len(t, page2, 2)
	assert.Equal(t, []string{"C03", "C04"}, channelIDs(page2),
		"page 2 must resume exactly after page 1 with no rows skipped or repeated")
	require.NotEmpty(t, cursor2)

	page3, cursor3, err := paginateChannels(channels, cursor2, 2)
	require.NoError(t, err)
	require.Len(t, page3, 1)
	assert.Equal(t, []string{"C05"}, channelIDs(page3))
	assert.Empty(t, cursor3, "the final page must not advertise another page")
}

func channelIDs(channels []provider.Channel) []string {
	ids := make([]string, len(channels))
	for i, c := range channels {
		ids[i] = c.ID
	}
	return ids
}

func TestUnitSortChannelsPopularityPaginatesInSortedOrder(t *testing.T) {
	channels := []provider.Channel{
		{ID: "C01", MemberCount: 5},
		{ID: "C02", MemberCount: 50},
		{ID: "C03", MemberCount: 50},
		{ID: "C04", MemberCount: 9},
	}
	sortChannels(channels)
	assert.Equal(t, []string{"C02", "C03", "C04", "C01"}, channelIDs(channels), "members desc, ties by ID")

	page1, cursor, err := paginateChannels(channels, "", 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"C02", "C03"}, channelIDs(page1))
	page2, cursor, err := paginateChannels(channels, cursor, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"C04", "C01"}, channelIDs(page2), "page 2 continues the popularity order")
	assert.Empty(t, cursor)
}

func TestUnitChannelsCSVCursorLineAndHeader(t *testing.T) {
	rows := []Channel{
		{ID: "C01", Name: "#general", Topic: "t", Purpose: "p", MemberCount: 12},
		{ID: "C02", Name: "#random", MemberCount: 3},
	}

	result, err := csvResult("", SlackResultMeta("page-2"), &rows)
	require.NoError(t, err)
	assert.Nil(t, result.StructuredContent)
	lines := strings.Split(ResultText(result), "\n")
	assert.Equal(t, "#next_cursor: page-2", lines[0])
	assert.Equal(t, "ID,Name,Topic,Purpose,MemberCount", lines[1])
	assert.Equal(t, "C01,#general,t,p,12", lines[2])

	last, err := csvResult("", slackMeta(), &rows)
	require.NoError(t, err)
	assert.Nil(t, last.StructuredContent)
	body := ResultText(last)
	assert.True(t, strings.HasPrefix(body, "ID,Name,Topic,Purpose,MemberCount\n"), body)
	assert.NotContains(t, body, "#next_cursor")
	assert.NotContains(t, body, "Cursor")
}

func TestUnitStarredChannelsCSVHeader(t *testing.T) {
	rows := []StarredChannel{{ID: "D01", Name: "@bob", ChannelType: "dm", IsMuted: "true", MemberCount: 2}}

	result, err := csvResult("", slackMeta(), &rows)
	require.NoError(t, err)
	assert.Nil(t, result.StructuredContent)
	assert.Equal(t, "ID,Name,ChannelType,IsMuted,MemberCount\nD01,@bob,dm,true,2\n", ResultText(result))
}

type starredAPI struct {
	ChannelsAPI
	ids      []string
	muted    map[string]bool
	mutedErr error
}

func (f starredAPI) Directory() *provider.Directory {
	return provider.NewDirectory(nil, &provider.ChannelsCache{Channels: map[string]provider.Channel{
		"C1234567890": {ID: "C1234567890", Name: "#one"}, "D1234567890": {ID: "D1234567890", Name: "@bob", IsIM: true},
	}})
}
func (f starredAPI) GetStarredChannelIDs(context.Context) ([]string, error) { return f.ids, nil }
func (f starredAPI) GetMutedChannels(context.Context) (map[string]bool, error) {
	return f.muted, f.mutedErr
}

func TestUnitStarredChannelsLeaveAnUnknownMuteStateBlank(t *testing.T) {
	run := func(api starredAPI, args map[string]any) string {
		result, err := NewChannelsHandler(api, zap.NewNop()).ChannelsStarredHandler(t.Context(), toolRequest(args))
		require.NoError(t, err)
		return ResultText(result)
	}
	ids := []string{"C1234567890", "D1234567890"}

	known := run(starredAPI{ids: ids, muted: map[string]bool{"C1234567890": true}}, nil)
	assert.Contains(t, known, "C1234567890,#one,internal,true,0")
	assert.Contains(t, known, "D1234567890,@bob,dm,false,0")

	failed := run(starredAPI{ids: ids, mutedErr: errors.New("boom")}, nil)
	assert.Contains(t, failed, "#partial: mute state unavailable")
	assert.Contains(t, failed, "C1234567890,#one,internal,,0")

	unread := run(starredAPI{ids: ids}, nil)
	assert.NotContains(t, unread, "#partial")
	assert.Contains(t, unread, "C1234567890,#one,internal,,0", "without a browser session nothing says it is unmuted")

	dms := run(starredAPI{ids: ids}, map[string]any{"channel_types": "dm", "limit": 1})
	assert.Contains(t, dms, "D1234567890,@bob", "the limit counts rows left after the type filter")
	assert.NotContains(t, dms, "C1234567890")
}

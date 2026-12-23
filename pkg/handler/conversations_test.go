package handler

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/korotovsky/slack-mcp-server/pkg/text"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestUnitParseFlexibleDate(t *testing.T) {
	now := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	for _, tt := range []struct{ input, want string }{
		{"2025-07-15", "2025-07-15"},
		{"July", "2025-07-01"},
		{"jan", "2026-01-01"},
		{"2025/07/15", "2025-07-15"},
		{"July 2025", "2025-07-01"},
		{"2025 July", "2025-07-01"},
		{"Jul 2025", "2025-07-01"},
		{"2025 Jul", "2025-07-01"},
		{"july 2025", "2025-07-01"},
		{"JULY 2025", "2025-07-01"},
		{"1-July-2025", "2025-07-01"},
		{"July-25-2025", "2025-07-25"},
		{"July 10 2025", "2025-07-10"},
		{"10 July 2025", "2025-07-10"},
		{"31-December-2025", "2025-12-31"},
		{"2025 July 10", "2025-07-10"},
		{"January 2025", "2025-01-01"},
		{"Feb 2025", "2025-02-01"},
		{"Sept 2025", "2025-09-01"},
		{"today", "2026-01-01"},
		{"yesterday", "2025-12-31"},
		{"Today", "2026-01-01"},
		{"Yesterday", "2025-12-31"},
		{"TODAY", "2026-01-01"},
		{"YESTERDAY", "2025-12-31"},
		{"tomorrow", "2026-01-02"},
		{"5 days ago", "2025-12-27"},
		{"1 day ago", "2025-12-31"},
		{"  July 2025  ", "2025-07-01"},
		{"Jully 2025", ""},
		{"2025-13-01", ""},
		{"31-February-2025", ""},
		{"", ""},
		{"999999999999999999999999 days ago", ""},
		{"2024-Sept-2", "2024-09-02"},
		{"February 29, 2024", "2024-02-29"},
	} {
		t.Run(tt.input, func(t *testing.T) {
			got, _, err := parseFlexibleDate(tt.input, now)
			if tt.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Format(time.DateOnly))
		})
	}
}

func BenchmarkParseFlexibleDate(b *testing.B) {
	inputs := []string{"January 2025", "1-January-2025", "January-1-2025", "2025-January-1", "5 days ago", "not-a-date"}
	for _, input := range inputs {
		b.Run(input, func(b *testing.B) {
			for b.Loop() {
				_, _, _ = parseFlexibleDate(input, time.Now())
			}
		})
	}
}

func TestUnitBuildDateFiltersUnit(t *testing.T) {
	tests := []struct {
		name    string
		before  string
		after   string
		on      string
		during  string
		want    map[string]string
		wantErr bool
	}{
		{
			name:    "On with flexible format July 2025",
			before:  "",
			after:   "",
			on:      "July 2025",
			during:  "",
			want:    map[string]string{"on": "2025-07-01"},
			wantErr: false,
		},
		{
			name:    "Before and After with flexible formats",
			before:  "December 2025",
			after:   "January 2025",
			on:      "",
			during:  "",
			want:    map[string]string{"before": "2025-12-01", "after": "2025-01-01"},
			wantErr: false,
		},
		{
			name:    "During with day format",
			before:  "",
			after:   "",
			on:      "",
			during:  "15-July-2025",
			want:    map[string]string{"during": "2025-07-15"},
			wantErr: false,
		},
		{
			name:   "During a month covers all of it",
			during: "July 2025",
			want:   map[string]string{"after": "2025-06-30", "before": "2025-08-01"},
		},
		{
			name:   "During a bare month is its most recent one",
			during: "December",
			want:   map[string]string{"after": "2025-11-30", "before": "2026-01-01"},
		},
		{
			name: "Today is the server's own day, not UTC's",
			on:   "today",
			want: map[string]string{"on": "2026-01-01"},
		},
		{
			name:    "Error: on with other filters",
			before:  "2025-12-01",
			after:   "",
			on:      "July 2025",
			during:  "",
			want:    nil,
			wantErr: true,
		},
		{
			name:    "Error: during with before",
			before:  "2025-12-01",
			after:   "",
			on:      "",
			during:  "July 2025",
			want:    nil,
			wantErr: true,
		},
		{
			name:    "Error: after date is after before date",
			before:  "January 2025",
			after:   "December 2025",
			on:      "",
			during:  "",
			want:    nil,
			wantErr: true,
		},
		{
			name:    "Valid: complex date formats",
			before:  "31-December-2025",
			after:   "1-January-2025",
			on:      "",
			during:  "",
			want:    map[string]string{"before": "2025-12-31", "after": "2025-01-01"},
			wantErr: false,
		},
		{
			name:    "Error: invalid date format",
			before:  "",
			after:   "",
			on:      "Jully 2025",
			during:  "",
			want:    nil,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildDateFilters(tt.before, tt.after, tt.on, tt.during, time.Date(2026, 1, 1, 23, 0, 0, 0, time.FixedZone("west", -8*3600)))
			if (err != nil) != tt.wantErr {
				t.Errorf("buildDateFilters() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if len(got) != len(tt.want) {
					t.Errorf("buildDateFilters() got map length = %v, want %v", len(got), len(tt.want))
					return
				}
				for k, v := range tt.want {
					if got[k] != v {
						t.Errorf("buildDateFilters() got[%s] = %v, want %v", k, got[k], v)
					}
				}
			}
		})
	}
}

func TestUnitLimitByExpression_Valid(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	now := time.Date(2026, 11, 1, 12, 30, 0, 0, zone)
	// Fall-back Sunday has 25 hours. Calendar windows must still start at local midnight.
	for _, tt := range []struct{ limit, start string }{
		{"6h", "2026-11-01T06:30:00-05:00"},
		{"1d", "2026-11-01T00:00:00-04:00"},
		{"2d", "2026-10-31T00:00:00-04:00"},
		{"1w", "2026-10-26T00:00:00-04:00"},
		{"2w", "2026-10-19T00:00:00-04:00"},
		{"1m", "2026-10-01T00:00:00-04:00"},
		{"2m", "2026-09-01T00:00:00-04:00"},
	} {
		t.Run(tt.limit, func(t *testing.T) {
			start, err := time.Parse(time.RFC3339, tt.start)
			require.NoError(t, err)
			limit, oldest, latest, err := limitByExpression(tt.limit, now)
			require.NoError(t, err)
			assert.Equal(t, 100, limit)
			assert.Equal(t, fmt.Sprintf("%d.000000", start.Unix()), oldest)
			assert.Equal(t, fmt.Sprintf("%d.000000", now.Unix()), latest)
		})
	}
}

func TestUnitLimitByExpression_Invalid(t *testing.T) {
	invalid := []string{
		"d",   // too short
		"0d",  // zero
		"-1d", // negative
		"1x",  // bad suffix
		"0h",  // zero hours
		"1",   // missing suffix
		"01",  // no suffix + zero value
	}

	for _, input := range invalid {
		t.Run(input, func(t *testing.T) {
			_, _, _, err := limitByExpression(input, time.Now())
			if err == nil {
				t.Errorf("expected error for %q, got nil", input)
			}
		})
	}
}

func TestUnitSendStatus(t *testing.T) {
	newHandler := func(sendEnabled bool) *PostingHandler {
		var served []string
		if sendEnabled {
			served = []string{capability.ConversationsAddMessage}
		}
		return NewPostingHandler(nil, MessagePipeline{availability: servedTools(served...)}, zap.NewNop(), envSettings())
	}

	t.Run("not available when add_message not enabled", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "")
		assert.Equal(t, "not available", newHandler(false).sendStatus("C123"))
	})

	t.Run("available when add_message enabled", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "")
		assert.Equal(t, "available", newHandler(true).sendStatus("C123"))
	})

	t.Run("not available when channel not in allowlist", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "C456,C789")
		assert.Equal(t, "not available for this channel", newHandler(true).sendStatus("C123"))
	})

	t.Run("available when channel in allowlist", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "C123,C456")
		assert.Equal(t, "available", newHandler(true).sendStatus("C123"))
	})

	t.Run("not available when channel in blocklist", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "!C123")
		assert.Equal(t, "not available for this channel", newHandler(true).sendStatus("C123"))
	})

	t.Run("allowlist alone does not enable sending", func(t *testing.T) {
		t.Setenv("SLACK_MCP_ADD_MESSAGE_TOOL", "C123")
		assert.Equal(t, "not available", newHandler(false).sendStatus("C123"))
	})
}

func TestUnitDraftPreviewThread(t *testing.T) {
	ch := NewPostingHandler(nil, MessagePipeline{}, zap.NewNop(), Settings{})
	for ts, want := range map[string]string{"": "(top-level message)", "1234567890.123456": "1234567890.123456"} {
		result, err := ch.ConversationsDraftMessageHandler(context.Background(), toolRequest(map[string]any{"channel_id": "C1234567890", "thread_ts": ts, "text": "hi", "content_type": "text/plain"}))
		require.NoError(t, err)
		assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "Thread: "+want+"\n")
	}
}

func TestUnitSplitQueryHasModifier(t *testing.T) {
	free, filters := splitQuery("quarterly report has:link from:@bob")
	assert.Equal(t, []string{"quarterly", "report"}, free)
	assert.Equal(t, []string{"link"}, filters["has"])
	assert.Equal(t, []string{"@bob"}, filters["from"])
}

func TestUnitBuildQueryEmitsHas(t *testing.T) {
	filters := map[string][]string{"has": {"link"}, "in": {"#general"}}
	q := buildQuery([]string{"report"}, filters)
	assert.Contains(t, q, "has:link")
	assert.Contains(t, q, "in:#general")
	assert.Contains(t, q, "report")
}

func TestUnitBuildQueryUnknownKeyStillDropped(t *testing.T) {
	q := buildQuery(nil, map[string][]string{"bogus": {"x"}})
	assert.Equal(t, "", q)
}

func compactCSVFixtureMessages() []Message {
	return []Message{
		{
			MsgID:         "1782935556.396379",
			UserID:        "U03BMAR2R50",
			UserName:      "robdezendorf",
			RealName:      "rob dezendorf",
			Channel:       "C039NRB81UL",
			ThreadTs:      "1782935556.396379",
			Text:          "hello",
			Time:          "2026-05-20T13:40:20Z",
			Permalink:     "https://loop.slack.com/archives/C039NRB81UL/p1782935556396379",
			Reactions:     "fire:1",
			AttachmentIDs: "F123 (deck.pdf)",
			HasMedia:      true,
		},
	}
}

func csvResultBody(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	var body string
	for _, content := range result.Content {
		if textContent, ok := content.(mcp.TextContent); ok {
			body = textContent.Text
			break
		}
	}
	require.NotEmpty(t, body)
	return body
}

func TestUnitMarshalMessagesToCompactCSV(t *testing.T) {
	result, err := marshalMessagesToCSV(compactCSVFixtureMessages(), renderOptions{mode: text.ModeStandard})
	require.NoError(t, err)
	require.NotNil(t, result)

	body := csvResultBody(t, result)

	assert.Contains(t, body, "MsgID")
	assert.Contains(t, body, "1782935556.396379")
	assert.Contains(t, body, "ThreadTs")
	assert.Contains(t, body, "F123 (deck.pdf)")
	assert.Contains(t, body, "Files")
	assert.Contains(t, body, "rob dezendorf")
	assert.NotContains(t, body, "Permalink")
	assert.NotContains(t, body, "U03BMAR2R50")
	assert.NotContains(t, body, "HasMedia")
}

func TestUnitMarshalMessagesToFullCSV(t *testing.T) {
	result, err := marshalMessagesToCSV(compactCSVFixtureMessagesN(3), renderOptions{mode: text.ModeFull, workspaceURL: "https://loop.slack.com/"})
	require.NoError(t, err)
	require.NotNil(t, result)

	body := csvResultBody(t, result)

	assert.Contains(t, body, "Permalink")
	assert.Contains(t, body, "U03BMAR2R50")
	assert.True(t, strings.HasPrefix(body, "MsgID,UserID,"), "full mode carries the columns the legend stands in for, so it has no legend: %s", body)
}

func compactCSVFixtureMessagesN(n int) []Message {
	base := compactCSVFixtureMessages()[0]
	users := []struct {
		id, userName, realName string
	}{
		{"U03BMAR2R50", "robdezendorf", "rob dezendorf"},
		{"U04CNAS3S61", "alicew", "Alice Wonderland"},
	}
	messages := make([]Message, 0, n)
	for i := 0; i < n; i++ {
		m := base
		m.MsgID = fmt.Sprintf("1782935556.%06d", 396379+i)
		if i%3 == 2 {
			// Every third message is a bot message, excluded from the legend.
			m.UserID = ""
			m.UserName = ""
			m.RealName = ""
			m.BotName = "GitHub"
		} else {
			u := users[i%2]
			m.UserID = u.id
			m.UserName = u.userName
			m.RealName = u.realName
			m.BotName = ""
		}
		messages = append(messages, m)
	}
	return messages
}

func TestUnitCompactCSVLegendHeader(t *testing.T) {
	messages := compactCSVFixtureMessagesN(4)
	result, err := marshalMessagesToCSV(messages, renderOptions{mode: text.ModeStandard, workspaceURL: "https://loop.slack.com/"})
	require.NoError(t, err)

	lines := strings.Split(csvResultBody(t, result), "\n")
	require.True(t, len(lines) >= 4)
	assert.Equal(t, "#users: U03BMAR2R50=robdezendorf|rob dezendorf, U04CNAS3S61=alicew|Alice Wonderland", lines[0],
		"bot rows are left out, and the order is fixed, not map order")
	assert.Equal(t, `#link_template: https://loop.slack.com/archives/{Channel}/p{MsgID with "." removed}`, lines[1])
	assert.True(t, strings.HasPrefix(lines[2], "#attachments: "), "the fixture messages carry files: %s", lines[2])
	assert.Equal(t, "User,Channel,Text,Time,MsgID,ThreadTs,Reactions,AttachmentIDs,Files", lines[3])
}

func TestUnitCompactCSVChannelsLegendAndCursor(t *testing.T) {
	messages := compactCSVFixtureMessagesN(4)
	names := map[string]string{messages[0].Channel: "#general"}
	opts := renderOptions{
		mode:         text.ModeStandard,
		workspaceURL: "https://loop.slack.com/",
		channelName:  func(id string) string { return names[id] },
		meta:         SlackResultMeta("cursor-2"),
	}
	result, err := marshalMessagesToCSV(messages, opts)
	require.NoError(t, err)
	assert.Nil(t, result.StructuredContent)

	lines := strings.Split(csvResultBody(t, result), "\n")
	assert.Equal(t, "#channels: "+messages[0].Channel+"=#general", lines[0])
	assert.True(t, strings.HasPrefix(lines[1], "#users:"))
	assert.True(t, strings.HasPrefix(lines[2], "#link_template:"))
	assert.True(t, strings.HasPrefix(lines[3], "#attachments: "))
	assert.Equal(t, "#next_cursor: cursor-2", lines[4])
	assert.True(t, strings.HasPrefix(lines[5], "User,Channel,"))
}

func TestUnitFullCSVCarriesCursorLine(t *testing.T) {
	messages := compactCSVFixtureMessagesN(1)
	result, err := marshalMessagesToCSV(messages, renderOptions{mode: text.ModeFull, meta: SlackResultMeta("c9")})
	require.NoError(t, err)
	body := csvResultBody(t, result)
	assert.True(t, strings.HasPrefix(body, "#next_cursor: c9\n"), body)
	assert.NotContains(t, body, "Cursor")
}

func TestUnitCompactCSVLegendSkippedForSmallResults(t *testing.T) {
	messages := compactCSVFixtureMessagesN(2)
	result, err := marshalMessagesToCSV(messages, renderOptions{mode: text.ModeStandard, workspaceURL: "https://loop.slack.com/", availability: servedTools(capability.AttachmentGetData)})
	require.NoError(t, err)
	require.NotNil(t, result)

	body := csvResultBody(t, result)

	assert.NotContains(t, body, "#users:")
	assert.NotContains(t, body, "#link_template:")
	assert.True(t, strings.HasPrefix(body, "#attachments: "), "files still need their recovery route on a small result: %s", body)
	assert.Contains(t, strings.SplitN(body, "\n", 2)[0], "attachment_get_data", "the legend names the tool that reads the files")

	unserved, err := marshalMessagesToCSV(messages, renderOptions{mode: text.ModeStandard})
	require.NoError(t, err)
	legend := strings.SplitN(csvResultBody(t, unserved), "\n", 2)[0]
	assert.True(t, strings.HasPrefix(legend, "#attachments: "), legend)
	assert.NotContains(t, legend, "attachment_get_data", "a server without the tool must not point at it")

	noFiles := compactCSVFixtureMessagesN(2)
	for i := range noFiles {
		noFiles[i].AttachmentIDs = ""
	}
	bare, err := marshalMessagesToCSV(noFiles, renderOptions{mode: text.ModeStandard, workspaceURL: "https://loop.slack.com/"})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(csvResultBody(t, bare), "User,Channel,Text,Time,MsgID"), "no files, no legend at all")
}

func TestUnitCompactCSVLegendNoWorkspace(t *testing.T) {
	messages := compactCSVFixtureMessagesN(4)
	result, err := marshalMessagesToCSV(messages, renderOptions{mode: text.ModeStandard, workspaceURL: ""})
	require.NoError(t, err)
	require.NotNil(t, result)

	body := csvResultBody(t, result)

	assert.Contains(t, body, "#users:")
	assert.NotContains(t, body, "#link_template:")
}

func TestUnitConversationFilter(t *testing.T) {
	cms := &provider.ChannelsCache{
		Channels: map[string]provider.Channel{
			"D1234567890": {ID: "D1234567890", Name: "@alice", IsIM: true, User: "U0000000001"},
			"D2222222222": {ID: "D2222222222", Name: "@bob", IsIM: true},
			"G1234567890": {ID: "G1234567890", Name: "@mpdm-alice--bob--carol", IsMpIM: true},
		},
		ChannelsInv: map[string]string{},
	}
	dir := provider.NewDirectory(nil, cms)

	tests := []struct {
		name    string
		dir     *provider.Directory
		input   string
		want    string
		wantErr bool
	}{
		{"DM resolves to the peer user link", dir, "D1234567890", "<@U0000000001>", false},
		{"DM without a peer falls back to the cached name", dir, "D2222222222", "@bob", false},
		{"MPIM resolves to the cached name", dir, "G1234567890", "@mpdm-alice--bob--carol", false},
		{"unknown conversation errors", dir, "D9999999999", "", true},
		{"empty cache errors", provider.NewDirectory(nil, nil), "D1234567890", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := conversationFilter(tt.dir, tt.input)
			if tt.wantErr {
				require.Error(t, err)
				// Never the misleading users-map error.
				assert.NotContains(t, err.Error(), "user ")
				assert.Contains(t, err.Error(), "not found in cache")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

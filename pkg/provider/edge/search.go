package edge

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

const (
	browsePageSize = 100
	// browseMaxPages keeps a cache warm-up from crawling a whole Enterprise
	// workspace; conversations.list supplies the rest.
	browseMaxPages = 5
)

var errPagination = errors.New("pagination fault")

type browseChannelsResponse struct {
	Pagination struct {
		NextCursor string `json:"next_cursor"`
	} `json:"pagination"`
	Items []Channel `json:"items"`
}

// browseChannelsForm is the request Slack's channel browser sends. The fields
// browseChannels leaves unset are still sent, as their zero values.
type browseChannelsForm struct {
	Cursor               string `json:"cursor,omitempty"`
	Module               string `json:"module"`
	Query                string `json:"query"`
	ClientReqID          string `json:"client_req_id"`
	BrowseID             string `json:"browse_session_id"`
	Extracts             int    `json:"extracts"`
	Highlight            int    `json:"highlight"`
	ExtraMsg             int    `json:"extra_message_data"`
	NoUserProfile        int    `json:"no_user_profile"`
	Count                int    `json:"count"`
	FileTitleOnly        bool   `json:"file_title_only"`
	QueryRewriteDisabled bool   `json:"query_rewrite_disabled"`
	IncludeFilesShares   int    `json:"include_files_shares"`
	Browse               string `json:"browse"`
	SearchContext        string `json:"search_context"`
	MaxFilterSuggestions int    `json:"max_filter_suggestions"`
	Sort                 string `json:"sort"`
	SortDir              string `json:"sort_dir"`
	ChannelType          string `json:"channel_type"`
	ExcludeMyChannels    int    `json:"exclude_my_channels"`
	SearchOnlyMyChannels bool   `json:"search_only_my_channels"`
	RecommendSource      string `json:"recommend_source"`
	WebClientFields
}

// browseChannels lists the first browseMaxPages pages of the channel browser,
// sorted by name.
func (cl *Client) browseChannels(ctx context.Context) ([]slack.Channel, error) {
	form := browseChannelsForm{
		Module:               "channels",
		ClientReqID:          uuid.NewString(),
		BrowseID:             uuid.NewString(),
		Cursor:               "*",
		NoUserProfile:        1,
		Count:                browsePageSize,
		IncludeFilesShares:   1,
		Browse:               "standard",
		SearchContext:        "desktop_channel_browser",
		MaxFilterSuggestions: 10,
		Sort:                 "name",
		SortDir:              "asc",
		RecommendSource:      "channel-browser",
		WebClientFields:      webclientReason("browser-query"),
	}

	var channels []slack.Channel
	seen := make(map[string]bool)
	for range browseMaxPages {
		var page browseChannelsResponse
		if err := cl.postForm(ctx, "search.modules.channels", form, &page); err != nil {
			return nil, err
		}
		channels = append(channels, slackChannels(page.Items)...)
		next := page.Pagination.NextCursor
		if next == "" {
			return channels, nil
		}
		if seen[next] {
			return nil, errPagination
		}
		seen[next] = true
		form.Cursor = next
	}
	cl.logger.Warn("Channel browser page cap reached with more pages left; results may be incomplete",
		zap.Int("max_pages", browseMaxPages),
		zap.Int("channels", len(channels)))
	return channels, nil
}

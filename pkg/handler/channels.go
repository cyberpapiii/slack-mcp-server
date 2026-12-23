package handler

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/gocarina/gocsv"
	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"
)

type Channel struct {
	ID          string `csv:"ID"`
	Name        string `csv:"Name"`
	Topic       string `csv:"Topic"`
	Purpose     string `csv:"Purpose"`
	MemberCount int    `csv:"MemberCount"`
}

// ChannelsAPI is the Slack side of channels_list, channels_me and
// channels_starred.
type ChannelsAPI interface {
	Directory() *provider.Directory
	ChannelsForUser(ctx context.Context, types []string, cursor string, limit int) ([]provider.Channel, string, error)
	GetStarredChannelIDs(ctx context.Context) ([]string, error)
	GetMutedChannels(ctx context.Context) (map[string]bool, error)
}

type ChannelsHandler struct {
	api    ChannelsAPI
	logger *zap.Logger
}

func NewChannelsHandler(api ChannelsAPI, logger *zap.Logger) *ChannelsHandler {
	return &ChannelsHandler{api: api, logger: logger}
}

var (
	defaultChannelTypes = []string{provider.PubChanType, provider.PrivateChanType}
	queryTargets        = []string{"name", "topic", "purpose"}
	channelSorts        = []string{"popularity"}
)

const (
	defaultChannelsLimit = 100
	maxChannelsLimit     = 999
	maxStarredLimit      = 1000
)

// allCategories is the channel_types value of conversations_unreads and
// channels_starred that filters nothing.
const allCategories = "all"

// categoryFilters is what conversations_unreads and channels_starred accept
// as channel_types: "all" or one category.
var categoryFilters = append([]string{allCategories}, provider.Categories...)

// channelRows is the CSV shape of cached or fetched channels.
func channelRows(channels []provider.Channel) []Channel {
	rows := make([]Channel, len(channels))
	for i, channel := range channels {
		rows[i] = Channel{
			ID:          channel.ID,
			Name:        channel.Name,
			Topic:       channel.Topic,
			Purpose:     channel.Purpose,
			MemberCount: channel.MemberCount,
		}
	}
	return rows
}

func (ch *ChannelsHandler) ChannelsResource(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	ch.logger.Debug("ChannelsResource called")

	channels, err := ch.api.Directory().Channels()
	if err != nil {
		ch.logger.Warn("Channels cache not ready", zap.Error(err))
		return nil, err
	}
	channelList := channelRows(channels)

	slices.SortFunc(channelList, func(a, b Channel) int { return strings.Compare(a.ID, b.ID) })
	csvBytes, err := gocsv.MarshalBytes(&channelList)
	if err != nil {
		ch.logger.Error("Failed to marshal channels to CSV", zap.Error(err))
		return nil, err
	}

	return []mcp.ResourceContents{
		mcp.TextResourceContents{
			URI:      request.Params.URI,
			MIMEType: "text/csv",
			Text:     string(csvBytes),
		},
	}, nil
}

func (ch *ChannelsHandler) ChannelsHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	_, err := parseChoice("sort", request.GetString("sort", ""), channelSorts, channelSorts[0])
	if err != nil {
		return nil, err
	}
	// channel_types and query_targets are comma-separated strings, not arrays:
	// MCP Inspector v0.14.0 mishandles array introspection.
	channelTypes, err := parseChoices("channel_types", request.GetString("channel_types", ""), provider.AllChanTypes, defaultChannelTypes)
	if err != nil {
		return nil, err
	}
	targets, err := parseChoices("query_targets", strings.ToLower(request.GetString("query_targets", "")), queryTargets, queryTargets[:1])
	if err != nil {
		return nil, err
	}
	cursor := request.GetString("cursor", "")
	limit := pageLimit(request, defaultChannelsLimit, maxChannelsLimit)
	query := request.GetString("query", "")

	allChannels, err := ch.api.Directory().Channels()
	if err != nil {
		return nil, err
	}
	channels := filterChannelsByTypes(allChannels, channelTypes)
	ch.logger.Debug("Channels after filtering by type", zap.Int("count", len(channels)))

	if query != "" {
		channels = filterChannelsByQuery(channels, query, targets)
		ch.logger.Debug("Channels after keyword filter", zap.Int("count", len(channels)))
	}

	sortChannels(channels)
	chans, nextcur, err := paginateChannels(channels, cursor, limit)
	if err != nil {
		ch.logger.Debug("Failed to paginate channels", zap.Error(err))
		return nil, err
	}

	ch.logger.Debug("Pagination results",
		zap.Int("returned_count", len(chans)),
		zap.Bool("has_next_page", nextcur != ""),
	)

	channelList := channelRows(chans)
	result, err := csvResult("", SlackResultMeta(nextcur), &channelList)
	if err != nil {
		ch.logger.Error("Failed to marshal channels to CSV", zap.Error(err))
		return nil, err
	}
	return result, nil
}

func (ch *ChannelsHandler) ChannelsMeHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	channelTypes, err := parseChoices("channel_types", request.GetString("channel_types", ""), provider.AllChanTypes, defaultChannelTypes)
	if err != nil {
		return nil, err
	}
	cursor := request.GetString("cursor", "")
	limit := pageLimit(request, defaultChannelsLimit, maxChannelsLimit)

	channels, nextCursor, err := ch.api.ChannelsForUser(ctx, channelTypes, cursor, limit)
	if err != nil {
		ch.logger.Debug("Failed to fetch user conversations", zap.Error(err))
		return nil, fmt.Errorf("failed to fetch your channels: %w", err)
	}
	channelList := channelRows(channels)
	return csvResult("", SlackResultMeta(nextCursor), &channelList)
}

func filterChannelsByTypes(channels []provider.Channel, types []string) []provider.Channel {
	result := make([]provider.Channel, 0, len(channels))
	for _, ch := range channels {
		if slices.Contains(types, ch.SlackType()) {
			result = append(result, ch)
		}
	}
	return result
}

type StarredChannel struct {
	ID          string `csv:"ID"`
	Name        string `csv:"Name"`
	ChannelType string `csv:"ChannelType"` // "dm", "group_dm", "internal", "partner"
	IsMuted     string `csv:"IsMuted"`     // blank when the mute state is unknown
	MemberCount int    `csv:"MemberCount"`
}

func (ch *ChannelsHandler) ChannelsStarredHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	channelTypesFilter, err := parseChoice("channel_types", request.GetString("channel_types", ""), categoryFilters, allCategories)
	if err != nil {
		return nil, err
	}
	limit := pageLimit(request, defaultChannelsLimit, maxStarredLimit)

	starredIDs, err := ch.api.GetStarredChannelIDs(ctx)
	if err != nil {
		ch.logger.Debug("Failed to get starred channel IDs", zap.Error(err))
		return nil, fmt.Errorf("failed to get starred channels: %w", err)
	}

	ch.logger.Debug("Got starred channel IDs", zap.Int("count", len(starredIDs)))

	meta := slackMeta()
	mutedChannels, err := ch.api.GetMutedChannels(ctx)
	if err != nil {
		ch.logger.Warn("Failed to fetch muted channels, proceeding without mute info", zap.Error(err))
		meta = SlackResultMeta("", "mute state unavailable; IsMuted is blank")
		mutedChannels = nil
	}

	dir := ch.api.Directory()

	var result []StarredChannel
	for _, id := range starredIDs {
		sc := StarredChannel{ID: id}
		if mutedChannels != nil {
			sc.IsMuted = strconv.FormatBool(mutedChannels[id])
		}

		if cached, err := dir.ChannelByRef(id); err == nil {
			sc.Name = cached.Name
			sc.MemberCount = cached.MemberCount
			sc.ChannelType = cached.Category()
		} else {
			sc.Name = id
			sc.ChannelType = provider.CategoryInternal
		}

		if channelTypesFilter != allCategories && sc.ChannelType != channelTypesFilter {
			continue
		}

		result = append(result, sc)
		if len(result) >= limit {
			break
		}
	}

	ch.logger.Debug("Returning starred channels", zap.Int("count", len(result)))

	rendered, err := csvResult("", meta, &result)
	if err != nil {
		ch.logger.Error("Failed to marshal starred channels to CSV", zap.Error(err))
		return nil, err
	}
	return rendered, nil
}

func filterChannelsByQuery(channels []provider.Channel, query string, targets []string) []provider.Channel {
	q := strings.ToLower(query)
	var result []provider.Channel
	for _, ch := range channels {
		if (slices.Contains(targets, "name") && strings.Contains(strings.ToLower(ch.Name), q)) ||
			(slices.Contains(targets, "topic") && strings.Contains(strings.ToLower(ch.Topic), q)) ||
			(slices.Contains(targets, "purpose") && strings.Contains(strings.ToLower(ch.Purpose), q)) {
			result = append(result, ch)
		}
	}
	return result
}

// sortChannels orders the full list by popularity, channelSorts' one choice,
// before pagination, so a cursor walks the ordering the first page showed.
func sortChannels(channels []provider.Channel) {
	sort.Slice(channels, func(i, j int) bool {
		if channels[i].MemberCount != channels[j].MemberCount {
			return channels[i].MemberCount > channels[j].MemberCount
		}
		return channels[i].ID < channels[j].ID
	})
}

// paginateChannels slices an already-ordered list. The cursor is the base64
// ID of the last row served; the next page starts right after it. An
// undecodable cursor is an error, not a silent restart at page one:
// restarting would hand a paginating agent the first page forever.
func paginateChannels(channels []provider.Channel, cursor string, limit int) ([]provider.Channel, string, error) {
	startIndex := 0
	if cursor != "" {
		lastID, err := decodeCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		startIndex = len(channels)
		for i, ch := range channels {
			if ch.ID == lastID {
				startIndex = i + 1
				break
			}
		}
	}

	endIndex := min(startIndex+limit, len(channels))

	paged := channels[startIndex:endIndex]
	var nextCursor string
	if endIndex > 0 && endIndex < len(channels) {
		nextCursor = encodeCursor(channels[endIndex-1].ID)
	}
	return paged, nextCursor, nil
}

var channelTypesDescription = fmt.Sprintf("Comma-separated channel types. Allowed values: %s. Default: '%s'.", quotedList(provider.AllChanTypes), strings.Join(defaultChannelTypes, ","))

func (ch *ChannelsHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.ChannelsList, Run: ch.ChannelsHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("List channels in the workspace, filtered by channel_types. Returns CSV."),
			mcp.WithString("channel_types",
				mcp.Description(channelTypesDescription),
			),
			mcp.WithString("sort",
				mcp.Description(fmt.Sprintf("Sort order. Allowed value: '%s' sorts by number of members in each channel.", channelSorts[0])),
			),
			mcp.WithNumber("limit",
				mcp.DefaultNumber(defaultChannelsLimit),
				mcp.Description(fmt.Sprintf("Maximum number of items to return, an integer between 1 and %d. Default is %d.", maxChannelsLimit, defaultChannelsLimit)),
			),
			cursorOption(),
			mcp.WithString("query",
				mcp.Description("Optional keyword to filter channels. Case-insensitive substring match against the fields specified by query_targets. Example: 'marketing' returns channels like #marketing, #marketing-ops."),
			),
			mcp.WithString("query_targets",
				mcp.DefaultString(queryTargets[0]),
				mcp.Description(fmt.Sprintf("Comma-separated list of fields to match the query against. Allowed values: %s. Example: '%s' to search all fields. Default is '%s'.", quotedList(queryTargets), strings.Join(queryTargets, ","), queryTargets[0])),
			),
		}},
		{Name: capability.ChannelsMe, Run: ch.ChannelsMeHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("List only the channels you have joined, unlike channels_list which returns all workspace channels. Useful on large workspaces where channels_list returns thousands of results."),
			mcp.WithString("channel_types",
				mcp.Description(channelTypesDescription),
			),
			mcp.WithNumber("limit",
				mcp.DefaultNumber(defaultChannelsLimit),
				mcp.Description(fmt.Sprintf("Maximum number of items to return (1-%d).", maxChannelsLimit)),
			),
			cursorOption(),
		}},
		{Name: capability.ChannelsStarred, Run: ch.ChannelsStarredHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("List channels and DMs the user has starred (bookmarked). Returns only that subset, not the full channel list."),
			mcp.WithString("channel_types",
				mcp.Description(fmt.Sprintf("Filter by channel type: '%s' (default), '%s' (direct messages), '%s' (group DMs), '%s' (ext-shared channels), '%s' (regular workspace channels).",
					allCategories, provider.CategoryDM, provider.CategoryGroupDM, provider.CategoryPartner, provider.CategoryInternal)),
				mcp.DefaultString(allCategories),
			),
			mcp.WithNumber("limit",
				mcp.DefaultNumber(defaultChannelsLimit),
				mcp.Description(fmt.Sprintf("Maximum number of starred channels to return (1-%d). Default is %d.", maxStarredLimit, defaultChannelsLimit)),
			),
		}},
	}
}

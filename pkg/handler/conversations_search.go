package handler

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

// SearchAPI is the Slack side of conversations_search_messages.
type SearchAPI interface {
	Directory() *provider.Directory
	PatchUser(ctx context.Context, userID string) (*slack.User, error)
	SearchContext(ctx context.Context, query string, params slack.SearchParameters) (*slack.SearchMessages, error)
}

type SearchHandler struct {
	api      SearchAPI
	messages MessagePipeline
	logger   *zap.Logger
	settings Settings
}

func NewSearchHandler(api SearchAPI, messages MessagePipeline, logger *zap.Logger, settings Settings) *SearchHandler {
	return &SearchHandler{api: api, messages: messages, logger: logger, settings: settings}
}

const (
	defaultSearchMessagesLimit = 100
	maxSearchMessagesLimit     = 100
)

// searchFilterKeys are Slack's search modifiers, in the order the rebuilt
// query lists them.
var searchFilterKeys = []string{"is", "in", "from", "with", "before", "after", "on", "during", "has"}

type searchParams struct {
	query string
	limit int
	page  int
	sort  string
}

func (h *SearchHandler) ConversationsSearchHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	budget, err := outputBudget(request)
	if err != nil {
		return nil, err
	}
	params, err := h.parseParamsToolSearch(ctx, request)
	if err != nil {
		h.logger.Debug("Failed to parse search params", zap.Error(err))
		return nil, err
	}
	mode, err := h.settings.outputMode(request)
	if err != nil {
		return nil, err
	}
	h.logger.Debug("Search params parsed", zap.Int("limit", params.limit), zap.Int("page", params.page))

	searchParams := slack.SearchParameters{
		Sort:          params.sort,
		SortDirection: slack.DEFAULT_SEARCH_SORT_DIR,
		Highlight:     false,
		Count:         params.limit,
		Page:          params.page,
	}

	messagesRes, err := h.api.SearchContext(ctx, params.query, searchParams)
	if err != nil {
		h.logger.Debug("Slack SearchContext failed", zap.Error(err))
		return nil, err
	}
	h.logger.Debug("Search completed", zap.Int("matches", len(messagesRes.Matches)))

	nextCursor := ""
	if params.page < max(messagesRes.Pagination.PageCount, messagesRes.Paging.Pages) {
		nextCursor = encodePageCursor(params.page + 1)
	}
	meta := SlackResultMeta(nextCursor)
	if request.GetBool("compact", false) {
		refs := make([]messageRef, len(messagesRes.Matches))
		for i, match := range messagesRes.Matches {
			m := searchMatchMessage(match)
			refs[i] = messageRef{m.Channel, m.Timestamp, m.ThreadTimestamp, m.User, m.Text}
		}
		return referenceCSV(refs, h.messages.availability, meta, budget)
	}
	messages := h.messages.searchRows(ctx, messagesRes.Matches, mode)
	return boundedMessages(messages, h.messages.render(mode, meta), budget)
}

func (h *SearchHandler) parseParamsToolSearch(ctx context.Context, req mcp.CallToolRequest) (*searchParams, error) {
	rawQuery := strings.TrimSpace(req.GetString("search_query", ""))
	freeText, filters := splitQuery(rawQuery)

	if req.GetBool("filter_threads_only", false) {
		addFilter(filters, "is", "thread")
	}
	if has := req.GetString("filter_has", ""); has != "" {
		addFilter(filters, "has", has)
	}
	if chName := req.GetString("filter_in_channel", ""); chName != "" {
		f, err := h.channelFilter(chName)
		if err != nil {
			h.logger.Debug("Invalid channel filter", zap.Error(err))
			return nil, err
		}
		addFilter(filters, "in", f)
	} else if im := strings.TrimSpace(req.GetString("filter_in_im_or_mpim", "")); im != "" {
		var (
			f   string
			err error
		)
		// The tool description documents the 'D1234567890' conversation-ID
		// form, which is not a user ID and must be resolved via the channels
		// cache rather than the users map.
		if kind := provider.ClassifyID(im); kind == provider.IDDirectMessage || kind == provider.IDGroup {
			f, err = conversationFilter(h.api.Directory(), im)
		} else {
			f, err = h.userFilter(ctx, im)
		}
		if err != nil {
			h.logger.Debug("Invalid IM/MPIM filter", zap.Error(err))
			return nil, err
		}
		addFilter(filters, "in", f)
	}
	if with := req.GetString("filter_users_with", ""); with != "" {
		f, err := h.userFilter(ctx, with)
		if err != nil {
			h.logger.Debug("Invalid with-user filter", zap.Error(err))
			return nil, err
		}
		addFilter(filters, "with", f)
	}
	if from := req.GetString("filter_users_from", ""); from != "" {
		f, err := h.userFilter(ctx, from)
		if err != nil {
			h.logger.Debug("Invalid from-user filter", zap.Error(err))
			return nil, err
		}
		addFilter(filters, "from", f)
	}

	dateMap, err := buildDateFilters(
		req.GetString("filter_date_before", ""),
		req.GetString("filter_date_after", ""),
		req.GetString("filter_date_on", ""),
		req.GetString("filter_date_during", ""),
		time.Now(),
	)
	if err != nil {
		h.logger.Debug("Invalid date filters", zap.Error(err))
		return nil, err
	}
	for key, val := range dateMap {
		addFilter(filters, key, val)
	}

	finalQuery := buildQuery(freeText, filters)
	limit := pageLimit(req, defaultSearchMessagesLimit, maxSearchMessagesLimit)

	sort := req.GetString("sort", "score")
	if sort != "score" && sort != "timestamp" {
		return nil, invalidArguments(fmt.Sprintf("invalid sort: %q (must be 'score' or 'timestamp')", sort))
	}

	page, err := decodePageCursor(req.GetString("cursor", ""))
	if err != nil {
		return nil, err
	}

	h.logger.Debug("Search parameters built",
		zap.Int("limit", limit),
		zap.Int("page", page),
	)
	return &searchParams{
		query: finalQuery,
		limit: limit,
		page:  page,
		sort:  sort,
	}, nil
}

// conversationFilter maps a DM (D...) or group (G...) ID to Slack's `in:`
// search form: the peer user for a DM, otherwise the cached name.
func conversationFilter(dir *provider.Directory, raw string) (string, error) {
	notFound := func(ref string) error {
		return invalidArguments(fmt.Sprintf("conversation %q not found in cache; pass the '@username' form instead", ref))
	}
	c, err := dir.ChannelByRef(raw)
	if err != nil {
		return "", cacheMiss(raw, err, notFound)
	}
	if c.IsIM && c.User != "" {
		return fmt.Sprintf("<@%s>", c.User), nil
	}
	if c.Name == "" {
		return "", notFound(raw)
	}
	return c.Name, nil
}

// userFilter maps a user reference to Slack's `<@U123>` search form. A user
// ID the cache does not know is fetched once; a name must be cached.
func (h *SearchHandler) userFilter(ctx context.Context, raw string) (string, error) {
	id, name := provider.ParseUserRef(raw)
	if id != "" {
		if _, ok := h.api.Directory().User(id); ok {
			return fmt.Sprintf("<@%s>", id), nil
		}
		patched, err := h.api.PatchUser(ctx, id)
		if err != nil {
			h.logger.Debug("Targeted user fetch failed, user not found", zap.String("user_id", id), zap.Error(err))
			return "", h.messages.availability.userNotFound(id)
		}
		return fmt.Sprintf("<@%s>", patched.ID), nil
	}
	u, err := h.api.Directory().UserByRef(name)
	if err != nil {
		return "", cacheMiss(name, err, h.messages.availability.userNotFound)
	}
	return fmt.Sprintf("<@%s>", u.ID), nil
}

// channelFilter maps a "#name", channel ID or channel mention to the cached
// "#name" Slack's `in:` filter takes.
func (h *SearchHandler) channelFilter(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	id, name := provider.ParseChannelRef(raw)
	kind := provider.ClassifyID(id)
	if strings.HasPrefix(name, "#") || kind == provider.IDChannel || kind == provider.IDGroup {
		c, err := h.api.Directory().ChannelByRef(raw)
		if err != nil {
			return "", cacheMiss(raw, err, h.messages.availability.channelNotFound)
		}
		return c.Name, nil
	}
	return "", invalidArguments(fmt.Sprintf("invalid channel %q; pass a channel ID (Cxxxxxxxxxx) or a #channel-name", raw))
}

func splitQuery(q string) (freeText []string, filters map[string][]string) {
	filters = make(map[string][]string)
	for _, tok := range strings.Fields(q) {
		key, value, found := strings.Cut(tok, ":")
		key = strings.ToLower(key)
		if found && slices.Contains(searchFilterKeys, key) {
			filters[key] = append(filters[key], value)
		} else {
			freeText = append(freeText, tok)
		}
	}
	return
}

func addFilter(filters map[string][]string, key, val string) {
	if !slices.Contains(filters[key], val) {
		filters[key] = append(filters[key], val)
	}
}

func buildQuery(freeText []string, filters map[string][]string) string {
	var out []string
	out = append(out, freeText...)
	for _, key := range searchFilterKeys {
		for _, val := range filters[key] {
			out = append(out, fmt.Sprintf("%s:%s", key, val))
		}
	}
	return strings.Join(out, " ")
}

func (h *SearchHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.ConversationsSearchMessages, Run: h.ConversationsSearchHandler, Options: []mcp.ToolOption{
			budgetOption(),
			mcp.WithBoolean("compact", mcp.Description(fmt.Sprintf("Return CSV message keys, user IDs and previews up to %d bytes. Skips name and attachment enrichment, and detail has no effect.", maxPreviewBytes))),
			mcp.WithDescription("Search messages across channels and DMs. All filters are optional. If no filter is set, search_query is required."),
			mcp.WithString("search_query",
				mcp.Description("Search query, e.g. 'marketing report'."),
			),
			mcp.WithString("filter_in_channel",
				mcp.Description("Limit search to one public or private channel by ID or name, e.g. 'C1234567890', 'G1234567890', or '#general'. Omit to search all channels."),
			),
			mcp.WithString("filter_in_im_or_mpim",
				mcp.Description("Limit search to one DM or multi-person DM by ID or name, e.g. 'D1234567890' or '@username_dm'. Omit to search all DMs and MPIMs."),
			),
			mcp.WithString("filter_users_with",
				mcp.Description("Only messages in threads and DMs with a specific user, by ID or display name, e.g. 'U1234567890' or '@username'. Omit to search all threads and DMs."),
			),
			mcp.WithString("filter_users_from",
				mcp.Description("Only messages sent by a specific user, by ID or display name, e.g. 'U1234567890' or '@username'. Omit to search all users."),
			),
			mcp.WithString("filter_date_before",
				mcp.Description("Only messages sent before a date. Accepts 'YYYY-MM-DD' (e.g. '2023-10-01'), 'Yesterday', 'Today', or a month ('July', 'July 2025'), which means its first day."),
			),
			mcp.WithString("filter_date_after",
				mcp.Description("Only messages sent after a date. Accepts 'YYYY-MM-DD' (e.g. '2023-10-01'), 'Yesterday', 'Today', or a month ('July', 'July 2025'), which means its first day."),
			),
			mcp.WithString("filter_date_on",
				mcp.Description("Only messages sent on a specific date. Accepts 'YYYY-MM-DD' (e.g. '2023-10-01'), 'Yesterday', 'Today', or a month ('July', 'July 2025'), which means its first day."),
			),
			mcp.WithString("filter_date_during",
				mcp.Description("Only messages sent during a month ('July 2025', or 'July' for the most recent July) or a day ('2023-10-01', 'Yesterday', 'Today')."),
			),
			mcp.WithBoolean("filter_threads_only",
				mcp.Description("If true, return only messages from threads. Default is false."),
			),
			mcp.WithString("filter_has",
				mcp.Description("Only messages containing a given element: 'link', 'reaction', 'pin', 'file', or an emoji name like ':eyes:'. Maps to Slack's has: search modifier."),
			),
			mcp.WithString("cursor",
				mcp.DefaultString(""),
				mcp.Description(descCursor),
			),
			mcp.WithNumber("limit",
				mcp.DefaultNumber(defaultSearchMessagesLimit),
				mcp.Description(fmt.Sprintf("Maximum number of results, an integer between 1 and %d. Default is %d.", maxSearchMessagesLimit, defaultSearchMessagesLimit)),
			),
			mcp.WithString("sort",
				mcp.DefaultString("score"),
				mcp.Description("Sort order: 'score' (default, relevance) or 'timestamp' (most recent first)."),
			),
			detailOption(),
		}},
	}
}

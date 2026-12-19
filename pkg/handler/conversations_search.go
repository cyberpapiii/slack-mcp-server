package handler

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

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

func (ch *ConversationsHandler) ConversationsSearchHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	budget, err := outputBudget(request)
	if err != nil {
		return nil, err
	}
	params, err := ch.parseParamsToolSearch(ctx, request)
	if err != nil {
		ch.logger.Debug("Failed to parse search params", zap.Error(err))
		return nil, err
	}
	mode, err := ch.settings.outputMode(request)
	if err != nil {
		return nil, err
	}
	ch.logger.Debug("Search params parsed", zap.Int("limit", params.limit), zap.Int("page", params.page))

	searchParams := slack.SearchParameters{
		Sort:          params.sort,
		SortDirection: slack.DEFAULT_SEARCH_SORT_DIR,
		Highlight:     false,
		Count:         params.limit,
		Page:          params.page,
	}

	messagesRes, _, err := ch.api.SearchContext(ctx, params.query, searchParams)
	if err != nil {
		ch.logger.Debug("Slack SearchContext failed", zap.Error(err))
		return nil, err
	}
	ch.logger.Debug("Search completed", zap.Int("matches", len(messagesRes.Matches)))

	nextCursor := ""
	if params.page < max(messagesRes.Pagination.PageCount, messagesRes.Paging.Pages) {
		nextCursor = encodePageCursor(params.page + 1)
	}
	meta := SlackResultMeta(nextCursor, false, "")
	if request.GetBool("compact", false) {
		refs := make([]messageRef, len(messagesRes.Matches))
		for i, match := range messagesRes.Matches {
			m := searchMatchMessage(match)
			refs[i] = messageRef{m.Channel, m.Timestamp, m.ThreadTimestamp, m.User, m.Text}
		}
		return referenceCSV(refs, meta, budget)
	}
	messages := ch.messages.searchRows(ctx, messagesRes.Matches, mode)
	return boundedMessages(messages, ch.messages.render(mode, meta), budget)
}

func (ch *ConversationsHandler) parseParamsToolSearch(ctx context.Context, req mcp.CallToolRequest) (*searchParams, error) {
	rawQuery := strings.TrimSpace(req.GetString("search_query", ""))
	freeText, filters := splitQuery(rawQuery)

	if req.GetBool("filter_threads_only", false) {
		addFilter(filters, "is", "thread")
	}
	if has := req.GetString("filter_has", ""); has != "" {
		addFilter(filters, "has", has)
	}
	if chName := req.GetString("filter_in_channel", ""); chName != "" {
		f, err := ch.channelFilter(chName)
		if err != nil {
			ch.logger.Debug("Invalid channel filter", zap.String("filter", chName), zap.Error(err))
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
			f, err = conversationFilter(ch.api.Directory(), im)
		} else {
			f, err = ch.userFilter(ctx, im)
		}
		if err != nil {
			ch.logger.Debug("Invalid IM/MPIM filter", zap.String("filter", im), zap.Error(err))
			return nil, err
		}
		addFilter(filters, "in", f)
	}
	if with := req.GetString("filter_users_with", ""); with != "" {
		f, err := ch.userFilter(ctx, with)
		if err != nil {
			ch.logger.Debug("Invalid with-user filter", zap.String("filter", with), zap.Error(err))
			return nil, err
		}
		addFilter(filters, "with", f)
	}
	if from := req.GetString("filter_users_from", ""); from != "" {
		f, err := ch.userFilter(ctx, from)
		if err != nil {
			ch.logger.Debug("Invalid from-user filter", zap.String("filter", from), zap.Error(err))
			return nil, err
		}
		addFilter(filters, "from", f)
	}

	dateMap, err := buildDateFilters(
		req.GetString("filter_date_before", ""),
		req.GetString("filter_date_after", ""),
		req.GetString("filter_date_on", ""),
		req.GetString("filter_date_during", ""),
	)
	if err != nil {
		ch.logger.Debug("Invalid date filters", zap.Error(err))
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

	ch.logger.Debug("Search parameters built",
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
func (ch *ConversationsHandler) userFilter(ctx context.Context, raw string) (string, error) {
	id, name := provider.ParseUserRef(raw)
	if id != "" {
		if _, ok := ch.api.Directory().User(id); ok {
			return fmt.Sprintf("<@%s>", id), nil
		}
		patched, err := ch.api.PatchUser(ctx, id)
		if err != nil {
			ch.logger.Debug("Targeted user fetch failed, user not found", zap.String("user_id", id), zap.Error(err))
			return "", ch.availability.userNotFound(id)
		}
		return fmt.Sprintf("<@%s>", patched.ID), nil
	}
	u, err := ch.api.Directory().UserByRef(name)
	if err != nil {
		return "", cacheMiss(name, err, ch.availability.userNotFound)
	}
	return fmt.Sprintf("<@%s>", u.ID), nil
}

// channelFilter maps a "#name", channel ID or channel mention to the cached
// "#name" Slack's `in:` filter takes.
func (ch *ConversationsHandler) channelFilter(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	id, name := provider.ParseChannelRef(raw)
	kind := provider.ClassifyID(id)
	if strings.HasPrefix(name, "#") || kind == provider.IDChannel || kind == provider.IDGroup {
		c, err := ch.api.Directory().ChannelByRef(raw)
		if err != nil {
			return "", cacheMiss(raw, err, ch.availability.channelNotFound)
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

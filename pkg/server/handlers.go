package server

import (
	"github.com/korotovsky/slack-mcp-server/pkg/handler"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"
)

type handlerSet struct {
	tools     []handler.ToolDef
	resources []server.ServerResource
}

// slackSource is the provider as the handlers see it: cache lookups and
// patches from the ApiProvider, Web API calls from its WebClient, and
// browser-session calls from its SlackAPI.
type slackSource struct {
	*provider.ApiProvider
	*provider.WebClient
	provider.SlackAPI
}

func buildHandlers(ws string, api *provider.ApiProvider, logger *zap.Logger, availability handler.Availability, settings handler.Settings) handlerSet {
	source := slackSource{ApiProvider: api, WebClient: api.WebAPI(), SlackAPI: api.Slack()}
	messages := handler.NewMessagePipeline(source, availability, logger)
	users := handler.NewUsersHandler(source, logger)
	channels := handler.NewChannelsHandler(source, logger)
	var set handlerSet
	set.resources = []server.ServerResource{
		{Resource: mcp.NewResource(
			"slack://"+ws+"/channels",
			"Directory of Slack channels",
			mcp.WithResourceDescription("CSV directory of Slack channels."),
			mcp.WithMIMEType("text/csv"),
		), Handler: channels.ChannelsResource},
		{Resource: mcp.NewResource(
			"slack://"+ws+"/users",
			"Directory of Slack users",
			mcp.WithResourceDescription("CSV directory of Slack users."),
			mcp.WithMIMEType("text/csv"),
		), Handler: users.UsersResource},
	}

	for _, tools := range [][]handler.ToolDef{
		handler.NewHistoryHandler(source, messages, logger, settings).Tools(),
		handler.NewSearchHandler(source, messages, logger, settings, availability).Tools(),
		handler.NewUnreadsHandler(source, messages, logger, settings).Tools(),
		handler.NewPostingHandler(source, messages, logger, settings, availability).Tools(),
		handler.NewReactionsHandler(source, messages, settings).Tools(),
		handler.NewMembershipHandler(source, messages, logger, availability).Tools(),
		handler.NewFilesHandler(source, messages, logger, settings).Tools(),
		users.Tools(),
		channels.Tools(),
		handler.NewAuthStatusHandler(api, availability).Tools(),
		handler.NewUsergroupsHandler(api.WebAPI(), api.Identity, logger).Tools(),
		handler.NewSavedHandler(source, messages, logger, settings).Tools(),
		handler.NewActivityHandler(source, messages, logger, settings).Tools(),
		handler.NewScheduledHandler(api.WebAPI(), api.Identity).Tools(),
		handler.NewChannelMutationHandler(api.ChannelMutations(), api.Identity, settings).Tools(),
		handler.NewListsHandler(api.Lists(), api.Identity).Tools(),
		handler.NewDNDHandler(api.WebAPI(), api.Identity).Tools(),
		handler.NewMessageFilesHandler(api.MessageFiles(), api.Identity, settings, logger).Tools(),
		handler.NewPeopleChannelsHandler(api.PeopleChannels(), api, api.Identity).Tools(),
		handler.NewCanvasHandler(api.Canvases()).Tools(),
		handler.NewDraftsHandler(api.Drafts(), api, api.Identity).Tools(),
		handler.NewSemanticSearchHandler(api.WebAPI(), api).Tools(),
	} {
		set.tools = append(set.tools, tools...)
	}
	return set
}

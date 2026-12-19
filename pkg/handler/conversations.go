package handler

import (
	"errors"
	"fmt"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"go.uber.org/zap"
)

type ConversationsHandler struct {
	api          ConversationsAPI
	messages     MessagePipeline
	logger       *zap.Logger
	settings     Settings
	availability Availability
}

func NewConversationsHandler(api ConversationsAPI, messages MessagePipeline, logger *zap.Logger, settings Settings, availability Availability) *ConversationsHandler {
	return &ConversationsHandler{
		api:          api,
		messages:     messages,
		logger:       logger,
		settings:     settings,
		availability: availability,
	}
}

// cacheMiss is a failed cache lookup of ref as the caller reports it:
// notFound once the cache is warm, the retryable warming error before.
func cacheMiss(ref string, err error, notFound func(string) error) error {
	if errors.Is(err, provider.ErrNotCached) {
		return notFound(ref)
	}
	return fmt.Errorf("resolve %q: %w", ref, err)
}

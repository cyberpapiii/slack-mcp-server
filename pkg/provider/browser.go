package provider

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/korotovsky/slack-mcp-server/pkg/keychain"
	"github.com/korotovsky/slack-mcp-server/pkg/slackcreds"
)

const browserKeychainService = "slack-mcp-server.browser"

// browserSource is where the browser session's tokens come from: the Keychain
// item account names, or the xoxc and xoxd of the environment without one.
type browserSource struct {
	account    string
	xoxc, xoxd string
	keychain   keychain.Store
}

func (s browserSource) configured() bool {
	return s.account != "" || (s.xoxc != "" && s.xoxd != "")
}

// load reads the tokens as they are now, so a refreshed Keychain item is
// picked up.
func (s browserSource) load(ctx context.Context) (slackcreds.Value, error) {
	if s.account == "" {
		return slackcreds.New(s.xoxc, s.xoxd)
	}
	raw, err := s.keychain.Read(ctx, browserKeychainService, s.account)
	if errors.Is(err, keychain.ErrNotFound) {
		return slackcreds.Value{}, errors.New("browser credential not found in macOS Keychain")
	}
	if err != nil {
		// Keychain errors are replaced wholesale because they may carry item data.
		return slackcreds.Value{}, errors.New("browser credential lookup in macOS Keychain failed: access denied or Keychain unavailable")
	}
	var item struct {
		Version int    `json:"version"`
		XOXC    string `json:"xoxc"`
		XOXD    string `json:"xoxd"`
	}
	if json.Unmarshal(raw, &item) != nil || item.Version != 1 || item.XOXC == "" || item.XOXD == "" {
		return slackcreds.Value{}, errors.New("browser credential in macOS Keychain is corrupt")
	}
	return slackcreds.New(item.XOXC, item.XOXD)
}

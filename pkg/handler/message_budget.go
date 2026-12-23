package handler

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	// minOutputBudget is the smallest max_bytes a caller may set.
	minOutputBudget = 512
	// maxPreviewBytes is the longest preview a reference row carries.
	maxPreviewBytes = 160
)

func budgetOption() mcp.ToolOption {
	return mcp.WithNumber("max_bytes", mcp.Description(fmt.Sprintf("Optional CSV byte budget (minimum %d). Oversize pages become previews with all message keys. If keys cannot fit, retry with a larger budget.", minOutputBudget)))
}

// messageRef retains the lookup key even when all message text is elided.
type messageRef struct {
	Channel  string `csv:"Channel"`
	MsgID    string `csv:"MsgID"`
	ThreadTs string `csv:"ThreadTs"`
	UserID   string `csv:"UserID"`
	Preview  string `csv:"Preview"`
}

func outputBudget(req mcp.CallToolRequest) (int, error) {
	if _, ok := req.GetArguments()["max_bytes"]; !ok {
		return 0, nil
	}
	n := req.GetInt("max_bytes", 0)
	if n < minOutputBudget {
		return 0, invalidArguments(fmt.Sprintf("max_bytes must be at least %d", minOutputBudget))
	}
	return n, nil
}

func boundedMessages(rows []Message, opts renderOptions, budget int) (*mcp.CallToolResult, error) {
	result, err := marshalMessagesToCSV(rows, opts)
	if err != nil || budget == 0 || len(result.Content[0].(mcp.TextContent).Text) <= budget {
		return result, err
	}
	refs := make([]messageRef, len(rows))
	for i, m := range rows {
		refs[i] = messageRef{m.Channel, m.MsgID, m.ThreadTs, m.UserID, m.Text}
	}
	return referenceCSV(refs, opts.availability, opts.meta, budget)
}

func referenceCSV(refs []messageRef, availability Availability, meta ResultMeta, budget int) (*mcp.CallToolResult, error) {
	legend := fmt.Sprintf("#coverage: %d page references; previews only.%s\n", len(refs),
		availability.toolHint(capability.ConversationsGetMessage, " Fetch full text with %s using Channel and MsgID.", ""))
	// Shorten previews uniformly, never split CSV records or discard page keys.
	for size := maxPreviewBytes; ; size /= 2 {
		for i := range refs {
			value := refs[i].Preview
			if len(value) > size {
				end := size
				for end > 0 && !utf8.RuneStart(value[end]) {
					end--
				}
				refs[i].Preview = strings.TrimSpace(value[:end])
			}
		}
		result, err := csvResult(legend, meta, &refs)
		if err != nil {
			return nil, err
		}
		n := len(result.Content[0].(mcp.TextContent).Text)
		if budget == 0 || n <= budget {
			return result, nil
		}
		if size == 0 {
			return nil, invalidArguments(fmt.Sprintf("max_bytes too small for all page references; retry with at least %d bytes or a smaller initial limit", n))
		}
	}
}

package handler

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/gocarina/gocsv"
	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

// UsersAPI is the Slack side of users_search and the users resource.
type UsersAPI interface {
	Directory() *provider.Directory
	SearchUsers(ctx context.Context, query string, limit int) ([]slack.User, error)
}

type UsersHandler struct {
	api    UsersAPI
	logger *zap.Logger
}

func NewUsersHandler(api UsersAPI, logger *zap.Logger) *UsersHandler {
	return &UsersHandler{api: api, logger: logger}
}

type User struct {
	UserID   string `csv:"UserID"`
	UserName string `csv:"UserName"`
	RealName string `csv:"RealName"`
}

type UserSearchResult struct {
	UserID      string `csv:"UserID"`
	UserName    string `csv:"UserName"`
	RealName    string `csv:"RealName"`
	DisplayName string `csv:"DisplayName"`
	Email       string `csv:"Email"`
	Title       string `csv:"Title"`
	DMChannelID string `csv:"DMChannelID"`
}

const (
	defaultUsersSearchLimit = 10
	maxUsersSearchLimit     = 100
)

func (h *UsersHandler) UsersResource(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	h.logger.Debug("UsersResource called")

	users, err := h.api.Directory().Users()
	if err != nil {
		h.logger.Warn("Users cache not ready", zap.Error(err))
		return nil, err
	}
	usersList := make([]User, 0, len(users))
	for _, user := range users {
		usersList = append(usersList, User{
			UserID:   user.ID,
			UserName: user.Name,
			RealName: user.RealName,
		})
	}

	slices.SortFunc(usersList, func(a, b User) int { return strings.Compare(a.UserID, b.UserID) })
	csvBytes, err := gocsv.MarshalBytes(&usersList)
	if err != nil {
		h.logger.Error("Failed to marshal users to CSV", zap.Error(err))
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

func (h *UsersHandler) UsersSearchHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query := strings.TrimSpace(request.GetString("query", ""))
	if query == "" {
		return nil, invalidArguments("query is required")
	}
	users, err := h.api.SearchUsers(ctx, query, pageLimit(request, defaultUsersSearchLimit, maxUsersSearchLimit))
	if err != nil {
		h.logger.Debug("UsersSearch failed", zap.Error(err))
		return nil, fmt.Errorf("users search failed: %w", err)
	}

	dir := h.api.Directory()
	results := make([]UserSearchResult, 0, len(users))
	for _, user := range users {
		if user.Deleted {
			continue
		}
		dm, _ := dir.DMChannelFor(user.ID)
		results = append(results, UserSearchResult{
			UserID:      user.ID,
			UserName:    user.Name,
			RealName:    user.RealName,
			DisplayName: user.Profile.DisplayName,
			Email:       user.Profile.Email,
			Title:       user.Profile.Title,
			DMChannelID: dm.ID,
		})
	}

	return csvResult("", slackMeta(), &results)
}

func (h *UsersHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.UsersSearch, Run: h.UsersSearchHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Search for users by name, email, display name, or Slack user ID. If a Slack user ID is provided (e.g. U07VCEPP4N5), the user is looked up directly. Returns user details and DM channel ID if available."),
			mcp.WithString("query",
				mcp.Required(),
				mcp.Description("Search query. Matches against real name, display name, username, email, or a Slack user ID (e.g. U07VCEPP4N5)."),
			),
			mcp.WithNumber("limit",
				mcp.DefaultNumber(defaultUsersSearchLimit),
				mcp.Description(fmt.Sprintf("Maximum number of results to return (1-%d). Default is %d.", maxUsersSearchLimit, defaultUsersSearchLimit)),
			),
		}},
	}
}

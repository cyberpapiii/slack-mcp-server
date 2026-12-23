package handler

import (
	"context"
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakePeopleChannelsService struct {
	profile       provider.UserProfile
	emoji         provider.EmojiPage
	members       provider.ChannelMembersPage
	channel       provider.ChannelState
	err           error
	update        provider.UserProfileUpdate
	statusEmoji   string
	statusExpires int64
	channelName   string
	invited       []string
	updateCalls   int
	statusCalls   int
	createCalls   int
	inviteCalls   int
}

func (f *fakePeopleChannelsService) GetProfile(context.Context, string, bool) (provider.UserProfile, error) {
	return f.profile, f.err
}
func (f *fakePeopleChannelsService) UpdateProfile(_ context.Context, _ string, update provider.UserProfileUpdate) (provider.UserProfile, error) {
	f.updateCalls++
	f.update = update
	return f.profile, f.err
}
func (f *fakePeopleChannelsService) SetStatus(_ context.Context, _ string, _ string, emoji string, expiration int64) (provider.UserProfile, error) {
	f.statusCalls++
	f.statusEmoji = emoji
	f.statusExpires = expiration
	return f.profile, f.err
}
func (f *fakePeopleChannelsService) ListEmoji(context.Context, string, int, int) (provider.EmojiPage, error) {
	return f.emoji, f.err
}
func (f *fakePeopleChannelsService) CreateChannel(_ context.Context, name string, _ bool, _ string) (provider.ChannelState, error) {
	f.createCalls++
	f.channelName = name
	return f.channel, f.err
}
func (f *fakePeopleChannelsService) ListChannelMembers(context.Context, string, string, int) (provider.ChannelMembersPage, error) {
	return f.members, f.err
}
func (f *fakePeopleChannelsService) InviteChannelMembers(_ context.Context, _ string, users []string) (provider.ChannelState, error) {
	f.inviteCalls++
	f.invited = append([]string(nil), users...)
	return f.channel, f.err
}

func newPeopleHandler(service PeopleChannelsService) *PeopleChannelsHandler {
	return NewPeopleChannelsHandler(service, mapLabels{}, func() provider.ProviderIdentity {
		return provider.ProviderIdentity{TeamID: "T1", UserID: "U1", ActorType: "user", TokenMode: "user-oauth"}
	})
}

func TestPeopleHandlerProfileReadDefaultsToActor(t *testing.T) {
	service := &fakePeopleChannelsService{profile: provider.UserProfile{UserID: "U1", DisplayName: "Rob"}}
	result, err := served(newPeopleHandler(service).GetUserProfile(context.Background(), toolRequest(map[string]any{})))
	require.NoError(t, err)
	structured := result.StructuredContent.(ToolResult[ProfileData])
	assert.Equal(t, "Rob", structured.Data.Profile.DisplayName)
	assert.Equal(t, TrustUntrusted, structured.Meta.Provenance.Trust)
}

func TestPeopleHandlerProfileUpdateSupportsExplicitClears(t *testing.T) {
	service := &fakePeopleChannelsService{profile: provider.UserProfile{UserID: "U1"}}
	result, err := served(newPeopleHandler(service).SetUserProfile(context.Background(), toolRequest(map[string]any{
		"display_name": "", "custom_fields": map[string]any{"X1": map[string]any{"value": "blue"}},
	})))
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Equal(t, 1, service.updateCalls)
	require.NotNil(t, service.update.DisplayName)
	assert.Empty(t, *service.update.DisplayName)
	assert.Equal(t, "blue", service.update.CustomFields["X1"].Value)
}

func TestPeopleHandlerRejectsEmptyProfileMutation(t *testing.T) {
	service := &fakePeopleChannelsService{}
	result, err := served(newPeopleHandler(service).SetUserProfile(context.Background(), toolRequest(map[string]any{})))
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Equal(t, 0, service.updateCalls)
	structured := result.StructuredContent.(ToolResult[struct{}])
	assert.Equal(t, "invalid_arguments", structured.Error.Code)
}

func TestPeopleHandlerStatusNormalizesEmojiAndDoesNotRetry(t *testing.T) {
	service := &fakePeopleChannelsService{err: context.DeadlineExceeded}
	result, err := servedWrite(newPeopleHandler(service).SetUserStatus(context.Background(), toolRequest(map[string]any{
		"status_text": "Heads down", "status_emoji": "focus", "status_expiration": 123,
	})))
	require.NoError(t, err)
	assert.Equal(t, 1, service.statusCalls)
	assert.Equal(t, ":focus:", service.statusEmoji)
	assert.EqualValues(t, 123, service.statusExpires)
	structured := result.StructuredContent.(ToolResult[struct{}])
	assert.Equal(t, "outcome_unknown", structured.Error.Code)
	assert.False(t, structured.Error.Retryable)
}

func TestPeopleHandlerStatusRejectsHalfWrappedEmoji(t *testing.T) {
	service := &fakePeopleChannelsService{}
	result, err := served(newPeopleHandler(service).SetUserStatus(context.Background(), toolRequest(map[string]any{
		"status_text": "Heads down", "status_emoji": "focus:",
	})))
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Zero(t, service.statusCalls)
}

func TestPeopleHandlerEmojiAndMembersReturnCSVWithNextCursor(t *testing.T) {
	service := &fakePeopleChannelsService{
		emoji:   provider.EmojiPage{Emoji: []provider.Emoji{{Name: "wave", URL: "https://emoji/wave.png"}, {Name: "hi", AliasFor: "wave"}}, NextOffset: 10},
		members: provider.ChannelMembersPage{ChannelID: "C1", UserIDs: []string{"U1", "U2"}, NextCursor: "next"},
	}
	handler := newPeopleHandler(service)
	handler.labels = mapLabels{users: map[string]string{"U1": "Alice Smith"}}

	emojiResult, err := served(handler.ListEmoji(context.Background(), toolRequest(map[string]any{"limit": 10})))
	require.NoError(t, err)
	assert.Nil(t, emojiResult.StructuredContent)
	assert.Equal(t, "#next_cursor: "+encodeCursor("10")+"\nName,URL,Alias\nwave,https://emoji/wave.png,\nhi,,wave\n", ResultText(emojiResult))

	membersResult, err := served(handler.ListChannelMembers(context.Background(), toolRequest(map[string]any{"channel_id": "C1", "limit": 10})))
	require.NoError(t, err)
	assert.Nil(t, membersResult.StructuredContent)
	assert.Equal(t, "#next_cursor: next\nUserID,Name\nU1,Alice Smith\nU2,\n", ResultText(membersResult))
}

func TestPeopleHandlerMembersLastPageHasNoCursorLine(t *testing.T) {
	service := &fakePeopleChannelsService{members: provider.ChannelMembersPage{ChannelID: "C1", UserIDs: []string{"U1"}}}
	result, err := served(newPeopleHandler(service).ListChannelMembers(context.Background(), toolRequest(map[string]any{"channel_id": "C1"})))
	require.NoError(t, err)
	assert.Equal(t, "UserID,Name\nU1,\n", ResultText(result))
}

func TestPeopleHandlerCreateAndInviteValidateBeforeOneMutation(t *testing.T) {
	service := &fakePeopleChannelsService{channel: provider.ChannelState{ChannelID: "C1", Name: "new-room"}}
	handler := newPeopleHandler(service)

	created, err := served(handler.CreateChannel(context.Background(), toolRequest(map[string]any{"name": "new-room"})))
	require.NoError(t, err)
	assert.False(t, created.IsError)
	assert.Equal(t, 1, service.createCalls)

	invited, err := served(handler.InviteChannelMembers(context.Background(), toolRequest(map[string]any{
		"channel_id": "C1", "user_ids": []any{"U2", "U1", "U2"},
	})))
	require.NoError(t, err)
	assert.False(t, invited.IsError)
	assert.Equal(t, 1, service.inviteCalls)
	assert.Equal(t, []string{"U1", "U2"}, service.invited)

	bad, err := served(handler.CreateChannel(context.Background(), toolRequest(map[string]any{"name": "Bad Name"})))
	require.NoError(t, err)
	assert.True(t, bad.IsError)
	assert.Equal(t, 1, service.createCalls)
}

func TestUnitEmojiCursorRoundTrips(t *testing.T) {
	offset, err := emojiOffset(encodeCursor("10"))
	require.NoError(t, err)
	assert.Equal(t, 10, offset)
	for _, bad := range []string{"10", encodeCursor("x"), encodeCursor("-1")} {
		_, err := emojiOffset(bad)
		var typed *ToolError
		require.ErrorAs(t, err, &typed, bad)
		assert.Equal(t, "invalid_cursor", typed.Code, bad)
	}
}

func TestPeopleHandlerStatusRejectsAnExpirationThatIsNotATime(t *testing.T) {
	service := &fakePeopleChannelsService{}
	_, err := newPeopleHandler(service).SetUserStatus(context.Background(), toolRequest(map[string]any{
		"status_text": "Lunch", "status_emoji": "", "status_expiration": "in an hour",
	}))
	assert.EqualError(t, err, "status_expiration must be 0 or a Unix timestamp in whole seconds")
	assert.Zero(t, service.statusCalls)
}

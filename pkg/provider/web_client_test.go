package provider

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Everything built from the provider before a managed OAuth rotation must send
// its next call through the client built after it.
func TestUnitServicesFollowClientRotation(t *testing.T) {
	for name, tt := range map[string]struct {
		body string
		// build stores what a handler stores at construction and returns its call.
		build func(*ApiProvider) func() error
	}{
		"scheduled": {`{"ok":true,"scheduled_messages":[]}`, func(ap *ApiProvider) func() error {
			service := ap.WebAPI()
			return func() error {
				_, err := service.ListScheduled(t.Context(), ScheduledListRequest{ChannelID: "C1"})
				return err
			}
		}},
		"channel mutations": {`{"ok":true,"channel":{"id":"C1","name":"renamed"}}`, func(ap *ApiProvider) func() error {
			service := ap.ChannelMutations()
			return func() error { _, err := service.PrepareArchive(t.Context(), "C1"); return err }
		}},
		"message files": {`{"ok":true,"channel":"C1","ts":"1.000001"}`, func(ap *ApiProvider) func() error {
			service := ap.MessageFiles()
			return func() error { _, err := service.Update(t.Context(), "C1", "1.000001", "updated"); return err }
		}},
		"people and channels": {`{"ok":true,"emoji":{"party":"https://example.com/party.png"}}`, func(ap *ApiProvider) func() error {
			service := ap.PeopleChannels()
			return func() error { _, err := service.ListEmoji(t.Context(), "", 0, 10); return err }
		}},
		"usergroups": {`{"ok":true,"usergroups":[]}`, func(ap *ApiProvider) func() error {
			service := ap.WebAPI()
			return func() error { _, err := service.GetUserGroupsContext(t.Context()); return err }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			before, after := alwaysAnswer(tt.body), alwaysAnswer(tt.body)
			ap := before.provider(ModeUserOAuth)
			call := tt.build(ap)

			ap.client.oauthClientMu.Lock()
			ap.client.slackClient = after.web("xoxp-rotated")
			ap.client.oauthClientMu.Unlock()

			require.NoError(t, call())
			assert.Empty(t, before.recorded(), "the pre-rotation client must not be used after rotation")
			assert.Len(t, after.recorded(), 1)
		})
	}
}

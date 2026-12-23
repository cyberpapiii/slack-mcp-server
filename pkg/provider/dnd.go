package provider

import (
	"context"

	"github.com/slack-go/slack"
)

func (c *WebClient) GetDNDInfoContext(ctx context.Context, user *string) (*slack.DNDStatus, error) {
	return pacedRead(ctx, c, "dnd.info", func(client *slack.Client) (*slack.DNDStatus, error) {
		return client.GetDNDInfoContext(ctx, user)
	})
}

func (c *WebClient) SetSnoozeContext(ctx context.Context, minutes int) (*slack.DNDStatus, error) {
	return c.resolve().SetSnoozeContext(ctx, minutes)
}

func (c *WebClient) EndSnoozeContext(ctx context.Context) (*slack.DNDStatus, error) {
	return c.resolve().EndSnoozeContext(ctx)
}

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/limiter"
	"github.com/korotovsky/slack-mcp-server/pkg/oauthcred"
	"github.com/korotovsky/slack-mcp-server/pkg/provider/edge"
	"github.com/korotovsky/slack-mcp-server/pkg/slackcreds"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

type browserRuntimeState int32

const (
	browserStateOAuthOnly browserRuntimeState = iota
	browserStateActive
	browserStateDegraded
)

// Reason is argv to a fixed script (never interpolated into AppleScript source).
func osascriptNotificationArgs(reason string) []string {
	const maxRunes = 200
	if r := []rune(reason); len(r) > maxRunes {
		reason = string(r[:maxRunes]) + "…"
	}
	const script = `on run argv
	display notification (item 1 of argv) with title "Slack MCP fallback active"
end run`
	return []string{"-e", script, reason}
}

// notifyBrowserDegradation posts a macOS notification; osascript exists
// nowhere else.
func notifyBrowserDegradation(reason string, logger *zap.Logger) {
	if runtime.GOOS != "darwin" {
		return
	}
	if err := exec.Command("osascript", osascriptNotificationArgs(reason)...).Run(); err != nil {
		logger.Debug("Failed to emit browser degradation notification", zap.Error(err))
	}
}

// deadLoginCodes are the Slack error codes that mean the login itself is dead,
// as opposed to a per-call failure.
var deadLoginCodes = map[string]bool{
	"invalid_auth":     true,
	"not_authed":       true,
	"token_revoked":    true,
	"token_expired":    true,
	"account_inactive": true,
}

// DeadLogin reports whether a Slack error code means the token no longer works
// and someone has to log in again.
func DeadLogin(code string) bool { return deadLoginCodes[code] }

func isBrowserSessionAuthError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr slack.StatusCodeError
	if errors.As(err, &statusErr) {
		return statusErr.Code == http.StatusUnauthorized || statusErr.Code == http.StatusForbidden
	}
	var slackErr slack.SlackErrorResponse
	if errors.As(err, &slackErr) {
		return DeadLogin(slackErr.Err)
	}
	return false
}

// browserCall runs one browser-session (edge) request on the live session. It
// refuses when the session is degraded and degrades the session when Slack
// reports dead auth. A call the re-probe overtook, refused on the replaced
// session, changed nothing and runs again on the new one.
func browserCall[T any](c *MCPSlackClient, feature string, fn func(*edge.Client) (T, error)) (T, error) {
	var zero T
	for {
		if err := c.ensureBrowserFeature(feature); err != nil {
			return zero, err
		}
		session := c.edgeClient.Load()
		v, err := fn(session)
		if !isBrowserSessionAuthError(err) {
			return v, err
		}
		if c.degradeBrowserClient(session, err) {
			return zero, ErrBrowserSessionUnavailable
		}
	}
}

// browserDo is browserCall for a request with no answer to return.
func browserDo(c *MCPSlackClient, feature string, fn func(*edge.Client) error) error {
	_, err := browserCall(c, feature, func(session *edge.Client) (struct{}, error) {
		return struct{}{}, fn(session)
	})
	return err
}

func (c *MCPSlackClient) browserFeaturesAvailable() bool {
	return browserRuntimeState(c.browserState.Load()) == browserStateActive
}

// prefersBrowser reports whether a read that Slack serves both ways should go
// through the browser session: always when it is the only session, and beside
// OAuth while it is healthy. It answers more completely there (users/search
// sees Slack Connect users, client.userBoot carries starred channels, mute
// state needs users.prefs).
func (c *MCPSlackClient) prefersBrowser() bool {
	switch c.mode {
	case ModeBrowser:
		return true
	case ModeUserOAuthBrowser:
		return c.browserFeaturesAvailable()
	default:
		return false
	}
}

func (c *MCPSlackClient) fallsBackToOAuth(err error) bool {
	return c.mode == ModeUserOAuthBrowser && errors.Is(err, ErrBrowserSessionUnavailable)
}

// preferBrowser answers a read Slack serves both ways: through the browser
// session while it is preferred, else (or once that read finds the session
// dead) through OAuth. A session that is not preferred always has OAuth.
func preferBrowser[T any](c *MCPSlackClient, feature string, browserRead func(*edge.Client) (T, error), oauthRead func() (T, error)) (T, error) {
	if c.prefersBrowser() {
		v, err := browserCall(c, feature, browserRead)
		if !c.fallsBackToOAuth(err) {
			return v, err
		}
	}
	return oauthRead()
}

func (c *MCPSlackClient) browserDegradedReason() string {
	if reason, ok := c.browserReason.Load().(string); ok {
		return reason
	}
	return ""
}

func (c *MCPSlackClient) initBrowserState() {
	state := browserStateOAuthOnly
	if c.mode.BrowserSession() {
		state = browserStateActive
	}
	c.browserState.Store(int32(state))
}

func (c *MCPSlackClient) degradeBrowserSession(reason error) {
	c.degradeBrowserClient(c.edgeClient.Load(), reason)
}

// degradeBrowserClient degrades the browser session if session is still its
// client, and reports whether it is.
func (c *MCPSlackClient) degradeBrowserClient(session *edge.Client, reason error) bool {
	if !c.mode.BrowserSession() {
		return true
	}
	reasonText := "browser-session Slack auth failed"
	if reason != nil {
		reasonText = reason.Error()
	}
	c.browserMu.Lock()
	if c.edgeClient.Load() != session {
		c.browserMu.Unlock()
		return false
	}
	if browserRuntimeState(c.browserState.Load()) == browserStateDegraded {
		c.browserMu.Unlock()
		return true
	}
	// The reason is stored before the state, so a caller that sees the session
	// degraded also sees why. Only the caller that degraded it notifies.
	c.browserReason.Store(reasonText)
	c.browserState.Store(int32(browserStateDegraded))
	c.browserMu.Unlock()
	c.logger.Warn("Browser-session Slack auth degraded", zap.String("reason", reasonText), zap.Bool("standard_oauth", c.mode.OAuth()))
	if c.notifyDegraded != nil {
		c.notifyDegraded(reasonText, c.logger)
	}
	return true
}

func (c *MCPSlackClient) ensureBrowserFeature(feature string) error {
	if c.browserFeaturesAvailable() {
		return nil
	}
	reason := c.browserDegradedReason()
	if reason == "" {
		reason = "browser-session Slack auth is unavailable"
	}
	return fmt.Errorf("%w: %s (%s)", ErrBrowserSessionUnavailable, reason, feature)
}

// attachBrowser adds the browser session to an OAuth client once auth.test
// says it belongs to the same workspace user. Web API calls keep using OAuth.
func (c *MCPSlackClient) attachBrowser(ctx context.Context, browserAuth slackcreds.Value) error {
	httpClient, identity, err := c.authTest(ctx, browserAuth, c.logger)
	if err != nil {
		return err
	}
	if err := oauthcred.IdentityOf(&c.authResponse).Match(oauthcred.IdentityOf(identity)); err != nil {
		return fmt.Errorf("browser provider %w", err)
	}
	c.useBrowserEdge(edge.NewWithInfo(identity, browserAuth.SlackToken(), httpClient, c.logger, c.pacing))
	return nil
}

// useBrowserEdge makes browserEdge the live browser client and marks the
// session active. The client is stored before the state, so a caller that
// sees the session active also sees the new client.
func (c *MCPSlackClient) useBrowserEdge(browserEdge *edge.Client) {
	c.browserMu.Lock()
	defer c.browserMu.Unlock()
	c.edgeClient.Store(browserEdge)
	c.browserReason.Store("")
	c.browserState.Store(int32(browserStateActive))
}

// browserReprobeInterval is how often a degraded browser session is retried.
// Recovery needs the credential to work again (a refreshed Keychain item, or
// Slack clearing a transient failure), so a slow cadence is enough.
const browserReprobeInterval = 5 * time.Minute

func BrowserReprobeEvery() string {
	return strconv.Itoa(int(browserReprobeInterval/time.Minute)) + " minutes"
}

// reprobeBrowser retries a degraded browser session once and reattaches it
// when the credential works again for the same workspace user.
func (c *MCPSlackClient) reprobeBrowser(ctx context.Context, source browserSource) error {
	if browserRuntimeState(c.browserState.Load()) != browserStateDegraded {
		return nil
	}
	browserAuth, err := source.load(ctx)
	if err != nil {
		return err
	}
	if err := c.attachBrowser(ctx, browserAuth); err != nil {
		return err
	}
	c.logger.Info("Browser-session Slack auth recovered")
	return nil
}

// runBrowserReprobe retries a degraded browser session every
// browserReprobeInterval until ctx ends, so it recovers without a restart. A
// healthy session costs one state check per tick.
func (c *MCPSlackClient) runBrowserReprobe(ctx context.Context, source browserSource) {
	ticker := time.NewTicker(browserReprobeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := c.reprobeBrowser(probeCtx, source)
		cancel()
		if err != nil {
			c.logger.Debug("Browser-session Slack auth still unavailable", zap.Error(err))
		}
	}
}

// SharedDMUsers lists the other person in each DM shared with another
// workspace.
func (c *MCPSlackClient) SharedDMUsers(ctx context.Context) ([]string, error) {
	boot, err := browserCall(c, "client.userBoot", func(session *edge.Client) (*edge.ClientUserBootResponse, error) {
		return session.ClientUserBoot(ctx)
	})
	if err != nil {
		return nil, err
	}
	return sharedDMUsers(boot.IMs), nil
}

func sharedDMUsers(ims []edge.Channel) []string {
	var users []string
	for _, im := range ims {
		if (im.IsShared || im.IsExtShared) && im.User != "" {
			users = append(users, im.User)
		}
	}
	return users
}

func (c *MCPSlackClient) ClientCounts(ctx context.Context) (UnreadCounts, error) {
	counts, err := browserCall(c, "client.counts", func(session *edge.Client) (edge.ClientCountsResponse, error) {
		return session.ClientCounts(ctx)
	})
	return unreadCountsFromEdge(counts), err
}

func (c *MCPSlackClient) ActivityFeed(ctx context.Context, limit int) ([]ActivityEntry, error) {
	feed, err := browserCall(c, "activity.feed", func(session *edge.Client) (edge.ActivityFeedResponse, error) {
		return session.ActivityFeed(ctx, limit)
	})
	return activityFromEdge(feed), err
}

func (c *MCPSlackClient) ActivityMarkRead(ctx context.Context, itemType, feedTs, key string) error {
	return browserDo(c, "activity.markRead", func(session *edge.Client) error {
		return session.ActivityMarkRead(ctx, itemType, feedTs, key)
	})
}

// GetMutedChannels reads mute state, which only the browser session's
// users.prefs.get has. Without a preferred browser session it returns nil,
// "unknown", rather than an error, so OAuth reads go on without mute info.
func (c *MCPSlackClient) GetMutedChannels(ctx context.Context) (map[string]bool, error) {
	if !c.prefersBrowser() {
		return nil, nil
	}
	return browserCall(c, "users.prefs.get", func(session *edge.Client) (map[string]bool, error) {
		return session.GetMutedChannels(ctx)
	})
}

func (c *MCPSlackClient) GetStarredChannelIDs(ctx context.Context) ([]string, error) {
	return preferBrowser(c, "client.userBoot",
		func(session *edge.Client) ([]string, error) { return bootStarredChannelIDs(ctx, session) },
		func() ([]string, error) { return c.starredChannelIDs(ctx) })
}

// starredPageSize is the most items one stars.list page is asked for.
const starredPageSize = 1000

type starsPage struct {
	items []slack.Item
	next  string
}

// starredChannelIDs walks every page: stars.list mixes channels with starred
// messages and files, so a page can hold few channels or none.
func (c *MCPSlackClient) starredChannelIDs(ctx context.Context) ([]string, error) {
	var channelIDs []string
	params := slack.StarsParameters{Limit: starredPageSize}
	for {
		page, err := limiter.Paced(ctx, c.pacing, "stars.list", nil, func() (starsPage, error) {
			items, next, err := c.standardSlackClient().ListStarsContext(ctx, params)
			return starsPage{items, next}, err
		})
		if err != nil {
			return nil, err
		}
		for _, item := range page.items {
			switch item.Type {
			case slack.TYPE_CHANNEL, slack.TYPE_IM, slack.TYPE_GROUP:
				if item.Channel != "" {
					channelIDs = append(channelIDs, item.Channel)
				}
			}
		}
		if page.next == "" || page.next == params.Cursor {
			return channelIDs, nil
		}
		params.Cursor = page.next
	}
}

func bootStarredChannelIDs(ctx context.Context, session *edge.Client) ([]string, error) {
	ub, err := session.ClientUserBoot(ctx)
	if err != nil {
		return nil, err
	}
	var channelIDs []string
	for _, item := range ub.Starred {
		if id, ok := item.(string); ok {
			channelIDs = append(channelIDs, id)
		}
	}
	return channelIDs, nil
}

func (c *MCPSlackClient) SavedList(ctx context.Context, filter string, limit int, cursor string) (SavedPage, error) {
	page, err := browserCall(c, "saved.list", func(session *edge.Client) (edge.SavedListResponse, error) {
		return session.SavedList(ctx, filter, limit, cursor)
	})
	return savedPageFromEdge(page), err
}

func (c *MCPSlackClient) SavedUpdate(ctx context.Context, update SavedUpdate) error {
	params := edge.SavedUpdateParams{ItemType: update.Type, ItemID: update.ID, Ts: update.Ts, Mark: update.Mark, TodoState: update.TodoState, DateDue: update.DateDue}
	return browserDo(c, "saved.update", func(session *edge.Client) error {
		return session.SavedUpdate(ctx, params)
	})
}

func (c *MCPSlackClient) SavedAdd(ctx context.Context, add SavedAdd) (SavedItem, error) {
	params, err := add.edgeParams()
	if err != nil {
		return SavedItem{}, err
	}
	item, err := browserCall(c, "saved.add", func(session *edge.Client) (edge.SavedItem, error) {
		return session.SavedAdd(ctx, params)
	})
	return savedItemFromEdge(item), err
}

func (c *MCPSlackClient) SavedDelete(ctx context.Context, ref SavedRef) error {
	return browserDo(c, "saved.delete", func(session *edge.Client) error {
		return session.SavedDelete(ctx, ref.Type, ref.ID, ref.Ts)
	})
}

func (c *MCPSlackClient) SavedClearCompleted(ctx context.Context) error {
	return browserDo(c, "saved.clearCompleted", func(session *edge.Client) error {
		return session.SavedClearCompleted(ctx)
	})
}

func (ap *ApiProvider) prefersBrowser() bool {
	return ap.client.prefersBrowser()
}

func (ap *ApiProvider) BrowserFeaturesAvailable() bool {
	return ap.client.browserFeaturesAvailable()
}

func (ap *ApiProvider) BrowserDegradedReason() string {
	return ap.client.browserDegradedReason()
}

func (ap *ApiProvider) BrowserCredentialSource() string {
	return ap.creds.browserCredentialSource()
}

package provider

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/limiter"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const oneSearchMatch = `{"ok":true,"messages":{"matches":[{"text":"hello","channel":{"id":"C1"}}]}}`

// slowSearch answers search.messages with one match after a second.
func slowSearch() *fakeSlack {
	return newFakeSlack(func(slackCall) *http.Response {
		time.Sleep(time.Second)
		return respond(http.StatusOK, oneSearchMatch)
	})
}

type searchResult struct {
	messages *slack.SearchMessages
	err      error
}

func searchAsync(ctx context.Context, c *WebClient) *searchResult {
	result := &searchResult{}
	go func() { result.messages, result.err = c.SearchContext(ctx, "query", slack.SearchParameters{}) }()
	return result
}

func TestOverlappingReadsShareOneRequest(t *testing.T) {
	for _, n := range []int{1, 4, 32} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := slowSearch()
				c := fake.webClient()
				results := make([]*searchResult, n)
				for i := range results {
					results[i] = searchAsync(t.Context(), c)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				assert.Equal(t, "search.messages", fake.only(t).Method)
				for _, r := range results {
					require.NoError(t, r.err)
					require.Len(t, r.messages.Matches, 1)
					assert.Equal(t, "hello", r.messages.Matches[0].Text)
					r.messages.Matches[0].Text = "modified"
				}

				later := searchAsync(t.Context(), c)
				time.Sleep(time.Second)
				synctest.Wait()
				require.NoError(t, later.err)
				assert.Len(t, fake.recorded(), 2, "a finished read is not a cache")
			})
		})
	}
}

// The caller that started the shared request can leave without ending it for
// the others.
func TestACancelledCallerLeavesTheSharedReadRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slowSearch()
		c := fake.webClient()
		ctx, cancel := context.WithCancel(t.Context())
		first := searchAsync(ctx, c)
		synctest.Wait()
		second := searchAsync(t.Context(), c)
		synctest.Wait()

		cancel()
		synctest.Wait()
		require.ErrorIs(t, first.err, context.Canceled)
		time.Sleep(time.Second)
		synctest.Wait()
		require.NoError(t, second.err)
		require.Len(t, second.messages.Matches, 1)
		fake.only(t)
	})
}

// rotateTo replaces the client the way managed OAuth rotation does.
func rotateTo(c *WebClient, next *slack.Client) {
	c.client.oauthClientMu.Lock()
	c.client.slackClient = next
	c.client.oauthClientMu.Unlock()
}

// A read that starts after a rotation does not join one on the old client, and
// the last caller to leave ends the request.
func TestReadGenerationAndLastWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := alwaysAnswer(oneSearchMatch).webClient()
		ctx, cancel := context.WithCancel(t.Context())
		var abandoned error
		stopped := false
		go func() {
			_, abandoned = c.client.keyword.do(ctx, c, "search.messages", keywordQuery{}, func(ctx context.Context, _ *slack.Client) (*slack.SearchMessages, error) {
				<-ctx.Done()
				stopped = true
				return nil, ctx.Err()
			})
		}()
		synctest.Wait()

		rotateTo(c, slack.New("replacement"))
		_, err := c.client.keyword.do(t.Context(), c, "search.messages", keywordQuery{}, func(context.Context, *slack.Client) (*slack.SearchMessages, error) {
			return &slack.SearchMessages{}, nil
		})
		require.NoError(t, err)

		cancel()
		synctest.Wait()
		require.ErrorIs(t, abandoned, context.Canceled)
		assert.True(t, stopped, "abandoned work still running")
	})
}

func TestQueuedReadRejoinsAfterRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		after := alwaysAnswer(oneSearchMatch)
		var c *WebClient
		before := newFakeSlack(func(slackCall) *http.Response {
			rotateTo(c, after.web("xoxp-rotated"))
			return respondRateLimited("1")
		})
		c = before.webClient()
		c.client.pacing = limiter.SlackPacing()

		messages, err := c.SearchContext(t.Context(), "query", slack.SearchParameters{})
		require.NoError(t, err)
		assert.Len(t, messages.Matches, 1)
		before.only(t)
		after.only(t)
	})
}

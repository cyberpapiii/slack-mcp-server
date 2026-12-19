package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	clone "github.com/huandu/go-clone/generic"
	"github.com/korotovsky/slack-mcp-server/pkg/limiter"
	"github.com/korotovsky/slack-mcp-server/pkg/telemetry"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"
)

func TestReadOverlap(t *testing.T) {
	for _, n := range []int{1, 4, 8, 16, 32} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			var calls atomic.Int32
			gate := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/search.messages" {
					t.Errorf("unexpected endpoint %s", r.URL.Path)
				}
				<-gate
				fmt.Fprint(w, `{"ok":true,"messages":{"matches":[{"text":"hello","channel":{"id":"C1"}}]}}`)
			}))
			defer server.Close()
			defer func() {
				select {
				case <-gate:
				default:
					close(gate)
				}
			}()
			client := &MCPSlackClient{slackClient: slack.New("test", slack.OptionAPIURL(server.URL+"/"))}
			c := &WebClient{client: client}
			start := time.Now()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			results := make(chan *slack.SearchMessages, n)
			failed := make(chan error, n)
			read := func(ctx context.Context) {
				m, f, err := c.SearchContext(ctx, "query", slack.SearchParameters{})
				if f != nil {
					t.Error("unexpected files")
				}
				if err != nil {
					failed <- err
					return
				}
				results <- m
			}
			go read(ctx)
			require.Eventually(t, func() bool { return calls.Load() == 1 }, time.Second, time.Millisecond)
			for i := 1; i < n; i++ {
				go read(context.Background())
			}
			require.Eventually(t, func() bool {
				client.keyword.mu.Lock()
				defer client.keyword.mu.Unlock()
				for _, f := range client.keyword.active {
					return f.waiters == n
				}
				return false
			}, time.Second, time.Millisecond)
			expected := n
			if n >= 4 {
				cancel()
				require.ErrorIs(t, <-failed, context.Canceled)
				expected--
			}
			close(gate)
			for range expected {
				select {
				case err := <-failed:
					t.Fatal(err)
				case m := <-results:
					require.Len(t, m.Matches, 1)
					require.Equal(t, "hello", m.Matches[0].Text)
					m.Matches[0].Text = "modified"
				case <-time.After(time.Second):
					t.Fatal("request stalled")
				}
			}
			require.Equal(t, int32(1), calls.Load())
			t.Logf("callers=%d requests=%d elapsed=%v (includes barriers)", n, calls.Load(), time.Since(start))
		})
	}
}

func TestReadGenerationAndLastWaiter(t *testing.T) {
	client := &MCPSlackClient{slackClient: slack.New("first")}
	c := &WebClient{client: client}
	entered := make(chan struct{})
	stopped := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := client.keyword.do(ctx, c, "search.messages", keywordQuery{}, func(ctx context.Context, _ *slack.Client) (*slack.SearchMessages, error) {
			close(entered)
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		})
		result <- err
	}()
	<-entered
	client.oauthClientMu.Lock()
	client.slackClient = slack.New("replacement")
	client.oauthClientMu.Unlock()
	bounded, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	_, err := client.keyword.do(bounded, c, "search.messages", keywordQuery{}, func(context.Context, *slack.Client) (*slack.SearchMessages, error) {
		return &slack.SearchMessages{}, nil
	})
	require.NoError(t, err)
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("abandoned work still running")
	}
}

func sampleHistory(size int) *slack.GetConversationHistoryResponse {
	page := &slack.GetConversationHistoryResponse{Messages: make([]slack.Message, size)}
	for i := range page.Messages {
		m := &page.Messages[i]
		m.Text = "example"
		m.Attachments = []slack.Attachment{{Text: "attachment"}}
		m.Blocks.BlockSet = []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject("mrkdwn", "block", false, false), nil, nil)}
	}
	return page
}

func TestReadClonePreservesBlocks(t *testing.T) {
	page := sampleHistory(2)
	other := clone.Clone(page)
	require.Equal(t, page, other)
	other.Messages[0].Attachments[0].Text = "changed"
	other.Messages[0].Blocks.BlockSet[0].(*slack.SectionBlock).Text.Text = "changed"
	require.Equal(t, "attachment", page.Messages[0].Attachments[0].Text)
	require.Equal(t, "block", page.Messages[0].Blocks.BlockSet[0].(*slack.SectionBlock).Text.Text)
}

func BenchmarkSharedReadClone(b *testing.B) {
	page := sampleHistory(50)
	b.ReportAllocs()
	for b.Loop() {
		_ = clone.Clone(page)
	}
}

func TestSemanticRetryTelemetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/assistant.search.context" || r.FormValue("query") != "example" {
			t.Error("wrong semantic request")
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"ok":true,"results":{"messages":[{"content":"success"}]}}`)
	}))
	defer server.Close()
	c := &WebClient{client: &MCPSlackClient{httpClient: server.Client(), authResponse: slack.AuthTestResponse{URL: server.URL}, pacing: limiter.Pacing{"assistant.search.context": limiter.NewLane(nil)}}}
	ctx, stats := telemetry.Start(context.Background())
	page, err := c.SearchSemantic(ctx, SemanticSearchRequest{Query: "example"})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "success", page.Items[0].Content)
	require.EqualValues(t, 2, stats.Attempts.Load())
	require.EqualValues(t, 1, stats.Retries.Load())
}

func TestQueuedReadRejoinsAfterRotation(t *testing.T) {
	first, next := slack.New("first"), slack.New("second")
	client := &MCPSlackClient{slackClient: first, pacing: limiter.Pacing{"search.messages": limiter.NewLane(nil)}}
	c := &WebClient{client: client}
	var seen []*slack.Client
	_, err := client.keyword.do(t.Context(), c, "search.messages", keywordQuery{}, func(_ context.Context, current *slack.Client) (*slack.SearchMessages, error) {
		seen = append(seen, current)
		if len(seen) == 1 {
			client.oauthClientMu.Lock()
			client.slackClient = next
			client.oauthClientMu.Unlock()
			return nil, &slack.RateLimitedError{RetryAfter: time.Millisecond}
		}
		return &slack.SearchMessages{}, nil
	})
	require.NoError(t, err)
	require.Len(t, seen, 2)
	require.Same(t, first, seen[0])
	require.Same(t, next, seen[1])
}

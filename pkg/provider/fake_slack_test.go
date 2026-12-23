package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/korotovsky/slack-mcp-server/pkg/provider/edge"
	"github.com/korotovsky/slack-mcp-server/pkg/slackcreds"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

// fakeSlack answers every HTTP call a client makes, in process, so it works
// inside a synctest bubble. It covers the Web API, the browser session's edge
// API and file upload URLs.
type fakeSlack struct {
	answer func(slackCall) *http.Response

	mu    sync.Mutex
	calls []slackCall
}

// slackCall is one request as Slack would see it.
type slackCall struct {
	Method string // the API method, such as "conversations.list" or "users/search"
	URL    string
	Header http.Header
	Form   url.Values
	Body   string
	At     time.Time
}

func newFakeSlack(answer func(slackCall) *http.Response) *fakeSlack {
	return &fakeSlack{answer: answer}
}

// alwaysAnswer is a fakeSlack with one body for every call.
func alwaysAnswer(body string) *fakeSlack {
	return newFakeSlack(func(slackCall) *http.Response { return respond(http.StatusOK, body) })
}

func respond(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func respondRateLimited(retryAfter string) *http.Response {
	response := respond(http.StatusTooManyRequests, `{"ok":false,"error":"ratelimited"}`)
	response.Header.Set("Retry-After", retryAfter)
	return response
}

func (f *fakeSlack) RoundTrip(r *http.Request) (*http.Response, error) {
	call := slackCall{Method: strings.TrimPrefix(r.URL.Path, "/api/"), URL: r.URL.String(), Header: r.Header, At: time.Now()}
	if _, method, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/cache/"), "/"); ok && r.URL.Host == "edgeapi.slack.com" {
		call.Method = method
	}
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		call.Body = string(body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	call.Form = r.Form

	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return f.answer(call), nil
}

func (f *fakeSlack) recorded() []slackCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// only returns the single call made so far.
func (f *fakeSlack) only(t *testing.T) slackCall {
	t.Helper()
	calls := f.recorded()
	if len(calls) != 1 {
		t.Fatalf("Slack was called %d times, want once", len(calls))
	}
	return calls[0]
}

func (f *fakeSlack) http() *http.Client { return &http.Client{Transport: f} }

var fakeIdentity = slack.AuthTestResponse{TeamID: "T1", UserID: "U1", URL: "https://example.slack.com/"}

func (f *fakeSlack) web(token string) *slack.Client {
	return slack.New(token, slack.OptionHTTPClient(f.http()), slack.OptionAPIURL(fakeIdentity.URL+"api/"))
}

func (f *fakeSlack) edge() *edge.Client {
	return edge.NewWithInfo(&fakeIdentity, "xoxc-test", f.http(), zap.NewNop(), nil)
}

// provider is an ApiProvider in mode whose every call reaches f, unpaced.
func (f *fakeSlack) provider(mode CredentialMode) *ApiProvider {
	ap := &ApiProvider{logger: zap.NewNop(), ctx: context.Background()}
	c := &ap.client
	c.mode, c.logger, c.authResponse = mode, zap.NewNop(), fakeIdentity
	c.slackClient, c.httpClient = f.web("xoxp-test"), f.http()
	c.token.Store("xoxp-test")
	c.initBrowserState()
	if mode.BrowserSession() {
		c.edgeClient.Store(f.edge())
	}
	ap.api = c
	return ap
}

func (f *fakeSlack) client(mode CredentialMode) *MCPSlackClient { return &f.provider(mode).client }

// webClient is the Web API surface on a user OAuth token.
func (f *fakeSlack) webClient() *WebClient { return f.provider(ModeUserOAuth).WebAPI() }

// authTestAs stands in for auth.test, naming the user the credential belongs to.
func authTestAs(teamID, userID string) authTestFunc {
	return func(context.Context, slackcreds.Value, *zap.Logger) (*http.Client, *slack.AuthTestResponse, error) {
		return http.DefaultClient, &slack.AuthTestResponse{TeamID: teamID, UserID: userID, URL: fakeIdentity.URL}, nil
	}
}

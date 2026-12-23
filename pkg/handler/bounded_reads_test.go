package handler

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"unicode/utf8"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type savedWalkFake struct {
	fakeSlack
	limits []int
}

func (f *savedWalkFake) SavedList(ctx context.Context, filter string, limit int, cursor string) (provider.SavedPage, error) {
	f.limits = append(f.limits, limit)
	return f.fakeSlack.SavedList(ctx, filter, limit, cursor)
}

func TestSavedWalkBounds(t *testing.T) {
	var timestamps []string
	for i := range 50 {
		timestamps = append(timestamps, fmt.Sprintf("%d.0", i+1))
	}
	f := &savedWalkFake{}
	f.savedPages = []provider.SavedPage{savedPage("a", timestamps...), savedPage("b", "51.0")}
	fetched := 0
	f.onGetMessage = func(string, string) { fetched++ }
	h := NewSavedHandler(f, f.pipeline(), zap.NewNop(), Settings{})
	r, err := h.SavedListHandler(t.Context(), toolRequest(map[string]any{"filter": "todo", "limit": 51}))
	require.NoError(t, err)
	require.Equal(t, []int{50, 1}, f.limits)
	require.Equal(t, 50, fetched)
	require.Contains(t, ResultText(r), "#next_cursor: b")
	require.Contains(t, ResultText(r), "#partial:")
	require.Contains(t, ResultText(r), "C1,51.0")

	// Slack mixes to-dos into "saved", so a small limit still reads whole pages.
	f = &savedWalkFake{}
	f.savedPages = []provider.SavedPage{savedPage("", "1.0")}
	h = NewSavedHandler(f, f.pipeline(), zap.NewNop(), Settings{})
	_, err = h.SavedListHandler(t.Context(), toolRequest(map[string]any{"limit": 1, "include_messages": false}))
	require.NoError(t, err)
	require.Equal(t, []int{50}, f.limits)

	h = newStubSavedHandler([]provider.SavedPage{savedPage("a", "1.0"), savedPage("a", "2.0")}, nil, nil)
	r, err = h.SavedListHandler(t.Context(), toolRequest(map[string]any{"include_messages": false}))
	require.NoError(t, err)
	require.Contains(t, ResultText(r), "#partial:")
	require.NotContains(t, ResultText(r), "#next_cursor:")
}

type compactSearchFake struct{ fakeSlack }

func (*compactSearchFake) SearchContext(context.Context, string, slack.SearchParameters) (*slack.SearchMessages, error) {
	var page slack.SearchMessages
	page.Pagination.Page, page.Pagination.PageCount = 1, 2
	for i := range 4 {
		var m slack.SearchMessage
		m.Channel.ID = "C1234567890"
		m.User = "U1234567890"
		m.Text = strings.Repeat("雪,\"\n", 500)
		m.Timestamp = fmt.Sprintf("1700000000.00000%d", i)
		m.Permalink = "https://example.test/p?thread_ts=1600000000.123456"
		page.Matches = append(page.Matches, m)
	}
	return &page, nil
}

func TestCompactAndBudgetedResultKeepEveryKey(t *testing.T) {
	f := &compactSearchFake{}
	for _, compact := range []bool{true, false} {
		pipeline := f.pipeline()
		if compact {
			pipeline = MessagePipeline{}
		} // compact search must never consult the directory
		ch := NewSearchHandler(f, pipeline, zap.NewNop(), Settings{})
		r, err := ch.ConversationsSearchHandler(t.Context(), toolRequest(map[string]any{"search_query": "x", "max_bytes": 512, "compact": compact}))
		require.NoError(t, err)
		body := ResultText(r)
		require.LessOrEqual(t, len(body), 512)
		require.True(t, utf8.ValidString(body))
		require.Contains(t, body, "#next_cursor: "+encodePageCursor(2))
		require.Contains(t, body, "#coverage: 4")
		for i := range 4 {
			require.Contains(t, body, fmt.Sprintf("C1234567890,1700000000.00000%d,1600000000.123456,U1234567890", i))
		}
	}
	_, err := referenceCSV(make([]messageRef, 200), Availability{}, slackMeta(), 512)
	require.ErrorContains(t, err, "retry")
}

func TestDeltaAndExactBatch(t *testing.T) {
	const a, b, c = "1700000000.000001", "1700000000.000002", "1700000000.000003"
	const channel = "C1234567890"
	m := slack.Message{Msg: slack.Msg{Timestamp: b, Text: "exact"}}
	f := &fakeSlack{messages: map[[2]string]slack.Message{{channel, b}: m}}
	f.history = func(p *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error) {
		require.Equal(t, a, p.Oldest)
		require.Equal(t, c, p.Latest)
		return &slack.GetConversationHistoryResponse{Messages: []slack.Message{{Msg: slack.Msg{Timestamp: a}}, m, {Msg: slack.Msg{Timestamp: c}}}}, nil
	}
	ch := NewHistoryHandler(f, f.pipeline(), zap.NewNop(), Settings{})
	r, err := ch.ConversationsHistoryHandler(t.Context(), toolRequest(map[string]any{"channel_id": channel, "since_ts": a, "before_ts": c}))
	require.NoError(t, err)
	require.Contains(t, ResultText(r), b)
	require.NotContains(t, ResultText(r), a)
	require.NotContains(t, ResultText(r), c)
	r, err = ch.ConversationsGetMessageHandler(t.Context(), toolRequest(map[string]any{"channel_id": channel, "timestamp": c + "," + b + "," + a}))
	require.NoError(t, err)
	body := ResultText(r)
	require.Contains(t, body, "#partial: 2 of 3")
	require.NotContains(t, body, "channel access denied")
	require.Contains(t, body, "exact")
	require.Contains(t, body, c)
	require.Less(t, strings.Index(body, c), strings.Index(body, b))
	require.Less(t, strings.Index(body, b), strings.Index(body, a))
	_, err = ch.ConversationsGetMessageHandler(t.Context(), toolRequest(map[string]any{"channel_id": channel, "timestamp": strings.Repeat(a+",", 20) + a}))
	require.ErrorContains(t, err, "20")
}

// streamFake serves one file, checking that the bytes go to a temporary file
// beside the destination. gate, when set, holds the transfer open.
type streamFake struct {
	fileFake
	root   string
	gate   chan struct{}
	writes atomic.Int32
}

func (f *streamFake) GetFileContext(ctx context.Context, url string, w io.Writer) error {
	f.writes.Add(1)
	if partial, _ := filepath.Glob(filepath.Join(f.root, ".slack-download-*")); len(partial) != 1 {
		return fmt.Errorf("expected one temporary file, found %v", partial)
	}
	if f.gate != nil {
		<-f.gate
	}
	return f.fileFake.GetFileContext(ctx, url, w)
}
func TestDownloadStreamAtomicAndCoalesced(t *testing.T) {
	root := t.TempDir()
	f := &streamFake{root: root, fileFake: fileFake{file: &slack.File{ID: "F1", Name: "test", Size: 5, URLPrivate: "https://example.test"}, body: "short!"}}
	ch := NewFilesHandler(f, f.pipeline(), zap.NewNop(), Settings{DownloadDir: root})
	download := func() error {
		_, err := ch.FilesDownloadHandler(t.Context(), toolRequest(map[string]any{"file_id": "F1"}))
		return err
	}
	dest := filepath.Join(root, "F1-test")
	require.NoError(t, os.WriteFile(dest, []byte("old"), 0600))
	require.ErrorContains(t, download(), "size mismatch")
	b, err := os.ReadFile(dest)
	require.NoError(t, err)
	require.Equal(t, "old", string(b))
	files, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, files, 1)
	f.body = "hello"
	var wg sync.WaitGroup
	errs := make([]error, 12)
	for i := range errs {
		wg.Go(func() { errs[i] = download() })
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, f.writes.Load())
	info, err := os.Stat(dest)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	b, err = os.ReadFile(dest)
	require.NoError(t, err)
	require.Equal(t, "hello", string(b))
}

type deltaRepliesFake struct{ fakeSlack }

func (*deltaRepliesFake) GetConversationRepliesContext(_ context.Context, p *slack.GetConversationRepliesParameters) ([]slack.Message, bool, string, error) {
	if p.Oldest != "1700000000.000001" || p.Latest != "1700000000.000003" || p.Inclusive || p.Cursor != "a" {
		return nil, false, "", fmt.Errorf("wrong bounds or cursor")
	}
	return []slack.Message{message("1600000000.000001", "parent"), message("1700000000.000002", "new reply")}, false, "b", nil
}

func TestDeltaRepliesWithCursor(t *testing.T) {
	f := &deltaRepliesFake{}
	ch := NewHistoryHandler(f, f.pipeline(), zap.NewNop(), Settings{})
	args := map[string]any{"channel_id": "C1234567890", "thread_ts": "1600000000.000001", "cursor": "a", "since_ts": "1700000000.000001", "before_ts": "1700000000.000003"}
	r, err := ch.ConversationsRepliesHandler(t.Context(), toolRequest(args))
	require.NoError(t, err)
	require.Contains(t, ResultText(r), "new reply")
	require.Contains(t, ResultText(r), "#next_cursor: b")
	require.NotContains(t, ResultText(r), "parent")
	for _, value := range []any{17, "", "1700000000.000004"} {
		args["since_ts"] = value
		_, err = ch.ConversationsRepliesHandler(t.Context(), toolRequest(args))
		require.ErrorContains(t, err, "since_ts")
	}
}

// A caller that gives up while another is downloading the same file neither
// interrupts that transfer nor starts its own.
func TestDownloadCancelledWaiterLeavesTheTransferAlone(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		f := &streamFake{root: root, gate: make(chan struct{}), fileFake: fileFake{file: &slack.File{ID: "F1", Name: "test", Size: 5, URLPrivate: "https://example.test"}, body: "hello"}}
		ch := NewFilesHandler(f, f.pipeline(), zap.NewNop(), Settings{DownloadDir: root})
		request := toolRequest(map[string]any{"file_id": "F1"})
		var first, second error
		go func() { _, first = ch.FilesDownloadHandler(t.Context(), request) }()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		go func() { _, second = ch.FilesDownloadHandler(ctx, request) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.ErrorIs(t, second, context.Canceled)
		close(f.gate)
		synctest.Wait()
		require.NoError(t, first)
		require.EqualValues(t, 1, f.writes.Load())
	})
}

func TestDownloadRefusesToReplaceASymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	require.NoError(t, os.WriteFile(target, []byte("other"), 0600))
	require.NoError(t, os.Symlink(target, filepath.Join(root, "F2-test")))
	f := &streamFake{root: root, fileFake: fileFake{file: &slack.File{ID: "F2", Name: "test", Size: 5, URLPrivate: "https://example.test"}, body: "hello"}}
	ch := NewFilesHandler(f, f.pipeline(), zap.NewNop(), Settings{DownloadDir: root})
	_, err := ch.FilesDownloadHandler(t.Context(), toolRequest(map[string]any{"file_id": "F2"}))
	require.ErrorContains(t, err, "regular file")
	require.Zero(t, f.writes.Load())
}

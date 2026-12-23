package provider

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeMessageFilesClient struct {
	MessageFilesClient

	calls       []string
	uploadData  []byte
	uploadType  string
	uploadErr   error
	completeErr error
}

func (f *fakeMessageFilesClient) GetUploadURLExternalContext(context.Context, slack.GetUploadURLExternalParameters) (*slack.GetUploadURLExternalResponse, error) {
	f.calls = append(f.calls, "get")
	return &slack.GetUploadURLExternalResponse{UploadURL: "https://upload.example", FileID: "F1"}, nil
}
func (f *fakeMessageFilesClient) UploadExternalBytes(_ context.Context, _ string, filename string, data []byte) error {
	f.calls = append(f.calls, "bytes")
	f.uploadData, f.uploadType = data, filename
	return f.uploadErr
}
func (f *fakeMessageFilesClient) CompleteUploadExternalContext(_ context.Context, params slack.CompleteUploadExternalParameters) (*slack.CompleteUploadExternalResponse, error) {
	f.calls = append(f.calls, "complete")
	if f.completeErr != nil {
		return nil, f.completeErr
	}
	return &slack.CompleteUploadExternalResponse{Files: params.Files}, nil
}
func TestUnitMessageFilesUploadRunsExternalPipelineOnce(t *testing.T) {
	client := &fakeMessageFilesClient{}
	result, err := newMessageFilesProvider(client).Upload(context.Background(), FileUploadRequest{
		Filename: "proof.png", Title: "Proof", Data: []byte("png"), ChannelID: "C1",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"get", "bytes", "complete"}, client.calls)
	assert.Equal(t, []byte("png"), client.uploadData)
	assert.Equal(t, "proof.png", client.uploadType)
	assert.Equal(t, "F1", result.FileID)
}

func TestUnitMessageFilesUploadNeverCompletesAfterByteFailure(t *testing.T) {
	client := &fakeMessageFilesClient{uploadErr: errors.New("timeout")}
	_, err := newMessageFilesProvider(client).Upload(context.Background(), FileUploadRequest{Filename: "a.txt", Data: []byte("x")})
	require.Error(t, err)
	assert.Equal(t, []string{"get", "bytes"}, client.calls)
}

func TestUnitUploadExternalBytesPostsMultipartFileOnce(t *testing.T) {
	fake := alwaysAnswer("OK")
	err := fake.webClient().UploadExternalBytes(t.Context(), "https://files.slack.com/upload/v1/abc", "proof.pdf", []byte("pdf"))
	require.NoError(t, err)

	call := fake.only(t)
	assert.Equal(t, "https://files.slack.com/upload/v1/abc", call.URL)
	_, params, err := mime.ParseMediaType(call.Header.Get("Content-Type"))
	require.NoError(t, err)
	part, err := multipart.NewReader(strings.NewReader(call.Body), params["boundary"]).NextPart()
	require.NoError(t, err)
	assert.Equal(t, "proof.pdf", part.FileName())
	body, err := io.ReadAll(part)
	require.NoError(t, err)
	assert.Equal(t, []byte("pdf"), body)
}

// GetMessage reads through conversations.replies, which answers for a thread
// reply that conversations.history omits as well as for a channel message.
func TestUnitGetMessageReadsConversationsReplies(t *testing.T) {
	fake := alwaysAnswer(`{"ok":true,"messages":[{"ts":"1710000000.000200","thread_ts":"1710000000.000100","user":"U1","text":"hi"}]}`)
	got, err := fake.provider(ModeUserOAuth).MessageFiles().GetMessage(t.Context(), "C1", "1710000000.000200")
	require.NoError(t, err)
	assert.Equal(t, "1710000000.000200", got.Timestamp)
	assert.Equal(t, "hi", got.Text)
	assert.Equal(t, "U1", got.User)

	call := fake.only(t)
	assert.Equal(t, "conversations.replies", call.Method)
	assert.Equal(t, "C1", call.Form.Get("channel"))
	assert.Equal(t, "1710000000.000200", call.Form.Get("ts"))
	assert.Equal(t, "1", call.Form.Get("limit"))
	assert.Equal(t, "1", call.Form.Get("inclusive"))
}

func TestUnitGetMessageRequiresTheAskedTimestamp(t *testing.T) {
	for name, body := range map[string]string{
		"another message": `{"ok":true,"messages":[{"ts":"1712345678.000100"}]}`,
		"no message":      `{"ok":true,"messages":[]}`,
	} {
		_, err := alwaysAnswer(body).webClient().GetMessage(t.Context(), "C1", "1712345678.000200")
		var slackErr slack.SlackErrorResponse
		require.ErrorAs(t, err, &slackErr, name)
		assert.Equal(t, "message_not_found", slackErr.Err, name)
		assert.True(t, IsMessageNotFound(err), name)
	}
	assert.False(t, IsMessageNotFound(slack.SlackErrorResponse{Err: "channel_not_found"}))
}

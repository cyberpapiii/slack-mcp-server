package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/korotovsky/slack-mcp-server/pkg/capability"
	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"go.uber.org/zap"
)

// FilesAPI is the Slack side of files_list, files_download and
// attachment_get_data.
type FilesAPI interface {
	Directory() *provider.Directory
	GetFilesContext(ctx context.Context, params slack.GetFilesParameters) ([]slack.File, *slack.Paging, error)
	GetFileInfoContext(ctx context.Context, fileID string, count, page int) (*slack.File, []slack.Comment, *slack.Paging, error)
	GetFileContext(ctx context.Context, downloadURL string, writer io.Writer) error
}

type FilesHandler struct {
	api      FilesAPI
	messages MessagePipeline
	logger   *zap.Logger
	settings Settings
}

func NewFilesHandler(api FilesAPI, messages MessagePipeline, logger *zap.Logger, settings Settings) *FilesHandler {
	return &FilesHandler{api: api, messages: messages, logger: logger, settings: settings}
}

const maxFileSizeBytes = 5 << 20

type filesListParams struct {
	channel string
	user    string
	types   string
	limit   int
	page    int
}

func (h *FilesHandler) FilesGetHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	fileID := request.GetString("file_id", "")
	if fileID == "" {
		return nil, invalidArguments("file_id is required")
	}

	fileInfo, err := h.fileInfo(ctx, fileID, maxFileSizeBytes)
	if err != nil {
		return nil, err
	}
	content, err := h.fileBytes(ctx, fileInfo, maxFileSizeBytes)
	if err != nil {
		return nil, err
	}

	// Native MCP image avoids base64-in-JSON overflow.
	if isImageMimetype(fileInfo.Mimetype) {
		imageData := base64.StdEncoding.EncodeToString(content)
		metadata := fallbackJSON(fileMetadataPayload{
			FileID:   fileInfo.ID,
			Filename: fileInfo.Name,
			Mimetype: fileInfo.Mimetype,
			Size:     len(content),
		})
		return mcp.NewToolResultImage(metadata, imageData, fileInfo.Mimetype), nil
	}

	encoding := "none"
	var contentStr string

	if isTextMimetype(fileInfo.Mimetype) {
		contentStr = string(content)
	} else {
		contentStr = base64.StdEncoding.EncodeToString(content)
		encoding = "base64"
	}

	return mcp.NewToolResultText(fallbackJSON(fileResultPayload{
		FileID:   fileInfo.ID,
		Filename: fileInfo.Name,
		Mimetype: fileInfo.Mimetype,
		Size:     len(content),
		Encoding: encoding,
		Content:  contentStr,
	})), nil
}

// fileMetadataPayload accompanies the native image content of
// attachment_get_data.
type fileMetadataPayload struct {
	FileID   string `json:"file_id"`
	Filename string `json:"filename"`
	Mimetype string `json:"mimetype"`
	Size     int    `json:"size"`
}

// fileResultPayload is attachment_get_data's result for text and binary files.
type fileResultPayload struct {
	FileID   string `json:"file_id"`
	Filename string `json:"filename"`
	Mimetype string `json:"mimetype"`
	Size     int    `json:"size"`
	Encoding string `json:"encoding"`
	Content  string `json:"content"`
}

func (h *FilesHandler) parseParamsToolFilesList(ctx context.Context, request mcp.CallToolRequest) (*filesListParams, error) {
	page, err := decodePageCursor(request.GetString("cursor", ""))
	if err != nil {
		return nil, err
	}
	channel := request.GetString("channel_id", "")
	if channel != "" {
		if channel, err = h.messages.channelID(ctx, channel); err != nil {
			return nil, err
		}
	}
	return &filesListParams{
		channel: channel,
		user:    request.GetString("user_id", ""),
		types:   request.GetString("types", ""),
		limit:   pageLimit(request, defaultFilesListLimit, maxFilesListLimit),
		page:    page,
	}, nil
}

const (
	defaultFilesListLimit = 50
	maxFilesListLimit     = 200
)

// files.list paginates by count/page, not by cursor (Slack ignores `limit`
// and never returns response_metadata), so the cursor this tool hands out
// carries the next page number.
func nextFilesCursor(paging *slack.Paging) string {
	if paging == nil || paging.Page >= paging.Pages {
		return ""
	}
	return encodePageCursor(paging.Page + 1)
}

func (h *FilesHandler) FilesListHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params, err := h.parseParamsToolFilesList(ctx, request)
	if err != nil {
		h.logger.Debug("Failed to parse "+capability.FilesList+" params", zap.Error(err))
		return nil, err
	}

	files, paging, err := h.api.GetFilesContext(ctx, slack.GetFilesParameters{
		Channel: params.channel,
		User:    params.user,
		Types:   params.types,
		Count:   params.limit,
		Page:    params.page,
	})
	if err != nil {
		h.logger.Debug("Slack GetFilesContext failed", zap.Error(err))
		return nil, err
	}

	nextCursor := nextFilesCursor(paging)

	resolver := h.messages.newUserResolver(ctx)
	authors := make([]string, len(files))
	for i, f := range files {
		authors[i] = f.User
	}
	resolver.prefetch(authors)
	rows := make([]fileRow, 0, len(files))
	for _, f := range files {
		rows = append(rows, fileRowFromSlack(f, params.channel, resolver.label))
	}

	result, err := marshalFilesToCSV(rows, nextCursor, h.api.Directory().ChannelLabel)
	if err != nil {
		h.logger.Error("Failed to marshal files to CSV", zap.Error(err))
		return nil, err
	}
	return result, nil
}

// fileRow is one files_list CSV row. FileID feeds attachment_get_data;
// Channel and MsgID locate the message the file was shared in.
type fileRow struct {
	FileID   string `csv:"FileID"`
	Name     string `csv:"Name"`
	Filetype string `csv:"Filetype"`
	Size     int    `csv:"Size"`
	Created  string `csv:"Created"`
	User     string `csv:"User"`
	Channel  string `csv:"Channel"`
	MsgID    string `csv:"MsgID"`
}

func fileRowFromSlack(f slack.File, preferredChannel string, userName func(string) string) fileRow {
	channel, msgID := fileShare(f, preferredChannel)
	return fileRow{
		FileID:   f.ID,
		Name:     f.Name,
		Filetype: f.Filetype,
		Size:     f.Size,
		Created:  unixTimeText(int64(f.Created)),
		User:     userName(f.User),
		Channel:  channel,
		MsgID:    msgID,
	}
}

// fileShare picks the conversation a file row reports: the channel the
// caller filtered on when the file is shared there, otherwise the first
// conversation Slack lists. msgID is that share's message timestamp when
// Slack reports one.
func fileShare(f slack.File, preferredChannel string) (channel, msgID string) {
	ids := make([]string, 0, len(f.Channels)+len(f.Groups)+len(f.IMs))
	ids = append(ids, f.Channels...)
	ids = append(ids, f.Groups...)
	ids = append(ids, f.IMs...)
	if len(ids) == 0 {
		return "", ""
	}
	channel = ids[0]
	for _, id := range ids {
		if id == preferredChannel {
			channel = id
		}
	}
	for _, shares := range []map[string][]slack.ShareFileInfo{f.Shares.Public, f.Shares.Private} {
		if infos := shares[channel]; len(infos) > 0 {
			return channel, infos[0].Ts
		}
	}
	return channel, ""
}

func marshalFilesToCSV(rows []fileRow, nextCursor string, channelName func(string) string) (*mcp.CallToolResult, error) {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.Channel)
	}
	return csvResult(channelsLegend(ids, channelName), SlackResultMeta(nextCursor), &rows)
}

// attachmentRef describes a file well enough for a reader to decide whether
// fetching it is worth a call: what it is and how big it is, not just its ID.
// The kind mirrors what attachment_get_data will actually return.
func attachmentRef(f slack.File) string {
	parts := make([]string, 0, 3)
	if f.Name != "" {
		parts = append(parts, f.Name)
	}
	parts = append(parts, attachmentKind(f))
	if f.Size > 0 {
		parts = append(parts, humanBytes(f.Size))
	}
	return fmt.Sprintf("%s (%s)", f.ID, strings.Join(parts, ", "))
}

func attachmentKind(f slack.File) string {
	switch {
	case isImageMimetype(f.Mimetype):
		return "image"
	case isTextMimetype(f.Mimetype):
		return "text"
	case f.Filetype != "":
		return f.Filetype
	default:
		return "binary"
	}
}

func megabytes(n int) string {
	return strconv.Itoa(n>>20) + "MB"
}

func humanBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%dKB", n/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	}
}

func isImageMimetype(mimetype string) bool {
	return strings.HasPrefix(mimetype, "image/")
}

func isTextMimetype(mimetype string) bool {
	if strings.HasPrefix(mimetype, "text/") {
		return true
	}
	textMimetypes := map[string]bool{
		"application/json":       true,
		"application/xml":        true,
		"application/javascript": true,
		"application/x-yaml":     true,
		"application/x-sh":       true,
	}
	return textMimetypes[mimetype]
}

// FileDownloadData is what files_download reports back: where the file landed
// and whether this call is what put it there.
type FileDownloadData struct {
	FileID   string `json:"file_id"`
	Filename string `json:"filename"`
	Mimetype string `json:"mimetype"`
	Size     int    `json:"size"`
	Path     string `json:"path"`
	Outcome  string `json:"outcome"`
}

// maxDownloadBytes caps a files_download write. It is far larger than
// maxFileSizeBytes because those bytes never enter the caller's context, but a
// cap still keeps a runaway download off the disk.
const maxDownloadBytes = 100 << 20

// downloadPath places a file inside root under a name derived from its ID and
// its Slack filename. The caller never supplies any part of the path, so there
// is nothing to traverse out of, and the same file always lands in the same
// place, which is what makes a repeat call idempotent.
func downloadPath(root string, f *slack.File) string {
	name := filepath.Base(strings.TrimSpace(f.Name))
	name = strings.Map(func(r rune) rune {
		if r == 0 || r == '/' || r == '\\' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		name = "file"
		if f.Filetype != "" {
			name += "." + f.Filetype
		}
	}
	return filepath.Join(root, f.ID+"-"+name)
}

// Wait for an in-flight writer to publish before checking the existing file.
// A cancelled waiter never interrupts another caller's transfer.
var downloadWriters sync.Map
var downloadSlots = make(chan struct{}, 3)

func lockDownload(ctx context.Context, dest string) (func(), error) {
	done := make(chan struct{})
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		active, loaded := downloadWriters.LoadOrStore(dest, done)
		if !loaded {
			return func() { downloadWriters.Delete(dest); close(done) }, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-active.(chan struct{}):
		}
	}
}

func (h *FilesHandler) FilesDownloadHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	root := h.settings.DownloadDir
	if root == "" {
		return nil, permissionDenied(capability.FilesDownload + " is disabled: set SLACK_MCP_DOWNLOAD_DIR to the directory the server may write files into")
	}

	fileID := strings.TrimSpace(request.GetString("file_id", ""))
	if fileID == "" {
		return nil, invalidArguments("file_id is required")
	}

	fileInfo, err := h.fileInfo(ctx, fileID, maxDownloadBytes)
	if err != nil {
		return nil, err
	}

	if fileInfo.ID != fileID || strings.ContainsAny(fileID+fileInfo.Filetype, "/\\") || fileInfo.Size < 0 {
		return nil, invalidArguments("invalid file metadata")
	}
	dest := downloadPath(root, fileInfo)
	unlock, err := lockDownload(ctx, dest)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(dest); err == nil {
		if !info.Mode().IsRegular() {
			return nil, invalidArguments("destination is not a regular file")
		}
		if fileInfo.Size > 0 && info.Size() == int64(fileInfo.Size) && info.Mode().Perm()&0077 == 0 {
			return downloadResult(fileInfo, dest, "already_present"), nil
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	select {
	case downloadSlots <- struct{}{}:
		defer func() { <-downloadSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	tmp, err := os.CreateTemp(root, ".slack-download-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	n, writeErr := h.streamFile(ctx, fileInfo, tmp, maxDownloadBytes)
	closeErr := tmp.Close()
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fileInfo.Size > 0 && n != fileInfo.Size {
		return nil, fmt.Errorf("download size mismatch: expected %d bytes, received %d", fileInfo.Size, n)
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return nil, err
	}
	downloaded := *fileInfo
	downloaded.Size = n
	return downloadResult(&downloaded, dest, "downloaded"), nil
}

func downloadResult(f *slack.File, path, outcome string) *mcp.CallToolResult {
	data := FileDownloadData{
		FileID:   f.ID,
		Filename: f.Name,
		Mimetype: f.Mimetype,
		Size:     f.Size,
		Path:     path,
		Outcome:  outcome,
	}
	return NewStructuredResult(data, slackMeta(), fallbackJSON(data))
}

// fileInfo reads a file's metadata and refuses one larger than limit.
func (h *FilesHandler) fileInfo(ctx context.Context, fileID string, limit int) (*slack.File, error) {
	fileInfo, _, _, err := h.api.GetFileInfoContext(ctx, fileID, 0, 0)
	if err != nil {
		h.logger.Debug("Slack GetFileInfoContext failed", zap.Error(err))
		return nil, err
	}
	if fileInfo.Size > limit {
		return nil, fileTooLarge(limit)
	}
	return fileInfo, nil
}

// fileBytes downloads a file's content and stops reading once it passes
// limit, in case the content is larger than the metadata said.
func (h *FilesHandler) fileBytes(ctx context.Context, f *slack.File, limit int) ([]byte, error) {
	var buf bytes.Buffer
	_, err := h.streamFile(ctx, f, &buf, limit)
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (h *FilesHandler) streamFile(ctx context.Context, f *slack.File, w io.Writer, limit int) (int, error) {
	downloadURL := f.URLPrivateDownload
	if downloadURL == "" {
		downloadURL = f.URLPrivate
	}
	if downloadURL == "" {
		return 0, invalidArguments("file has no downloadable URL")
	}
	writer := &cappedWriter{w: w, remaining: limit}
	if err := h.api.GetFileContext(ctx, downloadURL, writer); err != nil {
		if errors.Is(err, errFileTooLarge) {
			return 0, fileTooLarge(limit)
		}
		h.logger.Debug("Slack GetFileContext failed", zap.Error(err))
		return 0, err
	}
	return limit - writer.remaining, nil
}

func fileTooLarge(limit int) error {
	return invalidArguments(fmt.Sprintf("file is larger than this tool's %d byte limit", limit))
}

var errFileTooLarge = errors.New("file exceeds the size limit")

// cappedWriter passes at most remaining bytes to w and fails the write that
// would go past them.
type cappedWriter struct {
	w         io.Writer
	remaining int
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if len(p) > c.remaining {
		return 0, errFileTooLarge
	}
	c.remaining -= len(p)
	return c.w.Write(p)
}

func (h *FilesHandler) Tools() []ToolDef {
	return []ToolDef{
		{Name: capability.AttachmentGetData, Run: h.FilesGetHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("Download an attachment's content by file ID. Images come back as viewable image content, so use this to read a screenshot rather than guessing at it from the message text. Text files come back as readable text; other types come back as base64. Maximum file size is " + megabytes(maxFileSizeBytes) + "."),
			mcp.WithString("file_id",
				mcp.Required(),
				mcp.Description("Attachment ID in format Fxxxxxxxxxx. Message rows list them in the AttachmentIDs column as `FileID (name, kind, size)` when the Files column is non-zero; files_list reports them in its FileID column."),
			),
		}},
		{Name: capability.FilesDownload, Run: h.FilesDownloadHandler, Options: []mcp.ToolOption{
			mcp.WithOutputSchema[ToolResult[FileDownloadData]](),
			mcp.WithDescription("Save a Slack file to a local directory on the machine running this server and return its path. Use this instead of attachment_get_data when the file is meant to be opened, processed with local tooling, or kept: the bytes go to disk rather than through the response, up to " + strconv.Itoa(maxDownloadBytes>>20) + " MiB. Requires SLACK_MCP_DOWNLOAD_DIR to be configured."),
			mcp.WithString("file_id",
				mcp.Required(),
				mcp.Description("Attachment ID in format Fxxxxxxxxxx, from the AttachmentIDs column of a message row or the FileID column of files_list."),
			),
		}},
		{Name: capability.FilesList, Run: h.FilesListHandler, Options: []mcp.ToolOption{
			mcp.WithDescription("List files shared in a Slack channel or workspace. Returns CSV with FileID, Name, Filetype, Size, Created, User, Channel, MsgID. Pass a FileID from the results to attachment_get_data to download content. A #next_cursor line means more files exist."),
			mcp.WithString("channel_id",
				mcp.Description("Filter files by channel ID (format Cxxxxxxxxxx) or channel name (e.g. #general). If omitted, lists files across all channels."),
			),
			mcp.WithString("user_id",
				mcp.Description("Filter files uploaded by a specific user ID (format Uxxxxxxxxxx)."),
			),
			mcp.WithString("types",
				mcp.DefaultString("all"),
				mcp.Description("Filter by file type. Comma-separated values: all, spaces, snippets, images, gdocs, zips, pdfs. Default is all."),
			),
			mcp.WithNumber("limit",
				mcp.DefaultNumber(defaultFilesListLimit),
				mcp.Description(fmt.Sprintf("Maximum number of files to return (1-%d). Default is %d.", maxFilesListLimit, defaultFilesListLimit)),
			),
			cursorOption(),
		}},
	}
}

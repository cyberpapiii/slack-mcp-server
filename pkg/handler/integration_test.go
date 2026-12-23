//go:build integration

// Live tests against a real Slack workspace through the MCP server. They need
// SLACK_MCP_XOXP_TOKEN, SLACK_MCP_OPENAI_API and an ngrok token; run them with
// `make test-integration`.

package handler

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/korotovsky/slack-mcp-server/pkg/test/util"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/param"
	"github.com/openai/openai-go/responses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testEnv struct {
	mcpClient *client.Client
	ctx       context.Context
}

type matchingRule struct {
	csvFieldName    string
	csvFieldValueRE string
}

// serveSlackMCP runs the server behind an ngrok tunnel until the test ends and
// returns its public SSE URL and API key.
func serveSlackMCP(t *testing.T) (sseURL, sseKey string) {
	t.Helper()
	sseKey = uuid.New().String()
	mcpServer, err := util.SetupMCP(util.MCPConfig{SSEKey: sseKey, MessageToolEnabled: true, MessageToolMark: true})
	require.NoError(t, err, "Failed to set up MCP server")
	t.Cleanup(func() { mcpServer.Shutdown() })
	fwd, err := util.SetupForwarding(context.Background(), "http://"+mcpServer.Host+":"+strconv.Itoa(mcpServer.Port))
	require.NoError(t, err, "Failed to set up ngrok forwarding")
	t.Cleanup(func() { fwd.Shutdown() })
	return fmt.Sprintf("%s://%s/sse", fwd.URL.Scheme, fwd.URL.Host), sseKey
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()
	sseURL, sseKey := serveSlackMCP(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	mcpClient, err := client.NewSSEMCPClient(sseURL,
		client.WithHeaders(map[string]string{
			"Authorization": "Bearer " + sseKey,
		}),
	)
	require.NoError(t, err, "Failed to create MCP client")
	t.Cleanup(func() { mcpClient.Close() })

	err = mcpClient.Start(ctx)
	require.NoError(t, err, "Failed to start MCP client")

	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{
		Name:    "channels-test-client",
		Version: "1.0.0",
	}
	initReq.Params.Capabilities = mcp.ClientCapabilities{}

	_, err = mcpClient.Initialize(ctx, initReq)
	require.NoError(t, err, "Failed to initialize MCP client")

	return &testEnv{mcpClient: mcpClient, ctx: ctx}
}

// parseToolCSV splits a tool's CSV into its column positions and data rows.
func parseToolCSV(t *testing.T, output string) (map[string]int, [][]string) {
	t.Helper()
	reader := csv.NewReader(strings.NewReader(output))
	reader.Comment = '#'
	rows, err := reader.ReadAll()
	require.NoError(t, err, "Failed to parse CSV")
	require.NotEmpty(t, rows, "CSV must have at least a header row")
	columns := map[string]int{}
	for i, name := range rows[0] {
		columns[name] = i
	}
	return columns, rows[1:]
}

func requireRows(t *testing.T, output string, rules []matchingRule) {
	t.Helper()
	columns, rows := parseToolCSV(t, output)
	for _, rule := range rules {
		idx, ok := columns[rule.csvFieldName]
		require.Truef(t, ok, "CSV did not contain column %q: %s", rule.csvFieldName, output)
		re := regexp.MustCompile(rule.csvFieldValueRE)
		assert.Truef(t, slices.ContainsFunc(rows, func(row []string) bool { return re.MatchString(row[idx]) }),
			"No row in column %q matched %q; full CSV:\n%s", rule.csvFieldName, rule.csvFieldValueRE, output)
	}
}

func listChannels(t *testing.T, arguments map[string]any) string {
	t.Helper()
	env := setupTestEnv(t)
	callReq := mcp.CallToolRequest{}
	callReq.Params.Name = "channels_list"
	callReq.Params.Arguments = arguments
	result, err := env.mcpClient.CallTool(env.ctx, callReq)
	require.NoError(t, err, "Tool call failed")
	require.False(t, result.IsError, "Tool returned error: %s", ResultText(result))
	return ResultText(result)
}

func TestIntegrationChannelsListQueryFilter(t *testing.T) {
	columns, rows := parseToolCSV(t, listChannels(t, map[string]any{"channel_types": "public_channel", "query": "testcase"}))
	require.Contains(t, columns, "Name")
	for _, row := range rows {
		assert.Contains(t, strings.ToLower(row[columns["Name"]]), "testcase")
	}
	assert.GreaterOrEqual(t, len(rows), 3, "Expected at least testcase-1, testcase-2, testcase-3")
}

func TestIntegrationPublicChannelsList(t *testing.T) {
	requireRows(t, listChannels(t, map[string]any{"channel_types": "public_channel"}), []matchingRule{
		{csvFieldName: "Name", csvFieldValueRE: `^#general$`},
		{csvFieldName: "Name", csvFieldValueRE: `^#testcase-1$`},
		{csvFieldName: "Name", csvFieldValueRE: `^#testcase-2$`},
		{csvFieldName: "Name", csvFieldValueRE: `^#testcase-3$`},
	})
}

func TestIntegrationPrivateChannelsList(t *testing.T) {
	requireRows(t, listChannels(t, map[string]any{"channel_types": "private_channel"}), []matchingRule{
		{csvFieldName: "Name", csvFieldValueRE: `^#testcase-4$`},
	})
}

func TestIntegrationConversations(t *testing.T) {
	apiKey := os.Getenv("SLACK_MCP_OPENAI_API")
	require.NotEmpty(t, apiKey, "SLACK_MCP_OPENAI_API must be set for integration tests")
	sseURL, sseKey := serveSlackMCP(t)

	client := openai.NewClient(option.WithAPIKey(apiKey))
	ctx := context.Background()

	type tc struct {
		name                            string
		input                           string
		expectedToolName                string
		expectedToolOutputMatchingRules []matchingRule
		expectedLLMOutputMatchingRules  []string
	}

	cases := []tc{
		{
			name:             "Test conversations_history tool",
			input:            "Provide a list of slack messages from #testcase-1",
			expectedToolName: "conversations_history",
			expectedToolOutputMatchingRules: []matchingRule{
				{
					csvFieldName:    "Text",
					csvFieldValueRE: "^message 3$",
				},
				{
					csvFieldName:    "Text",
					csvFieldValueRE: "^message 2$",
				},
				{
					csvFieldName:    "Text",
					csvFieldValueRE: "^message 1$",
				},
			},
			expectedLLMOutputMatchingRules: []string{
				"message 1", "message 2", "message 3",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params := responses.ResponseNewParams{
				Model: "gpt-4.1-mini",
				Tools: []responses.ToolUnionParam{
					{
						OfMcp: &responses.ToolMcpParam{
							ServerLabel: "slack-mcp-server",
							ServerURL:   sseURL,
							RequireApproval: responses.ToolMcpRequireApprovalUnionParam{
								OfMcpToolApprovalSetting: param.NewOpt("never"),
							},
							Headers: map[string]string{
								"Authorization": "Bearer " + sseKey,
							},
						},
					},
				},
				Input: responses.ResponseNewParamsInputUnion{
					OfString: openai.String(tc.input),
				},
			}

			resp, err := client.Responses.New(ctx, params)
			require.NoError(t, err, "API call failed")

			assert.EqualValues(t, "completed", resp.Status)

			var llmOutput strings.Builder
			var toolOutput strings.Builder
			for _, out := range resp.Output {
				if out.Type == "message" && out.Role == "assistant" {
					for _, c := range out.Content {
						if c.Type == "output_text" {
							llmOutput.WriteString(c.Text)
						}
					}
				}
				if out.Type == "mcp_call" && out.Name == tc.expectedToolName {
					toolOutput.WriteString(out.Output)
				}
			}

			require.NotEmpty(t, toolOutput.String(), "no tool output captured")
			requireRows(t, toolOutput.String(), tc.expectedToolOutputMatchingRules)

			for _, pattern := range tc.expectedLLMOutputMatchingRules {
				re, err := regexp.Compile(pattern)
				require.NoErrorf(t, err, "invalid LLM regex %q", pattern)
				assert.Regexpf(t, re, llmOutput.String(), "LLM output did not match regex %q; output:\n%s",
					pattern, llmOutput.String())
			}
		})
	}
}

package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestReplyThroughSwitchboard(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		wantErr      bool
	}{
		{name: "success", result: `{"ok":true,"ts":"123.456"}`},
		{name: "Slack rejected", result: `{"ok":false,"error":"channel_not_found"}`, wantErr: true},
		{name: "malformed", result: `not JSON`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mcpServer := mcp.NewServer(&mcp.Implementation{Name: "fake Switchboard", Version: "1"}, nil)
			mcpServer.AddTool(&mcp.Tool{Name: "execute", InputSchema: json.RawMessage(`{"type":"object"}`)}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				var args struct {
					Tool      string            `json:"tool_name"`
					Arguments map[string]string `json:"arguments"`
				}
				if err := json.Unmarshal(req.Params.Arguments, &args); err != nil || args.Tool != "slack_send_message" || args.Arguments["channel_id"] != "C1" || args.Arguments["thread_ts"] != "1.0" || args.Arguments["team_id"] != "T1" || args.Arguments["text"] != "storybook link" {
					t.Errorf("unexpected tool request: %s (%v)", req.Params.Arguments, err)
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: tc.result}}}, nil
			})
			srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, nil))
			defer srv.Close()
			sb := NewSwitchboard(srv.URL, nil)
			defer sb.Close()
			if err := sb.Reply(t.Context(), "T1", "C1", "1.0", "storybook link"); (err != nil) != tc.wantErr {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

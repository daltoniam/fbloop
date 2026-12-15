// Package slack reads and writes Slack through a Switchboard MCP server's
// `execute` meta-tool, so fbloop never holds Slack credentials itself.
package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Message struct {
	TS       string `json:"ts"`
	User     string `json:"user"`
	Text     string `json:"text"`
	IsParent bool   `json:"is_parent,omitempty"`
	BotID    string `json:"bot_id,omitempty"`
	Subtype  string `json:"subtype,omitempty"`
}

// IsBot reports whether an app, integration, or workflow posted the message.
func (m Message) IsBot() bool {
	return m.BotID != "" || m.Subtype == "bot_message" || m.User == ""
}

// Match is one search result.
type Match struct {
	Message
	ChannelID string `json:"channel_id"`
	Channel   string `json:"channel"`
	Permalink string `json:"permalink"`
}

// ThreadTS is the parent timestamp of the thread the match belongs to (its
// own timestamp for a top-level message).
func (m Match) ThreadTS() string {
	if t, err := ParsePermalink(m.Permalink); err == nil && t.ThreadTS != "" {
		return t.ThreadTS
	}
	return m.TS
}

type Identity struct {
	UserID string `json:"user_id"`
	User   string `json:"user"`
	Team   string `json:"team"`
	TeamID string `json:"team_id"`
	URL    string `json:"url"`
}

// API is the subset of Slack operations fbloop needs.
type API interface {
	Whoami(ctx context.Context, teamID string) (Identity, error)
	Thread(ctx context.Context, teamID, channelID, threadTS string) ([]Message, error)
	Remind(ctx context.Context, teamID, text, when string) error
	Search(ctx context.Context, teamID, query string, count int) ([]Match, error)
}

// Switchboard implements API on top of a Switchboard MCP endpoint.
type Switchboard struct {
	endpoint string
	headers  map[string]string

	mu      sync.Mutex
	session *mcp.ClientSession
	ids     map[string]Identity
}

func NewSwitchboard(endpoint string, headers map[string]string) *Switchboard {
	return &Switchboard{endpoint: endpoint, headers: headers}
}

type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.headers {
		r.Header.Set(k, v)
	}
	return h.base.RoundTrip(r)
}

func (s *Switchboard) connect(ctx context.Context) (*mcp.ClientSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session != nil {
		return s.session, nil
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "fbloop", Version: "0.1.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: s.endpoint,
		HTTPClient: &http.Client{
			Timeout:   2 * time.Minute,
			Transport: headerTransport{base: http.DefaultTransport, headers: s.headers},
		},
		DisableStandaloneSSE: true,
	}
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to Switchboard at %s: %w", s.endpoint, err)
	}
	s.session = cs
	return cs, nil
}

func (s *Switchboard) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session != nil {
		_ = s.session.Close()
		s.session = nil
	}
}

func (s *Switchboard) Close() error {
	s.reset()
	return nil
}

// ToolError is a tool-level failure reported by Switchboard (as opposed to a
// transport failure).
type ToolError struct {
	Tool string
	Msg  string
}

func (e *ToolError) Error() string { return e.Tool + ": " + e.Msg }

// Execute runs one Switchboard tool and returns its first text content.
func (s *Switchboard) Execute(ctx context.Context, tool string, args map[string]any) (string, error) {
	text, err := s.execute(ctx, tool, args)
	var toolErr *ToolError
	if err != nil && !errors.As(err, &toolErr) {
		s.reset()
		text, err = s.execute(ctx, tool, args)
	}
	return text, err
}

func (s *Switchboard) execute(ctx context.Context, tool string, args map[string]any) (string, error) {
	cs, err := s.connect(ctx)
	if err != nil {
		return "", err
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "execute",
		Arguments: map[string]any{"tool_name": tool, "arguments": args},
	})
	if err != nil {
		return "", fmt.Errorf("execute %s: %w", tool, err)
	}
	var text string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text = tc.Text
			break
		}
	}
	if res.IsError {
		return "", &ToolError{Tool: tool, Msg: text}
	}
	return text, nil
}

func withTeam(args map[string]any, teamID string) map[string]any {
	if teamID != "" {
		args["team_id"] = teamID
	}
	return args
}

func (s *Switchboard) Whoami(ctx context.Context, teamID string) (Identity, error) {
	s.mu.Lock()
	cached, ok := s.ids[teamID]
	s.mu.Unlock()
	if ok {
		return cached, nil
	}
	text, err := s.Execute(ctx, "slack_auth_test", withTeam(map[string]any{}, teamID))
	if err != nil {
		return Identity{}, err
	}
	var id Identity
	if err := decode(text, &id); err != nil {
		return Identity{}, fmt.Errorf("slack_auth_test: %w", err)
	}
	if id.UserID == "" {
		return Identity{}, fmt.Errorf("slack_auth_test returned no user_id: %s", truncate(text, 200))
	}
	s.mu.Lock()
	if s.ids == nil {
		s.ids = map[string]Identity{}
	}
	s.ids[teamID] = id
	s.mu.Unlock()
	return id, nil
}

func (s *Switchboard) Thread(ctx context.Context, teamID, channelID, threadTS string) ([]Message, error) {
	text, err := s.Execute(ctx, "slack_get_thread", withTeam(map[string]any{
		"channel_id": channelID,
		"thread_ts":  threadTS,
	}, teamID))
	if err != nil {
		return nil, err
	}
	var out struct {
		Messages []Message `json:"messages"`
	}
	if err := decode(text, &out); err != nil {
		return nil, fmt.Errorf("slack_get_thread: %w", err)
	}
	return out.Messages, nil
}

// Search runs a Slack message search (Slack search syntax).
func (s *Switchboard) Search(ctx context.Context, teamID, query string, count int) ([]Match, error) {
	text, err := s.Execute(ctx, "slack_search_messages", withTeam(map[string]any{
		"query": query,
		"count": count,
	}, teamID))
	if err != nil {
		return nil, err
	}
	var out struct {
		Matches []Match `json:"matches"`
	}
	if err := decode(text, &out); err != nil {
		return nil, fmt.Errorf("slack_search_messages: %w", err)
	}
	return out.Matches, nil
}

func (s *Switchboard) Reply(ctx context.Context, teamID, channelID, threadTS, text string) error {
	raw, err := s.execute(ctx, "slack_send_message", withTeam(map[string]any{
		"channel_id": channelID,
		"thread_ts":  threadTS,
		"text":       text,
	}, teamID))
	if err != nil {
		return err
	}
	var out struct {
		OK    *bool  `json:"ok"`
		Error string `json:"error"`
	}
	if err := decode(raw, &out); err != nil {
		return fmt.Errorf("slack_send_message: %w", err)
	}
	if out.Error != "" || (out.OK != nil && !*out.OK) {
		return fmt.Errorf("slack_send_message failed: %s", out.Error)
	}
	return nil
}

// Remind creates a Slackbot reminder for the token's own user. The user is
// passed explicitly because browser-session tokens fail with user_not_found
// when it is omitted.
func (s *Switchboard) Remind(ctx context.Context, teamID, text, when string) error {
	me, err := s.Whoami(ctx, teamID)
	if err != nil {
		return err
	}
	_, err = s.Execute(ctx, "slack_add_reminder", withTeam(map[string]any{
		"text": text,
		"time": when,
		"user": me.UserID,
	}, teamID))
	return err
}

// decode unmarshals a Switchboard result, undoing the columnar reshape
// Switchboard applies to long arrays ({"columns":[...],"rows":[[...]]}).
func decode(text string, v any) error {
	var raw any
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &raw); err != nil {
		return fmt.Errorf("unexpected response %q: %w", truncate(text, 200), err)
	}
	data, err := json.Marshal(Decolumnarize(raw))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// Decolumnarize converts any {"columns","rows"[,"constants"]} objects back
// into arrays of objects, recursively.
func Decolumnarize(v any) any {
	switch val := v.(type) {
	case map[string]any:
		if rows, ok := columnarRows(val); ok {
			return rows
		}
		for k, child := range val {
			val[k] = Decolumnarize(child)
		}
		return val
	case []any:
		for i, child := range val {
			val[i] = Decolumnarize(child)
		}
		return val
	default:
		return v
	}
}

func columnarRows(m map[string]any) ([]any, bool) {
	cols, ok := m["columns"].([]any)
	if !ok {
		return nil, false
	}
	rows, ok := m["rows"].([]any)
	if !ok {
		return nil, false
	}
	for k := range m {
		if k != "columns" && k != "rows" && k != "constants" {
			return nil, false
		}
	}
	names := make([]string, len(cols))
	for i, c := range cols {
		name, ok := c.(string)
		if !ok {
			return nil, false
		}
		names[i] = name
	}
	constants, _ := m["constants"].(map[string]any)
	out := make([]any, 0, len(rows))
	for _, r := range rows {
		cells, ok := r.([]any)
		if !ok {
			return nil, false
		}
		obj := make(map[string]any, len(names)+len(constants))
		for k, v := range constants {
			obj[k] = v
		}
		for i, name := range names {
			if i < len(cells) && cells[i] != nil {
				obj[name] = Decolumnarize(cells[i])
			}
		}
		out = append(out, obj)
	}
	return out, true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

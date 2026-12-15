// Package decide routes new Slack feedback with the OpenAI Decisions API.
package decide

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Action is the routing outcome for a batch of new thread messages.
type Action string

const (
	ActionAgent  Action = "agent"
	ActionOwner  Action = "owner"
	ActionIgnore Action = "ignore"
	// ActionNew starts new work in a fresh worktree (mentions only).
	ActionNew   Action = "new"
	ActionLinks Action = "links"
)

// Kind is what the feedback asks for.
type Kind string

const (
	KindAnswer Kind = "answer"
	KindChange Kind = "change"
	KindOwner  Kind = "owner"
	KindIgnore Kind = "ignore"
)

type Message struct {
	TS     string `json:"ts"`
	Author string `json:"author"`
	Role   string `json:"role"`
	Text   string `json:"text"`
}

// Request is the evidence for one routing decision.
type Request struct {
	Parent  Message   `json:"parent"`
	Earlier []Message `json:"earlier_replies,omitempty"`
	New     []Message `json:"new_replies"`
	Note    string    `json:"work_context,omitempty"`
}

type Thresholds struct {
	AutoConfidence   float64
	MaxRisk          float64
	MinClarity       float64
	IgnoreConfidence float64
	TargetConfidence float64
}

type Result struct {
	Action     Action  `json:"action"`
	Kind       Kind    `json:"kind"`
	Confidence float64 `json:"confidence"`
	Risk       float64 `json:"risk"`
	Clarity    float64 `json:"clarity"`
	Urgency    float64 `json:"urgency"`
	Reason     string  `json:"reason"`
	// Target is the session a mention belongs to (ActionAgent on a mention).
	Target           string  `json:"target,omitempty"`
	TargetConfidence float64 `json:"target_confidence,omitempty"`
	// Repo is where new work starts (ActionNew).
	Repo            string `json:"repo,omitempty"`
	UnmatchedAnswer bool   `json:"-"`
}

// UrgencyLabel maps the 0..2 urgency score to a word.
func (r Result) UrgencyLabel() string {
	switch {
	case r.Urgency >= 1.5:
		return "blocking"
	case r.Urgency >= 0.6:
		return "normal"
	default:
		return "low"
	}
}

type Client struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
}

func New(baseURL, apiKey, model string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		HTTP:    &http.Client{Timeout: 60 * time.Second},
	}
}

const instructions = `You are triaging Slack feedback on a work-in-progress update.
The thread's parent message is an update (usually a demo video) posted by the owner, often written by their coding agent.
The coding agent has full access to the owner's git worktree for this work. It can read and change code, run checks, commit, push the feature branch, record and post a new demo video, and reply in the thread.
Only the replies under "new_replies" need routing. "earlier_replies" are context.
Messages with role "owner" or "agent" come from the owner's account.`

type question map[string]any

func questions() []question {
	return []question{
		{
			"type":         "choice",
			"name":         "kind",
			"instructions": "What do the new replies need from the owner's side?",
			"choices": []map[string]string{
				{"value": "answer", "description": "A question, or a request to look into how something works and report back, that the agent can handle by reading code, data, or the product."},
				{"value": "change", "description": "A request for a follow-up change, fix, or tweak to this work that the agent can implement."},
				{"value": "owner", "description": "Needs the owner: product or design decisions, scope or priority calls, disagreement, deadlines, people topics, or anything unclear."},
				{"value": "ignore", "description": "Nothing to do: thanks, approval, emoji, or chatter between other people."},
			},
		},
		{
			"type":         "predicate",
			"name":         "risky",
			"instructions": "Would acting on the new replies without the owner be risky: changing scope or commitments, touching another team's systems, production data, security, billing, or anything hard to undo?",
		},
		{
			"type":         "predicate",
			"name":         "clear",
			"instructions": "Are the new replies specific enough to act on without asking follow-up questions?",
		},
		{
			"type":         "score",
			"name":         "urgency",
			"instructions": "How urgent are the new replies?",
			"levels": []map[string]string{
				{"label": "low", "description": "Nice to have; can wait days."},
				{"label": "normal", "description": "Should be handled today."},
				{"label": "blocking", "description": "Someone is blocked or the work cannot ship until this is handled."},
			},
		},
	}
}

type answer struct {
	Type        string  `json:"type"`
	Name        string  `json:"name"`
	Probability float64 `json:"probability"`
	Choice      any     `json:"choice"`
	Confidence  float64 `json:"confidence"`
	Score       float64 `json:"score"`
}

type response struct {
	Answers []answer `json:"answers"`
}

// Body builds the JSON request body sent to /v1/decisions.
func (c *Client) Body(req Request) map[string]any {
	return map[string]any{
		"model": c.Model,
		"input": []map[string]any{
			{"role": "developer", "content": []map[string]any{
				{"type": "input_text", "text": instructions},
			}},
			{"role": "user", "content": []map[string]any{
				{"type": "input_text", "text": "Route the new replies in this Slack thread."},
				{"type": "input_json", "data": req},
			}},
		},
		"questions": questions(),
	}
}

func (c *Client) Decide(ctx context.Context, req Request, th Thresholds) (Result, error) {
	answers, err := c.post(ctx, c.Body(req))
	if err != nil {
		return Result{}, err
	}
	return Route(answers, th), nil
}

func (c *Client) post(ctx context.Context, reqBody map[string]any) ([]answer, error) {
	if c.APIKey == "" {
		return nil, errors.New("no OpenAI API key: set OPENAI_API_KEY or openai_api_key in the fbloop config")
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/decisions", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("decisions request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("decisions API %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if os.Getenv("FBLOOP_DEBUG") == "1" {
		fmt.Fprintf(os.Stderr, "decisions response: %s\n", body)
	}
	var out response
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode decisions response: %w", err)
	}
	return out.Answers, nil
}

// Route turns raw answers into an action. Any refusal or missing answer
// sends the feedback to the owner.
func Route(answers []answer, th Thresholds) Result {
	var r Result
	got := map[string]bool{}
	for _, a := range answers {
		if a.Type == "refusal" {
			r.Action = ActionOwner
			r.Kind = KindOwner
			r.Reason = "the router refused to answer " + a.Name
			return r
		}
		got[a.Name] = true
		switch a.Name {
		case "kind":
			if s, ok := a.Choice.(string); ok {
				r.Kind = Kind(s)
			}
			r.Confidence = a.Confidence
		case "risky":
			r.Risk = a.Probability
		case "clear":
			r.Clarity = a.Probability
		case "urgency":
			r.Urgency = a.Score
		}
	}
	for _, name := range []string{"kind", "risky", "clear", "urgency"} {
		if !got[name] {
			r.Action = ActionOwner
			r.Reason = "the router returned no " + name + " answer"
			return r
		}
	}

	switch r.Kind {
	case KindIgnore:
		if r.Confidence >= th.IgnoreConfidence {
			r.Action = ActionIgnore
			r.Reason = "no action needed"
			return r
		}
		r.Action = ActionOwner
		r.Reason = fmt.Sprintf("probably nothing to do, but only %.0f%% sure", r.Confidence*100)
	case KindAnswer, KindChange:
		switch {
		case r.Confidence < th.AutoConfidence:
			r.Action = ActionOwner
			r.Reason = fmt.Sprintf("looks like %s, but only %.0f%% sure", describe(r.Kind), r.Confidence*100)
		case r.Risk > th.MaxRisk:
			r.Action = ActionOwner
			r.Reason = fmt.Sprintf("%s, but acting looks risky (%.0f%%)", describe(r.Kind), r.Risk*100)
		case r.Kind == KindChange && r.Clarity < th.MinClarity:
			r.Action = ActionOwner
			r.Reason = "change request is not specific enough to act on"
		default:
			r.Action = ActionAgent
			r.Reason = describe(r.Kind)
		}
	default:
		r.Action = ActionOwner
		r.Reason = "needs your judgment"
	}
	return r
}

func describe(k Kind) string {
	switch k {
	case KindAnswer:
		return "a question the agent can answer"
	case KindChange:
		return "a change request the agent can implement"
	default:
		return string(k)
	}
}

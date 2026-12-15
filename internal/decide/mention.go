package decide

import (
	"context"
	"fmt"
)

// TargetNew is the target choice for work that matches no existing session.
const TargetNew = "new"

// Target is an existing Crush session a mention may belong to.
type Target struct {
	Key         string
	Description string
}

// RepoOption is a repository where new work may start.
type RepoOption struct {
	Name        string
	Description string
}

// MentionRequest is the evidence for routing a Slack message that mentions
// the owner outside any watched thread.
type MentionRequest struct {
	Channel string       `json:"channel,omitempty"`
	Parent  Message      `json:"thread_parent"`
	Earlier []Message    `json:"earlier_replies,omitempty"`
	New     []Message    `json:"new_messages"`
	Targets []Target     `json:"-"`
	Repos   []RepoOption `json:"-"`
}

const mentionInstructions = `You are triaging a Slack message that mentions the owner or messages them directly.
The owner runs coding agents. Each agent works in its own git worktree on one piece of work, can read and change code, run checks, commit, push its branch, open pull requests, and reply in Slack threads.
Only the messages under "new_messages" need routing. "thread_parent" and "earlier_replies" are context.
Roles: "owner" is the owner, "agent" is the owner's coding agent, "bot" is an app or integration, "teammate" is anyone else.
A message that only refers to the owner in passing, social chatter, FYI or CC tags, and automated notifications or alerts with no request from a person need nothing.`

func mentionQuestions(req MentionRequest) []question {
	qs := []question{
		{
			"type":         "choice",
			"name":         "kind",
			"instructions": "What do the new messages need from the owner's side?",
			"choices": []map[string]string{
				{"value": "answer", "description": "A question about code, data, or the product, or a request to look into something and report back, that a coding agent can handle."},
				{"value": "change", "description": "A request for a code change, fix, or follow-up that a coding agent can implement."},
				{"value": "owner", "description": "Needs the owner personally: product or design decisions, scope or priority calls, scheduling, opinions, people topics, or anything unclear."},
				{"value": "ignore", "description": "Nothing to do: passing references, thanks, social chatter, FYI or CC tags, or automated notifications."},
			},
		},
		{
			"type":         "predicate",
			"name":         "risky",
			"instructions": "Would acting on the new messages without the owner be risky: changing scope or commitments, touching another team's systems, production data, security, billing, or anything hard to undo?",
		},
		{
			"type":         "predicate",
			"name":         "clear",
			"instructions": "Are the new messages specific enough to act on without asking follow-up questions?",
		},
		questions()[3],
	}
	targets := make([]map[string]string, 0, len(req.Targets)+1)
	for _, t := range req.Targets {
		targets = append(targets, map[string]string{"value": t.Key, "description": t.Description})
	}
	targets = append(targets, map[string]string{"value": TargetNew, "description": "None of the registered sessions listed match, including questions about existing work that has no registered session."})
	qs = append(qs, question{
		"type":         "choice",
		"name":         "target",
		"instructions": "Which of the owner's in-progress work items are the new messages about?",
		"choices":      targets,
	})
	if len(req.Repos) > 1 {
		repos := make([]map[string]string, 0, len(req.Repos))
		for _, r := range req.Repos {
			repos = append(repos, map[string]string{"value": r.Name, "description": r.Description})
		}
		qs = append(qs, question{
			"type":         "choice",
			"name":         "repo",
			"instructions": "If this needs new work, which repository is it about?",
			"choices":      repos,
		})
	}
	return qs
}

// MentionBody builds the JSON request body for routing a mention.
func (c *Client) MentionBody(req MentionRequest) map[string]any {
	return map[string]any{
		"model": c.Model,
		"input": []map[string]any{
			{"role": "developer", "content": []map[string]any{
				{"type": "input_text", "text": mentionInstructions},
			}},
			{"role": "user", "content": []map[string]any{
				{"type": "input_text", "text": "Route the new messages that mention the owner."},
				{"type": "input_json", "data": req},
			}},
		},
		"questions": mentionQuestions(req),
	}
}

func (c *Client) DecideMention(ctx context.Context, req MentionRequest, th Thresholds) (Result, error) {
	answers, err := c.post(ctx, c.MentionBody(req))
	if err != nil {
		return Result{}, err
	}
	repos := make([]string, 0, len(req.Repos))
	for _, r := range req.Repos {
		repos = append(repos, r.Name)
	}
	return RouteMention(answers, th, repos), nil
}

// RouteMention is Route plus picking the session or repo the work belongs
// to. Anything unsure goes to the owner.
func RouteMention(answers []answer, th Thresholds, repos []string) Result {
	r := Route(answers, th)
	if r.Action != ActionAgent {
		return r
	}
	var target, repo *answer
	for i := range answers {
		switch answers[i].Name {
		case "target":
			target = &answers[i]
		case "repo":
			repo = &answers[i]
		}
	}
	owner := func(reason string) Result {
		r.Action = ActionOwner
		r.Reason = reason
		return r
	}
	if target == nil {
		return owner("the router returned no target answer")
	}
	choice, _ := target.Choice.(string)
	r.TargetConfidence = target.Confidence
	if target.Confidence < th.TargetConfidence {
		return owner(fmt.Sprintf("%s, but only %.0f%% sure which work it is about", describe(r.Kind), target.Confidence*100))
	}
	if choice == "" {
		return owner("the router returned an invalid target")
	}
	if choice != TargetNew {
		r.Target = choice
		return r
	}
	r.UnmatchedAnswer = r.Kind == KindAnswer
	switch {
	case len(repos) == 0:
		return owner(describe(r.Kind) + " for new work, but no repos are configured")
	case len(repos) == 1:
		r.Repo = repos[0]
	case repo == nil:
		return owner(describe(r.Kind) + " for new work, but the router returned no repo")
	default:
		name, _ := repo.Choice.(string)
		known := false
		for _, n := range repos {
			known = known || n == name
		}
		if !known || repo.Confidence < th.TargetConfidence {
			return owner(fmt.Sprintf("%s for new work, but only %.0f%% sure which repo", describe(r.Kind), repo.Confidence*100))
		}
		r.Repo = name
	}
	r.Action = ActionNew
	r.Reason = describe(r.Kind) + ", as new work in " + r.Repo
	return r
}

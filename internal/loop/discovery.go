package loop

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/daltoniam/fbloop/internal/discovery"
)

var prLinkRequest = regexp.MustCompile(`(?i)\b(?:link\s+(?:to|for)\s+(?:(?:this|that|the)\s+)?(?:pr|pull request)\b|(?:pr|pull request)\s+(?:link|url)\b)`)

func discoveryReply(q discovery.Query, found discovery.Result) string {
	if found.Status != discovery.Match || len(found.Candidates) == 0 || found.Candidates[0].PR == nil {
		return ""
	}
	pr := found.Candidates[0].PR
	if q.WantsPreview() {
		if len(found.Previews) != 1 {
			return ""
		}
		return fmt.Sprintf("I found the Chromatic Storybook for <%s|PR #%d>: <%s>. This is the Storybook entry point, not a direct link to an individual story.", pr.URL, pr.Number, found.Previews[0])
	}
	if prLinkRequest.MatchString(q.Question) {
		return fmt.Sprintf("I found <%s|PR #%d>.", pr.URL, pr.Number)
	}
	return ""
}

func discoveryHandoff(found discovery.Result) string {
	reason := "no registered session matches, and no relevant PR or worktree was found"
	switch found.Status {
	case discovery.Match:
		reason = "found related work, but couldn't answer with verified links"
	case discovery.Ambiguous:
		reason = "no clear match among discovered worktrees or PRs"
	case discovery.Incomplete:
		reason = "couldn't complete the worktree and GitHub lookup"
	}
	var prs []string
	for _, c := range found.Candidates {
		if c.PR != nil {
			prs = append(prs, fmt.Sprintf("%s #%d (%s)", c.Repo, c.PR.Number, c.PR.URL))
		}
		if len(prs) == 2 {
			break
		}
	}
	if len(prs) != 0 {
		reason += "; candidate PRs: " + strings.Join(prs, ", ")
	}
	return reason
}

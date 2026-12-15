package decide

import (
	"strings"
	"testing"
)

func mentionAnswers(kind string, conf float64, target string, targetConf float64, repo string, repoConf float64) []answer {
	a := append(answers(kind, conf, 0.1, 0.9, 1), answer{Type: "choice", Name: "target", Choice: target, Confidence: targetConf})
	if repo != "" {
		a = append(a, answer{Type: "choice", Name: "repo", Choice: repo, Confidence: repoConf})
	}
	return a
}

func TestRouteMention(t *testing.T) {
	mth := th
	mth.TargetConfidence = 0.7
	cases := []struct {
		name   string
		in     []answer
		repos  []string
		want   Action
		target string
		repo   string
	}{
		{"existing session", mentionAnswers("change", 0.9, "sess1", 0.9, "", 0), nil, ActionAgent, "sess1", ""},
		{"unsure which session", mentionAnswers("change", 0.9, "sess1", 0.5, "", 0), nil, ActionOwner, "", ""},
		{"new work single repo", mentionAnswers("answer", 0.9, TargetNew, 0.9, "", 0), []string{"app"}, ActionNew, "", "app"},
		{"new work picks repo", mentionAnswers("change", 0.9, TargetNew, 0.9, "api", 0.8), []string{"app", "api"}, ActionNew, "", "api"},
		{"new work unsure repo", mentionAnswers("change", 0.9, TargetNew, 0.9, "api", 0.4), []string{"app", "api"}, ActionOwner, "", ""},
		{"new work unknown repo", mentionAnswers("change", 0.9, TargetNew, 0.9, "web", 0.9), []string{"app", "api"}, ActionOwner, "", ""},
		{"new work no repos", mentionAnswers("change", 0.9, TargetNew, 0.9, "", 0), nil, ActionOwner, "", ""},
		{"missing target", answers("change", 0.9, 0.1, 0.9, 1), nil, ActionOwner, "", ""},
		{"ignore", mentionAnswers("ignore", 0.9, TargetNew, 0.9, "", 0), []string{"app"}, ActionIgnore, "", ""},
		{"owner", mentionAnswers("owner", 0.9, "sess1", 0.9, "", 0), nil, ActionOwner, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := RouteMention(c.in, mth, c.repos)
			if got.Action != c.want || got.Target != c.target || got.Repo != c.repo {
				t.Fatalf("got %s target=%q repo=%q (%s), want %s target=%q repo=%q", got.Action, got.Target, got.Repo, got.Reason, c.want, c.target, c.repo)
			}
			if got.Reason == "" {
				t.Fatal("empty reason")
			}
		})
	}
}

func TestMentionBodyChoices(t *testing.T) {
	c := New("http://x", "k", "m")
	req := MentionRequest{
		New:     []Message{{TS: "1.0", Role: "teammate", Text: "hi"}},
		Targets: []Target{{Key: "sess1", Description: "export flow"}},
		Repos:   []RepoOption{{Name: "app"}, {Name: "api"}},
	}
	qs := c.MentionBody(req)["questions"].([]question)
	names := []string{}
	for _, q := range qs {
		names = append(names, q["name"].(string))
	}
	if strings.Join(names, ",") != "kind,risky,clear,urgency,target,repo" {
		t.Fatalf("questions %v", names)
	}
	choices := qs[4]["choices"].([]map[string]string)
	if len(choices) != 2 || choices[0]["value"] != "sess1" || choices[1]["value"] != TargetNew {
		t.Fatalf("target choices %v", choices)
	}
	req.Repos = req.Repos[:1]
	if n := len(c.MentionBody(req)["questions"].([]question)); n != 5 {
		t.Fatalf("single repo should not ask for a repo, got %d questions", n)
	}
}

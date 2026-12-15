package loop

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daltoniam/fbloop/internal/config"
	"github.com/daltoniam/fbloop/internal/decide"
	"github.com/daltoniam/fbloop/internal/discovery"
	"github.com/daltoniam/fbloop/internal/state"
)

type finderFunc func(context.Context, discovery.Query) discovery.Result

func (f finderFunc) Find(ctx context.Context, q discovery.Query) discovery.Result { return f(ctx, q) }

type replierFunc func(context.Context, string, string, string, string) error

func (f replierFunc) Reply(ctx context.Context, teamID, channelID, threadTS, text string) error {
	return f(ctx, teamID, channelID, threadTS, text)
}

func TestMentionDiscoveryRouting(t *testing.T) {
	for _, tc := range []struct {
		name, target, kind, conf, risk string
		status                         string
		shadow, dry, disabled          bool
		find, reply, alert, resume     bool
	}{
		{name: "answer", find: true, reply: true},
		{name: "ambiguous", status: discovery.Ambiguous, find: true, alert: true},
		{name: "incomplete", status: discovery.Incomplete, find: true, alert: true},
		{name: "no match", status: discovery.None, find: true, alert: true},
		{name: "registered session", target: "sess1", resume: true, alert: true},
		{name: "uncertain target", conf: "0.2", alert: true},
		{name: "risky", risk: "0.9", alert: true},
		{name: "change", kind: "change", alert: true},
		{name: "ignore", kind: "ignore"},
		{name: "disabled", disabled: true, alert: true},
		{name: "shadow", shadow: true, find: true},
		{name: "dry", dry: true, find: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMentionHarness(t)
			h.loop.Cfg.Repos = nil
			if !tc.disabled {
				h.loop.Cfg.DiscoveryRepos = []config.DiscoveryRepo{{Name: "product", Path: "/tmp/product"}}
			}
			h.loop.Cfg.Shadow, h.loop.Cfg.DryRun = tc.shadow, tc.dry
			h.loop.ShadowFile = filepath.Join(t.TempDir(), "shadow.jsonl")
			h.loop.Cfg.SlackTeamID = "T1"
			parent := "style lock for the workspace, and for each template"
			question := "<@" + owner + "> Where are the storybooks for the Layers and Options tabs of the AI designer?"
			thread := h.slack.postTo("C2", "", "UTEAM", parent)
			mention := h.slack.postTo("C2", thread, "UTEAM", question)
			target, kind, conf, risk := tc.target, tc.kind, tc.conf, tc.risk
			if target == "" {
				target = "new"
			}
			if kind == "" {
				kind = "answer"
			}
			if conf == "" {
				conf = "0.9"
			}
			if risk == "" {
				risk = "0.1"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/decisions" {
					t.Errorf("unexpected router request: %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(`{"answers":[{"name":"kind","choice":"` + kind + `","confidence":0.99},{"name":"risky","probability":` + risk + `},{"name":"clear","probability":0.99},{"name":"urgency","score":1},{"name":"target","choice":"` + target + `","confidence":` + conf + `}]}`))
			}))
			defer server.Close()
			h.loop.Decider = decide.New(server.URL, "test", "test")
			finds, replies := 0, 0
			prURL, preview := "https://github.com/example/product/pull/104", "https://example.chromatic.com"
			h.loop.Finder = finderFunc(func(_ context.Context, q discovery.Query) discovery.Result {
				finds++
				if q.Context != parent || q.Question != question {
					t.Errorf("lookup inputs: %+v", q)
				}
				status := tc.status
				if status == "" {
					status = discovery.Match
				}
				return discovery.Result{Status: status, Candidates: []discovery.Candidate{{Repo: "product", PR: &discovery.PullRequest{Number: 104, URL: prURL}, Worktrees: []discovery.Worktree{{Path: "/never/run/here", Branch: "feature"}}}}, Previews: []string{preview}}
			})
			h.loop.Replier = replierFunc(func(_ context.Context, team, channel, ts, text string) error {
				replies++
				if team != "T1" || channel != "C2" || ts != thread || !strings.Contains(text, prURL) || !strings.Contains(text, preview) || !strings.Contains(text, "not a direct link") {
					t.Errorf("bad reply %s:%s:%s %q", team, channel, ts, text)
				}
				return nil
			})
			h.loop.Once(t.Context())
			if (finds == 1) != tc.find || (replies == 1) != tc.reply || (len(h.alert.alerts) == 1) != tc.alert || (len(h.ag.prompts) == 1) != tc.resume || len(h.wt.created) != 0 || len(h.ag.starts) != 0 {
				t.Fatalf("finds=%d replies=%d alerts=%+v prompts=%+v created=%+v", finds, replies, h.alert.alerts, h.ag.prompts, h.wt.created)
			}
			s := h.state(t)
			if (s.FindThread("C2", thread) != nil) != tc.resume || s.Mentions.IsSeen(state.MentionKey("C2", mention)) == tc.dry {
				t.Fatalf("unexpected state: %+v", s)
			}
			if tc.dry && s.Mentions.Since != "" {
				t.Fatalf("dry run advanced mention floor: %+v", s.Mentions)
			}
			if tc.shadow {
				data, err := os.ReadFile(h.loop.ShadowFile)
				if err != nil {
					t.Fatal(err)
				}
				var entry ShadowEntry
				if err := json.Unmarshal(data, &entry); err != nil || entry.Result.Action != decide.ActionLinks || entry.Discovery == nil || !strings.Contains(entry.Reply, preview) {
					t.Fatalf("bad shadow output: %s (%v)", data, err)
				}
			}
		})
	}
}

func TestDiscoveryReplyRequiresEnoughEvidence(t *testing.T) {
	got := discovery.Result{Status: discovery.Match, Candidates: []discovery.Candidate{{PR: &discovery.PullRequest{Number: 1, URL: "https://github.com/example/product/pull/1"}}}}
	q := discovery.Query{Question: "Can you link to the storybook?"}
	if reply := discoveryReply(q, got); reply != "" {
		t.Fatal(reply)
	}
	got.Previews = []string{"https://main.chromatic.com", "https://branch.chromatic.com"}
	if reply := discoveryReply(q, got); reply != "" {
		t.Fatal(reply)
	}
	got.Previews = got.Previews[:1]
	if reply := discoveryReply(discovery.Query{Question: "Why is the Storybook not loading?"}, got); reply != "" {
		t.Fatal(reply)
	}
	if reply := discoveryReply(discovery.Query{Question: "Can you share the PR link?"}, got); !strings.Contains(reply, "PR #1") {
		t.Fatal(reply)
	}
}

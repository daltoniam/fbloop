package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/daltoniam/fbloop/internal/config"
)

var storybookQuery = Query{
	Context:  "style lock for the workspace, and for each template",
	Question: "Where are the storybooks for the Layers and Options tabs of the AI designer?",
}

var examplePR = PullRequest{
	Number: 104, Title: "AI Designer: style lock settings UI for templates",
	URL: "https://github.com/example/product/pull/104", State: "MERGED", HeadRefName: "feature/ai-designer-style-lock-settings",
}

func TestFindStorybookForRecentlyClosedPR(t *testing.T) {
	root := t.TempDir()
	var calls []string
	f := Finder{
		Repos: []config.DiscoveryRepo{{Name: "product", Path: root}},
		now:   func() time.Time { return time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC) },
		run: func(_ context.Context, dir, exe string, args ...string) ([]byte, error) {
			if dir != root {
				t.Fatalf("command outside configured root: %s", dir)
			}
			call := exe + " " + strings.Join(args, " ")
			calls = append(calls, call)
			switch {
			case call == "git rev-parse --show-prefix":
				return []byte("\n"), nil
			case call == "git worktree list --porcelain -z":
				return []byte("worktree /must not be opened\x00branch refs/heads/" + examplePR.HeadRefName + "\x00\x00"), nil
			case call == "git config --local --get remote.origin.url":
				return []byte("git@github.com:example/product.git\n"), nil
			case strings.HasPrefix(call, "gh pr list ") && strings.Contains(call, "--repo github.com/example/product"):
				if strings.Contains(call, "updated:>=2026-09-16") {
					return json.Marshal([]PullRequest{
						examplePR,
						{Number: 2, Title: "AI Designer: style lock animation demo", URL: "https://github.com/example/product/pull/2", State: "OPEN"},
					})
				}
				return []byte("[]"), nil
			case call == "gh pr view 2 --repo github.com/example/product --json body,comments,statusCheckRollup,files":
				return []byte(`{}`), nil
			case call == "gh pr view 104 --repo github.com/example/product --json body,comments,statusCheckRollup,files":
				return []byte(`{"body":"[Build](https://www.chromatic.com/build?number=42)","comments":[{"body":"[Storybook](https://abc.chromatic.com/?path=/story/settings--options)"}],"statusCheckRollup":[{"detailsUrl":"https://abc.chromatic.com/","targetUrl":"https://chromatic.com.evil.example/"}]}`), nil
			default:
				t.Fatalf("unexpected command: %s", call)
				return nil, nil
			}
		},
	}
	got := f.Find(t.Context(), storybookQuery)
	if got.Status != Match || len(got.Candidates) == 0 || got.Candidates[0].PR.Number != 104 || got.Candidates[0].PR.State != "MERGED" {
		t.Fatalf("lookup: %+v", got)
	}
	if !slices.Equal(got.Previews, []string{"https://abc.chromatic.com"}) || len(got.Chromatic) != 3 || len(got.Candidates[0].Worktrees) != 1 {
		t.Fatalf("evidence: %+v", got)
	}
	if !strings.Contains(strings.Join(calls, "\n"), `in:title "ai designer" "style lock"`) {
		t.Fatalf("missing combined title search: %v", calls)
	}
}

func TestFindAmbiguityAndFailuresDoNotReadPreview(t *testing.T) {
	for _, fail := range []bool{false, true} {
		f := Finder{Repos: []config.DiscoveryRepo{{Name: "product", Path: t.TempDir()}}, run: func(_ context.Context, _, exe string, args ...string) ([]byte, error) {
			switch {
			case exe == "git" && args[0] == "config":
				return []byte("https://github.com/example/product"), nil
			case exe == "git":
				return nil, nil
			case args[1] == "list":
				if fail && slices.Contains(args, "open") {
					return nil, errors.New("gh offline")
				}
				other := examplePR
				other.Number, other.URL = 3, "https://github.com/example/product/pull/3"
				return json.Marshal([]PullRequest{other, examplePR})
			default:
				t.Fatal("must not hydrate ambiguous/incomplete candidates")
				return nil, nil
			}
		}}
		got := f.Find(t.Context(), Query{Context: storybookQuery.Context, Question: "What changed for AI designer style lock?"})
		want := Ambiguous
		if fail {
			want = Incomplete
		}
		if got.Status != want || len(got.Candidates) != 2 || len(got.Previews) != 0 {
			t.Fatalf("wanted %s with candidates, got %+v", want, got)
		}
	}
}

func TestFindExplicitPRWithoutSearchingUnrelatedRepos(t *testing.T) {
	product, other := t.TempDir(), t.TempDir()
	views := 0
	f := Finder{Repos: []config.DiscoveryRepo{{Name: "product", Path: product}, {Name: "other", Path: other}}, run: func(_ context.Context, dir, exe string, args ...string) ([]byte, error) {
		if exe == "git" {
			if args[0] == "config" {
				if dir == other {
					return []byte("https://github.com/example/other.git"), nil
				}
				return []byte("ssh://git@github.com/example/product.git"), nil
			}
			return nil, nil
		}
		if dir != product || args[1] != "view" || args[2] != "104" {
			t.Fatalf("unscoped query: %s %v", dir, args)
		}
		views++
		if slices.Contains(args, prFields) {
			return json.Marshal(examplePR)
		}
		return []byte(`{"statusCheckRollup":[{"targetUrl":"https://branch.chromatic.com/"}]}`), nil
	}}
	got := f.Find(t.Context(), Query{Question: "Can you link to the Storybook for <https://github.com/example/product/pull/104|the PR>?"})
	if got.Status != Match || len(got.Previews) != 1 || views != 2 {
		t.Fatalf("lookup: %+v, views: %d", got, views)
	}
}

func TestFindWorktreeUsesPorcelainWithoutCheckingOutSibling(t *testing.T) {
	root := t.TempDir()
	sibling := filepath.Join(t.TempDir(), "notification options\nworktree")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, data)
		}
	}
	git("init", "-b", "main")
	git("-c", "user.name=fbloop test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "initial")
	git("worktree", "add", "-b", "notification-options", sibling)
	locked := filepath.Join(t.TempDir(), "locked missing")
	git("worktree", "add", "--lock", "-b", "another-branch", locked)
	if err := os.RemoveAll(locked); err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(sibling))
	if err != nil {
		t.Fatal(err)
	}
	sibling = filepath.Join(parent, filepath.Base(sibling))
	f := Finder{Repos: []config.DiscoveryRepo{{Name: "local", Path: root}}}
	got := f.Find(t.Context(), Query{Question: "Where are the notification options?"})
	if got.Status != Match || len(got.Candidates) != 1 || !slices.Equal(got.Candidates[0].Worktrees, []Worktree{{Path: sibling, Branch: "notification-options"}}) || got.Candidates[0].PR != nil {
		t.Fatalf("local worktree lookup: %+v", got)
	}
}

func TestParseWorktreesSkipsDetachedBareAndPrunable(t *testing.T) {
	got := parseWorktrees([]byte("worktree /bare\x00bare\x00\x00worktree /detached\x00detached\x00\x00worktree /stale\x00branch refs/heads/old\x00prunable missing\x00\x00worktree /active\x00branch refs/heads/current\x00locked keep\x00\x00"))
	if !slices.Equal(got, []Worktree{{Path: "/active", Branch: "current"}}) {
		t.Fatalf("worktrees: %+v", got)
	}
}

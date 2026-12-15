package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/daltoniam/fbloop/internal/config"
)

func TestPreviewRanksCompetingCandidates(t *testing.T) {
	root, linked := t.TempDir(), t.TempDir()
	prs := []PullRequest{
		{Number: 102, Title: "AI Designer: style lock layers settings draft"},
		{Number: 103, Title: "AI Designer: style lock workspace defaults settings", HeadRefName: "style-lock-defaults"},
		examplePR,
		{Number: 105, Title: "AI Designer: style lock export settings UI"},
		{Number: 106, Title: "AI Designer: style lock on the welcome page"},
	}
	for i := range prs {
		prs[i].URL = fmt.Sprintf("https://github.com/example/product/pull/%d", prs[i].Number)
	}
	for _, tc := range []struct {
		name, want, draft, export, settings string
		landing, stories, extra, fail       bool
	}{
		{name: "unique usable preview", want: Match},
		{name: "settings title beats landing page with same boilerplate", want: Match, landing: true},
		{name: "changed Storybook names support requested tabs", want: Match, landing: true, stories: true},
		{name: "UI beats higher text score", want: Match, draft: "https://draft.chromatic.com"},
		{name: "competing UI previews", want: Ambiguous, export: "https://export.chromatic.com"},
		{name: "matching story breaks UI tie", want: Match, export: "https://export.chromatic.com", settings: "https://settings.chromatic.com/?path=/story/settings--layers"},
		{name: "multiple hosts on strongest PR", want: Ambiguous, settings: "https://settings.chromatic.com https://alternate.chromatic.com"},
		{name: "build link without preview", want: Ambiguous, settings: "https://www.chromatic.com/build?number=42"},
		{name: "incomplete details", want: Incomplete, fail: true},
		{name: "bounded shortlist", want: Match, extra: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := slices.Clone(prs)
			if tc.extra {
				extra := examplePR
				extra.Number, extra.URL = 99999, "https://github.com/example/product/pull/99999"
				items = append(items, extra)
			}
			var viewed []int
			lists := 0
			f := Finder{Repos: []config.DiscoveryRepo{{Name: "product", Path: root}, {Name: "linked", Path: linked}}, run: func(_ context.Context, dir, exe string, args ...string) ([]byte, error) {
				if dir != root && dir != linked {
					t.Fatalf("command outside configured roots: %s", dir)
				}
				if exe == "git" {
					switch args[0] {
					case "config":
						return []byte("https://github.com/example/product.git"), nil
					case "worktree":
						return []byte("worktree /must not be opened\x00branch refs/heads/style-lock-defaults\x00\x00"), nil
					}
					return nil, nil
				}
				if !slices.Contains(args, "github.com/example/product") {
					t.Fatalf("unscoped lookup: %v", args)
				}
				if args[1] == "list" {
					lists++
					return json.Marshal(items)
				}
				number, err := strconv.Atoi(args[2])
				if err != nil || !slices.Contains(args, "body,comments,statusCheckRollup,files") || slices.Contains(viewed, number) {
					t.Fatalf("unexpected or repeated preview lookup: %v", args)
				}
				viewed = append(viewed, number)
				body := ""
				var files []map[string]string
				switch number {
				case 102:
					body = tc.draft
				case 103:
					if tc.fail {
						return nil, errors.New("gh request failed")
					}
				case 105:
					body = tc.export
				case 106:
					if tc.landing {
						body = "https://landing.chromatic.com/):**"
					}
					if tc.stories {
						files = []map[string]string{{"path": "src/WelcomeBanner.stories.tsx"}, {"path": "src/ChooseTemplate.stories.tsx"}, {"path": "src/QuickStart.stories.tsx"}, {"path": "src/Layers.tsx"}}
					}
				case 104:
					if tc.stories {
						files = []map[string]string{{"path": "src/AiDesignerLayersPanel.stories.tsx"}, {"path": "src/AiDesignerStyleLockSettings.stories.tsx"}}
					}
					body = tc.settings
					if body == "" {
						body = "https://settings.chromatic.com"
					}
				}
				if tc.landing {
					body += "\n![Storybook](https://www.chromatic.com/integrations/storybook.svg):** [build](https://www.chromatic.com/build?number=42):**"
				}
				return json.Marshal(map[string]any{"body": body, "files": files})
			}}
			q := storybookQuery
			if tc.landing {
				q.Question = "Where are the storybooks for the ‘Layers’ and ‘Options’ tabs of the AI designer? I am reviewing mockups."
				if !slices.Contains(titleSearches(q), `in:title "ai designer" "style lock"`) || slices.Contains(titleSearches(q), `in:title "reviewing mockups"`) {
					t.Fatalf("follow-up changed title searches: %v", titleSearches(q))
				}
			}
			got := f.Find(t.Context(), q)
			if len(viewed) > 0 && viewed[0] != 102 {
				t.Fatalf("expected the strongest text-only candidate to be inspected first, got %v", viewed)
			}
			if got.Status != tc.want || len(viewed) != 5 || lists != 5 {
				t.Fatalf("wanted %s and five unique list/detail calls, got %+v (lists %d, viewed %v)", tc.want, got, lists, viewed)
			}
			if tc.want == Match {
				if got.Candidates[0].PR.Number != 104 || !slices.Equal(got.Previews, []string{"https://settings.chromatic.com"}) {
					t.Fatalf("wrong winner: %+v", got)
				}
				if tc.landing {
					if !slices.Equal(got.Chromatic, []string{"https://settings.chromatic.com", "https://www.chromatic.com/build?number=42"}) {
						t.Fatalf("bad normalized evidence: %v", got.Chromatic)
					}
					i := slices.IndexFunc(got.Candidates, func(c Candidate) bool { return c.PR.Number == 106 })
					if i < 0 || got.Candidates[i].Preview == nil || !slices.Equal(got.Candidates[i].Preview.Chromatic, []string{"https://landing.chromatic.com/", "https://www.chromatic.com/build?number=42"}) || got.Candidates[i].Preview.UI >= got.Candidates[0].Preview.UI {
						t.Fatalf("landing page evidence: %+v", got.Candidates)
					}
				}
				if tc.stories && !slices.Equal(got.Candidates[0].Preview.Stories, []string{"AiDesignerLayersPanel.stories.tsx"}) {
					t.Fatalf("unexpected story filename evidence: %+v", got.Candidates[0].Preview)
				}
			} else if len(got.Previews) != 0 {
				t.Fatalf("unresolved evidence must not publish a selected preview: %+v", got)
			}
		})
	}
}

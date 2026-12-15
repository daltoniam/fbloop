package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/daltoniam/fbloop/internal/config"
)

const previewLimit = 5
const previewScoreWindow = 8

var storybookLinkRequest = regexp.MustCompile(`(?i)\b(?:link\s+(?:to|for)\s+(?:the\s+)?(?:chromatic\s+)?(?:storybooks?|chromatic|previews?)\b|(?:storybooks?|chromatic|previews?)\s+(?:link|url)s?\b|where\s+(?:is|are)\s+(?:the\s+)?(?:storybooks?|chromatic\s+previews?)\b)`)

func (q Query) WantsPreview() bool {
	return storybookLinkRequest.MatchString(q.Question)
}

type PreviewEvidence struct {
	Chromatic []string `json:"chromatic,omitempty"`
	Hosts     []string `json:"hosts,omitempty"`
	UI        int      `json:"ui_score,omitempty"`
	Stories   []string `json:"matching_stories,omitempty"`
}

type runner func(context.Context, string, string, ...string) ([]byte, error)

func (f Finder) loadPreview(ctx context.Context, run runner, c *Candidate, out *Result) bool {
	root := ""
	for _, repo := range f.Repos {
		if repo.Name == c.Repo {
			root = filepath.Clean(config.ExpandHome(repo.Path))
			break
		}
	}
	prURL, _ := url.Parse(c.PR.URL)
	remote := strings.Split(strings.TrimPrefix(prURL.Path, "/"), "/pull/")[0]
	data, err := run(ctx, root, "gh", "pr", "view", strconv.Itoa(c.PR.Number), "--repo", "github.com/"+remote, "--json", "body,comments,statusCheckRollup,files")
	var evidence PreviewEvidence
	if err == nil {
		evidence.Chromatic, evidence.Hosts, err = chromaticLinks(data)
		if err == nil {
			c.stories, err = changedStories(data)
		}
	}
	if err != nil {
		out.Status = Incomplete
		out.Errors = append(out.Errors, fmt.Sprintf("%s: read PR #%d links: %v", c.Repo, c.PR.Number, err))
		return false
	}
	c.Preview = &evidence
	return true
}

func (f Finder) resolvePreview(ctx context.Context, run runner, q Query, out *Result) bool {
	top := 0
	for _, c := range out.Candidates {
		if c.PR != nil && c.strong {
			top = c.Score
			break
		}
	}
	if top == 0 {
		return false
	}
	searched := 0
	winner, bestUI := -1, -1
	tied := false
	for i := range out.Candidates {
		c := &out.Candidates[i]
		if c.PR == nil || !c.strong || top-c.Score > previewScoreWindow {
			continue
		}
		if searched == previewLimit {
			break
		}
		searched++
		if !f.loadPreview(ctx, run, c, out) {
			continue
		}
		c.Preview.Stories = matchingStories(q.Question, c.stories)
		c.Preview.UI = previewUI(q.Question, c.PR.Title, c.Preview.Chromatic, c.Preview.Stories)
		if len(c.Preview.Hosts) == 0 {
			continue
		}
		if c.Preview.UI > bestUI {
			winner, bestUI, tied = i, c.Preview.UI, false
		} else if c.Preview.UI == bestUI {
			tied = true
		}
	}
	if out.Status == Incomplete {
		return true
	}
	if tied || winner < 0 || len(out.Candidates[winner].Preview.Hosts) != 1 {
		out.Status = Ambiguous
		return true
	}
	best := out.Candidates[winner]
	copy(out.Candidates[1:winner+1], out.Candidates[:winner])
	out.Candidates[0] = best
	out.Status, out.Chromatic, out.Previews = Match, best.Preview.Chromatic, best.Preview.Hosts
	return true
}

func previewUI(question, title string, links, stories []string) int {
	ui := 0
	titleWords := words(title)
	for _, word := range titleWords {
		switch word {
		case "ui", "storybook", "stories", "components", "component", "tab", "tabs":
			ui = max(ui, 2)
		case "screen", "screens", "page", "pages", "dialog", "form":
			ui = max(ui, 1)
		}
	}
	if ui == 2 && slices.Contains(titleWords, "settings") {
		ui = 3
	}
	if len(stories) != 0 {
		ui = 5
	}
	for _, link := range links {
		u, err := url.Parse(link)
		if err != nil || !previewHost(strings.ToLower(u.Hostname())) {
			continue
		}
		story := u.Query().Get("path")
		if !strings.HasPrefix(story, "/story/") {
			continue
		}
		ui = max(ui, 4)
		storyWords := words(strings.TrimPrefix(story, "/story/"))
		for _, word := range words(question) {
			if useful(word) && slices.Contains(storyWords, word) {
				return 6
			}
		}
	}
	return ui
}

func changedStories(data []byte) ([]string, error) {
	var detail struct {
		Files []struct{ Path string }
	}
	if err := json.Unmarshal(data, &detail); err != nil {
		return nil, err
	}
	var out []string
	for _, file := range detail.Files {
		base := filepath.Base(file.Path)
		if _, suffix, ok := strings.Cut(strings.ToLower(base), ".stories."); ok && slices.Contains([]string{"ts", "tsx", "js", "jsx", "mdx", "vue", "svelte"}, suffix) {
			out = append(out, base)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

var quotedTopic = regexp.MustCompile(`‘([^’]+)’|“([^”]+)”|'([^']+)'|"([^"]+)"`)

func matchingStories(question string, stories []string) []string {
	if head, _, ok := strings.Cut(question, "?"); ok {
		question = head
	}
	var topics []string
	for _, match := range quotedTopic.FindAllStringSubmatch(question, -1) {
		topics = append(topics, words(strings.Join(match[1:], " "))...)
	}
	if len(topics) == 0 {
		return nil
	}
	var out []string
	for _, base := range stories {
		stem, _, _ := strings.Cut(base, ".")
		var split strings.Builder
		var prev rune
		for _, r := range stem {
			if unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsDigit(prev)) {
				split.WriteByte(' ')
			}
			split.WriteRune(r)
			prev = r
		}
		storyWords := words(split.String())
		if slices.ContainsFunc(topics, func(w string) bool { return useful(w) && slices.Contains(storyWords, w) }) {
			out = append(out, base)
		}
	}
	return out
}

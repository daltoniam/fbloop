package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/daltoniam/fbloop/internal/config"
)

type Query struct {
	Context  string `json:"context,omitempty"`
	Question string `json:"question"`
}

type Worktree struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
}

type PullRequest struct {
	Number            int    `json:"number"`
	Title             string `json:"title"`
	URL               string `json:"url"`
	State             string `json:"state"`
	HeadRefName       string `json:"headRefName"`
	IsCrossRepository bool   `json:"isCrossRepository"`
}

type Candidate struct {
	Repo      string           `json:"repo"`
	PR        *PullRequest     `json:"pr,omitempty"`
	Worktrees []Worktree       `json:"worktrees,omitempty"`
	Score     int              `json:"score"`
	Preview   *PreviewEvidence `json:"preview_evidence,omitempty"`
	explicit  bool
	strong    bool
	stories   []string
}

type Result struct {
	Status     string      `json:"status"`
	Candidates []Candidate `json:"candidates,omitempty"`
	Chromatic  []string    `json:"chromatic,omitempty"`
	Previews   []string    `json:"previews,omitempty"`
	Errors     []string    `json:"errors,omitempty"`
}

const (
	None       = "none"
	Match      = "match"
	Ambiguous  = "ambiguous"
	Incomplete = "incomplete"
	prFields   = "number,title,url,state,headRefName,isCrossRepository"
)

type Finder struct {
	Repos []config.DiscoveryRepo
	run   func(context.Context, string, string, ...string) ([]byte, error)
	now   func() time.Time
}

func command(ctx context.Context, root, executable string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = root
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") || key == "GH_HOST" || key == "GH_REPO" {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1", "GH_PAGER=cat")
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, err
}

func (f Finder) Find(ctx context.Context, q Query) (out Result) {
	run := f.run
	if run == nil {
		run = command
	}
	now := time.Now
	if f.now != nil {
		now = f.now
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	out = Result{Status: None}
	seen := map[string]bool{}
	lookups := map[string][]byte{}
	explicit := references(q, len(f.Repos) == 1)
	for _, repo := range f.Repos {
		if ctx.Err() != nil {
			out.Errors = append(out.Errors, ctx.Err().Error())
			break
		}
		root := filepath.Clean(config.ExpandHome(repo.Path))
		issue := func(operation string, err error) {
			out.Errors = append(out.Errors, fmt.Sprintf("%s: %s: %v", repo.Name, operation, err))
		}
		if !filepath.IsAbs(root) {
			issue("repository root", errors.New("path must be absolute"))
			continue
		}
		prefix, err := run(ctx, root, "git", "rev-parse", "--show-prefix")
		if err != nil || strings.TrimSpace(string(prefix)) != "" {
			if err == nil {
				err = errors.New("path is not a repository root")
			}
			issue("repository root", err)
			continue
		}
		metadata, err := run(ctx, root, "git", "worktree", "list", "--porcelain", "-z")
		if err != nil {
			issue("list worktrees", err)
		}
		worktrees := parseWorktrees(metadata)
		origin, err := run(ctx, root, "git", "config", "--local", "--get", "remote.origin.url")
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				issue("read origin URL", err)
			}
		}
		remote := githubRepo(string(origin))
		prs := map[int]PullRequest{}
		if err == nil && remote != "" {
			gh := func(args ...string) ([]byte, error) {
				key := strings.ToLower(remote) + "\x00" + strings.Join(args, "\x00")
				if data, ok := lookups[key]; ok {
					return data, nil
				}
				data, err := run(ctx, root, "gh", append(args, "--repo", "github.com/"+remote)...)
				if err == nil {
					lookups[key] = data
				}
				return data, err
			}
			list := func(state, limit, search string) {
				args := []string{"pr", "list", "--state", state, "--limit", limit, "--json", prFields}
				if search != "" {
					args = append(args, "--search", search)
				}
				data, err := gh(args...)
				var items []PullRequest
				if err == nil {
					err = json.Unmarshal(data, &items)
				}
				if err != nil {
					issue("list GitHub PRs", err)
				}
				for _, pr := range items {
					if validPR(pr, remote) {
						prs[pr.Number] = pr
					}
				}
			}
			if len(explicit) == 0 {
				list("open", "100", "")
				list("all", "100", "updated:>="+now().UTC().AddDate(0, 0, -90).Format("2006-01-02")+" sort:updated-desc")
				for _, search := range titleSearches(q) {
					list("all", "25", search)
				}
			} else {
				for _, ref := range explicit {
					if ref.repo != "" && !strings.EqualFold(ref.repo, remote) {
						continue
					}
					data, err := gh("pr", "view", strconv.Itoa(ref.number), "--json", prFields)
					var pr PullRequest
					if err == nil {
						err = json.Unmarshal(data, &pr)
					}
					if err != nil {
						issue("view explicitly referenced PR", err)
					} else if pr.Number == ref.number && validPR(pr, remote) {
						prs[pr.Number] = pr
					}
				}
			}
		}
		attached := map[string]bool{}
		for _, pr := range prs {
			c := Candidate{Repo: repo.Name, PR: &pr}
			c.Score, c.strong = relevance(q, pr.Title+" "+pr.HeadRefName)
			if !pr.IsCrossRepository {
				for _, w := range worktrees {
					if w.Branch == pr.HeadRefName {
						attached[w.Path] = true
						c.Worktrees = append(c.Worktrees, w)
						if score, strong := relevance(q, w.Branch+" "+filepath.Base(w.Path)); score > c.Score {
							c.Score, c.strong = score, strong
						}
					}
				}
			}
			c.explicit = len(explicit) != 0
			if c.explicit {
				c.Score, c.strong = 1000, true
			}
			if c.Score > 0 {
				out.Candidates = append(out.Candidates, c)
			}
		}
		if len(explicit) == 0 {
			for _, w := range worktrees {
				if attached[w.Path] {
					continue
				}
				if score, strong := relevance(q, w.Branch+" "+filepath.Base(w.Path)); score > 0 {
					out.Candidates = append(out.Candidates, Candidate{Repo: repo.Name, Worktrees: []Worktree{w}, Score: score, strong: strong})
				}
			}
		}
	}
	slices.SortFunc(out.Candidates, func(a, b Candidate) int {
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		if keyOrder := strings.Compare(candidateKey(a), candidateKey(b)); keyOrder != 0 {
			return keyOrder
		}
		return strings.Compare(a.Repo, b.Repo)
	})
	out.Candidates = slices.DeleteFunc(out.Candidates, func(c Candidate) bool {
		key := candidateKey(c)
		duplicate := seen[key]
		seen[key] = true
		return duplicate
	})
	defer func() {
		if len(out.Candidates) > 5 {
			out.Candidates = out.Candidates[:5]
		}
	}()
	if len(out.Errors) != 0 {
		out.Status = Incomplete
		return out
	}
	if len(out.Candidates) == 0 {
		return out
	}
	if len(explicit) == 0 && q.WantsPreview() && f.resolvePreview(ctx, run, q, &out) {
		return out
	}
	best := &out.Candidates[0]
	if !best.strong || (len(explicit) > 1) || (!best.explicit && len(out.Candidates) > 1 && best.Score-out.Candidates[1].Score < 4) {
		out.Status = Ambiguous
		return out
	}
	out.Status = Match
	if best.PR != nil {
		if f.loadPreview(ctx, run, best, &out) {
			out.Chromatic, out.Previews = best.Preview.Chromatic, best.Preview.Hosts
		}
	}
	return out
}

func candidateKey(c Candidate) string {
	if c.PR != nil {
		return strings.ToLower(c.PR.URL)
	}
	return c.Worktrees[0].Path
}

func parseWorktrees(data []byte) []Worktree {
	var out []Worktree
	var w Worktree
	skip := false
	for _, field := range strings.Split(string(data), "\x00") {
		key, value, _ := strings.Cut(field, " ")
		switch key {
		case "worktree":
			w.Path = value
		case "branch":
			w.Branch, _ = strings.CutPrefix(value, "refs/heads/")
		case "bare", "detached", "prunable":
			skip = true
		case "":
			if !skip && w.Branch != "" && filepath.IsAbs(w.Path) {
				out = append(out, w)
			}
			w, skip = Worktree{}, false
		}
	}
	return out
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func githubRepo(origin string) string {
	origin = strings.TrimSpace(origin)
	var path string
	if rest, ok := strings.CutPrefix(origin, "git@github.com:"); ok {
		path = rest
	} else if u, err := url.Parse(origin); err == nil && (u.Scheme == "https" || u.Scheme == "ssh") && strings.EqualFold(u.Host, "github.com") {
		path = strings.TrimPrefix(u.Path, "/")
	}
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	if !repoPattern.MatchString(path) {
		return ""
	}
	for _, part := range strings.Split(path, "/") {
		if part == "." || part == ".." || strings.HasPrefix(part, "-") {
			return ""
		}
	}
	return path
}

func validPR(pr PullRequest, repo string) bool {
	return pr.Number > 0 && strings.EqualFold(pr.URL, fmt.Sprintf("https://github.com/%s/pull/%d", repo, pr.Number))
}

var (
	prURLPattern    = regexp.MustCompile(`(?i)https://github\.com/([a-z0-9_.-]+/[a-z0-9_.-]+)/pull/([0-9]+)\b`)
	prNumberPattern = regexp.MustCompile(`(?i)(?:\bPR\s*#?\s*|(?:^|\s)#)([0-9]+)\b`)
)

type reference struct {
	repo   string
	number int
}

func references(q Query, allowBare bool) []reference {
	text := q.Question + "\n" + q.Context
	var out []reference
	for _, m := range prURLPattern.FindAllStringSubmatch(text, -1) {
		n, _ := strconv.Atoi(m[2])
		r := reference{strings.ToLower(m[1]), n}
		if n > 0 && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	if len(out) == 0 && allowBare {
		for _, m := range prNumberPattern.FindAllStringSubmatch(text, -1) {
			n, _ := strconv.Atoi(m[1])
			r := reference{number: n}
			if n > 0 && !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	return out
}

var stop = strings.Fields("a about added all an and are as at be both by can check chromatic could did do does each find flow flows for from get have how i in into is it its just link links me need of on or our please pr preview previews pull request settings share should show side so story stories storybook storybooks tab tabs that the their them there these they this to update us want was we were what when where which who will with work would you your")

func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return r > unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func useful(w string) bool {
	return len(w) >= 2 && len(w) <= 32 && w[0] >= 'a' && w[0] <= 'z' && !slices.Contains(stop, w)
}

func phrases(text string) []string {
	var out []string
	ws := words(text)
	for i := 1; i < len(ws); i++ {
		if useful(ws[i-1]) && useful(ws[i]) && ws[i-1] != ws[i] {
			p := ws[i-1] + " " + ws[i]
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

func titleSearches(q Query) []string {
	questionText := q.Question
	if head, _, ok := strings.Cut(questionText, "?"); ok && (Query{Question: head}).WantsPreview() {
		questionText = head
	}
	question, context := phrases(questionText), phrases(q.Context)
	var searches []string
	if len(question) > 0 && len(context) > 0 && question[len(question)-1] != context[0] {
		searches = append(searches, `in:title "`+question[len(question)-1]+`" "`+context[0]+`"`)
	}
	var out []string
	for _, text := range []string{questionText, q.Context} {
		ps := phrases(text)
		if len(ps) == 0 {
			continue
		}
		for _, p := range []string{ps[len(ps)-1], ps[0]} {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	for _, phrase := range out {
		searches = append(searches, `in:title "`+phrase+`"`)
	}
	return searches
}

func relevance(q Query, text string) (int, bool) {
	fields := words(text)
	joined := " " + strings.Join(fields, " ") + " "
	matched := map[string]bool{}
	score, question, pair := 0, false, false
	for i, input := range []string{q.Question, q.Context} {
		for _, w := range words(input) {
			if useful(w) && !matched[w] && slices.Contains(fields, w) {
				matched[w] = true
				score += 3 - i
				question = question || i == 0
			}
		}
		for _, p := range phrases(input) {
			if strings.Contains(joined, " "+p+" ") {
				score += 4 - i
				pair = true
			}
		}
	}
	return score, question && pair && score >= 10 && len(matched) >= 2
}

func previewHost(host string) bool {
	return host != "www.chromatic.com" && (strings.HasSuffix(host, ".chromatic.com") || strings.HasSuffix(host, ".chromaticqa.com") || strings.HasSuffix(host, ".chromatic-storybook.com"))
}

var httpsURL = regexp.MustCompile(`https://[^\s<>"'\x60\\]+`)

func chromaticLinks(data []byte) ([]string, []string, error) {
	var detail struct {
		Body              string
		Comments          []struct{ Body string }
		StatusCheckRollup []struct {
			DetailsURL string
			TargetURL  string
		}
	}
	if err := json.Unmarshal(data, &detail); err != nil {
		return nil, nil, err
	}
	texts := []string{detail.Body}
	for _, comment := range detail.Comments {
		texts = append(texts, comment.Body)
	}
	for _, check := range detail.StatusCheckRollup {
		texts = append(texts, check.DetailsURL, check.TargetURL)
	}
	var links, previews []string
	for _, text := range texts {
		for _, raw := range httpsURL.FindAllString(text, -1) {
			u, err := url.Parse(strings.TrimRight(raw, ").],;|:*_~!?}"))
			if err != nil || u.User != nil || u.Port() != "" {
				continue
			}
			host := strings.ToLower(u.Hostname())
			preview := false
			switch {
			case host == "www.chromatic.com" || host == "chromatic.com":
				if strings.HasPrefix(strings.ToLower(u.Path), "/integrations/") {
					continue
				}
			case previewHost(host):
				preview = true
			default:
				continue
			}
			if link := u.String(); !slices.Contains(links, link) {
				links = append(links, link)
			}
			if preview {
				origin := "https://" + host
				if !slices.Contains(previews, origin) {
					previews = append(previews, origin)
				}
			}
		}
	}
	slices.Sort(links)
	slices.Sort(previews)
	return links, previews, nil
}

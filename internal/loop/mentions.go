package loop

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/daltoniam/fbloop/internal/agent"
	"github.com/daltoniam/fbloop/internal/decide"
	"github.com/daltoniam/fbloop/internal/discovery"
	"github.com/daltoniam/fbloop/internal/notify"
	"github.com/daltoniam/fbloop/internal/slack"
	"github.com/daltoniam/fbloop/internal/state"
	"github.com/daltoniam/fbloop/internal/worktree"
)

const (
	mentionSearchCount = 50
	maxTargets         = 15
)

// mentionGroup is the unhandled mentions in one thread.
type mentionGroup struct {
	channelID string
	channel   string
	threadTS  string
	domain    string
	keys      []string
	first     string
}

// PollMentions finds new Slack messages that mention the owner outside any
// watched thread and hands each thread to handleMention.
func (l *Loop) PollMentions(ctx context.Context) error {
	l.init()
	team := l.Cfg.SlackTeamID
	me, err := l.identity(ctx, team)
	if err != nil {
		return fmt.Errorf("slack identity: %w", err)
	}
	s, err := l.Store.Load()
	if err != nil {
		return err
	}
	since := s.Mentions.Since
	if since == "" {
		since = fmt.Sprintf("%d.000000", l.Now().Add(-l.Cfg.LookbackDuration()).Unix())
		if !l.Cfg.DryRun {
			err := l.Store.Update(func(s *state.State) error {
				if s.Mentions.Since == "" {
					s.Mentions.Since = since
				}
				since = s.Mentions.Since
				return nil
			})
			if err != nil {
				return err
			}
		}
	}

	after := time.Unix(slack.TSUnix(since), 0).Add(-48 * time.Hour).Format("2006-01-02")
	queries := []string{"<@" + me.UserID + ">"}
	if l.Cfg.Mentions.IncludeDMs && me.User != "" {
		queries = append(queries, "to:@"+me.User)
	}
	groups := map[string]*mentionGroup{}
	var skipped []string
	for _, q := range queries {
		matches, err := l.Slack.Search(ctx, team, q+" after:"+after, mentionSearchCount)
		if err != nil {
			return fmt.Errorf("search mentions: %w", err)
		}
		for _, m := range matches {
			if m.ChannelID == "" || slack.CompareTS(m.TS, since) <= 0 {
				continue
			}
			key := state.MentionKey(m.ChannelID, m.TS)
			if s.Mentions.IsSeen(key) {
				continue
			}
			thread := m.ThreadTS()
			if l.skipMention(m, me.UserID) || s.FindThread(m.ChannelID, thread) != nil {
				skipped = append(skipped, key)
				continue
			}
			gk := m.ChannelID + ":" + thread
			g := groups[gk]
			if g == nil {
				g = &mentionGroup{channelID: m.ChannelID, channel: m.Channel, threadTS: thread, first: m.TS}
				if u, err := url.Parse(m.Permalink); err == nil {
					g.domain = u.Host
				}
				groups[gk] = g
			}
			if !slices.Contains(g.keys, key) {
				g.keys = append(g.keys, key)
			}
			if slack.CompareTS(m.TS, g.first) < 0 {
				g.first = m.TS
			}
		}
	}
	if len(skipped) > 0 {
		if err := l.markMentions(skipped...); err != nil {
			return err
		}
	}

	ordered := make([]*mentionGroup, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	sort.Slice(ordered, func(i, j int) bool { return slack.CompareTS(ordered[i].first, ordered[j].first) < 0 })
	for _, g := range ordered {
		l.spawn(ctx, "mention:"+g.channelID+":"+g.threadTS, func() {
			if err := l.handleMention(ctx, team, me, g); err != nil {
				l.Log.Error("handle mention", "channel", g.channelID, "thread", g.threadTS, "err", err)
				l.alertError(ctx, err)
			}
		}, true)
	}
	return nil
}

func (l *Loop) skipMention(m slack.Match, ownerID string) bool {
	return m.User == ownerID || m.IsBot() ||
		slices.Contains(l.Cfg.Mentions.IgnoreChannels, m.ChannelID) ||
		slices.Contains(l.Cfg.Mentions.IgnoreUsers, m.User)
}

func (l *Loop) markMentions(keys ...string) error {
	if l.Cfg.DryRun {
		return nil
	}
	return l.Store.Update(func(s *state.State) error {
		s.Mentions.MarkSeen(keys...)
		return nil
	})
}

func mentionRole(m slack.Message, ownerID string) string {
	switch {
	case m.User == ownerID:
		return "owner"
	case m.IsBot():
		return "bot"
	default:
		return "teammate"
	}
}

func mentionMessages(msgs []slack.Message, ownerID string) []decide.Message {
	out := make([]decide.Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, decide.Message{TS: m.TS, Author: m.User, Role: mentionRole(m, ownerID), Text: m.Text})
	}
	return out
}

// Targets lists the sessions a mention can be routed to, most recently
// active first, keyed by session ID, with the watch that represents each.
func Targets(s *state.State) ([]decide.Target, map[string]*state.Watch) {
	byKey := map[string]*state.Watch{}
	topics := map[string][]string{}
	for _, w := range s.Watches {
		if w.SessionID == "" {
			continue
		}
		if cur := byKey[w.SessionID]; cur == nil || w.LastActivity.After(cur.LastActivity) {
			byKey[w.SessionID] = w
		}
		for _, t := range []string{w.Note, w.Topic} {
			if t != "" && !slices.Contains(topics[w.SessionID], t) {
				topics[w.SessionID] = append(topics[w.SessionID], t)
			}
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return byKey[keys[i]].LastActivity.After(byKey[keys[j]].LastActivity) })
	if len(keys) > maxTargets {
		keys = keys[:maxTargets]
	}
	out := make([]decide.Target, 0, len(keys))
	for _, k := range keys {
		w := byKey[k]
		var b strings.Builder
		fmt.Fprintf(&b, "Worktree %s", filepath.Base(w.Worktree))
		if w.Branch != "" {
			fmt.Fprintf(&b, " on branch %s", w.Branch)
		}
		if w.Repo != "" {
			fmt.Fprintf(&b, " (repo %s)", w.Repo)
		}
		b.WriteString(".")
		ts := topics[k]
		if len(ts) > 3 {
			ts = ts[len(ts)-3:]
		}
		for _, t := range ts {
			fmt.Fprintf(&b, " %s", clip(t, 200))
		}
		out = append(out, decide.Target{Key: k, Description: b.String()})
	}
	return out, byKey
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// handleMention routes one thread's new mentions and acts on the result.
// Returning nil without marking the mentions seen retries them next poll.
func (l *Loop) handleMention(ctx context.Context, team string, me slack.Identity, g *mentionGroup) error {
	log := l.Log.With("channel", g.channelID, "thread", g.threadTS)
	now := l.Now()
	msgs, err := l.Slack.Thread(ctx, team, g.channelID, g.threadTS)
	if err != nil {
		return fmt.Errorf("read thread: %w", err)
	}
	var parent slack.Message
	var earlier, pending []slack.Message
	ownerReplied := false
	for _, m := range msgs {
		isParent := m.IsParent || m.TS == g.threadTS
		if isParent {
			parent = m
		}
		if slack.CompareTS(m.TS, g.first) < 0 {
			if !isParent {
				earlier = append(earlier, m)
			}
			continue
		}
		switch {
		case m.User == me.UserID:
			ownerReplied = true
			pending = nil
		case !m.IsBot():
			pending = append(pending, m)
		}
	}
	if len(pending) == 0 {
		log.Info("mention needs no routing", "owner_replied", ownerReplied)
		return l.markMentions(g.keys...)
	}
	if len(earlier) > maxEarlier {
		earlier = earlier[len(earlier)-maxEarlier:]
	}

	s, err := l.Store.Load()
	if err != nil {
		return err
	}
	if s.FindThread(g.channelID, g.threadTS) != nil {
		return l.markMentions(g.keys...)
	}
	targets, byKey := Targets(s)
	repos := make([]decide.RepoOption, 0, len(l.Cfg.Repos))
	for _, r := range l.Cfg.Repos {
		repos = append(repos, decide.RepoOption{Name: r.Name, Description: r.Description})
	}
	if parent.TS == "" {
		parent = pending[0]
	}
	req := decide.MentionRequest{
		Channel: g.channel,
		Parent:  mentionMessages([]slack.Message{parent}, me.UserID)[0],
		Earlier: mentionMessages(earlier, me.UserID),
		New:     mentionMessages(pending, me.UserID),
		Targets: targets,
		Repos:   repos,
	}
	res, err := l.Decider.DecideMention(ctx, req, decide.Thresholds(l.Cfg.Thresholds))
	if err != nil {
		return fmt.Errorf("route mention: %w", err)
	}

	domain := g.domain
	if domain == "" {
		if u, err := url.Parse(me.URL); err == nil {
			domain = u.Host
		}
	}
	link := slack.Permalink(domain, g.channelID, pending[0].TS, g.threadTS)
	target := byKey[res.Target]
	if res.Action == decide.ActionAgent && target == nil {
		res.Action = decide.ActionOwner
		res.Reason = "the router picked a session fbloop does not know"
	}
	var found *discovery.Result
	var reply string
	if target == nil && res.Kind == decide.KindAnswer && res.UnmatchedAnswer && l.Finder != nil && len(l.Cfg.DiscoveryRepos) > 0 {
		var contextText, questions []string
		contextText = append(contextText, req.Parent.Text)
		for _, m := range req.Earlier {
			contextText = append(contextText, m.Text)
		}
		for _, m := range req.New {
			questions = append(questions, m.Text)
		}
		query := discovery.Query{Context: strings.Join(contextText, "\n"), Question: strings.Join(questions, "\n")}
		evidence := l.Finder.Find(ctx, query)
		found = &evidence
		res.Action, res.Repo = decide.ActionOwner, ""
		res.Reason = discoveryHandoff(evidence)
		if len(req.New) == 1 && l.Replier != nil {
			reply = discoveryReply(query, evidence)
			if reply != "" {
				res.Action = decide.ActionLinks
				res.Reason = "found verified metadata for a link request"
			}
		}
		log.Info("mention discovery", "evidence", evidence)
	}
	repo, repoOK := l.Cfg.Repo(res.Repo)
	if res.Action == decide.ActionNew && (!repoOK || l.Worktrees == nil) {
		res.Action = decide.ActionOwner
		res.Reason = "new work in an unknown repo " + res.Repo
	}

	log.Info("routed mention", "action", res.Action, "kind", res.Kind, "confidence", res.Confidence,
		"target", res.Target, "repo", res.Repo, "target_confidence", res.TargetConfidence,
		"risk", res.Risk, "clarity", res.Clarity, "urgency", res.UrgencyLabel(), "reason", res.Reason)
	if l.Cfg.DryRun {
		return nil
	}
	if l.Cfg.Shadow {
		entry := ShadowEntry{
			Time:      now,
			Source:    "mention",
			Channel:   g.channelID,
			ThreadTS:  g.threadTS,
			Link:      link,
			Replies:   req.New,
			Result:    res,
			Discovery: found,
			Reply:     reply,
		}
		switch res.Action {
		case decide.ActionAgent:
			entry.Watch, entry.Worktree, entry.Session = target.ID, target.Worktree, target.SessionID
			entry.Prompt = BuildMentionPrompt(g.channelID, g.threadTS, team, pending, me.UserID, res, link)
		case decide.ActionNew:
			entry.Repo = repo.Name
			entry.Prompt = BuildNewWorkPrompt(worktree.Created{Dir: "<new worktree>", Branch: "fbloop/<new>", Base: repo.Base}, repo.Name, g.channelID, g.threadTS, team, pending, me.UserID, res, link)
		}
		if err := l.journal(entry); err != nil {
			log.Warn("write shadow journal", "err", err)
		}
		log.Info("shadow: would have", "action", res.Action)
		return l.markMentions(g.keys...)
	}

	switch res.Action {
	case decide.ActionIgnore:
		return l.markMentions(g.keys...)
	case decide.ActionOwner:
		l.Alert.Send(ctx, notify.Alert{
			Title:    "Mention needs you",
			Message:  fmt.Sprintf("%s (%s urgency): %s", res.Reason, res.UrgencyLabel(), snippet(pending)),
			Link:     link,
			Reminder: true,
		})
		return l.markMentions(g.keys...)
	case decide.ActionLinks:
		if err := l.Replier.Reply(ctx, team, g.channelID, g.threadTS, reply); err != nil {
			return fmt.Errorf("reply with discovery links: %w", err)
		}
		return l.markMentions(g.keys...)
	case decide.ActionAgent:
		return l.mentionToSession(ctx, team, me, g, target, pending, parent, res, link)
	case decide.ActionNew:
		return l.mentionToNewWork(ctx, team, me, g, repo.Name, pending, parent, res, link)
	}
	return nil
}

func (l *Loop) mentionToSession(ctx context.Context, team string, me slack.Identity, g *mentionGroup, target *state.Watch, pending []slack.Message, parent slack.Message, res decide.Result, link string) error {
	log := l.Log.With("channel", g.channelID, "thread", g.threadTS, "session", target.SessionID)
	if !l.claimSession(target.SessionID) {
		log.Info("session already running, deferring mention")
		return nil
	}
	defer l.releaseSession(target.SessionID)
	if busy, why := l.sessionBusy(ctx, target); busy {
		log.Info("session in use, deferring mention", "reason", why)
		return nil
	}
	now := l.Now()
	prompt := BuildMentionPrompt(g.channelID, g.threadTS, team, pending, me.UserID, res, link)
	logPath := filepath.Join(l.LogDir, "mentions", g.channelID+"-"+g.threadTS, now.Format("20060102-150405")+".log")
	log.Info("resuming crush session for mention", "log", logPath)
	run := l.Agent.Resume(ctx, target.SessionID, target.Worktree, prompt, logPath, l.Cfg.RunTimeoutDuration())
	run.SessionID = target.SessionID
	resume := fmt.Sprintf("crush --cwd %s --session %s", shellQuote(target.Worktree), target.SessionID)
	return l.finishMentionRun(ctx, team, me, g, run, pending, parent, res, link, resume, state.Watch{
		Worktree: target.Worktree,
		Repo:     target.Repo,
		Branch:   target.Branch,
		Note:     target.Note,
	})
}

func (l *Loop) mentionToNewWork(ctx context.Context, team string, me slack.Identity, g *mentionGroup, repoName string, pending []slack.Message, parent slack.Message, res decide.Result, link string) error {
	log := l.Log.With("channel", g.channelID, "thread", g.threadTS, "repo", repoName)
	repo, _ := l.Cfg.Repo(repoName)
	created, err := l.Worktrees.Create(ctx, repo, pending[0].Text)
	if err != nil {
		log.Error("create worktree", "err", err)
		l.Alert.Send(ctx, notify.Alert{
			Title:    "Mention needs you",
			Message:  fmt.Sprintf("%s, but creating a worktree in %s failed: %v", res.Reason, repo.Name, err),
			Link:     link,
			Reminder: true,
		})
		return l.markMentions(g.keys...)
	}
	now := l.Now()
	prompt := BuildNewWorkPrompt(created, repo.Name, g.channelID, g.threadTS, team, pending, me.UserID, res, link)
	logPath := filepath.Join(l.LogDir, "mentions", g.channelID+"-"+g.threadTS, now.Format("20060102-150405")+".log")
	log.Info("starting crush session for new work", "worktree", created.Dir, "branch", created.Branch, "log", logPath)
	run := l.Agent.Start(ctx, created.Dir, prompt, logPath, l.Cfg.RunTimeoutDuration())
	if run.SessionID == "" {
		_, summary := runOutcome(run, l.Cfg.RunTimeout, "Crush did not start a session")
		l.Alert.Send(ctx, notify.Alert{
			Title:    "Agent needs you",
			Message:  fmt.Sprintf("Could not start new work in %s: %s. Log: %s", created.Dir, summary, run.LogPath),
			Link:     link,
			Reminder: true,
		})
		return l.markMentions(g.keys...)
	}
	resume := fmt.Sprintf("crush --cwd %s --session %s", shellQuote(created.Dir), run.SessionID)
	return l.finishMentionRun(ctx, team, me, g, run, pending, parent, res, link, resume, state.Watch{
		Worktree: created.Dir,
		Repo:     repo.Name,
		Branch:   created.Branch,
		Note:     "New work from Slack: " + clip(pending[0].Text, 160),
	})
}

// finishMentionRun records a mention-triggered run: it registers (or updates)
// a watch on the thread so follow-ups reach the same session, and alerts the
// owner.
func (l *Loop) finishMentionRun(ctx context.Context, team string, me slack.Identity, g *mentionGroup, run agent.RunResult, pending []slack.Message, parent slack.Message, res decide.Result, link, resume string, tmpl state.Watch) error {
	now := l.Now()
	agentTS := l.agentPosts(ctx, team, g.channelID, g.threadTS, me.UserID, run)
	var baseline time.Time
	if meta, err := l.Agent.Session(ctx, run.SessionID, tmpl.Worktree); err == nil {
		baseline = meta.Modified
	}
	outcome, summary := runOutcome(run, l.Cfg.RunTimeout, "handled "+string(res.Kind))
	var id string
	err := l.Store.Update(func(s *state.State) error {
		s.Mentions.MarkSeen(g.keys...)
		w := s.FindThread(g.channelID, g.threadTS)
		if w == nil {
			w = &state.Watch{ID: state.NewID(), Created: now, ChannelID: g.channelID, ThreadTS: g.threadTS, TeamID: team, LastTS: g.threadTS}
			s.Watches = append(s.Watches, w)
		}
		w.Permalink = slack.Permalink(g.domain, g.channelID, g.threadTS, "")
		w.Worktree = tmpl.Worktree
		w.SessionID = run.SessionID
		w.Repo = tmpl.Repo
		w.Branch = tmpl.Branch
		if w.Note == "" {
			w.Note = tmpl.Note
		}
		w.Topic = clip(parent.Text, 300)
		if newest := newestOf(pending); slack.CompareTS(newest, w.LastTS) > 0 {
			w.LastTS = newest
		}
		w.AddAgentTS(agentTS...)
		w.LastActivity = now
		w.LastRun = &state.Run{Started: run.Started, Finished: run.Finished, Outcome: outcome, Summary: summary, LogPath: run.LogPath}
		id = w.ID
		return nil
	})
	l.refreshBaseline(run.SessionID, baseline)
	l.Log.Info("mention run finished", "watch", id, "outcome", outcome, "summary", summary, "agent_posts", len(agentTS))
	if outcome == "done" && res.Action == decide.ActionNew {
		l.Alert.Send(ctx, notify.Alert{
			Title:   "Agent started new work",
			Message: fmt.Sprintf("%s (%s on %s)", summary, filepath.Base(tmpl.Worktree), tmpl.Branch),
			Link:    link,
			Resume:  resume,
		})
	} else {
		l.runAlert(ctx, outcome, summary, run.LogPath, link, resume)
	}
	return err
}

// BuildMentionPrompt is sent into an existing session when a mention
// elsewhere in Slack is about its work.
func BuildMentionPrompt(channelID, threadTS, teamID string, pending []slack.Message, ownerID string, res decide.Result, link string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[fbloop] Someone mentioned <@%s> in Slack about this work. fbloop routed it to this session and now watches the thread for follow-ups; do not run `fbloop watch` for it.\n\n", ownerID)
	writeThread(&b, link, channelID, threadTS, teamID, res, pending)
	writeRules(&b, ownerID)
	return b.String()
}

// BuildNewWorkPrompt starts a new session for a mention that matches no
// existing work.
func BuildNewWorkPrompt(wt worktree.Created, repo, channelID, threadTS, teamID string, pending []slack.Message, ownerID string, res decide.Result, link string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[fbloop] Someone mentioned <@%s> in Slack with a request that matches none of their in-progress work, so fbloop started this session for it in a fresh worktree. fbloop now watches the thread for follow-ups; do not run `fbloop watch` for it.\n\n", ownerID)
	fmt.Fprintf(&b, "Worktree: %s\nRepo: %s\nBranch: %s (new", wt.Dir, repo, wt.Branch)
	if wt.Base != "" {
		fmt.Fprintf(&b, ", from %s", wt.Base)
	}
	b.WriteString(")\n")
	writeThread(&b, link, channelID, threadTS, teamID, res, pending)
	fmt.Fprintf(&b, `
This is new work:
- Install dependencies or run setup first if the project needs it.
- A question does not need code changes: investigate here and answer in the thread.
- A change: implement it on branch %[1]s, push it with `+"`git push -u origin %[1]s`"+`, and open a draft pull request (`+"`gh pr create --draft`"+`) when the repo is on GitHub. Put the pull request link in your thread update.
`, wt.Branch)
	writeRules(&b, ownerID)
	return b.String()
}

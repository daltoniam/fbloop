// Package loop is the fbloop poller: it reads watched threads and new
// mentions of the owner, routes them, resumes or starts the Crush session for
// the work, and alerts the owner.
package loop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/daltoniam/fbloop/internal/agent"
	"github.com/daltoniam/fbloop/internal/config"
	"github.com/daltoniam/fbloop/internal/decide"
	"github.com/daltoniam/fbloop/internal/discovery"
	"github.com/daltoniam/fbloop/internal/notify"
	"github.com/daltoniam/fbloop/internal/slack"
	"github.com/daltoniam/fbloop/internal/state"
	"github.com/daltoniam/fbloop/internal/worktree"
)

// Decider routes a batch of feedback.
type Decider interface {
	Decide(ctx context.Context, req decide.Request, th decide.Thresholds) (decide.Result, error)
	DecideMention(ctx context.Context, req decide.MentionRequest, th decide.Thresholds) (decide.Result, error)
}

// Agent resumes and starts Crush sessions.
type Agent interface {
	Session(ctx context.Context, id, cwd string) (agent.SessionMeta, error)
	Resume(ctx context.Context, sessionID, cwd, prompt, logPath string, timeout time.Duration) agent.RunResult
	Start(ctx context.Context, cwd, prompt, logPath string, timeout time.Duration) agent.RunResult
}

// Worktrees creates worktrees for new work.
type Worktrees interface {
	Create(ctx context.Context, repo config.Repo, name string) (worktree.Created, error)
}

// Alerter notifies the owner.
type Alerter interface {
	Send(ctx context.Context, a notify.Alert)
}

type MentionFinder interface {
	Find(context.Context, discovery.Query) discovery.Result
}

type MentionReplier interface {
	Reply(ctx context.Context, teamID, channelID, threadTS, text string) error
}

type Loop struct {
	Cfg     config.Config
	Store   *state.Store
	Slack   slack.API
	Decider Decider
	Agent   Agent
	Alert   Alerter
	// Worktrees creates worktrees when a mention needs new work.
	Worktrees Worktrees
	Finder    MentionFinder
	Replier   MentionReplier
	LogDir    string
	// ShadowFile is where shadow mode records what it would have done.
	ShadowFile string
	Log        *slog.Logger
	Now        func() time.Time

	mu       sync.Mutex
	running  map[string]bool
	sessions map[string]bool
	idCache  map[string]slack.Identity
	errAlert map[string]time.Time
	wg       sync.WaitGroup
	sem      chan struct{}
}

func (l *Loop) init() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running == nil {
		l.running = map[string]bool{}
		l.sessions = map[string]bool{}
		l.idCache = map[string]slack.Identity{}
		l.errAlert = map[string]time.Time{}
		l.sem = make(chan struct{}, l.Cfg.MaxParallel)
	}
	if l.Now == nil {
		l.Now = time.Now
	}
}

// Run polls until ctx is cancelled.
func (l *Loop) Run(ctx context.Context) error {
	l.init()
	interval := l.Cfg.PollIntervalDuration()
	l.Log.Info("fbloop running", "switchboard", l.Cfg.SwitchboardURL, "interval", interval, "dry_run", l.Cfg.DryRun, "shadow", l.Cfg.Shadow)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		l.Tick(ctx)
		select {
		case <-ctx.Done():
			l.wg.Wait()
			return nil
		case <-ticker.C:
		}
	}
}

// Once polls every watch a single time and waits for any runs to finish.
func (l *Loop) Once(ctx context.Context) {
	l.init()
	l.Tick(ctx)
	l.wg.Wait()
}

// Tick starts processing for every watch that is not already being handled.
func (l *Loop) Tick(ctx context.Context) {
	l.init()
	s, err := l.Store.Load()
	if err != nil {
		l.Log.Error("load state", "err", err)
		return
	}
	if l.Cfg.Mentions.Enabled {
		l.spawn(ctx, mentionsKey, func() {
			if err := l.PollMentions(ctx); err != nil {
				l.Log.Error("poll mentions", "err", err)
				l.alertError(ctx, err)
			}
		}, false)
	}
	for _, w := range s.Watches {
		if w.Paused {
			continue
		}
		watch := *w
		l.spawn(ctx, watch.ID, func() {
			if err := l.Process(ctx, &watch); err != nil && !errors.Is(err, state.ErrWatchGone) {
				l.Log.Error("process watch", "watch", watch.ID, "err", err)
				l.alertError(ctx, err)
			}
		}, true)
	}
}

const mentionsKey = "mentions"

// spawn runs fn in the background unless work under the same key is still
// running. With limit set, fn waits for one of the max_parallel slots.
func (l *Loop) spawn(ctx context.Context, key string, fn func(), limit bool) {
	l.mu.Lock()
	busy := l.running[key]
	if !busy {
		l.running[key] = true
	}
	l.mu.Unlock()
	if busy {
		return
	}
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer func() {
			l.mu.Lock()
			delete(l.running, key)
			l.mu.Unlock()
		}()
		if limit {
			select {
			case l.sem <- struct{}{}:
				defer func() { <-l.sem }()
			case <-ctx.Done():
				return
			}
		}
		fn()
	}()
}

// claimSession marks a Crush session as in use by fbloop so two watches or
// mentions never run it at the same time.
func (l *Loop) claimSession(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sessions[id] {
		return false
	}
	l.sessions[id] = true
	return true
}

func (l *Loop) releaseSession(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.sessions, id)
}

const errAlertEvery = time.Hour

// alertError tells the owner about a failing poll (for example exhausted
// OpenAI credits) at most once an hour per distinct error, so problems do not
// fail silently in the daemon log.
func (l *Loop) alertError(ctx context.Context, err error) {
	if l.Cfg.DryRun {
		return
	}
	key := err.Error()
	if len(key) > 120 {
		key = key[:120]
	}
	now := l.Now()
	l.mu.Lock()
	last, seen := l.errAlert[key]
	if seen && now.Sub(last) < errAlertEvery {
		l.mu.Unlock()
		return
	}
	l.errAlert[key] = now
	l.mu.Unlock()
	msg := err.Error()
	if r := []rune(msg); len(r) > 200 {
		msg = string(r[:200]) + "..."
	}
	l.Alert.Send(ctx, notify.Alert{Title: "fbloop is failing", Message: msg})
}

func (l *Loop) identity(ctx context.Context, teamID string) (slack.Identity, error) {
	l.mu.Lock()
	id, ok := l.idCache[teamID]
	l.mu.Unlock()
	if ok {
		return id, nil
	}
	id, err := l.Slack.Whoami(ctx, teamID)
	if err != nil {
		return slack.Identity{}, err
	}
	l.mu.Lock()
	l.idCache[teamID] = id
	l.mu.Unlock()
	return id, nil
}

func (l *Loop) teamFor(w *state.Watch) string {
	if w.TeamID != "" {
		return w.TeamID
	}
	return l.Cfg.SlackTeamID
}

// Batch is the classified view of a thread relative to a watch cursor.
type Batch struct {
	Parent  slack.Message
	Earlier []slack.Message
	New     []slack.Message
	// Pending are the new messages from other people after the owner's last
	// manual reply; these are what fbloop acts on.
	Pending []slack.Message
	// OwnerTookOver is set when the owner replied manually among the new
	// messages.
	OwnerTookOver bool
	NewestTS      string
}

// Classify splits thread messages around the watch cursor.
func Classify(msgs []slack.Message, w *state.Watch, ownerID string) Batch {
	var b Batch
	for _, m := range msgs {
		if m.IsParent || m.TS == w.ThreadTS {
			b.Parent = m
			continue
		}
		if slack.CompareTS(m.TS, w.LastTS) <= 0 {
			b.Earlier = append(b.Earlier, m)
			continue
		}
		b.New = append(b.New, m)
		if b.NewestTS == "" || slack.CompareTS(m.TS, b.NewestTS) > 0 {
			b.NewestTS = m.TS
		}
	}
	for _, m := range b.New {
		switch {
		case m.User == ownerID && w.IsAgentTS(m.TS):
		case m.User == ownerID:
			b.OwnerTookOver = true
			b.Pending = nil
		default:
			b.Pending = append(b.Pending, m)
		}
	}
	return b
}

func role(m slack.Message, w *state.Watch, ownerID string) string {
	switch {
	case m.User == ownerID && w.IsAgentTS(m.TS):
		return "agent"
	case m.User == ownerID:
		return "owner"
	default:
		return "teammate"
	}
}

func toDecision(msgs []slack.Message, w *state.Watch, ownerID string) []decide.Message {
	out := make([]decide.Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, decide.Message{TS: m.TS, Author: m.User, Role: role(m, w, ownerID), Text: m.Text})
	}
	return out
}

const maxEarlier = 20

// Process handles one watch: read, route, act, and advance the cursor.
func (l *Loop) Process(ctx context.Context, w *state.Watch) error {
	l.init()
	log := l.Log.With("watch", w.ID, "worktree", w.Worktree)
	now := l.Now()

	if exp := l.Cfg.ExpireAfterDuration(); exp > 0 && !w.LastActivity.IsZero() && now.Sub(w.LastActivity) > exp {
		log.Info("watch expired, removing", "last_activity", w.LastActivity)
		return l.Store.Update(func(s *state.State) error {
			s.Remove(w.ID)
			return nil
		})
	}

	team := l.teamFor(w)
	me, err := l.identity(ctx, team)
	if err != nil {
		return fmt.Errorf("slack identity: %w", err)
	}
	msgs, err := l.Slack.Thread(ctx, team, w.ChannelID, w.ThreadTS)
	if err != nil {
		return fmt.Errorf("read thread: %w", err)
	}
	b := Classify(msgs, w, me.UserID)
	if len(b.New) == 0 {
		return nil
	}
	if len(b.Pending) == 0 {
		log.Info("no new feedback needing action", "new", len(b.New), "owner_took_over", b.OwnerTookOver)
		return l.advance(w.ID, b.NewestTS, nil)
	}

	if !l.claimSession(w.SessionID) {
		log.Info("session already running for other feedback, deferring")
		return nil
	}
	defer l.releaseSession(w.SessionID)

	if !l.Cfg.DryRun {
		if busy, why := l.sessionBusy(ctx, w); busy {
			log.Info("session in use, deferring", "reason", why)
			return nil
		}
	}

	earlier := b.Earlier
	if len(earlier) > maxEarlier {
		earlier = earlier[len(earlier)-maxEarlier:]
	}
	req := decide.Request{
		Parent:  toDecision([]slack.Message{b.Parent}, w, me.UserID)[0],
		Earlier: toDecision(earlier, w, me.UserID),
		New:     toDecision(b.Pending, w, me.UserID),
		Note:    w.Note,
	}
	th := l.Cfg.Thresholds
	res, err := l.Decider.Decide(ctx, req, decide.Thresholds(th))
	if err != nil {
		return fmt.Errorf("route feedback: %w", err)
	}
	log.Info("routed", "action", res.Action, "kind", res.Kind, "confidence", res.Confidence,
		"risk", res.Risk, "clarity", res.Clarity, "urgency", res.UrgencyLabel(), "reason", res.Reason)
	if l.Cfg.DryRun {
		return nil
	}

	domain := ""
	if t, err := slack.ParsePermalink(w.Permalink); err == nil {
		domain = t.Domain
	}
	first := b.Pending[0]
	link := slack.Permalink(domain, w.ChannelID, first.TS, w.ThreadTS)
	resume := fmt.Sprintf("crush --cwd %s --session %s", shellQuote(w.Worktree), w.SessionID)

	if l.Cfg.Shadow {
		entry := ShadowEntry{
			Time:     now,
			Watch:    w.ID,
			Worktree: w.Worktree,
			Session:  w.SessionID,
			Link:     link,
			Replies:  toDecision(b.Pending, w, me.UserID),
			Result:   res,
		}
		if res.Action == decide.ActionAgent {
			entry.Prompt = BuildPrompt(w, b.Pending, me.UserID, res, link)
		}
		if err := l.journal(entry); err != nil {
			log.Warn("write shadow journal", "err", err)
		}
		log.Info("shadow: would have", "action", res.Action)
		return l.advance(w.ID, b.NewestTS, func(w *state.Watch) {
			w.LastRun = &state.Run{Started: now, Finished: now, Outcome: "shadow_" + string(res.Action), Summary: res.Reason}
		})
	}

	switch res.Action {
	case decide.ActionIgnore:
		return l.advance(w.ID, b.NewestTS, nil)
	case decide.ActionOwner:
		l.Alert.Send(ctx, notify.Alert{
			Title:    "Feedback needs you",
			Message:  fmt.Sprintf("%s (%s urgency): %s", res.Reason, res.UrgencyLabel(), snippet(b.Pending)),
			Link:     link,
			Resume:   resume,
			Reminder: true,
		})
		return l.advance(w.ID, b.NewestTS, func(w *state.Watch) {
			w.LastRun = &state.Run{Started: now, Finished: now, Outcome: "sent_to_owner", Summary: res.Reason}
		})
	}

	prompt := BuildPrompt(w, b.Pending, me.UserID, res, link)
	logPath := filepath.Join(l.LogDir, w.ID, now.Format("20060102-150405")+".log")
	log.Info("resuming crush session", "session", w.SessionID, "log", logPath)
	run := l.Agent.Resume(ctx, w.SessionID, w.Worktree, prompt, logPath, l.Cfg.RunTimeoutDuration())

	agentTS := l.agentPosts(ctx, team, w.ChannelID, w.ThreadTS, me.UserID, run)
	var baseline time.Time
	if meta, err := l.Agent.Session(ctx, w.SessionID, w.Worktree); err == nil {
		baseline = meta.Modified
	}
	outcome, summary := runOutcome(run, l.Cfg.RunTimeout, "handled "+string(res.Kind))
	err = l.advance(w.ID, newestOf(b.Pending), func(w *state.Watch) {
		w.AddAgentTS(agentTS...)
		w.LastRun = &state.Run{Started: run.Started, Finished: run.Finished, Outcome: outcome, Summary: summary, LogPath: run.LogPath}
	})
	l.refreshBaseline(w.SessionID, baseline)
	log.Info("crush run finished", "outcome", outcome, "summary", summary, "agent_posts", len(agentTS))
	l.runAlert(ctx, outcome, summary, run.LogPath, link, resume)
	return err
}

func runOutcome(run agent.RunResult, timeout, fallback string) (outcome, summary string) {
	outcome, summary = "done", run.Done
	switch {
	case run.TimedOut:
		outcome, summary = "timed_out", "Crush run hit the "+timeout+" timeout"
	case run.ExitErr != nil:
		outcome, summary = "failed", "Crush run failed: "+run.ExitErr.Error()
	case run.NeedsOwner != "":
		outcome, summary = "needs_owner", run.NeedsOwner
	}
	if summary == "" {
		summary = fallback
	}
	return outcome, summary
}

func (l *Loop) runAlert(ctx context.Context, outcome, summary, logPath, link, resume string) {
	if outcome == "done" {
		if l.Cfg.NotifyOnAgentDone {
			l.Alert.Send(ctx, notify.Alert{Title: "Agent handled feedback", Message: summary, Link: link})
		}
		return
	}
	l.Alert.Send(ctx, notify.Alert{
		Title:    "Agent needs you",
		Message:  summary + ". Log: " + logPath,
		Link:     link,
		Resume:   resume,
		Reminder: true,
	})
}

// refreshBaseline records the session's modified time after an fbloop run
// on every watch that shares the session, so the run itself does not look
// like a human using it.
func (l *Loop) refreshBaseline(sessionID string, baseline time.Time) {
	if baseline.IsZero() {
		return
	}
	err := l.Store.Update(func(s *state.State) error {
		for _, w := range s.Watches {
			if w.SessionID == sessionID {
				w.SessionBaseline = baseline
			}
		}
		return nil
	})
	if err != nil {
		l.Log.Warn("refresh session baseline", "session", sessionID, "err", err)
	}
}

// agentPosts returns the owner-authored messages posted in the thread while
// the agent run was in progress.
func (l *Loop) agentPosts(ctx context.Context, team, channelID, threadTS, ownerID string, run agent.RunResult) []string {
	msgs, err := l.Slack.Thread(ctx, team, channelID, threadTS)
	if err != nil {
		l.Log.Warn("re-read thread after run", "channel", channelID, "thread", threadTS, "err", err)
		return nil
	}
	start := run.Started.Add(-2 * time.Second).Unix()
	end := run.Finished.Add(5 * time.Second).Unix()
	var out []string
	for _, m := range msgs {
		if m.User != ownerID || m.IsParent || m.TS == threadTS {
			continue
		}
		if sec := slack.TSUnix(m.TS); sec >= start && sec <= end {
			out = append(out, m.TS)
		}
	}
	return out
}

// sessionBusy reports whether someone used the Crush session since fbloop
// last touched it, within the busy window.
func (l *Loop) sessionBusy(ctx context.Context, w *state.Watch) (bool, string) {
	meta, err := l.Agent.Session(ctx, w.SessionID, w.Worktree)
	if err != nil {
		return false, ""
	}
	window := l.Cfg.BusyWindowDuration()
	if l.Now().Sub(meta.Modified) > window {
		return false, ""
	}
	if !w.SessionBaseline.IsZero() && !meta.Modified.After(w.SessionBaseline.Add(10*time.Second)) {
		return false, ""
	}
	return true, fmt.Sprintf("session modified %s ago", l.Now().Sub(meta.Modified).Round(time.Second))
}

func (l *Loop) advance(id, ts string, fn func(*state.Watch)) error {
	now := l.Now()
	return l.Store.UpdateWatch(id, func(w *state.Watch) {
		if ts != "" && slack.CompareTS(ts, w.LastTS) > 0 {
			w.LastTS = ts
		}
		w.LastActivity = now
		if fn != nil {
			fn(w)
		}
	})
}

func newestOf(msgs []slack.Message) string {
	var newest string
	for _, m := range msgs {
		if newest == "" || slack.CompareTS(m.TS, newest) > 0 {
			newest = m.TS
		}
	}
	return newest
}

func snippet(msgs []slack.Message) string {
	var parts []string
	for _, m := range msgs {
		parts = append(parts, strings.TrimSpace(m.Text))
	}
	s := strings.Join(parts, " / ")
	if r := []rune(s); len(r) > 180 {
		s = string(r[:180]) + "..."
	}
	return s
}

func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " '\"\\$`!*?;&|<>()[]{}~#") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// BuildPrompt is the message fbloop sends into the owning Crush session.
func BuildPrompt(w *state.Watch, pending []slack.Message, ownerID string, res decide.Result, link string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[fbloop] New feedback arrived in the Slack thread for this work.\n\n")
	writeThread(&b, link, w.ChannelID, w.ThreadTS, w.TeamID, res, pending)
	writeRules(&b, ownerID)
	return b.String()
}

func writeThread(b *strings.Builder, link, channelID, threadTS, teamID string, res decide.Result, pending []slack.Message) {
	fmt.Fprintf(b, "Thread: %s\nchannel_id: %s\nthread_ts: %s\n", link, channelID, threadTS)
	if teamID != "" {
		fmt.Fprintf(b, "team_id: %s\n", teamID)
	}
	fmt.Fprintf(b, "Routing: %s (confidence %.0f%%, urgency %s)\n\n", res.Reason, res.Confidence*100, res.UrgencyLabel())
	fmt.Fprintf(b, "New messages:\n")
	for _, m := range pending {
		fmt.Fprintf(b, "- <@%s> (ts %s): %s\n", m.User, m.TS, strings.TrimSpace(m.Text))
	}
}

func writeRules(b *strings.Builder, ownerID string) {
	fmt.Fprintf(b, `
How to handle it:
- Read the full thread with Switchboard (slack_get_thread) if you need more context. Use this project's skills and your own skills as usual, including the one for recording and posting update videos.
- A question: answer it as a reply in the thread (slack_send_message with channel_id and thread_ts above). Mention the person who asked.
- A change request: make the change in this worktree, run the project's checks, commit, and push the current branch only. Never force-push, never push to another branch, never merge. Then post an update in the thread (a new video when the change is visible).
- Reply only in this thread. Do not DM people or post anywhere else.
- If the request turns out to be ambiguous, risky, a product or design decision, or you cannot finish it, do not guess and do not reply in the thread. End your response with a line: FBLOOP_NEEDS_OWNER: <one sentence on what you need from %s>
- When finished, end your response with a line: FBLOOP_DONE: <one-line summary of what you did>
`, "<@"+ownerID+">")
}

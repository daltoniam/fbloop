package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daltoniam/fbloop/internal/agent"
	"github.com/daltoniam/fbloop/internal/config"
	"github.com/daltoniam/fbloop/internal/decide"
	"github.com/daltoniam/fbloop/internal/notify"
	"github.com/daltoniam/fbloop/internal/slack"
	"github.com/daltoniam/fbloop/internal/state"
	"github.com/daltoniam/fbloop/internal/worktree"
)

const owner = "UOWNER"

type fakeSlack struct {
	mu      sync.Mutex
	msgs    []slack.Message
	others  map[string][]slack.Message
	reminds []string
}

func (f *fakeSlack) Whoami(context.Context, string) (slack.Identity, error) {
	return slack.Identity{UserID: owner}, nil
}

func (f *fakeSlack) Thread(_ context.Context, _, channel, thread string) ([]slack.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if msgs, ok := f.others[channel+":"+thread]; ok {
		return append([]slack.Message(nil), msgs...), nil
	}
	return append([]slack.Message(nil), f.msgs...), nil
}

// Search returns every message that mentions the owner, like Slack search.
func (f *fakeSlack) Search(_ context.Context, _, _ string, _ int) ([]slack.Match, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []slack.Match
	add := func(channel, thread string, msgs []slack.Message) {
		for _, m := range msgs {
			if strings.Contains(m.Text, "<@"+owner+">") {
				out = append(out, slack.Match{Message: m, ChannelID: channel, Channel: "general", Permalink: slack.Permalink("acme.slack.com", channel, m.TS, thread)})
			}
		}
	}
	if len(f.msgs) > 0 {
		add("C1", f.msgs[0].TS, f.msgs)
	}
	for k, msgs := range f.others {
		channel, thread, _ := strings.Cut(k, ":")
		add(channel, thread, msgs)
	}
	return out, nil
}

// postTo posts in another channel; an empty thread starts a new one.
func (f *fakeSlack) postTo(channel, thread, user, text string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.others == nil {
		f.others = map[string][]slack.Message{}
	}
	ts := fmt.Sprintf("%d.%06d", time.Now().Unix(), 500000+len(f.others)*1000+len(f.others[channel+":"+thread]))
	m := slack.Message{TS: ts, User: user, Text: text}
	if thread == "" {
		thread = ts
		m.IsParent = true
	}
	f.others[channel+":"+thread] = append(f.others[channel+":"+thread], m)
	return ts
}

func (f *fakeSlack) Remind(_ context.Context, _, text, _ string) error {
	f.reminds = append(f.reminds, text)
	return nil
}

func (f *fakeSlack) post(user, text string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ts := fmt.Sprintf("%d.%06d", time.Now().Unix(), len(f.msgs))
	f.msgs = append(f.msgs, slack.Message{TS: ts, User: user, Text: text})
	return ts
}

type fakeDecider struct {
	res      decide.Result
	calls    []decide.Request
	mres     decide.Result
	mentions []decide.MentionRequest
}

func (f *fakeDecider) Decide(_ context.Context, req decide.Request, _ decide.Thresholds) (decide.Result, error) {
	f.calls = append(f.calls, req)
	return f.res, nil
}

func (f *fakeDecider) DecideMention(_ context.Context, req decide.MentionRequest, _ decide.Thresholds) (decide.Result, error) {
	f.mentions = append(f.mentions, req)
	return f.mres, nil
}

type fakeAgent struct {
	modified time.Time
	prompts  []string
	starts   []string
	run      func() agent.RunResult
}

func (f *fakeAgent) Session(context.Context, string, string) (agent.SessionMeta, error) {
	return agent.SessionMeta{ID: "sess1", Modified: f.modified}, nil
}

func (f *fakeAgent) Resume(_ context.Context, _, _, prompt, logPath string, _ time.Duration) agent.RunResult {
	f.prompts = append(f.prompts, prompt)
	r := f.run()
	r.LogPath = logPath
	return r
}

func (f *fakeAgent) Start(_ context.Context, cwd, prompt, logPath string, _ time.Duration) agent.RunResult {
	f.starts = append(f.starts, cwd)
	f.prompts = append(f.prompts, prompt)
	r := f.run()
	r.LogPath = logPath
	r.SessionID = "sess-new"
	return r
}

type fakeWorktrees struct{ created []string }

func (f *fakeWorktrees) Create(_ context.Context, repo config.Repo, name string) (worktree.Created, error) {
	f.created = append(f.created, name)
	return worktree.Created{Dir: "/tmp/" + repo.Name + "-worktrees/new", Branch: "fbloop/new", Base: "main"}, nil
}

type fakeAlert struct{ alerts []notify.Alert }

func (f *fakeAlert) Send(_ context.Context, a notify.Alert) { f.alerts = append(f.alerts, a) }

type harness struct {
	loop  *Loop
	slack *fakeSlack
	dec   *fakeDecider
	ag    *fakeAgent
	alert *fakeAlert
	wt    *fakeWorktrees
	store *state.Store
	watch string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	h := &harness{
		slack: &fakeSlack{},
		dec:   &fakeDecider{},
		ag:    &fakeAgent{modified: time.Now().Add(-time.Hour)},
		alert: &fakeAlert{},
		wt:    &fakeWorktrees{},
		store: state.NewStore(dir),
	}
	h.ag.run = func() agent.RunResult {
		start := time.Now()
		h.slack.post(owner, "Done, pushed a fix")
		return agent.RunResult{Started: start, Finished: time.Now(), Done: "made the button blue"}
	}
	parent := h.slack.post(owner, "Demo of the new export flow")
	h.slack.msgs[0].IsParent = true
	cfg := config.Default()
	h.loop = &Loop{
		Cfg:       cfg,
		Store:     h.store,
		Slack:     h.slack,
		Decider:   h.dec,
		Agent:     h.ag,
		Alert:     h.alert,
		Worktrees: h.wt,
		LogDir:    dir,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	h.watch = "w1"
	err := h.store.Update(func(s *state.State) error {
		s.Watches = append(s.Watches, &state.Watch{
			ID: h.watch, ChannelID: "C1", ThreadTS: parent, LastTS: parent,
			Permalink: "https://acme.slack.com/archives/C1/p" + strings.ReplaceAll(parent, ".", ""),
			Worktree:  "/tmp/wt", SessionID: "sess1", Created: time.Now(), LastActivity: time.Now(),
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) get(t *testing.T) *state.Watch {
	t.Helper()
	s, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return s.Find(h.watch)
}

func TestAgentHandlesFeedback(t *testing.T) {
	h := newHarness(t)
	h.dec.res = decide.Result{Action: decide.ActionAgent, Kind: decide.KindChange, Confidence: 0.9, Reason: "a change request"}
	fb := h.slack.post("UTEAM", "Can the button be blue?")

	h.loop.Once(context.Background())

	if len(h.ag.prompts) != 1 || !strings.Contains(h.ag.prompts[0], "Can the button be blue?") || !strings.Contains(h.ag.prompts[0], "thread_ts") {
		t.Fatalf("prompt: %v", h.ag.prompts)
	}
	w := h.get(t)
	if w.LastTS != fb {
		t.Fatalf("cursor %s, want %s", w.LastTS, fb)
	}
	if len(w.AgentTS) != 1 {
		t.Fatalf("agent post not recorded: %v", w.AgentTS)
	}
	if w.LastRun == nil || w.LastRun.Outcome != "done" {
		t.Fatalf("last run %+v", w.LastRun)
	}
	if len(h.alert.alerts) != 1 || h.alert.alerts[0].Reminder {
		t.Fatalf("expected one non-reminder done alert, got %+v", h.alert.alerts)
	}

	// The agent's own reply must not trigger another run.
	h.loop.Once(context.Background())
	if len(h.ag.prompts) != 1 || len(h.dec.calls) != 1 {
		t.Fatalf("agent reply re-triggered routing: prompts=%d decisions=%d", len(h.ag.prompts), len(h.dec.calls))
	}
}

func TestOwnerNotified(t *testing.T) {
	h := newHarness(t)
	h.dec.res = decide.Result{Action: decide.ActionOwner, Kind: decide.KindOwner, Reason: "needs your judgment"}
	h.slack.post("UTEAM", "Should we ship this to all customers?")

	h.loop.Once(context.Background())

	if len(h.ag.prompts) != 0 {
		t.Fatal("agent should not run")
	}
	if len(h.alert.alerts) != 1 || !h.alert.alerts[0].Reminder || !strings.Contains(h.alert.alerts[0].Resume, "--session sess1") {
		t.Fatalf("alert %+v", h.alert.alerts)
	}
	if h.get(t).LastRun.Outcome != "sent_to_owner" {
		t.Fatal("outcome not recorded")
	}
}

func TestAgentAsksForOwner(t *testing.T) {
	h := newHarness(t)
	h.dec.res = decide.Result{Action: decide.ActionAgent, Kind: decide.KindChange, Confidence: 0.9}
	h.ag.run = func() agent.RunResult {
		return agent.RunResult{Started: time.Now(), Finished: time.Now(), NeedsOwner: "which color?"}
	}
	h.slack.post("UTEAM", "change the color")
	h.loop.Once(context.Background())
	if len(h.alert.alerts) != 1 || !h.alert.alerts[0].Reminder || !strings.Contains(h.alert.alerts[0].Message, "which color?") {
		t.Fatalf("alert %+v", h.alert.alerts)
	}
}

func TestOwnerTakeover(t *testing.T) {
	h := newHarness(t)
	h.dec.res = decide.Result{Action: decide.ActionAgent, Kind: decide.KindAnswer, Confidence: 0.9}
	h.slack.post("UTEAM", "why is it slow?")
	last := h.slack.post(owner, "I'll look at this one myself")

	h.loop.Once(context.Background())

	if len(h.dec.calls) != 0 || len(h.ag.prompts) != 0 {
		t.Fatal("should not route after owner replied")
	}
	if h.get(t).LastTS != last {
		t.Fatal("cursor should advance past the takeover")
	}

	h.slack.post("UTEAM", "thanks! also, can you add a CSV option?")
	h.loop.Once(context.Background())
	if len(h.dec.calls) != 1 || len(h.dec.calls[0].New) != 1 {
		t.Fatalf("expected only the post-takeover reply routed: %+v", h.dec.calls)
	}
}

func TestBusySessionDefers(t *testing.T) {
	h := newHarness(t)
	h.dec.res = decide.Result{Action: decide.ActionAgent, Kind: decide.KindAnswer, Confidence: 0.9}
	h.ag.modified = time.Now().Add(-30 * time.Second)
	h.slack.post("UTEAM", "question?")

	h.loop.Once(context.Background())
	if len(h.dec.calls) != 0 {
		t.Fatal("should defer while the session is in use")
	}
	if w := h.get(t); w.LastTS != w.ThreadTS {
		t.Fatal("cursor must not advance while deferred")
	}

	h.ag.modified = time.Now().Add(-time.Hour)
	h.loop.Once(context.Background())
	if len(h.ag.prompts) != 1 {
		t.Fatal("should run once the session is idle")
	}
}

func TestDryRunDoesNotAct(t *testing.T) {
	h := newHarness(t)
	h.loop.Cfg.DryRun = true
	h.dec.res = decide.Result{Action: decide.ActionAgent, Kind: decide.KindAnswer, Confidence: 0.9}
	h.slack.post("UTEAM", "question?")
	h.loop.Once(context.Background())
	if len(h.dec.calls) != 1 || len(h.ag.prompts) != 0 || len(h.alert.alerts) != 0 {
		t.Fatal("dry run should route only")
	}
	if w := h.get(t); w.LastTS != w.ThreadTS {
		t.Fatal("dry run must not advance the cursor")
	}
}

func TestIgnoreAdvances(t *testing.T) {
	h := newHarness(t)
	h.dec.res = decide.Result{Action: decide.ActionIgnore, Kind: decide.KindIgnore, Confidence: 0.9}
	ts := h.slack.post("UTEAM", "nice!")
	h.loop.Once(context.Background())
	if len(h.ag.prompts) != 0 || len(h.alert.alerts) != 0 || h.get(t).LastTS != ts {
		t.Fatal("ignore should only advance the cursor")
	}
}

func TestExpiredWatchRemoved(t *testing.T) {
	h := newHarness(t)
	_ = h.store.UpdateWatch(h.watch, func(w *state.Watch) { w.LastActivity = time.Now().Add(-30 * 24 * time.Hour) })
	h.loop.Once(context.Background())
	if h.get(t) != nil {
		t.Fatal("expired watch should be removed")
	}
}

func TestParseMarkers(t *testing.T) {
	needs, done := agent.ParseMarkers("work...\n**FBLOOP_DONE: answered the question**\n")
	if needs != "" || done != "answered the question" {
		t.Fatalf("got %q %q", needs, done)
	}
	needs, _ = agent.ParseMarkers("`FBLOOP_NEEDS_OWNER: pick a color`")
	if needs != "pick a color" {
		t.Fatalf("got %q", needs)
	}
}

type errDecider struct{}

func (errDecider) Decide(context.Context, decide.Request, decide.Thresholds) (decide.Result, error) {
	return decide.Result{}, fmt.Errorf("decisions API 429: credit_balance_exhausted")
}

func (errDecider) DecideMention(context.Context, decide.MentionRequest, decide.Thresholds) (decide.Result, error) {
	return decide.Result{}, fmt.Errorf("decisions API 429: credit_balance_exhausted")
}

func TestRoutingErrorAlertsOncePerHour(t *testing.T) {
	h := newHarness(t)
	h.loop.Decider = errDecider{}
	h.slack.post("UTEAM", "question?")
	h.loop.Once(context.Background())
	h.loop.Once(context.Background())
	if len(h.alert.alerts) != 1 || !strings.Contains(h.alert.alerts[0].Message, "credit_balance_exhausted") {
		t.Fatalf("expected one throttled error alert, got %+v", h.alert.alerts)
	}
	if w := h.get(t); w.LastTS != w.ThreadTS {
		t.Fatal("cursor must not advance when routing fails")
	}
}

func TestShadowRecordsWithoutActing(t *testing.T) {
	h := newHarness(t)
	h.loop.Cfg.Shadow = true
	h.loop.ShadowFile = filepath.Join(t.TempDir(), "shadow.jsonl")
	h.dec.res = decide.Result{Action: decide.ActionAgent, Kind: decide.KindChange, Confidence: 0.9, Reason: "a change request"}
	ts := h.slack.post("UTEAM", "Can the button be blue?")

	h.loop.Once(context.Background())

	if len(h.ag.prompts) != 0 || len(h.alert.alerts) != 0 || len(h.slack.reminds) != 0 {
		t.Fatal("shadow mode must not run Crush or notify")
	}
	w := h.get(t)
	if w.LastTS != ts || w.LastRun == nil || w.LastRun.Outcome != "shadow_agent" {
		t.Fatalf("cursor/outcome not recorded: %+v %+v", w.LastTS, w.LastRun)
	}
	data, err := os.ReadFile(h.loop.ShadowFile)
	if err != nil {
		t.Fatal(err)
	}
	var entry ShadowEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Result.Action != decide.ActionAgent || !strings.Contains(entry.Prompt, "Can the button be blue?") || len(entry.Replies) != 1 {
		t.Fatalf("journal entry %+v", entry)
	}

	h.loop.Once(context.Background())
	if len(h.dec.calls) != 1 {
		t.Fatal("shadow mode must not re-route handled replies")
	}
}

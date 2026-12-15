package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/daltoniam/fbloop/internal/agent"
	"github.com/daltoniam/fbloop/internal/config"
	"github.com/daltoniam/fbloop/internal/decide"
	"github.com/daltoniam/fbloop/internal/slack"
	"github.com/daltoniam/fbloop/internal/state"
)

func newMentionHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.loop.Cfg.Mentions.Lookback = "1h"
	h.loop.Cfg.Repos = []config.Repo{{Name: "app", Path: "/tmp/app", Description: "the web app"}}
	_ = h.store.UpdateWatch(h.watch, func(w *state.Watch) { w.Note = "new export flow" })
	return h
}

func (h *harness) state(t *testing.T) *state.State {
	t.Helper()
	s, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMentionRoutedToExistingSession(t *testing.T) {
	h := newMentionHarness(t)
	thread := h.slack.postTo("C2", "", "UTEAM", "<@"+owner+"> can the export include dates?")
	h.ag.run = func() agent.RunResult {
		start := time.Now()
		h.slack.postTo("C2", thread, owner, "Yes, added dates")
		return agent.RunResult{Started: start, Finished: time.Now(), Done: "added dates"}
	}
	h.dec.mres = decide.Result{Action: decide.ActionAgent, Kind: decide.KindChange, Confidence: 0.9, Target: "sess1", Reason: "a change request"}

	h.loop.Once(context.Background())

	if len(h.dec.mentions) != 1 {
		t.Fatalf("expected one mention routed, got %d", len(h.dec.mentions))
	}
	req := h.dec.mentions[0]
	if len(req.Targets) != 1 || req.Targets[0].Key != "sess1" || !strings.Contains(req.Targets[0].Description, "new export flow") {
		t.Fatalf("targets %+v", req.Targets)
	}
	if len(req.New) != 1 || req.New[0].Role != "teammate" {
		t.Fatalf("new messages %+v", req.New)
	}
	if len(h.ag.prompts) != 1 || !strings.Contains(h.ag.prompts[0], "Someone mentioned") || !strings.Contains(h.ag.prompts[0], "thread_ts: "+thread) {
		t.Fatalf("prompt %v", h.ag.prompts)
	}
	w := h.state(t).FindThread("C2", thread)
	if w == nil || w.SessionID != "sess1" || w.Worktree != "/tmp/wt" || len(w.AgentTS) != 1 || w.LastRun.Outcome != "done" {
		t.Fatalf("watch not registered: %+v", w)
	}

	h.loop.Once(context.Background())
	if len(h.dec.mentions) != 1 || len(h.dec.calls) != 0 {
		t.Fatalf("handled mention re-routed: mentions=%d calls=%d", len(h.dec.mentions), len(h.dec.calls))
	}

	h.slack.postTo("C2", thread, "UTEAM", "and the time zone too")
	h.dec.res = decide.Result{Action: decide.ActionAgent, Kind: decide.KindChange, Confidence: 0.9}
	h.loop.Once(context.Background())
	if len(h.dec.calls) != 1 || len(h.ag.prompts) != 2 {
		t.Fatalf("follow-up should go through the new watch: calls=%d prompts=%d", len(h.dec.calls), len(h.ag.prompts))
	}
}

func TestMentionStartsNewWork(t *testing.T) {
	h := newMentionHarness(t)
	thread := h.slack.postTo("C2", "", "UTEAM", "<@"+owner+"> the signup page 500s on long emails")
	h.ag.run = func() agent.RunResult {
		return agent.RunResult{Started: time.Now(), Finished: time.Now(), Done: "fixed and opened a PR"}
	}
	h.dec.mres = decide.Result{Action: decide.ActionNew, Kind: decide.KindChange, Confidence: 0.9, Repo: "app", Reason: "new work"}

	h.loop.Once(context.Background())

	if len(h.wt.created) != 1 || len(h.ag.starts) != 1 {
		t.Fatalf("worktree/start: %v %v", h.wt.created, h.ag.starts)
	}
	if !strings.Contains(h.ag.prompts[0], "Branch: fbloop/new") || !strings.Contains(h.ag.prompts[0], "gh pr create --draft") {
		t.Fatalf("prompt %s", h.ag.prompts[0])
	}
	w := h.state(t).FindThread("C2", thread)
	if w == nil || w.SessionID != "sess-new" || w.Repo != "app" || w.Branch != "fbloop/new" || !strings.HasPrefix(w.Note, "New work from Slack") {
		t.Fatalf("watch %+v", w)
	}
	if len(h.alert.alerts) != 1 || h.alert.alerts[0].Title != "Agent started new work" || !strings.Contains(h.alert.alerts[0].Resume, "sess-new") {
		t.Fatalf("alerts %+v", h.alert.alerts)
	}
}

func TestMentionSkipsOwnBotsIgnoredAndWatched(t *testing.T) {
	h := newMentionHarness(t)
	h.loop.Cfg.Mentions.IgnoreChannels = []string{"CALERTS"}
	h.slack.postTo("C3", "", owner, "note to self <@"+owner+">")
	h.slack.postTo("CALERTS", "", "UTEAM", "<@"+owner+"> deploy finished")
	bot := h.slack.postTo("C4", "", "UBOT", "<@"+owner+"> PR #12 was approved")
	h.slack.mu.Lock()
	h.slack.others["C4:"+bot][0].BotID = "B1"
	h.slack.mu.Unlock()
	h.slack.post("UTEAM", "<@"+owner+"> in the watched thread")
	h.dec.res = decide.Result{Action: decide.ActionIgnore, Kind: decide.KindIgnore, Confidence: 0.9}

	h.loop.Once(context.Background())

	if len(h.dec.mentions) != 0 {
		t.Fatalf("nothing should be routed as a mention: %+v", h.dec.mentions)
	}
	if len(h.dec.calls) != 1 {
		t.Fatal("the watched thread should still be handled by its watch")
	}
	if seen := h.state(t).Mentions.Seen; len(seen) != 4 {
		t.Fatalf("skipped mentions should be marked seen: %v", seen)
	}
}

func TestMentionOwnerAlreadyReplied(t *testing.T) {
	h := newMentionHarness(t)
	thread := h.slack.postTo("C2", "", "UTEAM", "<@"+owner+"> quick question")
	h.slack.postTo("C2", thread, owner, "answered")

	h.loop.Once(context.Background())

	if len(h.dec.mentions) != 0 {
		t.Fatal("should not route a mention the owner already answered")
	}
	if !h.state(t).Mentions.IsSeen(state.MentionKey("C2", thread)) {
		t.Fatal("mention should be marked seen")
	}
}

func TestMentionNeedsOwner(t *testing.T) {
	h := newMentionHarness(t)
	h.slack.postTo("C2", "", "UTEAM", "<@"+owner+"> should we drop IE support?")
	h.dec.mres = decide.Result{Action: decide.ActionOwner, Kind: decide.KindOwner, Reason: "needs your judgment"}

	h.loop.Once(context.Background())
	h.loop.Once(context.Background())

	if len(h.dec.mentions) != 1 || len(h.ag.prompts) != 0 {
		t.Fatalf("mentions=%d prompts=%d", len(h.dec.mentions), len(h.ag.prompts))
	}
	if len(h.alert.alerts) != 1 || !h.alert.alerts[0].Reminder || h.alert.alerts[0].Title != "Mention needs you" {
		t.Fatalf("alerts %+v", h.alert.alerts)
	}
}

func TestMentionUnknownTargetGoesToOwner(t *testing.T) {
	h := newMentionHarness(t)
	h.slack.postTo("C2", "", "UTEAM", "<@"+owner+"> fix the thing")
	h.dec.mres = decide.Result{Action: decide.ActionAgent, Kind: decide.KindChange, Confidence: 0.9, Target: "nope"}
	h.loop.Once(context.Background())
	if len(h.ag.prompts) != 0 || len(h.alert.alerts) != 1 {
		t.Fatalf("prompts=%d alerts=%+v", len(h.ag.prompts), h.alert.alerts)
	}
}

func TestMentionDefersWhileSessionBusy(t *testing.T) {
	h := newMentionHarness(t)
	thread := h.slack.postTo("C2", "", "UTEAM", "<@"+owner+"> can you add dates?")
	h.dec.mres = decide.Result{Action: decide.ActionAgent, Kind: decide.KindChange, Confidence: 0.9, Target: "sess1"}
	h.ag.modified = time.Now().Add(-30 * time.Second)

	h.loop.Once(context.Background())
	if len(h.ag.prompts) != 0 || h.state(t).Mentions.IsSeen(state.MentionKey("C2", thread)) {
		t.Fatal("mention should wait while the session is in use")
	}

	h.ag.modified = time.Now().Add(-time.Hour)
	h.loop.Once(context.Background())
	if len(h.ag.prompts) != 1 {
		t.Fatal("mention should run once the session is idle")
	}
}

func TestMentionOldMessagesIgnored(t *testing.T) {
	h := newMentionHarness(t)
	h.loop.Cfg.Mentions.Lookback = "0s"
	h.slack.mu.Lock()
	h.slack.others = map[string][]slack.Message{"C2:1000.000100": {{TS: "1000.000100", User: "UTEAM", Text: "<@" + owner + "> old", IsParent: true}}}
	h.slack.mu.Unlock()
	h.loop.Once(context.Background())
	if len(h.dec.mentions) != 0 {
		t.Fatal("mentions before the hub started must not be routed")
	}
	if h.state(t).Mentions.Since == "" {
		t.Fatal("the mention floor should be recorded")
	}
}

func TestMentionShadow(t *testing.T) {
	h := newMentionHarness(t)
	h.loop.Cfg.Shadow = true
	h.loop.ShadowFile = filepath.Join(t.TempDir(), "shadow.jsonl")
	thread := h.slack.postTo("C2", "", "UTEAM", "<@"+owner+"> the signup page 500s")
	h.dec.mres = decide.Result{Action: decide.ActionNew, Kind: decide.KindChange, Confidence: 0.9, Repo: "app"}

	h.loop.Once(context.Background())

	if len(h.wt.created) != 0 || len(h.ag.prompts) != 0 || len(h.alert.alerts) != 0 {
		t.Fatal("shadow mode must not create worktrees, run Crush, or notify")
	}
	data, err := os.ReadFile(h.loop.ShadowFile)
	if err != nil {
		t.Fatal(err)
	}
	var entry ShadowEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Source != "mention" || entry.Repo != "app" || entry.ThreadTS != thread || !strings.Contains(entry.Prompt, "the signup page 500s") {
		t.Fatalf("entry %+v", entry)
	}
	h.loop.Once(context.Background())
	if len(h.dec.mentions) != 1 {
		t.Fatal("shadow mode must not re-route handled mentions")
	}
}

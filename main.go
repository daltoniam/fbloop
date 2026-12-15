// Command fbloop watches Slack threads where you posted work updates, routes
// new feedback with the OpenAI Decisions API, and either resumes the Crush
// session that did the work or alerts you.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/daltoniam/fbloop/internal/agent"
	"github.com/daltoniam/fbloop/internal/config"
	"github.com/daltoniam/fbloop/internal/decide"
	"github.com/daltoniam/fbloop/internal/discovery"
	"github.com/daltoniam/fbloop/internal/loop"
	"github.com/daltoniam/fbloop/internal/notify"
	"github.com/daltoniam/fbloop/internal/slack"
	"github.com/daltoniam/fbloop/internal/state"
	"github.com/daltoniam/fbloop/internal/worktree"
)

const usage = `fbloop: route Slack feedback and mentions to the Crush session for the work, or start new work.

Usage:
  fbloop watch <permalink> [--session ID] [--cwd DIR] [--team T] [--note TEXT] [--from-start]
  fbloop unwatch <id|permalink>
  fbloop pause <id> | resume <id>
  fbloop list
  fbloop once [--dry-run|--shadow]  poll every watch and new mentions once and exit
  fbloop run  [--dry-run|--shadow]  poll forever (what launchd runs)
  fbloop test-notify           send a test macOS notification and Slack reminder
  fbloop eval <thread.json>    replay a transcribed thread through the router
  fbloop discover [--context TEXT] QUESTION   inspect worktree and PR evidence without acting
  fbloop init                  write a starter config file
  fbloop install-agent         install and load the launchd agent

Config: ~/.config/fbloop/config.json (override the directory with FBLOOP_HOME).
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "watch":
		err = cmdWatch(ctx, args)
	case "unwatch":
		err = cmdUnwatch(args)
	case "pause", "resume":
		err = cmdPause(args, cmd == "pause")
	case "list", "ls":
		err = cmdList()
	case "once":
		err = cmdPoll(ctx, args, true)
	case "run":
		err = cmdPoll(ctx, args, false)
	case "test-notify":
		err = cmdTestNotify(ctx)
	case "eval":
		err = cmdEval(ctx, args)
	case "discover":
		err = cmdDiscover(ctx, args)
	case "init":
		err = cmdInit()
	case "install-agent":
		err = cmdInstallAgent()
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fbloop:", err)
		os.Exit(1)
	}
}

type env struct {
	cfg   config.Config
	dir   string
	store *state.Store
	sb    *slack.Switchboard
	crush agent.Crush
	log   *slog.Logger
}

func setup() (*env, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	dir, err := config.Dir()
	if err != nil {
		return nil, err
	}
	return &env{
		cfg:   cfg,
		dir:   dir,
		store: state.NewStore(dir),
		sb:    slack.NewSwitchboard(cfg.SwitchboardURL, cfg.SwitchboardHeaders),
		crush: agent.Crush{Path: cfg.CrushPath, Model: cfg.CrushModel},
		log:   slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}, nil
}

// interspersed lets flags follow positional arguments.
func interspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

func cmdWatch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	session := fs.String("session", "", "Crush session ID (default: most recent session for --cwd)")
	cwd := fs.String("cwd", "", "worktree directory (default: current directory)")
	team := fs.String("team", "", "Slack team ID (default: config slack_team_id)")
	note := fs.String("note", "", "short description of the work, given to the router")
	fromStart := fs.Bool("from-start", false, "also handle replies that already exist in the thread")
	channel := fs.String("channel", "", "channel ID, instead of a permalink (use with --ts)")
	ts := fs.String("ts", "", "parent message ts, instead of a permalink (use with --channel)")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	var thread slack.Thread
	switch {
	case len(pos) == 1 && *channel == "" && *ts == "":
		if thread, err = slack.ParsePermalink(pos[0]); err != nil {
			return err
		}
	case len(pos) == 0 && *channel != "" && *ts != "":
		thread = slack.Thread{ChannelID: *channel, ThreadTS: *ts}
	default:
		return errors.New("usage: fbloop watch <permalink> [flags]  or  fbloop watch --channel C123 --ts 1700000000.000100 [flags]")
	}
	e, err := setup()
	if err != nil {
		return err
	}
	defer e.sb.Close()

	dir := *cwd
	if dir == "" {
		if dir, err = os.Getwd(); err != nil {
			return err
		}
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return err
	}

	var meta agent.SessionMeta
	if *session != "" {
		meta, err = e.crush.Session(ctx, *session, dir)
	} else {
		meta, err = e.crush.LastSession(ctx, dir)
	}
	if err != nil {
		return fmt.Errorf("find crush session: %w", err)
	}

	teamID := *team
	if teamID == "" {
		teamID = e.cfg.SlackTeamID
	}
	msgs, err := e.sb.Thread(ctx, teamID, thread.ChannelID, thread.ThreadTS)
	if err != nil {
		return fmt.Errorf("read thread through Switchboard: %w", err)
	}
	if len(msgs) == 0 {
		return errors.New("thread has no messages; check the permalink and that Switchboard's Slack token can read the channel")
	}
	lastTS := thread.ThreadTS
	var topic string
	for _, m := range msgs {
		if m.IsParent || m.TS == thread.ThreadTS {
			topic = strings.Join(strings.Fields(m.Text), " ")
			if r := []rune(topic); len(r) > 300 {
				topic = string(r[:300]) + "..."
			}
		}
	}
	if !*fromStart {
		for _, m := range msgs {
			if slack.CompareTS(m.TS, lastTS) > 0 {
				lastTS = m.TS
			}
		}
	}
	me, err := e.sb.Whoami(ctx, teamID)
	if err != nil {
		return fmt.Errorf("slack identity: %w", err)
	}
	if thread.Domain == "" {
		if u, err := url.Parse(me.URL); err == nil {
			thread.Domain = u.Host
		}
	}

	now := time.Now()
	var id string
	var replaced bool
	err = e.store.Update(func(s *state.State) error {
		w := s.FindThread(thread.ChannelID, thread.ThreadTS)
		if w == nil {
			w = &state.Watch{ID: state.NewID(), Created: now}
			s.Watches = append(s.Watches, w)
		} else {
			replaced = true
		}
		w.Permalink = slack.Permalink(thread.Domain, thread.ChannelID, thread.ThreadTS, "")
		w.ChannelID = thread.ChannelID
		w.ThreadTS = thread.ThreadTS
		w.TeamID = teamID
		w.Worktree = dir
		w.SessionID = meta.ID
		w.Note = *note
		w.Topic = topic
		w.Branch = worktree.Branch(ctx, dir)
		w.LastTS = lastTS
		w.SessionBaseline = meta.Modified
		w.LastActivity = now
		w.Paused = false
		id = w.ID
		return nil
	})
	if err != nil {
		return err
	}
	verb := "Watching"
	if replaced {
		verb = "Updated watch"
	}
	fmt.Printf("%s %s: thread %s in %s\n  worktree: %s\n  crush session: %s (%s)\n  replies so far: %d (handled from now on: new replies only)\n",
		verb, id, thread.ThreadTS, thread.ChannelID, dir, meta.ID, meta.Title, len(msgs)-1)
	if *fromStart {
		fmt.Println("  --from-start: existing replies will be routed on the next poll")
	}
	return nil
}

func resolveWatch(s *state.State, ref string) *state.Watch {
	if w := s.Find(ref); w != nil {
		return w
	}
	if t, err := slack.ParsePermalink(ref); err == nil {
		return s.FindThread(t.ChannelID, t.ThreadTS)
	}
	return nil
}

func cmdUnwatch(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: fbloop unwatch <id|permalink>")
	}
	e, err := setup()
	if err != nil {
		return err
	}
	return e.store.Update(func(s *state.State) error {
		w := resolveWatch(s, args[0])
		if w == nil {
			return fmt.Errorf("no watch matches %q", args[0])
		}
		s.Remove(w.ID)
		fmt.Printf("Stopped watching %s (%s)\n", w.ID, w.Worktree)
		return nil
	})
}

func cmdPause(args []string, pause bool) error {
	if len(args) != 1 {
		return errors.New("usage: fbloop pause|resume <id|permalink>")
	}
	e, err := setup()
	if err != nil {
		return err
	}
	return e.store.Update(func(s *state.State) error {
		w := resolveWatch(s, args[0])
		if w == nil {
			return fmt.Errorf("no watch matches %q", args[0])
		}
		w.Paused = pause
		if !pause {
			w.LastActivity = time.Now()
		}
		return nil
	})
}

func cmdList() error {
	e, err := setup()
	if err != nil {
		return err
	}
	s, err := e.store.Load()
	if err != nil {
		return err
	}
	if len(s.Watches) == 0 {
		fmt.Println("No watches. Register one with: fbloop watch <slack-permalink>")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tWORKTREE\tSESSION\tLAST RUN\tSTATUS\tTHREAD")
	for _, w := range s.Watches {
		last := "-"
		if w.LastRun != nil {
			last = w.LastRun.Outcome + " " + humanAgo(w.LastRun.Finished)
		}
		status := "active"
		if w.Paused {
			status = "paused"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", w.ID, shortPath(w.Worktree), w.SessionID, last, status, w.Permalink)
	}
	return tw.Flush()
}

func humanAgo(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return time.Since(t).Round(time.Minute).String() + " ago"
}

func shortPath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

func (e *env) notifier() *notify.Notifier {
	return &notify.Notifier{
		Slack:         e.sb,
		TeamID:        e.cfg.SlackTeamID,
		ReminderTime:  e.cfg.ReminderTime,
		Mac:           e.cfg.NotifyMac,
		SlackReminder: e.cfg.NotifySlack,
		App:           e.cfg.NotifierApp,
		Log:           e.log,
	}
}

func cmdPoll(ctx context.Context, args []string, once bool) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "route and log only; do not run Crush, notify, or advance cursors")
	shadow := fs.Bool("shadow", false, "route, record what would happen in shadow.jsonl, and advance cursors; never run Crush or send reminders")
	if err := fs.Parse(args); err != nil {
		return err
	}
	e, err := setup()
	if err != nil {
		return err
	}
	defer e.sb.Close()
	if *dry {
		e.cfg.DryRun = true
	}
	if *shadow {
		e.cfg.Shadow = true
	}
	l := &loop.Loop{
		Cfg:        e.cfg,
		Store:      e.store,
		Slack:      e.sb,
		Decider:    decide.New(e.cfg.OpenAIBaseURL, e.cfg.OpenAIAPIKey, e.cfg.DecisionsModel),
		Agent:      e.crush,
		Alert:      e.notifier(),
		Worktrees:  worktree.Git{},
		Finder:     discovery.Finder{Repos: e.cfg.DiscoveryRepos},
		Replier:    e.sb,
		LogDir:     filepath.Join(e.dir, "logs"),
		ShadowFile: loop.ShadowPath(e.dir),
		Log:        e.log,
	}
	if once {
		l.Once(ctx)
		return nil
	}
	return l.Run(ctx)
}

func cmdTestNotify(ctx context.Context) error {
	e, err := setup()
	if err != nil {
		return err
	}
	defer e.sb.Close()
	me, err := e.sb.Whoami(ctx, e.cfg.SlackTeamID)
	if err != nil {
		return fmt.Errorf("slack identity: %w", err)
	}
	fmt.Printf("Slack identity: %s (%s) in %s\n", me.User, me.UserID, me.Team)
	err = e.notifier().SendErr(ctx, notify.Alert{
		Title:    "Test notification",
		Message:  "If you see this on your Mac and from Slackbot, alerts work.",
		Reminder: true,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Sent. The Slack reminder fires %s.\n", e.cfg.ReminderTime)
	return nil
}

func cmdInit() error {
	path, created, err := config.WriteDefault()
	if err != nil {
		return err
	}
	if created {
		fmt.Println("Wrote", path)
	} else {
		fmt.Println("Config already exists:", path)
	}
	fmt.Println("Set openai_api_key there (or OPENAI_API_KEY) and check switchboard_url.")
	return nil
}

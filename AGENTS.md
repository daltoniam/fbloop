# AGENTS.md

fbloop is a single Go binary (macOS-oriented) that acts as a Slack-to-Crush hub. It watches Slack threads where a Crush session posted a work update, and it also searches for every message that tags the owner. New messages are routed through the OpenAI Decisions API. fbloop then resumes the matching Crush session (`crush run --session ... --yolo`), starts a new session in a fresh git worktree, or alerts the owner. README.md covers user-facing setup, commands, and config keys; don't duplicate it here.

## Commands

```bash
go build ./...                 # binary name `fbloop` is gitignored at repo root
go test ./...                  # all tests are offline (fakes + httptest), no network/creds needed
go vet ./...
go install .                   # needed before `fbloop install-agent` (it refuses `go run` binaries)
./notifier/build.sh            # Swift notification helper -> ~/Applications/fbloop.app (needs swiftc, codesign)
fbloop once --dry-run          # safe manual poll: routes and logs, acts on nothing, cursors not advanced
fbloop eval thread.json        # replay a hand-transcribed thread through the real router (needs OpenAI key)
```

No Makefile, CI, or linter config in the repo. Code carries `//nolint:gosec // reason` annotations on file/exec calls; keep that style (with a reason) when adding similar calls.

Set `FBLOOP_HOME=<tmpdir>` when running the binary during development so you don't touch the real `~/.config/fbloop` state/config used by the user's launchd daemon. `FBLOOP_DEBUG=1` dumps raw Decisions API responses to stderr.

## Layout and data flow

- `main.go`: subcommand dispatch via `switch` on `os.Args[1]`, each `cmdX` uses its own `flag.FlagSet`. `interspersed()` lets flags follow positionals; use it for commands with positional args. `setup()` builds the shared `env` (config, store, Switchboard client, Crush, logger). `eval.go` and `install.go` are more subcommands in package main.
- `internal/config`: JSON config + env overrides (`OPENAI_API_KEY`, `FBLOOP_SWITCHBOARD_URL`, `FBLOOP_SWITCHBOARD_TOKEN`, `FBLOOP_CRUSH_PATH`, `FBLOOP_DRY_RUN=1`, `FBLOOP_SHADOW=1`, `FBLOOP_HOME`, `XDG_CONFIG_HOME`). Durations are stored as strings, validated in `Validate()`, and read through `XxxDuration()` helpers. New config fields need: struct field, `Default()` value, README config table row if user-facing.
- `internal/state`: `state.json` with a `flock` on `state.json.lock`, atomic write via `.tmp` + rename. CLI and daemon mutate it concurrently, so always go through `Store.Update` / `Store.UpdateWatch`, never hold a `Load()` snapshot and write it back. `UpdateWatch` returns `ErrWatchGone` if the watch was unwatched mid-run; the loop treats that as non-error.
- `internal/slack`: all Slack I/O goes through a Switchboard MCP server's `execute` meta-tool (`slack_auth_test`, `slack_get_thread`, `slack_search_messages`, `slack_add_reminder`); fbloop never holds Slack creds. `slack.API` is the interface the loop depends on. `Match.ThreadTS()` derives the parent thread from the search permalink's `thread_ts` query.
- `internal/decide`: builds the `/v1/decisions` request (questions: `kind` choice, `risky`/`clear` predicates, `urgency` score) and `Route()` maps answers + thresholds to `agent | owner | ignore`. Any refusal, missing answer, or unknown kind fails safe to `owner`. `mention.go` adds dynamic `target` (session IDs + `new`) and `repo` choice questions (`repo` only asked with 2+ repos); `RouteMention` runs `Route` first, then gates on `TargetConfidence` and yields `ActionNew` with `Repo`, or `ActionAgent` with `Target`.
- `internal/agent`: shells out to `crush` (`session show|last --json --cwd`, `run [--session] --cwd --quiet --yolo`, prompt on stdin, env `FBLOOP=1`). `Start` runs without `--session` and learns the new session ID afterwards via `session last`. Parses trailing `FBLOOP_NEEDS_OWNER:` / `FBLOOP_DONE:` marker lines from output.
- `internal/worktree`: `git worktree add -b fbloop/<slug>` for new work (`GIT_TERMINAL_PROMPT=0`; fetch failures fall back to the local base branch). `Branch()` is also used by `fbloop watch` to record a worktree's branch.
- `internal/notify`: macOS notification via the native helper app (falls back to `osascript`) plus Slackbot reminders (only when `Alert.Reminder` is true).
- `internal/loop`: the core. `Tick` loads state, spawns the mention poller (key `mentions`), and spawns one goroutine per unpaused watch. `spawn` dedupes by key in the `running` map and optionally waits on `sem` (`max_parallel`). `Process(watch)`: expire -> whoami -> read thread -> `Classify` -> claim session -> busy check -> `Decide` -> dry-run return / shadow journal / ignore / alert owner / resume Crush -> record agent posts -> `advance` cursor -> refresh baselines -> alert. `BuildPrompt` is the exact text injected into the Crush session. `shadow.go` appends JSONL entries.
- `internal/loop/mentions.go`: `PollMentions` searches `<@owner> after:<date>` (plus `to:@user` with DMs on), filters by `state.Mentions.Since` and `Seen`, skips own/bot/ignored/already-watched messages (marking them seen), groups by thread, and spawns `handleMention` per thread (key `mention:<channel>:<thread>`, takes a `sem` slot). `Targets()` builds router choices from watches grouped by `SessionID`. A routed run ends in `finishMentionRun`, which registers a watch on the thread so follow-ups flow through `Process`. `BuildMentionPrompt` / `BuildNewWorkPrompt` share `writeThread` / `writeRules` with `BuildPrompt`.
- `skills/fbloop/SKILL.md`: the Crush skill users symlink into `~/.config/crush/skills/`. It must stay consistent with `BuildPrompt`, `BuildMentionPrompt`, `BuildNewWorkPrompt`, and the marker strings in `internal/agent`.
- `notifier/`: standalone Swift app (`main.swift`, `Info.plist`); its CLI flags must match `notify.NativeArgs`.

## Non-obvious behavior (gotchas)

- **Identity model**: the Switchboard Slack token is the owner's own user, so agent posts and owner posts have the same `User`. They are distinguished by `Watch.AgentTS` (messages posted by the owner's account during a fbloop-launched run, detected in `agentPosts` by time window around the run, capped at 200). An owner message not in `AgentTS` means "owner took over" and clears `Pending`; only later teammate replies are acted on.
- **Cursor semantics differ by mode**: normal agent runs advance to `newestOf(b.Pending)`; ignore/owner/shadow advance to `b.NewestTS`; `--dry-run` never advances (same replies re-route every poll, and error alerts are suppressed); shadow advances and records `LastRun.Outcome = "shadow_<action>"`. Keep these distinctions when changing `Process`.
- **Busy detection**: `sessionBusy` defers when the Crush session was modified within `busy_window` *and* after `SessionBaseline` + 10s. After each run `refreshBaseline` updates the baseline on *every* watch sharing that session, otherwise fbloop's own run would look like human use. Skipped in dry-run.
- **One run per session**: several watches (and mentions) can point at the same session. `claimSession` / `releaseSession` guard it in-process; a loser defers without advancing its cursor or marking mentions seen.
- **Mention bookkeeping**: there is no cursor. `Mentions.Since` (set on first poll to now minus `mentions.lookback`) is the floor, and `Mentions.Seen` (`channel:ts` keys, capped at 1000) records what has been handled. Returning nil from `handleMention` *without* `markMentions` means "retry next poll" (busy session, dry-run, routing error). The watch for a mention thread is only created after the run, so that the watch poller cannot misread the agent's in-flight posts as an owner takeover.
- Mentions in a thread that is already watched are never routed by the hub; the thread's watch handles them.
- `slack.Message.IsBot()` treats an empty `User` as a bot; search results for app posts often lack a user.
- Slack timestamps must be compared with `slack.CompareTS` (numeric `big.Rat`), not string compare. `TSUnix` gives whole seconds.
- Switchboard may return long arrays in columnar form (`{"columns","rows","constants"}`); always parse tool output with `slack.decode` / `Decolumnarize`. `Execute` reconnects and retries once on transport errors but not on `*ToolError`.
- `Remind` passes `user` explicitly because browser-session tokens fail with `user_not_found` otherwise.
- `alertError` rate-limits failure notifications to once per hour per distinct (truncated) error message.
- `decide.Thresholds(cfg.Thresholds)` is a direct type conversion; the two structs must keep identical fields.
- `install-agent` is macOS-only and writes `~/Library/LaunchAgents/com.daltoniam.fbloop.plist`, baking in the current `PATH` (so `crush` must be resolvable from it).

## Testing patterns

- `internal/loop/loop_test.go` uses a `harness` (`newHarness(t)`) with in-memory fakes for every interface (`fakeSlack`, `fakeDecider`, `fakeAgent`, `fakeAlert`, `fakeWorktrees`) and a real `state.Store` in `t.TempDir()`. `fakeSlack.post(user, text)` appends to the watched thread (channel `C1`) and returns its ts; `postTo(channel, thread, user, text)` writes other threads (empty thread starts one). `fakeSlack.Search` returns every message containing `<@UOWNER>`. `h.get(t)` reloads the watch. Drive with `h.loop.Once(ctx)` or `Process`, then assert prompts, alerts, reminders, and cursor/`LastRun`.
- `config.Default()` enables mentions, so every harness test also runs `PollMentions`. Mention tests use `newMentionHarness` (lookback 1h, one repo); with the default lookback of `0s`, messages posted before the first poll are below the floor and never route.
- `internal/decide` tests are table-driven over `Route` / `RouteMention` with `answers(...)` / `mentionAnswers(...)` helpers, plus `httptest` for the HTTP client.
- `internal/worktree` tests run real `git` in a temp repo.
- Use `config.Default()` as the base config in tests and override fields as needed.
- No tests for `agent`, `config`, `state`, or `main`; the routing quality loop is `fbloop eval` against a transcribed thread JSON (`note`, `parent`, `messages[]` with `role` and optional `expected` action). `eval` covers watched-thread routing only, not mentions.

## Style

- Standard library first; the only direct dependency is `github.com/modelcontextprotocol/go-sdk`. Logging via `log/slog` with key/value pairs.
- Errors wrapped with `fmt.Errorf("context: %w", err)`; user-facing CLI errors are lowercase and printed as `fbloop: <err>`.
- Files written under the config dir use `0o600`, dirs `0o700`.
- Doc comments on exported identifiers and packages; comments explain why.

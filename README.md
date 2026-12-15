# fbloop

Routes Slack feedback and mentions to the Crush session doing the related work, or starts a new session for new requests.

1. A Crush session in a worktree does the work, posts an update to Slack through Switchboard, and runs `fbloop watch` (see `skills/fbloop/SKILL.md`).
2. `fbloop run` (a launchd agent) polls each watched thread through Switchboard's MCP `execute` tool.
3. New replies from teammates are routed with the OpenAI Decisions API (`gpt-6-luna`): question, change request, needs the owner, or ignore, plus risk, clarity, and urgency.
4. Questions and clear, low-risk change requests resume the same session: `crush run --session <id> --cwd <worktree> --yolo`. Everything else, and anything the agent flags with `FBLOOP_NEEDS_OWNER:`, sends you a Slackbot reminder (it notifies, unlike a DM to yourself) and a macOS notification.

Your own manual replies in a thread mean you took over; fbloop only acts on later replies from other people. Replies the agent posts during a run are recorded and never re-trigger it. If you are actively using the session (modified within `busy_window`), fbloop waits. fbloop never runs two prompts in the same session at once.

## Mentions hub

fbloop also picks up every Slack message that tags you (`<@you>`) outside the threads it already watches, with Slack search through Switchboard:

1. Messages you wrote, messages from bots and integrations (anything with a `bot_id`, a `bot_message` subtype, or no user), and messages in `mentions.ignore_channels` or from `mentions.ignore_users` are skipped. Group tags (`@here`, `@channel`, user groups) never match, since only direct tags are searched.
2. If you already replied in the thread after the mention, it is treated as handled.
3. Otherwise the thread is routed like feedback, plus two more questions: which of your active sessions it belongs to (every session fbloop knows about from watches, most recent first, described by its worktree, branch, `--note`, and the update's text) or new work, and for new work which entry in `repos`. Bot posts in the thread are shown to the router as role `bot`, so notification threads with a real request from a person still route, while passing references, CC tags, and automated alerts are ignored.
4. A match resumes that session with the mention. New work gets a fresh worktree (`git worktree add -b fbloop/<slug>` from the repo's base, fetched from origin when possible) and a new Crush session that answers or implements, pushes the branch, and opens a draft PR. Low confidence on the session or repo goes to you instead.
5. Either way fbloop then watches the thread, so follow-ups reach the same session.

Only mentions after the hub first runs are handled (`mentions.lookback` widens this once). DMs are off unless `mentions.include_dms` is set. Shadow mode covers mentions too (`"source": "mention"` in `shadow.jsonl`), so turn it on before giving the hub `repos`.

```json
"mentions": {"enabled": true, "ignore_channels": ["C0ALERTS"], "ignore_users": ["U0GITHUBBOT"]},
"repos": [
  {"name": "web", "path": "~/code/web", "description": "Customer web app: signup, billing UI, exports"},
  {"name": "api", "path": "~/code/api", "description": "Go API and background jobs", "base": "master", "worktree_dir": "~/code/api-worktrees"}
]
```

Repo descriptions are what the router sees, so say what lives where. Worktrees default to `<path>-worktrees/<slug>`; the base defaults to origin's HEAD.

## Setup

```bash
go install .                       # installs fbloop to $(go env GOPATH)/bin
fbloop init                        # writes ~/.config/fbloop/config.json
./notifier/build.sh                 # native notifications: builds ~/Applications/fbloop.app
~/Applications/fbloop.app/Contents/MacOS/fbloop-notifier --authorize
# set openai_api_key in the config (or OPENAI_API_KEY)
ln -s "$PWD/skills/fbloop" ~/.config/crush/skills/fbloop
fbloop test-notify                 # checks Switchboard + Slack identity, sends test alerts
fbloop install-agent               # launchd: runs `fbloop run` at login
```

Switchboard defaults to local (`http://127.0.0.1:3847/mcp`). For another instance set `switchboard_url` and `switchboard_headers` in the config, or `FBLOOP_SWITCHBOARD_URL` and `FBLOOP_SWITCHBOARD_TOKEN`.

## Commands

```bash
fbloop watch <permalink> [--session ID] [--cwd DIR] [--note TEXT] [--team T] [--from-start]
fbloop watch --channel C123 --ts 1700000000.000100 ...
fbloop list | unwatch <id> | pause <id> | resume <id>
fbloop once --dry-run              # route new replies and log the decision; act on nothing
fbloop run --shadow                # route and record what it would do; never runs Crush or reminds you
fbloop run
```

## Shadow mode

Set `"shadow": true` in the config (or pass `--shadow`, or `FBLOOP_SHADOW=1`) to run the full loop without acting. Each routed reply is recorded in `~/.config/fbloop/shadow.jsonl` with the decision, scores, and the exact prompt Crush would have received, and the watch cursor advances so nothing is routed twice. No Crush runs, no Slack reminders, no Slack posts. Failures (for example out of OpenAI credits) still raise a macOS notification.

```bash
jq -c '{time, action: .result.action, reason: .result.reason, reply: .replies[0].text}' ~/.config/fbloop/shadow.jsonl
```

Turn `shadow` off when the decisions look right. `--dry-run` is stricter: it does not advance cursors either, so the same replies are routed again on every poll.

Run transcripts: `~/.config/fbloop/logs/<watch>/`. Daemon log: `~/.config/fbloop/fbloop.log`.

## Config

| Key | Default | Meaning |
|---|---|---|
| `thresholds.auto_confidence` | 0.75 | Minimum routing confidence for the agent to act |
| `thresholds.max_risk` | 0.35 | Maximum risk probability for the agent to act |
| `thresholds.min_clarity` | 0.6 | Minimum clarity for change requests |
| `thresholds.ignore_confidence` | 0.6 | Minimum confidence to silently skip a reply |
| `thresholds.target_confidence` | 0.7 | Minimum confidence on which session or repo a mention belongs to |
| `mentions.enabled` | true | Route every message that tags you, not only watched threads |
| `mentions.include_dms` | false | Also route direct messages to you |
| `mentions.ignore_channels` / `ignore_users` | none | Slack IDs whose mentions are never routed |
| `mentions.lookback` | 0s | How far back to pick up mentions the first time the hub runs |
| `repos` | none | Where new work from mentions can start (`name`, `path`, `description`, optional `base`, `worktree_dir`) |
| `poll_interval` | 60s | How often to poll |
| `busy_window` | 5m | Defer while the session was used this recently |
| `run_timeout` | 45m | Kill a Crush run after this long |
| `expire_after` | 336h | Drop watches with no activity for this long |
| `max_parallel` | 2 | Concurrent Crush runs |
| `crush_model` | (Crush default) | Model for resumed runs |
| `reminder_time` | in 1 minute | When the Slackbot reminder fires |
| `notifier_app` | ~/Applications/fbloop.app | Native notification helper (falls back to osascript if missing) |

## License

MIT

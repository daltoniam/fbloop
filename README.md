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
4. A match resumes that session with the mention. With discovery enabled, a low-risk question that clearly matches no registered session goes to the read-only lookup below. Otherwise, confident new work in a repo listed in `repos` gets a fresh worktree (`git worktree add -b fbloop/<slug>` from the repo's base, fetched from origin when possible) and a new Crush session that answers or implements, pushes the branch, and opens a draft PR. Low confidence on the session or repo goes to you instead.
5. When Crush resumes or starts work, fbloop then watches the thread so follow-ups reach that session. A direct discovery reply does not create a watch or session.

Only mentions after the hub first runs are handled (`mentions.lookback` widens this once). DMs are off unless `mentions.include_dms` is set. Shadow mode covers mentions too (`"source": "mention"` in `shadow.jsonl`), so turn it on before giving the hub `repos`.

```json
"mentions": {"enabled": true, "ignore_channels": ["C0ALERTS"], "ignore_users": ["U0GITHUBBOT"]},
"repos": [
  {"name": "web", "path": "~/code/web", "description": "Customer web app: signup, billing UI, exports"},
  {"name": "api", "path": "~/code/api", "description": "Go API and background jobs", "base": "master", "worktree_dir": "~/code/api-worktrees"}
]
```

Repo descriptions are what the router sees, so say what lives where. Worktrees default to `<path>-worktrees/<slug>`; the base defaults to origin's HEAD.

### Read-only discovery for unmatched questions

Add `discovery_repos` to opt in. Use a checkout root and an absolute or `~/` path. This is separate from `repos`: **leave `repos` absent or empty if fbloop should never create worktrees for mentions**. A repo may be in both lists if you want both behaviors.

```json
{
  "discovery_repos": [
    {"name": "product", "path": "~/code/product"}
  ]
}
```

fbloop reads `git worktree list --porcelain -z` and the local `origin` URL from each configured root. It uses branch names and worktree paths as metadata only: it does not open files, look up Crush sessions, or run commands in any discovered worktree. When `origin` points to `github.com`, authenticated `gh` on the daemon's `PATH` looks up PRs in that repository only. It checks up to 100 open PRs, up to 100 PRs updated in the last 90 days (including merged and closed PRs), and targeted title matches using short phrases derived from the Slack thread. Explicit GitHub PR links are scoped to configured origins; shorthand like `PR #123` is used only with one discovery repo. For Storybook or Chromatic link requests without an explicit PR reference, fbloop checks the body, comments, check rollup, and changed Storybook filenames of up to five plausible PRs before choosing. It favors a relevant story link or a changed Storybook filename matching a quoted topic in the request. Otherwise, an explicit settings UI title outranks a generic page title. Chromatic integration badges do not count as evidence. A tie, a failed lookup, or multiple preview hosts on the best PR prevents an automatic reply. The JSON includes `preview_evidence` on inspected candidates. fbloop does not visit the extracted HTTPS URLs.

A low-risk request for a PR link can get a short Slack thread reply. For a Storybook/Chromatic link request, fbloop requires one clear PR match and one Chromatic preview host. It gives the Storybook entry point, not guessed deep links to individual stories. General questions, ambiguous matches, missing links, and lookup failures go to you instead; discovery never starts Crush or creates a worktree. Existing registered sessions still come first. In shadow mode the journal records the evidence and any proposed reply; dry-run logs the route without posting or marking mentions seen.

To test discovery without Slack, OpenAI, Crush, or fbloop state changes:

```bash
FBLOOP_HOME=/path/to/test-config fbloop discover \
  --context 'style lock for the workspace, and for each template' \
  'Where are the storybooks for the Layers and Options tabs of the AI designer?'
```

Use a `config.json` containing only `discovery_repos` in that test directory, or omit `FBLOOP_HOME` to use the normal config read-only. The command runs local Git and read-only GitHub requests. It prints JSON with `status` (`match`, `none`, `ambiguous`, or `incomplete`), ranked `candidates`, and any `chromatic` URLs and `previews` hosts. The example is synthetic; substitute a question about work in your configured repository.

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
| `discovery_repos` | none | Read-only discovery roots for unmatched questions (`name`, `path`); does not permit creating worktrees |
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

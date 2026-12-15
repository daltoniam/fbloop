---
name: fbloop
description: Use after posting a work update (demo video, screenshot, or status) to a Slack thread from a worktree, to hand the thread to fbloop so teammate feedback is routed back into this same Crush session. Also use when a prompt starts with "[fbloop]".
---

# fbloop

fbloop watches Slack threads where you posted an update. When teammates reply, it
routes the reply with the OpenAI Decisions API and either resumes **this Crush
session** with the feedback (via `crush run --session`) or alerts the owner with
a Slack reminder and a macOS notification.

## After posting an update

1. Note the `channel` and `ts` that `slack_send_message` returned for the update
   you just posted (or use its Slack permalink).
2. Register the thread from the worktree root, passing this session's ID:

   ```bash
   fbloop watch --channel <channel> --ts <ts> \
     --session "$(crush session last --json --cwd "$PWD" | jq -r .meta.id)" \
     --note "<one line: what this work is>"
   ```

   With a permalink instead: `fbloop watch "<permalink>" --session ... --note ...`.

   Pass `--team <team_id>` if Switchboard has more than one Slack workspace.
3. Tell the user the watch ID that fbloop printed.

Register each update thread once. Running `fbloop watch` again on the same thread
updates it (new session or worktree). `fbloop list` shows watches; `fbloop unwatch
<id>` stops one.

## When you are resumed by fbloop

The prompt starts with `[fbloop]` and lists the new replies, the `channel_id`,
`thread_ts`, and the routing result. It can be feedback on your update, a Slack
mention of the owner that fbloop matched to this work, or (in a brand-new session
in a fresh `fbloop/...` worktree) a new request. Mention and new-work threads are
already watched; do not run `fbloop watch` for them. Follow its instructions exactly:

- Reply only in that thread, with `slack_send_message` and `thread_ts`.
- Push only the current branch. Never force-push, never merge.
- If you are unsure, the change is risky, or it needs a product decision, do not
  reply in the thread. End with `FBLOOP_NEEDS_OWNER: <what you need>`.
- Otherwise end with `FBLOOP_DONE: <one-line summary>`.

Posts you make during the run are recorded as agent posts, so they do not
re-trigger fbloop. If the owner replies in the thread by hand, fbloop treats it as
the owner taking over and only acts on later replies from other people.

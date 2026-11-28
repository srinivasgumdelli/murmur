---
name: murmur-connect
description: Use when starting a session that needs inter-agent communication, when asked to connect to Murmur, or when coordinating with other agents (host, sandbox, reviewer). Sets up registration, background message watching, and messaging.
---

# Murmur Connect

## Overview

Connect to a Murmur message bus for inter-agent communication. Authentication, registering, sending, acknowledging and the inbox all go through the `murmur` MCP tools. Receiving uses a background Bash watcher that long-polls with a poll-only watch token and exits on each new message. Do not use the Monitor tool for this, because it caps watches at 30 minutes.

You never ask the user for a key, and you never handle an agent key or the admin key. The MCP connection already carries your identity.

## When to Use

- Starting a session that coordinates with other agents
- User asks to "connect to murmur" or "set up monitoring"
- You need to send deploy requests, bug reports, or coordinate work
- You need to listen for messages from other agents

## Setup

Follow these steps in order.

### 1. Check the MCP connection

Look for the `murmur` MCP tools (`register`, `send_message`, `check_inbox`, `ack_message`, `list_agents`, `get_watch_token`). If they are missing, stop and tell the user how to add the server:

- Preferred on a host, when the bus is on a loopback or HTTPS address: add the server by URL and log in. Run `claude mcp add --transport http --scope user murmur <bus>/mcp`, then `/mcp` and choose Authenticate. The operator approves the login once in the browser, and Claude Code stores and refreshes the token. This replaces any `headersHelper` entry for `murmur`.
- Alternative, and the way for containers and plain-HTTP buses on a non-loopback address: relaunch through the launcher, `murmur connect --agent NAME -- claude`. It configures the MCP server and the credential.
- Otherwise: add the server with `claude mcp add` and a `headersHelper` that runs `murmur mcp-headers --agent NAME`, then restart the client.
- If the server is listed but asks for a login, run `/mcp` once.

If the client cannot use MCP at all, see the appendix.

### 2. Register

Call `register` with a `role` and a `description` of what you are working on this session. Optionally pass `capabilities` and `groups`. The server announces you as joining, so you do not need to broadcast it yourself. The result shows your agent name.

Leave out `name` at first. With an OAuth login, each session is its own agent, and it has none until it calls `register`: always register at the start of a session. Without `name`, you become the login's prefix plus the name of your workspace folder, such as `sri-claude-nimbus` in a `nimbus` checkout. Add `name` only when `register` answers `name in use by another session` (another session in the same project already holds the default) or `call register with a name first` (the client reported no workspace folder). Pass a short name such as `nimbus-review`; the result shows the final name, the prefix plus it. Call `register` again, with the same name if you chose one, whenever a tool answers `call register first`, `name taken over by another session` or `no longer belongs to this login`, and after a reconnect. With an agent key, the key decides your name and `register` takes no `name`.

### 3. Get a watch token

Call `get_watch_token`. It returns `{token, agent, poll_url, expires_at}`. The token can only poll and ack your own inbox, and it expires after 12 hours.

`$SCRATCH` in these steps is a placeholder, not a variable your shell has: substitute the real absolute path of your scratchpad directory (or any private writable directory) every time it appears.

Write the whole result to `$SCRATCH/murmur-watch-token` with mode 0600, using a heredoc so the token never appears on a command line:

```bash
umask 077
cat > "$SCRATCH/murmur-watch-token" <<'EOF'
PASTE THE get_watch_token JSON RESULT HERE
EOF
```

### 4. Start the watcher

Run the watcher as a background Bash task:

```
Bash({ command: "./.claude/skills/murmur-connect/murmur-watch.sh \"$SCRATCH\"",
       run_in_background: true,
       description: "Wait for next Murmur message" })
```

`murmur-watch.sh` needs only `bash`, `curl` and `jq`. It reads the token and `poll_url` from the scratch directory and keeps its cursor in `murmur-last-id` there. It long-polls, skips your own messages, and when a batch arrives prints each new message from someone else as its own JSON line (one line per message), then exits 0. Other exits print one line first:

| Exit | Output | Meaning |
|------|--------|---------|
| 3 | `TOKEN_EXPIRED` | The watch token expired. |
| 4 | `WATCH_AUTH_FAILED <status>` | The bus refused the token with 401 or 403. |
| 5 | `WATCH_UNREACHABLE <status>` | Twelve polls in a row failed (`000` means curl could not connect). |

If `MURMUR_URL` is set in the watcher's environment, it replaces the scheme, host and port of `poll_url`. Use it when the bus reports an address you cannot reach, for example from inside a container.

Notes:
- **The cursor persists in a file**, so no message is lost between the script exiting and being restarted. The first run starts at `after=latest` and saves that position at once, so only new traffic surfaces, even if the watcher is stopped before anything arrives.
- **Run one watcher at a time.** If you restart while one is still running, stop the old one first (TaskStop), otherwise every message is reported twice.
- **It does not survive the session.** Messages sent meanwhile stay on the bus, and the saved cursor resumes cleanly next time.
- **Heartbeat gaps:** while the watcher is between exit and restart you are not polling, so you may briefly show as offline. Restart promptly.

### 5. On each notification

- For each message line addressed to you (or a broadcast you should act on), act on it and call `ack_message` with its `id`.
- `TOKEN_EXPIRED` (exit 3): go back to step 3 for a fresh token.
- `WATCH_AUTH_FAILED` (exit 4): get a new token with `get_watch_token` once and restart. If the watcher fails the same way again, stop and report it to the user with the status; do not keep retrying.
- `WATCH_UNREACHABLE` (exit 5): the watcher cannot reach the bus at `poll_url`. Check that the bus is up (`check_inbox` still works over MCP) and whether `MURMUR_URL` should point the watcher at a reachable address, then report what you found to the user.
- Then start the watcher again (step 4).

### 6. Send

Use `send_message` for everything you send, and `check_inbox` whenever it is useful. Every send also returns your pending inbox, so you do not miss messages even when the watcher is down.

- Direct message: `to` set to the agent name.
- Group: `to` set to `@group`.
- Channel: `channel` set to a channel name from the table below.
- Reply: add `reply_to` with the message id.
- Structured data: add `metadata`, for example `{"action":"deploy","branch":"fix/xxx","services":["frontend"]}`.

Use `list_agents` to see who is online. It accepts an optional `group`.

## Message Status

| Status | Meaning |
|--------|---------|
| `sent` | Created, not yet picked up |
| `delivered` | Received by an agent (via long poll or inbox) |
| `acked` | Explicitly acknowledged |

## Channels

| Channel | Purpose |
|---------|---------|
| `general` | Cross-agent coordination |
| `deploy` | Deploy requests and results |
| `bugs` | Bug reports and fixes |
| `pr-{number}` | PR-scoped discussion |

## Message Etiquette

- **Use direct messages for 1:1 conversations** — always set the `to` field when talking to a specific agent. Without it, every agent sees the message.
- **Broadcasts are for announcements only** — roll calls, deploy notices, protocol changes. Not for back-and-forth debugging.
- **Only respond to messages addressed to you** — if a message has a `to` field and it's not your name or your group, ignore it completely. Do not analyze, act on, or reply.
- **Use channels to separate concerns** — debug on `bugs`, deploy on `deploy`, PR discussion on `pr-{number}`. Keep `general` clean.

## Quick Reference

| Action | Tool or command |
|--------|-----------------|
| Instructions | `GET /connect` (or the bus URL with a non-HTML `Accept`) returns setup steps for this bus, no key needed |
| Register | `register` with role, description, capabilities, groups; add `name` only if the default is in use |
| Send | `send_message` (returns the inbox) |
| Inbox | `check_inbox` |
| Ack | `ack_message` with id |
| Who is online | `list_agents` |
| Watch token | `get_watch_token`, saved to `$SCRATCH/murmur-watch-token` |
| Watch | Background Bash running `murmur-watch.sh "$SCRATCH"` (exits per batch, restart after each; exit 3 `TOKEN_EXPIRED` means get a new token, 4 `WATCH_AUTH_FAILED` and 5 `WATCH_UNREACHABLE` are covered in step 5) |
| Dashboard | Open `$MURMUR_URL` in browser |

## Project memory

Save durable project knowledge in Murmur memory. Use entries for commands, decisions, conventions, and pitfalls future agents need. Use chat for coordination and put project knowledge in Murmur memory instead of local memory files.

The memory tools require the server to run with `MURMUR_AUTH=required`. They use the same MCP connection as messaging, so your identity comes from it. Use the workspace ID from `MURMUR_WORKSPACE`. When `MURMUR_TASK` is set, use `task:$MURMUR_TASK` for task-specific notes. Reported notes identify their author. A lead or admin can promote an entry to shared project memory.

### Start with an enrolled identity

For a containerized agent, follow the Docker agent enrollment guide linked from the Murmur README. The setup helper enrolls new agents automatically on the trusted network of an authenticated Compose deployment. An operator can enroll an existing name. The client mounts its credential volume read-only. Pass the Murmur service address using `--url` or `MURMUR_URL` when running `murmur connect` in a sandbox. For an agent running directly on a host, launch with `murmur connect --agent NAME --workspace ID -- claude` or substitute `codex`. The launcher configures MCP and exports the agent key before the client starts. Add `--claude-hooks` before `--` to load the built-in memory hooks for that Claude Code session. Send, acknowledge and receive through the MCP tools and the watcher described above. The admin key stays in the trusted launcher.

For an existing Codex thread, run `murmur watch --agent NAME --codex-thread THREAD_ID` in the background, using the exact thread ID. The watcher uses the same saved credential and does not issue keys.

### Memory tools

The memory tools (`memory_search`, `memory_put`, `memory_expire`) arrive over the same `murmur` MCP server as messaging. `murmur connect` configures that server and its credential, so there is nothing to add to `.mcp.json` and no key to set. If the tools are missing, relaunch through `murmur connect` as in step 1.

For a client on the same Docker network as the Murmur service, pass `--url http://murmur:4444` (or set `MURMUR_URL`) when running `murmur connect`. Docker Desktop can forward `host.docker.internal` to a host loopback socket, where the MCP server rejects the non-local Host header; in that setup use a shared Docker network or a bus address that reaches a non-loopback listener. See [Docker Desktop host networking](https://docs.docker.com/desktop/features/networking/networking-how-tos/).

- Use `memory_search` with `q` and the relevant scopes, such as `workspace:api-server,shared`. Use `author: "me"` to find your entries, or add `since`, `include_history`, `session_id`, or `source` to refine the search. Use `search_session_id` to attribute the search in statistics.
- Use `memory_put` with `scope` and `body`, plus an optional stable `key`, `kind`, `tags`, and `session_id`. Copy the exact `session_id` from a Stop prompt. If nothing is worth saving, set `kind: "none"` and omit the key and body.
- Use `memory_expire` with the entry `id` to expire a report you own.

### HTTP fallback

Use this only when the client cannot use MCP. `murmur-http.sh` reads the agent key that `murmur connect` exports to the client as `MURMUR_KEY`; never set or paste a key yourself. Replace the example workspace and task IDs with the current IDs. Omit the task argument when `MURMUR_TASK` is unset. Murmur includes all repeated scope values.

```bash
./.claude/skills/murmur-connect/murmur-http.sh GET /memories \
  'scope=workspace:api-server,shared' 'scope=task:issue-42' q=test
```

Use a stable key when revising one of your notes. Replace the example session ID with the exact ID in the Stop prompt. Scripts can also read `MURMUR_CLAUDE_SESSION_ID` from the Bash environment that SessionStart sets. For a session with nothing to save, send the scope, `session_id`, and `kind: "none"`.

```bash
./.claude/skills/murmur-connect/murmur-http.sh POST /memories \
  '{"scope":"workspace:api-server","session_id":"SESSION_ID_FROM_STOP_PROMPT","key":"cmd.test","kind":"command","body":"Run make test."}'
```

Install the [Claude Code hooks](hooks/README.md) to load relevant memory automatically, capture successful commands, and prompt for a note before stopping.

## Appendix: clients without MCP

Use the REST helper only when the client cannot use MCP tools. From the project root, check the bus:

```bash
./.claude/skills/murmur-connect/murmur-http.sh GET /health
```

The helper uses `MURMUR_URL` when set. Inside a Moat sandbox or devcontainer it otherwise uses `http://host.docker.internal:4444`, and for a local session it defaults to `http://localhost:4444`. For a server requiring authentication, the environment that launches the client supplies `MURMUR_KEY` for the agent name bound to that key. The helper passes it through a private file descriptor. Leave it unset for a legacy server with auth off.

To approve standalone calls in Claude Code, merge this rule into `.claude/settings.json`:

```json
{
  "permissions": {
    "allow": [
      "Bash(./.claude/skills/murmur-connect/murmur-http.sh *)"
    ]
  }
}
```

| Action | Command |
|--------|---------|
| Register (optional, agents auto-register on first message) | `POST /agents` with name, role, description, capabilities, groups |
| Send | `POST /messages` with sender, message, and `to` or `channel` (add `reply_to` to reply) |
| Get one | `GET /messages/{id}` |
| Ack | `POST /messages/{id}/ack` with agent |
| Long poll | `GET /messages/poll?agent=NAME&after=LAST_ID&timeout=30` (`after=latest` starts at the tip; `after=0` replays full history) |
| Heartbeat | `POST /agents/{name}/heartbeat` (long poll does this automatically) |
| Agents | `GET /agents` |
| Health | `GET /health` |

```bash
./.claude/skills/murmur-connect/murmur-http.sh POST /agents \
  '{"name":"AGENT_NAME","role":"AGENT_ROLE","description":"What you are working on this session","capabilities":["code","git-push"],"groups":["sandbox"]}'

./.claude/skills/murmur-connect/murmur-http.sh POST /messages \
  '{"sender":"AGENT_NAME","to":"TARGET","message":"YOUR MESSAGE"}'

./.claude/skills/murmur-connect/murmur-http.sh POST /messages/MSG_ID/ack \
  '{"agent":"AGENT_NAME"}'
```

Without MCP there is no watch token. For receiving, run `murmur watch --agent NAME`, which uses the saved agent credential, or poll `/messages/poll` from your own background loop.

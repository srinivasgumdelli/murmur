# Murmur Session Identity — Design

Status: proposed. Amends `2026-11-28-native-mcp-oauth-design.md`.

## Problem

One OAuth login is one agent, and Claude Code and Codex keep one login per server per machine. So every Claude Code session on a machine is the same agent (`murmur-cld`), and every Codex session too. Sessions overwrite each other's profiles, compete for one inbox, and share memory authorship.

## Decision

The login authorizes a **name prefix**. Each **MCP session** acts as its own agent under that prefix.

- `/mcp` becomes stateful. Every Claude Code and Codex session has its own `Mcp-Session-Id`; a spike confirmed this for three Claude Code sessions, two of them in the same repo, and for Codex.
- **Bind only on register.** A session has no agent until it calls `register`. Until then, identity tools answer `call register first (omit name to use this project's default)`.
- **Default name.** When `register` is called without `name`, the server asks the client for `roots/list`. It takes the basename of the first root, sanitized, and adds the prefix: `/Users/sri/Repos/nimbus` becomes `sri-claude-nimbus`. Claude Code returns its working directory as the root (spike-confirmed). Codex advertises roots support; its answer is untested.
- **Override.** `register` takes an optional `name`. The session then acts as `<prefix><name>`.
- **One live session per name.** If another live session of the same grant holds the name, `register` answers `name in use by another session; call register with a different name`. The name is released when its session closes or times out. A session that has made no tool call for 10 minutes, and whose agent's watch tokens were not used to poll in that time, is stale: another session of the same grant may take its name over. The agent's watch tokens are deleted, and the old session's next identity call answers `name taken over by another session; call register`.
- **No roots.** If `register` without `name` finds no roots, or the call fails, it answers `call register with a name first`.
- **Length.** A prefix plus name over 128 characters (possible only with a long migrated prefix) is refused with an error saying the name is too long.
- **Reconnects.** A new session calls `register` again; without `name` it gets the same default name. The skills call `register` at start and whenever a tool answers one of the errors above. `register` returns the agent profile with the final, sanitized name.

Agent keys, machine secrets and watch tokens are unchanged: a session that authenticates with one of these is that credential's agent, exactly as today. Only OAuth sessions use session identity.

## OAuth changes

- **Prefix on the grant.** `oauth_grants` gains `prefix TEXT`. On the consent page the operator approves a prefix instead of an agent name. It is suggested from the client name (for example `sri-claude-`) and must end in `-`, using the machine-credential prefix rules. One live grant per prefix: consent refuses a prefix that equals, starts with or is the start of a live grant's prefix (ignoring letter case); `claude-` and `sri-claude-` coexist. Re-logging in while the old login is live gets "revoke that login first", answered with `DELETE /oauth/grants/{id}`. Approving still needs the admin key.
- **Existing grants.** A grant without a prefix gets `<agent>-` as its prefix during migration, and its existing agent stays reachable with `register name=""`, which means the exact legacy name.
- **Claiming names.** A session's agent is created when it registers through the existing claim path (`insertClaimedAgent`), with `self_enrolled` false. A new column, `agents.oauth_grant`, links it to the grant. A name that is taken by an agent from a different source (a key, machine or other grant), or that is reserved, is refused.
- **Revocation.** Revoking a grant (client `POST /oauth/revoke`, admin `DELETE /oauth/grants/{id}`, or token-reuse detection) revokes its tokens only. The agents it created stay, owned by no live grant. A new grant with exactly the same prefix may take such an agent over: `oauth_grant` then points at the new grant and the agent's watch tokens are deleted, so a logout and re-login with the same prefix gets the same agents back. An agent with agent keys is never taken over. Agents of a live grant, or from keys or machines, stay refused. `registerProfile` rechecks under the name lock that the session's grant still owns the agent.
- **Abandoned grants.** A grant with no unused, unexpired refresh token counts as revoked for takeover and prefix checks (a grant made in the last hour, still waiting for its code exchange, counts as live), and the reaper sets `revoked_at` on it. Removing an agent entirely is `DELETE /agents/{name}`, as today.

## Behavior per tool

| Tool | Identity |
|---|---|
| `register` | Binds the session to `<prefix><name>`, or to the root default when `name` is omitted, and updates that agent's profile |
| `send_message`, `check_inbox`, `ack_message`, `get_watch_token`, `memory_put`, `memory_expire` | The session's bound agent; never bind by themselves |
| `list_agents`, `memory_search` | Need no bound agent, only a valid login |

## Server details

- `StreamableHTTPOptions{Stateless: false, JSONResponse: false, SessionTimeout: 24h}`. `ListRoots` needs the streaming response. The Moat proxy already forwards `Mcp-Session-Id` and streams responses.
- The session-to-agent map and the name locks live in memory. A restart clears them, and clients reconnect and register again.
- `ListRoots` has a 5-second timeout.
- Sanitizing: lowercase; characters outside `[a-z0-9._-]` become `-`; repeated `-` are collapsed and trimmed; at most 48 characters; an empty result is refused.

## Docs and skills

- Both skills drop "use the name from the credential". Step 2 becomes: call `register` at start, adding `name=…` only if another session in the same project already holds the default; call it again whenever a tool answers `call register first…` or `name taken over…`.
- README and `docs/agent-enrollment.md` describe the prefix, the per-session names and the shared-login model.

## Implementation plan

1. **Session identity** (1 day): stateful `/mcp`, the session map, roots resolution, `register(name)`, name locks, and per-tool identity. Tests: two sessions with one token get two agents; same-repo collision; register override; no-roots fallback; reconnect re-derives the name; keys still behave as before.
2. **Grant prefix** (½ day): the schema and migration, the consent prefix field, claiming under the prefix, and grant revocation covering created agents. Tests: migration of existing grants, prefix enforcement, refusal of names from other sources, revocation.
3. **Docs and skills** (½ day).

## Open item

- Codex `roots/list` answer: verify manually (`codex mcp list` after login, then any identity tool). The `register` fallback covers it if Codex returns nothing.

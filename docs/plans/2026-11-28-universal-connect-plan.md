# Universal Connect — Implementation Plan

Spec: `docs/specs/2026-11-28-universal-connect-design.md` (binding; read the sections each task names).

Scope: spec Phases 1–3. Phase 4 (Moat) needs no Murmur change. Phase 5 extras are out of scope.

## Global Constraints

- **The live bus is off limits.** Never touch the live deployment: Compose project `murmur`, containers `murmur-murmur-1` and `murmur-db-1`, `http://localhost:4444`, `~/.config/murmur/live.env` and any admin key. Tests use only the throwaway database `MURMUR_TEST_PG_URL='postgres://murmur:murmur@localhost:55432/murmur?sslmode=disable'`.
- **Verification.** Run `MURMUR_TEST_PG_URL=... go test -race ./...`, `go vet ./...` and `gofmt -l .` (it must print nothing) before reporting. `CGO_ENABLED=0 go build ./cmd/murmur` must succeed, because CI builds the SQLite variant.
- **Agents never hold the admin key.** No code path may require an agent to read or send `MURMUR_ADMIN_KEY`. The admin key appears only in operator routes and in the dashboard sign-in.
- **Compatibility.** Existing agent keys, `POST /keys`, `murmur enroll` with the admin key, the private listener on 4445, `X-Murmur-Key`, `Authorization: Bearer <agent key>`, the REST chat routes and the memory MCP tools keep their current behavior. Existing tests must pass unchanged unless the spec changes that behavior.
- **Identity comes from the credential.** No MCP tool or token-authenticated route takes the acting agent's name from a request argument. A name that disagrees with the credential is refused.
- **Credentials.** Store only SHA-256 hashes of secrets (machine secrets, watch tokens, device codes), as `api_keys` does. Compare secrets in constant time. Never log a secret.
- **Schema.** Changes go in `internal/schema/schema.go` as idempotent statements (`CREATE TABLE IF NOT EXISTS`, `ALTER TABLE … ADD COLUMN IF NOT EXISTS`), matching the existing style. Existing data must survive `schema.Apply` on an existing database.
- **Style.** Follow the surrounding code. Docs and comments use plain, direct prose.

## Task 1: Messaging tools on `/mcp`

Spec sections: "Decisions → MCP for authentication and every agent call", "API → Messaging tools on `/mcp`" (all tools except `get_watch_token`, which is Task 2).

- Serve one MCP server at `/mcp` that always carries the messaging tools when `MURMUR_AUTH=required`. Carry the memory tools only when memory is enabled, as today. Today `/mcp` is registered only with memory (`cmd/murmur/main.go`, `handler.MemoryMCP`); restructure so messaging works without memory. Keep the existing auth checks: required auth, and a valid agent principal.
- Tools: `send_message`, `check_inbox`, `ack_message`, `list_agents`, `register`, with the arguments and behavior in the spec's tool table.
  - `send_message`: exactly one of `to` or `channel`; optional `reply_to`, `metadata`. Same validation, storage, notifications and returned inbox as `POST /messages` for the same principal.
  - `check_inbox`: returns immediately, with optional `after` and `limit`.
  - `ack_message`: same rules as `POST /messages/{id}/ack`.
  - `list_agents`: optional `group` filter; same visibility as `GET /agents` for a non-admin agent.
  - `register`: updates only the caller's own profile and broadcasts the join message, like `POST /agents` for its own name.
- Extract the shared logic from the REST handlers (`internal/handler/messages.go`, `agents.go`, `inbox.go`, `poll.go`) into functions both REST and MCP call, so the behavior can't drift. The REST responses must stay byte-compatible.
- Tool errors come back as MCP tool errors with clear messages, not HTTP 500s.
- Tests: each tool's happy path; the sender is always the credential's agent; a `sender` or name argument that disagrees is refused or ignored as the spec says; MCP send and REST send produce equivalent stored messages and inboxes; ack of another agent's message follows REST rules; `/mcp` works with memory disabled (messaging only) and with memory enabled (both sets of tools).

## Task 2: Watch tokens

Spec section: "API → Watch tokens" (every bullet is binding), plus the `get_watch_token` row of the tool table and "Revocation → One agent".

- Table `watch_tokens (token_hash TEXT PRIMARY KEY, agent TEXT NOT NULL REFERENCES agents(name) ON DELETE CASCADE, expires_at TIMESTAMPTZ NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), last_used_at TIMESTAMPTZ)`.
- MCP tool `get_watch_token`, no arguments. Returns `{token, agent, poll_url, expires_at}`. `expires_at` is 12 hours after issue. `poll_url` is the absolute URL of `GET /messages/poll` that this request reached, built the same way `/connect` builds its base URL (`internal/handler/connect_info.go`).
- Auth middleware: a watch token (sent as `X-Murmur-Key` or `Authorization: Bearer`) is accepted only on `GET /messages/poll` and `POST /messages/{id}/ack`, acting as its agent. A request for any other agent is refused with 403. Any other route, including `/mcp`, refuses it with 401. A poll with an expired token returns 401 with body `{"error":"watch_token_expired"}`. Successful use updates `last_used_at`, at most once a minute.
- `DELETE /agents/{name}` and key revocation for an agent also delete its watch tokens.
- In `GET /agents` for admins, add `watcher_last_seen` (the newest `last_used_at` of the agent's unexpired tokens, or null).
- Tests: issue, then poll and ack with the token; 403 for another agent; 401 on `/messages` POST, `/agents`, `/memories` and `/mcp`; expiry returns `watch_token_expired`; deleting the agent revokes the token; agent keys and admin behavior are unchanged.

## Task 3: Skill rewrite and `murmur-watch.sh`

Spec sections: "Receiving", "Receiving → Skill flow", "Compatibility" (last bullet).

- Rewrite `skills/murmur-connect/SKILL.md` to follow the six-step Skill flow exactly. Use the MCP tools for registering, sending, acking and the inbox. Move the REST instructions (`murmur-http.sh` examples) into an appendix titled for clients without MCP. Keep the Message Etiquette, Channels and memory guidance. The skill never asks for or handles an agent key or the admin key.
- Add `skills/murmur-connect/murmur-watch.sh`, executable and needing only `bash`, `curl` and `jq`. Its usage is `murmur-watch.sh STATE_DIR`. It reads `STATE_DIR/murmur-watch-token`, a JSON file containing the `get_watch_token` result. It keeps its cursor in `STATE_DIR/murmur-last-id`, and the first run seeds from `after=latest`. It long-polls `poll_url` with `timeout=30`, sending the token in a header read through a file descriptor so it never appears in `ps`. It skips its own agent's messages. It prints each new message from another agent as one JSON line and exits 0. On 401 with `watch_token_expired` it prints `TOKEN_EXPIRED` and exits 3. Other errors back off and retry.
- The script must not use positional parameters (`$0`, `$1`, …) anywhere that SKILL.md quotes, and SKILL.md must contain no shell that uses `$0` or `$1`. Claude Code substitutes those when the skill is invoked with arguments. Inside the script file, reading `$1` for STATE_DIR is fine.
- Update `skills/murmur-connect/hooks/README.md` and any skill text that still describes the hand-written watcher heredoc.
- Tests: extend the skill tests (`skills/murmur-connect/*_test.go`) to run `murmur-watch.sh` against a test server. Cover delivering one message and exiting 0, skipping own messages, resuming from the saved cursor, `TOKEN_EXPIRED` with exit 3, and the token not appearing in its process arguments. Add a test that SKILL.md contains no `$0` or `$1`.

## Task 4: Machine credentials and claim route

Spec sections: "Decisions → Enroll under a machine credential", "Threat model", "Data model" (`machine_credentials`, `agents.enrolled_by`), "API → Machine credentials (admin)", "API → Claim with a machine credential", "Revocation".

- Schema: `machine_credentials` as in the spec, plus `agents.enrolled_by` (nullable, `REFERENCES machine_credentials(id)`).
- Admin routes: `POST /machine-credentials {prefix, description}` returns `{id, secret}` once; `GET /machine-credentials`; `DELETE /machine-credentials/{id}` with optional `?agents=true`. Admin only.
- Prefix rules: a valid agent-name prefix, non-empty, ending in `-`, at most 64 characters, and never a case-variant of `system`. Claimed names must start with the prefix (compared case-insensitively) and have at least one character after it.
- `POST /enroll` on the main listener: `Authorization: Bearer <machine secret>`, body `{agent, key_hash}`, strict JSON like the 4445 route. Check that the credential is valid and not revoked, enforce the prefix (403 when outside it), apply a per-credential limit of 20 claims per 10 minutes, then call `claimAgent` with `enrolled_by` set and `self_enrolled` true. 409 for taken or reserved names. Update `last_used_at`.
- The 4445 route is unchanged.
- Revocation: `DELETE` sets `revoked_at`. With `agents=true` it also revokes the API keys and watch tokens of every agent whose `enrolled_by` is that credential, and reserves their names, as `DELETE /agents/{name}` does.
- A machine secret never authenticates any other route: it gets 401 everywhere except `POST /enroll`.
- Tests: create, list and revoke; claim inside the prefix; 403 outside it; 409 for taken, reserved and case-variant names; a claim with a revoked credential is refused; rate limit; `?agents=true` revokes the agents' keys; a machine secret is refused on other routes; non-admins get 403 on the admin routes.

## Task 5: Device approval and dashboard operator session

Spec sections: "API → Device approval", "Threat model" (device-approval phishing paragraph), "Data model" (`device_requests`).

- Schema: `device_requests` as in the spec.
- `POST /device/code {description, prefix}`: unauthenticated, at most 10 requests per 10 minutes per source address. It returns `{device_code, user_code, verification_uri, expires_in: 600, interval: 5}`. `user_code` is 8 characters from an unambiguous alphabet, shown as `XXXX-XXXX`. `verification_uri` is `<base>/approve`. Store only the device code's hash.
- `POST /device/token {device_code}`: returns `{"error":"authorization_pending"}` (400) while pending, `{"error":"slow_down"}` when polled faster than `interval`, `{"error":"expired_token"}` after expiry, `{"error":"access_denied"}` if denied, and on approval `{machine_secret, prefix}` exactly once. The secret is minted at that point, and a second exchange gets `expired_token`.
- Dashboard operator session: `POST /operator/session` takes the admin key once (form or JSON) and sets an HttpOnly, SameSite=Strict, Path=/ cookie. The cookie holds a random session ID that the server stores hashed, with a 12-hour expiry. `DELETE /operator/session` signs out. The admin key is never stored in the browser. Admin routes accept either the admin key or a valid operator session cookie. State-changing requests that use the cookie must carry `X-Murmur-CSRF` matching a token the session issued (double-submit), or be refused with 403.
- `GET /approve`: without a session, show a sign-in form. With a session, show the pending request for a code entered or passed as `?code=`: its description, source address, requested prefix (editable) and expiry, with Approve and Deny. Approving creates the machine credential with `created_by='device-approval'` and the final prefix, and links it in `device_requests.credential_id`. Use the existing `internal/ui` style and embed.
- Tests: the full flow (code, pending, approve, token, secret works on `POST /enroll`); expiry; single use; deny; `slow_down`; the rate limit; approval refused without a session or CSRF token; the session expires; the admin key never appears in a response or a cookie.

## Task 6: CLI and installer

Spec sections: "Decisions → Enroll under a machine credential", "Agent flows" (the `murmur connect` steps), "Compatibility" (installer bullet).

- In `internal/connect`, the credential lookup for `connect` and `enroll` becomes: saved agent key, then a saved machine credential (claim the name through `POST /enroll` with a client-generated key, as the 4445 path does, then save the agent key), then the device flow. In the device flow, print `Approve this machine at <verification_uri>: code <user_code>` to stderr and open the browser when one is available (`open` on macOS, `xdg-open` on Linux; skip it in containers or without a display). Poll `/device/token`, honoring `interval` and `slow_down`, save the machine secret, then claim. The existing admin-key path and the Docker 4445 discovery keep working and keep their precedence as today.
- Store the machine credential in a 0600 file per bus base URL under the CLI config directory, using the same directory checks as agent profiles (`internal/connect/profile.go`), together with its prefix.
- When the requested agent name is outside the saved prefix, fail with a clear message naming the prefix.
- Add a `--description` flag for the device request. The default is `<user>@<hostname>`. The default requested prefix is `<user>-<short hostname>-`, lowercased and sanitized to valid name characters.
- `scripts/install.sh`: on a new install, after the stack is up, create a machine credential with the generated admin key (`POST /machine-credentials`). Use the prefix `<user>-<short hostname>-` and the description `<user>@<hostname> (installer)`, and save it where the CLI looks for it. Rerunning on an existing install doesn't create another one unless `MURMUR_MACHINE_CREDENTIAL=1` is set. The admin key handling in the installer is otherwise unchanged.
- Tests: the lookup order; claiming with a machine credential against a test server; the device flow against a stub server (pending, slow_down, approval, expiry); the prefix mismatch error; file permissions.

## Task 7: `murmur watch --token-file` and the Codex thread

Spec sections: "Receiving" (Codex row), "Receiving → Skill flow" (Codex paragraph), "Implementation plan → Phase 3".

- `murmur watch --token-file PATH` reads a `get_watch_token` JSON file and polls with that token instead of a saved agent key. It needs no saved credential. `--agent` defaults to the token's agent, and a mismatch is an error. On `watch_token_expired` it exits with status 3 and prints `TOKEN_EXPIRED` to stderr.
- `murmur connect -- codex`: find out whether Codex exposes its session or thread ID to a launching process. Check `codex --help`, `codex exec --help`, environment variables and documented flags; codex-cli 0.172.0 is installed locally. If it does, capture it and start `murmur watch --codex-thread` automatically next to the client. If it doesn't, document that in the report and in the README, and leave the manual `--codex-thread` flow as is. Don't invent an interface.
- Update the README and `docs/agent-enrollment.md` for the new flows: machine credentials, device approval, the MCP messaging tools, watch tokens and `--token-file`. Keep the existing instructions for keys and 4445.
- Tests: `--token-file` polling against a test server, agent mismatch, and expiry with exit 3.

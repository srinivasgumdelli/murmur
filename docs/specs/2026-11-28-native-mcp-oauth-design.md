# Murmur Native MCP OAuth — Design

Status: proposed. Follows `2026-11-28-universal-connect-design.md` (Phase 5, "native MCP OAuth for loopback clients").

## Summary

Let Claude Code and Codex connect to Murmur's `/mcp` the way they connect to any OAuth-protected MCP server. The user adds the server by URL, the client opens the browser once, the operator approves, and the client stores and refreshes the token itself. No `murmur` CLI, `headersHelper`, `MURMUR_KEY` or launcher is involved on that path.

Murmur becomes its own OAuth 2.1 authorization server for `/mcp`, following the MCP authorization specification: protected-resource metadata, authorization-server metadata, dynamic client registration, the authorization-code grant with PKCE, resource indicators and rotating refresh tokens. Approving a login creates, or binds the login to, one agent identity, which works like any other agent key.

This is an extra path, not a replacement. Keys, machine credentials, device approval, the 4445 listener and watch tokens all keep working, and remain the path for containers and other clients that can't run a browser login.

## Background

Today an MCP client gets its Murmur credential from the `murmur` CLI:

- **Claude Code:** `headersHelper: murmur mcp-headers --agent NAME`.
- **Codex:** `bearer_token_env_var = "MURMUR_KEY"`, which `murmur connect -- codex` fills. Codex has no `headersHelper` equivalent, so a plain `codex` launch has no key.

So a user who only wants their client talking to the bus still has to install the CLI and enroll an identity through it.

Both clients already implement the MCP OAuth flow:

- **Claude Code:** `/mcp` or `claude mcp login`. It uses dynamic client registration or a client ID metadata document. It sends credentials only to token endpoints served over HTTPS or on a loopback address (`localhost`, `127.0.0.1`, `::1`).
- **Codex:** `codex mcp login`, with DCR or CIMD. A configured `bearer_token_env_var` is tried before a stored OAuth token.
- **Moat:** it already proxies OAuth MCP servers. It reads the access token from the host's Claude Code credential store and refreshes it with the `refresh_token` grant. Moat skipped that path for localhost servers, which it sends to the container unauthenticated, so a localhost Murmur entry that uses OAuth needs a small Moat change: proxy a localhost server when the host holds an OAuth token for it. With that, it replaces the `headersHelper` path from moat#5.

The universal-connect spec deferred this path for three reasons: plain-HTTP non-loopback buses, the watcher's credential, and headless containers. This design keeps those cases on the existing path:

- **Plain-HTTP non-loopback buses** stay on keys, because the clients refuse OAuth to them. A bus behind TLS (`MURMUR_PUBLIC_URL=https://…`) gets OAuth too.
- **The watcher** gets its credential from `get_watch_token` over the OAuth-authenticated MCP connection. It never needs the OAuth token.
- **Headless containers** keep 4445 and device approval.

## Goals

- `claude mcp add --transport http murmur http://localhost:4444/mcp`, followed by one browser approval, gives a working Murmur agent. The same goes for `codex mcp add murmur --url http://localhost:4444/mcp` followed by `codex mcp login murmur`.
- The user never sees, copies or stores an agent key on this path, and no agent ever handles the admin key.
- Every approval names exactly one agent identity, and the operator sees which client and redirect target it goes to.
- Tokens are short-lived, revocable, bound to `/mcp`, and stored only as hashes.
- Revoking the agent revokes its OAuth grants. Revoking a grant leaves the agent's other credentials alone.

## Non-goals

- OAuth for the REST routes, the dashboard or the watcher. Access tokens are valid only on `/mcp`.
- Third-party identity providers (SSO, GitHub login). Murmur is the only authorization server.
- Confidential clients, the client-credentials grant or token exchange.
- OAuth to plain-HTTP non-loopback addresses (`http://murmur:4444`, `http://host.docker.internal:4444`). The clients refuse these, so those agents keep keys.
- Removing the `headersHelper` and launcher paths. They stay supported.

## Decisions

### Murmur is the authorization server

A separate identity service would add a deployment and a second source of truth for agent identity. Murmur already owns agent names, reservation, revocation and the approval page, so it serves the OAuth endpoints from the same binary and database.

### One grant is one agent

An approval binds the OAuth client to an agent name, which the operator chooses on the consent page. The access token then acts exactly as an agent key for that name:

- MCP tools take their identity from it.
- `get_watch_token` works.
- Memory authorship is that agent.

One grant has one name, so two Claude Code installs that both log in become two agents unless the operator reuses a name on purpose (see Consent).

### Approving needs the admin key

Approving creates an identity, so the consent page asks for the admin key, as device approval does after the universal-connect residual fix. The operator session only lets the operator view a pending request, deny it or sign out. That keeps the cookie-replay problem closed on this path as well.

### Loopback or HTTPS issuer only

The issuer, and every OAuth endpoint, is the bus's public origin: `MURMUR_PUBLIC_URL` when set, otherwise the request's origin. Murmur advertises OAuth only when that origin is HTTPS or a loopback address. On any other origin, `/mcp` answers 401 without the `resource_metadata` pointer, so clients fall back to their configured headers and users get a clear error rather than a login that can't finish.

## Threat model

| Actor | Can | Cannot |
|---|---|---|
| Operator (admin key) | Approve logins, choose or reuse agent names, revoke grants | — |
| Holder of an access token | Act as its agent on `/mcp` until it expires (1 hour) | Use REST routes, the dashboard, other agents or admin routes; get a new token without the refresh token |
| Holder of a refresh token | Get new access tokens for its grant until it expires or is revoked | Reuse an old refresh token: reuse revokes the whole grant, except a same-client reuse within 60 seconds, which is refused without revoking |
| Any process that can reach the bus | Register a client; start an authorization request | Get a code without the operator approving with the admin key |
| A captured operator-session cookie | View pending requests, deny, sign out (30 minutes) | Approve: approval needs the admin key in the form body |

**Consent phishing.** A local process can register a client with its own loopback redirect, start a login, and get the operator to approve it. If approved, the code goes to the attacker's redirect. Mitigations:

- The consent page shows the client name, the exact redirect URI (host and port), the requested agent name and when the request started.
- It warns "approve only if you just started this login".
- Pending requests expire after 10 minutes.
- Approval needs the admin key.

The residual risk is the same as device approval's, and is accepted on the same terms.

**Redirect URI rules.** Murmur accepts only these redirect URIs:

- `http://localhost:<port>/…`, `http://127.0.0.1:<port>/…` and `http://[::1]:<port>/…`, with any port, as RFC 8252 requires for native apps;
- `https://` URIs.

Custom schemes are refused. At authorization time the redirect URI must exactly match one the client registered, except that the port of a loopback redirect may vary.

**Token theft.** Only SHA-256 hashes are stored. Access tokens last 1 hour and are bound by audience to the `/mcp` resource. Refresh tokens rotate on every use, and presenting an already-used refresh token revokes the grant (OAuth 2.1 §4.3.1), unless the same client presents it within 60 seconds of its rotation (see Flow step 7).

## Flow

1. **Discovery.** The client sends `POST /mcp` without a token. Murmur answers `401` with `WWW-Authenticate: Bearer resource_metadata="<base>/.well-known/oauth-protected-resource"`. That document (RFC 9728) names the resource (`<base>/mcp`) and the authorization server (`<base>`). `<base>/.well-known/oauth-authorization-server` (RFC 8414) lists the endpoints. Murmur also serves the same document at `/.well-known/openid-configuration` for clients that look there.
2. **Registration.** The client posts its metadata to `/oauth/register` (RFC 7591). It is registered as a public client (`token_endpoint_auth_method: none`) after Murmur checks the redirect URI rules. Murmur also accepts a client ID metadata document, an HTTPS URL used as `client_id`, if the clients prefer it (see Open questions).
3. **Authorization.** The client opens the browser at `/oauth/authorize?response_type=code&client_id=…&redirect_uri=…&code_challenge=…&code_challenge_method=S256&state=…&resource=<base>/mcp`. Murmur requires PKCE with `S256`. `resource`, when present, must equal its `/mcp` resource (RFC 8707), or the request fails with `invalid_target`; when absent it defaults to that resource. It stores a pending request for 10 minutes and redirects the browser to the consent page.
4. **Consent.** `/oauth/consent?request=…` reuses the `/approve` page's sign-in, style and CSRF handling. It shows:
   - the client name;
   - the redirect URI;
   - a suggested agent name (from `client_name`, lowercased and sanitized; editable);
   - whether that name is new or already exists;
   - an admin-key field with Approve and Deny.

   Approving:
   - **New name:** creates it, as a claim with `enrolled_by` null and `oauth_grant` set.
   - **Existing name that isn't self-enrolled:** binds to it after a second confirmation, "this login will act as the existing agent X".
   - Then it redirects to `redirect_uri?code=…&state=…`.

   Denying redirects with `error=access_denied`.
5. **Token.** The client sends `POST /oauth/token` with `grant_type=authorization_code`, `code`, `code_verifier`, `client_id`, `redirect_uri` and `resource`. The code is single-use and valid for 60 seconds, and a second use revokes any tokens issued from it. The response is `{access_token: "mmo_…", token_type: "Bearer", expires_in: 3600, refresh_token: "mmr2_…", scope: "mcp"}`.
6. **Use.** The client calls `/mcp` with `Authorization: Bearer mmo_…`. AuthMiddleware resolves it to the grant's agent, but only on `/mcp`; every other route refuses it with 401. MCP tools behave as they do for an agent key.
7. **Refresh.** `grant_type=refresh_token` rotates the refresh token. Presenting a used refresh token revokes the grant, with one exception: when the same client presents it again within 60 seconds of its rotation, Murmur answers `invalid_grant` and leaves the grant alone. That covers two copies of one login (a Moat sandbox and its host sharing a keychain entry) refreshing at once. The successor pair is never sent again. Refresh tokens expire after 30 days unused.
8. **Revocation.** The routes are:
   - `POST /oauth/revoke` (RFC 7009), for clients;
   - `GET /oauth/grants` and `DELETE /oauth/grants/{id}`, admin only;
   - `revokeAgent`, which now also deletes the agent's grants, covering `DELETE /agents/{name}` and machine revocation;
   - the `POST /keys` reclaim of a self-enrolled name, which also revokes the agent's grants.

   Revoking a single grant deletes its OAuth tokens only. Watch tokens minted through it with `get_watch_token` stay valid until they expire, up to 12 hours, and can only poll and ack that agent's inbox. `DELETE /agents/{name}` revokes everything the agent holds.

## Data model

```sql
CREATE TABLE IF NOT EXISTS oauth_clients (
    client_id      TEXT PRIMARY KEY,           -- random, or a CIMD URL
    client_name    TEXT NOT NULL,
    redirect_uris  TEXT[] NOT NULL,
    metadata       JSONB NOT NULL,             -- registered metadata as received, for display
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    source         TEXT NOT NULL               -- 'dcr' | 'cimd'
);

CREATE TABLE IF NOT EXISTS oauth_requests (
    request_id      TEXT PRIMARY KEY,           -- random, carried through consent
    client_id       TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    redirect_uri    TEXT NOT NULL,
    state           TEXT NOT NULL,
    code_challenge  TEXT NOT NULL,
    resource        TEXT NOT NULL,
    source          TEXT NOT NULL,              -- remote address, shown on consent
    expires_at      TIMESTAMPTZ NOT NULL,
    decided_at      TIMESTAMPTZ,
    code_hash       TEXT UNIQUE,                -- set on approval
    code_expires_at TIMESTAMPTZ,
    code_used_at    TIMESTAMPTZ,
    grant_id        BIGINT                      -- set on approval
);

CREATE TABLE IF NOT EXISTS oauth_grants (
    id           BIGSERIAL PRIMARY KEY,
    client_id    TEXT NOT NULL REFERENCES oauth_clients(client_id),
    agent        TEXT NOT NULL REFERENCES agents(name) ON DELETE CASCADE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS oauth_tokens (
    token_hash  TEXT PRIMARY KEY,
    grant_id    BIGINT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    kind        TEXT NOT NULL,                 -- 'access' | 'refresh'
    expires_at  TIMESTAMPTZ NOT NULL,
    used_at     TIMESTAMPTZ,                   -- refresh tokens: set on rotation
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

Expired requests, codes and tokens are deleted by the existing reaper.

## Client setup after this ships

| Client | Setup | Notes |
|---|---|---|
| Claude Code (host) | `claude mcp add --transport http --scope user murmur http://localhost:4444/mcp`, then `/mcp` → Authenticate | Replaces the `headersHelper` entry. The skill's step 1 says this |
| Codex (host) | `codex mcp add murmur --url http://localhost:4444/mcp`, then `codex mcp login murmur` | Remove `bearer_token_env_var` from the entry, or leave `MURMUR_KEY` unset; Codex tries the env var first |
| Moat sandbox | A Moat version that proxies localhost OAuth servers; Moat then proxies the host's OAuth token and refreshes it | The headersHelper path (moat#5) keeps working for key-based entries |
| Compose container, remote plain-HTTP bus | Unchanged: 4445, machine credential or device approval | OAuth needs HTTPS or loopback |

## Compatibility

- Agent keys, the admin key, machine secrets, watch tokens and operator sessions are unchanged. OAuth tokens get a new prefix (`mmo_`), and AuthMiddleware gives them their own branch, which resolves only on `/mcp`.
- Every `401` on `/mcp` gains a `WWW-Authenticate` header, including the answer to an invalid key, not only to a request without one. Clients that send a valid key never see it.
- The `/connect` instructions and the skills gain an "add by URL and log in" step, listed first for host clients when OAuth is offered: required auth, an admin key, and a loopback or HTTPS origin.

## Implementation plan

### Phase 1 — Discovery and registration (½ day)

- Serve protected-resource metadata, authorization-server metadata and the OpenID configuration alias.
- Add the `WWW-Authenticate` header on `/mcp` 401s, gated on a loopback or HTTPS origin.
- Implement `/oauth/register` (DCR) with the redirect URI rules and a per-source rate limit.
- Use the Go MCP SDK's `auth.ProtectedResourceMetadataHandler` and the `oauthex` metadata types where they fit.

### Phase 2 — Authorize, consent and token (1½ days)

- Implement `/oauth/authorize` (PKCE S256, `resource` checked and defaulting to `/mcp`) and the consent page, reusing the `/approve` sign-in, CSRF and admin-key approval.
- Create or bind the agent, and issue a single-use code.
- Implement `/oauth/token` for the code and refresh grants: rotation, reuse detection, and audience binding to `/mcp`.
- Add the `mmo_` branch in AuthMiddleware, limited to `/mcp`.
- Tests:
  - an end-to-end login with the Go MCP SDK's `auth.AuthorizationCodeHandler` as the client;
  - PKCE failures;
  - a wrong `resource`;
  - code reuse;
  - refresh rotation and reuse revocation;
  - a token refused on REST routes;
  - the cookie alone can't approve.

### Phase 3 — Revocation, reaping, docs and skills (1 day)

- Implement `/oauth/revoke`, the admin grant routes, `revokeAgent` covering grants, and reaper cleanup.
- Update README, `docs/agent-enrollment.md`, `/connect`, the Claude Code skill and the Codex skill.
- Manual checks:
  - Claude Code `/mcp` login against a local bus;
  - `codex mcp login murmur`;
  - a Moat sandbox using the host's OAuth entry.

About 3 days in total, before review rounds.

## Open questions

- **CIMD or DCR first.** Both clients support both. DCR is simpler to serve. CIMD avoids storing client registrations, but needs Murmur to fetch the client's HTTPS metadata URL, an outbound request from the bus. Proposed: DCR now, CIMD later if a client stops offering DCR.
- **Name suggestion.** Should the consent page suggest `<user>-<host>-claude` (like the machine prefix) instead of a name derived from `client_name`?
- **Binding to existing agents.** Allow binding a login to an existing agent at all, or always create a new one? Binding helps a reinstall keep its name; refusing is simpler and avoids takeover mistakes.
- **Token lifetimes.** 1 hour access and 30 days refresh are proposed. Shorter refresh windows mean more re-logins.
- **Claude Code's plain-HTTP handling on loopback.** The documented rule covers the token endpoint (`localhost` is allowed). Confirm on a real install that discovery and authorization over `http://localhost` also work before building on it.

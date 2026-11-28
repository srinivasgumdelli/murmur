# Native MCP OAuth — Implementation Plan

Spec: `docs/specs/2026-11-28-native-mcp-oauth-design.md` (binding). Background: `docs/specs/2026-11-28-universal-connect-design.md`.

## Rulings on the spec's open questions

- **Registration:** dynamic client registration only. Don't build CIMD; `client_id_metadata_document_supported` is omitted from metadata.
- **Name suggestion:** derive the name from `client_name`: lowercased, with characters outside `[a-z0-9._-]` replaced by `-`, runs of `-` collapsed, trimmed, and capped at 48 characters, falling back to `mcp-client`. If that name is taken, suggest `<name>-2`, `-3` and so on. The operator can edit it.
- **Binding to existing agents:** allowed only for an existing agent that is not self-enrolled and not reserved-only, after a second confirmation on the consent page. Self-enrolled names and reserved names are refused.
- **Lifetimes:** access tokens 1 hour, refresh tokens 30 days, codes 60 seconds, pending requests 10 minutes.
- **Plain HTTP on loopback:** advertise OAuth on loopback HTTP origins as the spec says. Task 4 records the manual check with a real Claude Code install as an open item for the operator.

## Global Constraints

- **The live bus is off limits.** Never touch the live deployment: Compose project `murmur`, containers `murmur-murmur-1` and `murmur-db-1`, `http://localhost:4444`, `~/.config/murmur/live.env` and any real admin key. Tests use only the throwaway database named in each task (`postgres://murmur:murmur@localhost:55432/<db>?sslmode=disable`).
- **Verification.** Run `go test -race ./...` with `MURMUR_TEST_PG_URL`, `go vet ./...` and `gofmt -l .` (it must print nothing) before reporting. `CGO_ENABLED=0 go build ./cmd/murmur` must succeed.
- **Agents never hold the admin key.** Approval on the consent page needs the admin key in the form body, as `POST /device/approve` does (`decideDevice` in `internal/handler/device.go`). The operator-session cookie alone may only view, deny or sign out.
- **Credentials.** Store only SHA-256 hashes of codes, access tokens and refresh tokens. Compare secrets in constant time. Never log a secret. Token prefixes: access `mmo_`, refresh `mmr2_`.
- **Scope of OAuth tokens.** An `mmo_` access token authenticates only `/mcp` (any method on that exact path), acting as its grant's agent. It gets 401 on every other route, in every auth mode. Refresh tokens authenticate nothing; they are only accepted at `/oauth/token`.
- **Compatibility.** Agent keys, the admin key, machine secrets (`mmc_`), watch tokens (`mmw_`), operator sessions, device approval, 4445, the REST routes and the existing MCP tools keep their current behavior. Existing tests pass unchanged unless the spec changes that behavior.
- **Origins.** The issuer and endpoint URLs come from `requestBaseURL` (`internal/handler/connect_info.go`), which honors `MURMUR_PUBLIC_URL`. OAuth is advertised (metadata served, `WWW-Authenticate` on `/mcp` 401s) only when that origin is HTTPS or a loopback host (`localhost`, `127.0.0.1`, `::1`). Otherwise the metadata routes return 404 and `/mcp` 401s carry no `resource_metadata`.
- **Schema.** Changes go in `internal/schema/schema.go` as idempotent statements, matching the existing migrations style. Existing data must survive `schema.Apply`.
- **Style.** Follow the surrounding code. Docs use plain, direct prose.

## Task 1: Schema, discovery and dynamic client registration

Spec sections: "Flow" steps 1–2, "Data model", "Threat model → Redirect URI rules", "Decisions → Loopback or HTTPS issuer only".

- Add all four tables from the spec's Data model (`oauth_clients`, `oauth_requests`, `oauth_grants`, `oauth_tokens`) now, so later tasks build on one schema. `oauth_requests.grant_id` references `oauth_grants(id) ON DELETE CASCADE`. Add an index on `oauth_tokens(grant_id)` and one on `oauth_grants(agent)`.
- `GET /.well-known/oauth-protected-resource` (RFC 9728) returns `{resource: "<base>/mcp", authorization_servers: ["<base>"], bearer_methods_supported: ["header"], scopes_supported: ["mcp"]}`. Also serve it at `/.well-known/oauth-protected-resource/mcp`.
- `GET /.well-known/oauth-authorization-server` (RFC 8414), aliased at `/.well-known/openid-configuration`, returns:
  - `issuer: <base>`;
  - `authorization_endpoint: <base>/oauth/authorize`;
  - `token_endpoint: <base>/oauth/token`;
  - `registration_endpoint: <base>/oauth/register`;
  - `revocation_endpoint: <base>/oauth/revoke`;
  - `response_types_supported: ["code"]`;
  - `grant_types_supported: ["authorization_code", "refresh_token"]`;
  - `code_challenge_methods_supported: ["S256"]`;
  - `token_endpoint_auth_methods_supported: ["none"]`;
  - `scopes_supported: ["mcp"]`.

  Use the Go MCP SDK's `oauthex` metadata types and `auth.ProtectedResourceMetadataHandler` where they fit.
- `/mcp` 401 responses gain `WWW-Authenticate: Bearer resource_metadata="<base>/.well-known/oauth-protected-resource"` when OAuth is advertised (see Origins). The response bodies and status codes are unchanged.
- `POST /oauth/register` (RFC 7591):
  - **Public clients only.** Refuse `token_endpoint_auth_method` other than `none` or absent with `invalid_client_metadata`.
  - **Grants and responses.** Require `grant_types` to be a subset of `authorization_code` and `refresh_token`, and `response_types` a subset of `code`.
  - **Redirect URIs.** Require at least one, each `https://` or `http://` on a loopback host (`localhost`, `127.0.0.1`, `[::1]`), with no fragment and no userinfo. Refuse custom schemes with `invalid_redirect_uri`.
  - **Client name.** Required. Trim it and cap it at 100 characters; refuse control and bidi or format characters, using the same rule as `validDeviceDescription`.
  - **Storage and response.** Store the client with a random `client_id` (`mmcl_` plus 32 hex characters) and `source='dcr'`. Return 201 with the registered metadata and `client_id`, and no secret.
  - **Limits.** At most 20 registrations per 10 minutes per source address; return 429 with `{"error":"slow_down"}`. The body is capped at 16 KiB.
- AuthMiddleware lets the `/.well-known/*` OAuth metadata routes and `POST /oauth/register` through unauthenticated in every auth mode.
- Test DB: `murmur_o1`.
- Tests:
  - the metadata documents and their 404 on a non-loopback HTTP origin;
  - the header on `/mcp` 401;
  - registration success, every refusal and the rate limit;
  - that a client with a loopback redirect on any port is stored as registered.

## Task 2: Authorize, consent, token and `mmo_` authentication

Spec sections: "Flow" steps 3–7, "Decisions → One grant is one agent", "Decisions → Approving needs the admin key", "Threat model". Builds on Task 1's schema and client storage.

- `GET /oauth/authorize`:
  - **Required parameters:** `response_type=code`, a registered `client_id`, `redirect_uri`, `code_challenge` with `code_challenge_method=S256`, `state`, and `resource` equal to `<base>/mcp` (RFC 8707). `scope`, if present, must be `mcp`.
  - **Redirect URI match:** `redirect_uri` must exactly match a registered URI. The one exception is the port of a loopback `http` URI, which may differ.
  - **Errors before the redirect URI is validated** (unknown client, bad `redirect_uri`) render an error page and never redirect. Errors after it redirect with `error=…&state=…` (RFC 6749 §4.1.2.1).
  - **Success** stores a pending request (10 minutes) with the source address, then redirects to `/oauth/consent?request=<id>`. Authorization is rate-limited per source address, 20 per 10 minutes.
- `/oauth/consent`:
  - **Shared approval page code.** It reuses `/approve`'s operator sign-in, CSRF token, templates, CSP and escaping (`internal/ui`, `internal/handler/operator_session.go`, `device.go`). Extend `operatorSessionRoute` to cover `GET /oauth/consent` and `POST /oauth/consent/approve|deny`.
  - **What it shows:** the client name, the exact redirect URI, the source address, when the request started, a suggested agent name (editable, per the name ruling), and whether the name is new or existing.
  - **Admin key and warning.** An admin-key password field with no `name` attribute, posted by script as in `approve.html`, and a warning to approve only a login you just started.
  - **Approve:**
    - checks the admin key in the body (constant time), or accepts the admin key header without a session;
    - **new name:** creates the agent through the claim path with `self_enrolled` false;
    - **existing name:** allowed only as the name ruling says, with a second confirmation;
    - creates a grant, stores the hash of a single-use code (60 seconds), and redirects to `redirect_uri?code=…&state=…`.
  - **Deny** redirects with `error=access_denied&state=…`. Both decisions are single-use per request.
- `POST /oauth/token` (form-encoded, RFC 6749):
  - `grant_type=authorization_code` checks `code`, the `code_verifier` against S256, and that `client_id`, `redirect_uri` and `resource` match the request.
    - It issues `{access_token: "mmo_…", token_type: "Bearer", expires_in: 3600, refresh_token: "mmr2_…", scope: "mcp"}` with `Cache-Control: no-store`.
    - Reusing a code revokes the grant.
  - `grant_type=refresh_token` rotates the token: the old one is marked used and a new pair is issued.
    - Presenting an already-used refresh token revokes the whole grant.
    - Refresh tokens expire 30 days after issue. `client_id` must match the grant.
  - Errors follow RFC 6749 §5.2 (`invalid_grant`, `invalid_request`, `invalid_client`, `unsupported_grant_type`) with HTTP 400.
- AuthMiddleware: add an `mmo_` branch, after the `api_keys` lookup misses, like the `mmw_` branch for watch tokens.
  - A valid, unexpired access token of an unrevoked grant authenticates only the exact path `/mcp`, as the grant's agent, with `admin=false`.
  - It gets 401 on every other route.
  - An expired token gets 401 with `WWW-Authenticate: Bearer error="invalid_token"` and the `resource_metadata` pointer.
  - Update `grant.last_used_at` at most once a minute.
  - `keyRevoked` treats a revoked grant or a deleted token as revoked.
- `get_watch_token` and every MCP tool work with an `mmo_` principal exactly as with an agent key.
- Test DB: `murmur_o2`.
- Tests:
  - an end-to-end login using the Go MCP SDK's `auth.AuthorizationCodeHandler` as the client against real handlers: DCR, authorize, consent approve with the admin key, token, a `/mcp` tools/list, `get_watch_token`, refresh;
  - PKCE failures, a wrong or missing `resource`, a redirect mismatch (and the loopback port exception), and code reuse revoking the grant;
  - refresh rotation, and reuse revoking the grant;
  - an `mmo_` token refused on REST routes and on admin routes;
  - a cookie plus CSRF without the admin key can't approve;
  - deny;
  - expiry, and existing-name binding rules.

## Task 3: Revocation, admin grant routes and reaping

Spec sections: "Flow" step 8, "Data model" (reaper sentence), "Threat model". Builds on Task 1's schema. Task 2 is the token issuer; tests here insert grants and tokens directly.

- `POST /oauth/revoke` (RFC 7009), form-encoded:
  - It takes `token`, an optional `token_type_hint` and `client_id`, and revokes the token's grant when the token belongs to that client.
  - It always returns 200 for unknown tokens.
  - It is rate-limited per source address.
- Admin routes (admin key header only, like `/machine-credentials`):
  - `GET /oauth/grants` lists id, client name, `client_id`, redirect URIs, agent, `created_at`, `last_used_at` and `revoked_at`, without tokens.
  - `DELETE /oauth/grants/{id}` sets `revoked_at` and deletes the grant's tokens. It is idempotent.
- `revokeAgent` (`internal/handler/agents.go`) also revokes every grant for the agent and deletes their tokens. That covers `DELETE /agents/{name}` and `DELETE /machine-credentials/{id}?agents=true`. The `POST /keys` reclaim path in `issueKey` does the same.
- Reaper (`internal/handler/reaper.go`) deletes:
  - expired or decided `oauth_requests` older than 1 day;
  - expired `oauth_tokens`;
  - `oauth_clients` with no grants and no pending requests that are older than 30 days.
- Test DB: `murmur_o3`.
- Tests:
  - revoke by access and by refresh token;
  - the wrong `client_id` leaves the grant alone;
  - an unknown token gets 200;
  - the admin list and delete, and non-admins refused;
  - `DELETE /agents` and machine revocation revoke grants;
  - reclaim revokes grants;
  - the reaper removes exactly the stale rows.

## Task 4: Docs, `/connect` and both skills

Spec sections: "Client setup after this ships", "Compatibility", "Summary".

- **README.md, `docs/agent-enrollment.md` and DESIGN.md:** add the OAuth path for host clients as the first option when the bus is loopback or HTTPS.
  - It covers Claude Code (`claude mcp add --transport http --scope user murmur <base>/mcp`, then `/mcp` → Authenticate) and Codex (`codex mcp add murmur --url <base>/mcp`, then `codex mcp login murmur`, without `bearer_token_env_var`).
  - It covers the operator consent page, revocation (`GET`/`DELETE /oauth/grants`), and what stays on keys (containers, plain-HTTP non-loopback buses).
  - Moat needs no change.
- **`GET /connect`** (`internal/handler/connect_info.go`): when the request origin is loopback or HTTPS, the first step becomes "add the MCP server by URL and log in", with the two commands. The `murmur connect` path stays as the alternative. Update its tests.
- **Repo Claude skill** (`skills/murmur-connect/SKILL.md`): step 1 offers the URL-and-login path first, then the launcher.
- **Codex skill:** add the repo file `docs/codex-skill/murmur-connect/` as a copy of the user's current Codex skill.
  - Copy it from `/Users/sri/.codex/skills/murmur-connect/`: SKILL.md, `agents/openai.yaml`, `scripts/murmur-poll.sh` and `scripts/murmur-watch.py`.
  - Update its step 1 the same way.
  - Add a `skills/murmur-connect` test-style check that the Codex SKILL.md has no `$0`/`$1` substitutions.
  - Don't modify files under `~/.codex` or `~/.claude`; the controller installs them after merge.
- **Open item:** record in the report and in `docs/agent-enrollment.md` that the operator should confirm a real Claude Code `/mcp` login over `http://localhost` works, since only the token-endpoint rule is documented.
- Test DB: `murmur_o4` (if needed).
- Tests: the `/connect` text for a loopback origin and a non-loopback HTTP origin.

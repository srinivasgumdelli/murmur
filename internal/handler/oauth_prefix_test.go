package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/srinivasgumdelli/murmur/internal/model"
	"github.com/srinivasgumdelli/murmur/internal/schema"
)

func TestGrantPrefixMigration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// Put the database back in its shape before prefixes, with one login.
	exec(`ALTER TABLE agents DROP COLUMN oauth_grant`)
	exec(`ALTER TABLE oauth_grants DROP COLUMN prefix`)
	exec(`ALTER TABLE oauth_grants ALTER COLUMN agent SET NOT NULL`)
	exec(`INSERT INTO oauth_clients (client_id, client_name, redirect_uris, metadata, source) VALUES ('mmcl_old', 'Claude Code', '{http://localhost/cb}', '{}', 'dcr')`)
	exec(`INSERT INTO agents (name, session_id, role, description) VALUES ('murmur-cld', 's', 'reviewer', 'kept')`)
	exec(`INSERT INTO oauth_grants (client_id, agent) VALUES ('mmcl_old', 'murmur-cld')`)
	exec(`INSERT INTO oauth_tokens (token_hash, grant_id, kind, expires_at) SELECT $1, id, 'access', now() + interval '1 hour' FROM oauth_grants`,
		hashKey("mmo_legacy"))

	for range 2 {
		if err := schema.Apply(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	var prefix, description string
	var agent *string
	if err := pool.QueryRow(ctx, `SELECT g.prefix, g.agent, a.description FROM oauth_grants g JOIN agents a ON a.name = g.agent`).
		Scan(&prefix, &agent, &description); err != nil || prefix != "murmur-cld-" || agent == nil || *agent != "murmur-cld" || description != "kept" {
		t.Fatalf("migrated grant: %q %v %q %v", prefix, agent, description, err)
	}
	// New grants carry only a prefix, and agents record their grant.
	exec(`INSERT INTO oauth_grants (client_id, prefix) VALUES ('mmcl_old', 'sri-claude-')`)
	exec(`UPDATE agents SET oauth_grant = (SELECT id FROM oauth_grants WHERE prefix = 'sri-claude-') WHERE name = 'murmur-cld'`)
	exec(`UPDATE agents SET oauth_grant = NULL`)

	// The migrated login still works, and its old agent is reachable.
	b := startMessagingBus(t, ctx, pool, nil)
	s := b.rootsSession("mmo_legacy", "file:///Users/sri/Repos/murmur")
	if got := b.enter(s); got != "murmur-cld-murmur" {
		t.Fatalf("migrated login's default agent %s", got)
	}
	out := decodeJSON[model.Agent](t, b.call(s, "register", map[string]any{"role": "reviewer", "name": ""}, false))
	if out.Name != "murmur-cld" || b.watchAgent(s) != "murmur-cld" {
		t.Fatalf("legacy agent %+v", out)
	}
}

func TestGrantRevocationKeepsSessionAgents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	b := startMessagingBus(t, ctx, pool, nil)
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	clientOf := func(grant int64) string {
		t.Helper()
		var client string
		if err := pool.QueryRow(ctx, `SELECT client_id FROM oauth_grants WHERE id = $1`, grant).Scan(&client); err != nil {
			t.Fatal(err)
		}
		return client
	}

	b.enroll("rv")
	grantID, token := b.grant("rv-", "rv")
	alpha := b.rootsSession(token, "file:///w/alpha")
	beta := b.rootsSession(token, "file:///w/beta")
	b.call(alpha, "register", map[string]any{"role": "reviewer", "description": "alpha work"}, false)
	b.enter(beta)
	b.watchAgent(alpha)
	gamma := b.rootsSession(token, "file:///w/gamma")
	b.enter(gamma)
	// An operator key on a session agent keeps it from any takeover.
	if status, body := b.rest(http.MethodPost, "/keys", messagingTestAdmin, `{"agent":"rv-gamma"}`); status != http.StatusCreated {
		t.Fatalf("key for rv-gamma: %d %s", status, body)
	}
	status, body := b.rest(http.MethodGet, "/oauth/grants", messagingTestAdmin, "")
	var grants []oauthGrantView
	if err := json.Unmarshal(body, &grants); status != http.StatusOK || err != nil || len(grants) != 1 ||
		!slices.Equal(grants[0].Agents, []string{"rv-alpha", "rv-beta", "rv-gamma"}) || grants[0].Prefix != "rv-" {
		t.Fatalf("grants: %d %s", status, body)
	}

	// A client logout (RFC 7009) revokes the grant's tokens, nothing else.
	form := url.Values{"token": {token}, "client_id": {clientOf(grantID)}}.Encode()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, b.server.URL+"/oauth/revoke", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	if n := count(`SELECT count(*) FROM oauth_grants WHERE id = $1 AND revoked_at IS NOT NULL`, grantID); n != 1 {
		t.Fatal("grant not revoked")
	}
	if n := count(`SELECT count(*) FROM oauth_tokens WHERE grant_id = $1`, grantID); n != 0 {
		t.Fatalf("%d tokens survive", n)
	}
	if _, err := alpha.CallTool(ctx, &mcp.CallToolParams{Name: "check_inbox"}); err == nil {
		t.Fatal("a session of a revoked grant still works")
	}
	if n := count(`SELECT count(*) FROM agents WHERE name IN ('rv-alpha', 'rv-beta', 'rv-gamma') AND oauth_grant = $1`, grantID); n != 3 {
		t.Fatalf("%d agents kept", n)
	}
	if n := count(`SELECT count(*) FROM reserved_agent_names WHERE name IN ('rv-alpha', 'rv-beta', 'rv')`); n != 0 {
		t.Fatalf("%d names reserved", n)
	}
	if n := count(`SELECT count(*) FROM api_keys WHERE agent = 'rv'`); n != 1 {
		t.Fatalf("legacy agent has %d keys", n)
	}

	rvKey := b.enroll("rv-sender")
	b.restSend(rvKey, `{"sender":"rv-sender","to":"rv-alpha","message":"while you were out"}`)
	// Logging in again with the same prefix gets the same agents back.
	reloginID, relogin := b.grant("rv-", "")
	back := b.rootsSession(relogin, "file:///w/alpha")
	if got := b.enter(back); got != "rv-alpha" {
		t.Fatalf("re-login acts as %s", got)
	}
	// The old login's watch token for it is gone.
	if n := count(`SELECT count(*) FROM watch_tokens WHERE agent = 'rv-alpha'`); n != 0 {
		t.Fatalf("takeover kept %d watch tokens", n)
	}
	if text := b.call(back, "register", map[string]any{"role": "coding-agent", "name": "gamma"}, true); !strings.Contains(text, "belongs to another agent") {
		t.Fatalf("keyed agent taken over: %q", text)
	}
	b.call(back, "register", map[string]any{"role": "coding-agent", "name": "alpha"}, false)
	if g := b.agentGrant("rv-alpha"); g == nil || *g != reloginID {
		t.Fatalf("rv-alpha oauth_grant = %v, want %d", g, reloginID)
	}
	// Its inbox carried over, including mail sent while logged out.
	if inbox := decodeJSON[Inbox](t, b.call(back, "check_inbox", nil, false)); len(inbox.Messages) != 1 || inbox.Messages[0].Message != "while you were out" {
		t.Fatalf("re-login inbox %+v", inbox)
	}
	// Another live grant with the same prefix can't take it.
	_, rival := b.grant("rv-", "")
	if text := b.call(b.rootsSession(rival, "file:///w/alpha"), "register", map[string]any{"role": "coding-agent"}, true); !strings.Contains(text, "belongs to another agent") {
		t.Fatalf("a live grant's agent was taken: %q", text)
	}
	// Keys and machines stay out of reach, revoked grant or not.
	b.enroll("rv-keyed")
	if text := b.call(back, "register", map[string]any{"role": "coding-agent", "name": "keyed"}, true); !strings.Contains(text, "belongs to another agent") {
		t.Fatalf("key agent taken: %q", text)
	}

	// The admin route also revokes tokens only.
	if status, body := b.rest(http.MethodDelete, "/oauth/grants/"+strconv.FormatInt(reloginID, 10), messagingTestAdmin, ""); status != http.StatusNoContent {
		t.Fatalf("admin revoke: %d %s", status, body)
	}
	if n := count(`SELECT count(*) FROM reserved_agent_names WHERE name = 'rv-alpha'`); n != 0 {
		t.Fatal("admin revoke reserved rv-alpha")
	}
	// DELETE /agents/{name} still removes one for good.
	if status, body := b.rest(http.MethodDelete, "/agents/rv-beta", messagingTestAdmin, ""); status != http.StatusOK {
		t.Fatalf("delete rv-beta: %d %s", status, body)
	}
	_, third := b.grant("rv-", "")
	if text := b.call(b.rootsSession(third, "file:///w/beta"), "register", map[string]any{"role": "coding-agent"}, true); !strings.Contains(text, "reserved") {
		t.Fatalf("deleted agent reclaimed: %q", text)
	}
	if got := b.enter(b.rootsSession(third, "file:///w/alpha")); got != "rv-alpha" {
		t.Fatalf("third login acts as %s", got)
	}
}

func TestAbandonedGrantCountsAsRevoked(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	b := startMessagingBus(t, ctx, pool, nil)
	oldGrant, oldToken := b.grant("ab-", "")
	b.enter(b.rootsSession(oldToken, "file:///w/kept"))

	// No usable refresh token, made over an hour ago: abandoned. Its
	// access token still works until it expires.
	if _, err := pool.Exec(ctx, `UPDATE oauth_tokens SET used_at = now() WHERE grant_id = $1 AND kind = 'refresh'`, oldGrant); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE oauth_grants SET created_at = now() - interval '2 hours' WHERE id = $1`, oldGrant); err != nil {
		t.Fatal(err)
	}
	_, token := b.grant("ab-", "")
	if got := b.enter(b.rootsSession(token, "file:///w/kept")); got != "ab-kept" {
		t.Fatalf("takeover from an abandoned grant got %s", got)
	}

	// The reaper marks abandoned grants revoked, and leaves live ones.
	if err := reapOAuth(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var revoked bool
	if err := pool.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM oauth_grants WHERE id = $1`, oldGrant).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("abandoned grant revoked = %v, %v", revoked, err)
	}
	var live int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM oauth_grants WHERE revoked_at IS NULL`).Scan(&live); err != nil || live != 1 {
		t.Fatalf("%d live grants after reaping, want 1", live)
	}
}

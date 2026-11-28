package handler

import (
	"context"
	"encoding/json"
	"net/http"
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
	if got := b.watchAgent(s); got != "murmur-cld-murmur" {
		t.Fatalf("migrated login's default agent %s", got)
	}
	out := decodeJSON[model.Agent](t, b.call(s, "register", map[string]any{"role": "reviewer", "name": ""}, false))
	if out.Name != "murmur-cld" || b.watchAgent(s) != "murmur-cld" {
		t.Fatalf("legacy agent %+v", out)
	}
}

func TestGrantRevocationRevokesSessionAgents(t *testing.T) {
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

	b.enroll("rv")
	grantID, token := b.grant("rv-", "rv")
	alpha := b.rootsSession(token, "file:///w/alpha")
	beta := b.rootsSession(token, "file:///w/beta")
	b.watchAgent(alpha)
	b.watchAgent(beta)
	if n := count(`SELECT count(*) FROM watch_tokens WHERE agent IN ('rv-alpha', 'rv-beta')`); n != 2 {
		t.Fatalf("%d watch tokens", n)
	}
	status, body := b.rest(http.MethodGet, "/oauth/grants", messagingTestAdmin, "")
	var grants []oauthGrantView
	if err := json.Unmarshal(body, &grants); status != http.StatusOK || err != nil || len(grants) != 1 ||
		!slices.Equal(grants[0].Agents, []string{"rv-alpha", "rv-beta"}) || grants[0].Prefix != "rv-" {
		t.Fatalf("grants: %d %s", status, body)
	}

	if status, body := b.rest(http.MethodDelete, "/oauth/grants/"+strconv.FormatInt(grantID, 10), messagingTestAdmin, ""); status != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", status, body)
	}
	if n := count(`SELECT count(*) FROM watch_tokens WHERE agent IN ('rv-alpha', 'rv-beta')`); n != 0 {
		t.Fatalf("%d watch tokens survive the grant", n)
	}
	if n := count(`SELECT count(*) FROM reserved_agent_names WHERE name IN ('rv-alpha', 'rv-beta')`); n != 2 {
		t.Fatalf("%d names reserved", n)
	}
	// The legacy agent keeps its key and its name.
	if n := count(`SELECT count(*) FROM api_keys WHERE agent = 'rv'`); n != 1 {
		t.Fatalf("legacy agent has %d keys", n)
	}
	if n := count(`SELECT count(*) FROM reserved_agent_names WHERE name = 'rv'`); n != 0 {
		t.Fatal("legacy agent reserved")
	}
	if _, err := alpha.CallTool(ctx, &mcp.CallToolParams{Name: "check_inbox"}); err == nil {
		t.Fatal("a session of a revoked grant still works")
	}
	// A new login with the same prefix cannot take the old agents.
	_, again := b.grant("rv-", "")
	if text := b.call(b.rootsSession(again, "file:///w/alpha"), "check_inbox", nil, true); !strings.Contains(text, "belongs to another agent") {
		t.Fatalf("new grant took a revoked agent: %q", text)
	}

	// Deleting a legacy agent revokes its grant, and so the grant's agents.
	b.enroll("lg")
	legacyGrant, legacyToken := b.grant("lg-", "lg")
	b.watchAgent(b.rootsSession(legacyToken, "file:///w/one"))
	if status, body := b.rest(http.MethodDelete, "/agents/lg", messagingTestAdmin, ""); status != http.StatusOK {
		t.Fatalf("delete lg: %d %s", status, body)
	}
	if n := count(`SELECT count(*) FROM watch_tokens WHERE agent = 'lg-one'`); n != 0 {
		t.Fatal("lg-one kept its watch token")
	}
	if n := count(`SELECT count(*) FROM reserved_agent_names WHERE name = 'lg-one'`); n != 1 {
		t.Fatal("lg-one not revoked")
	}
	// The legacy agent's grant row goes with it, and its agents forget it.
	if n := count(`SELECT count(*) FROM oauth_grants WHERE id = $1`, legacyGrant); n != 0 {
		t.Fatal("grant of a deleted agent remains")
	}
}

package handler

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/srinivasgumdelli/murmur/internal/memory"
	"github.com/srinivasgumdelli/murmur/internal/memory/pgstore"
	"github.com/srinivasgumdelli/murmur/internal/model"
)

func TestSanitizeSessionName(t *testing.T) {
	for in, want := range map[string]string{
		"nimbus":                       "nimbus",
		"Murmur WT Session":            "murmur-wt-session",
		"--a__b..c--":                  "a__b..c",
		"my repo (copy)!":              "my-repo-copy",
		"":                             "",
		"!!!":                          "",
		"..":                           "",
		strings.Repeat("ab", 40):       strings.Repeat("ab", 24),
		strings.Repeat("a", 47) + "-b": strings.Repeat("a", 47),
	} {
		if got := sanitizeSessionName(in); got != want {
			t.Errorf("sanitizeSessionName(%q) = %q, want %q", in, got, want)
		}
	}
	for uri, want := range map[string]string{
		"file:///Users/sri/Repos/nimbus":  "nimbus",
		"file:///Users/sri/Repos/nimbus/": "nimbus",
		"file:///C:/work/My%20Repo":       "My Repo",
		"/plain/path/atlas":               "atlas",
		"file:///":                        "",
	} {
		if got := rootBasename(uri); got != want {
			t.Errorf("rootBasename(%q) = %q, want %q", uri, got, want)
		}
	}
}

// grant stores an OAuth grant with prefix, and optionally a legacy agent,
// and returns its ID and an access token.
func (b *messagingBus) grant(prefix, legacy string) (int64, string) {
	b.t.Helper()
	clientID := "mmcl_" + strings.ReplaceAll(prefix, "-", "x") + "client"
	var id int64
	var access string
	err := pgx.BeginFunc(b.ctx, b.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(b.ctx, `INSERT INTO oauth_clients (client_id, client_name, redirect_uris, metadata, source)
			VALUES ($1, 'Session Test', '{http://localhost/cb}', '{}', 'dcr') ON CONFLICT DO NOTHING`, clientID); err != nil {
			return err
		}
		var agent *string
		if legacy != "" {
			agent = &legacy
			if _, err := insertClaimedAgent(b.ctx, tx, legacy, false, nil); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(b.ctx, `INSERT INTO oauth_grants (client_id, agent, prefix) VALUES ($1, $2, $3) RETURNING id`,
			clientID, agent, prefix).Scan(&id); err != nil {
			return err
		}
		tokens, err := issueOAuthTokens(b.ctx, tx, id)
		access = tokens.AccessToken
		return err
	})
	if err != nil {
		b.t.Fatal(err)
	}
	return id, access
}

// rootsSession connects with token, advertising roots. With no roots the
// client advertises the capability and answers an empty list.
func (b *messagingBus) rootsSession(token string, roots ...string) *mcp.ClientSession {
	b.t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "session-test", Version: "1"}, nil)
	for _, root := range roots {
		client.AddRoots(&mcp.Root{URI: root})
	}
	return b.clientSession(client, token)
}

func (b *messagingBus) clientSession(client *mcp.Client, token string) *mcp.ClientSession {
	b.t.Helper()
	session, err := client.Connect(b.ctx, &mcp.StreamableClientTransport{
		Endpoint: b.server.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{key: token}},
	}, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = session.Close() })
	return session
}

// enter registers session with its default name and returns the name.
func (b *messagingBus) enter(session *mcp.ClientSession) string {
	b.t.Helper()
	return decodeJSON[model.Agent](b.t, b.call(session, "register", map[string]any{"role": "coding-agent"}, false)).Name
}

func (b *messagingBus) watchAgent(session *mcp.ClientSession) string {
	b.t.Helper()
	return decodeJSON[watchTokenOutput](b.t, b.call(session, "get_watch_token", nil, false)).Agent
}

func (b *messagingBus) agentGrant(name string) *int64 {
	b.t.Helper()
	var grant *int64
	if err := b.pool.QueryRow(b.ctx, `SELECT oauth_grant FROM agents WHERE name = $1`, name).Scan(&grant); err != nil {
		b.t.Fatalf("agent %s: %v", name, err)
	}
	return grant
}

// eventually retries f until it returns true or a few seconds pass.
func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSessionIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	store := pgstore.New(pool)
	if err := store.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	b := startMessagingBus(t, ctx, pool, memory.NewService(store, memory.Config{AuthMode: "required", TTLDays: 90, ScopeCap: 1000}))
	grantID, token := b.grant("sri-claude-", "")

	t.Run("two sessions on one token are two agents", func(t *testing.T) {
		b := *b
		b.t = t
		nimbus := b.rootsSession(token, "file:///Users/sri/Repos/nimbus")
		atlas := b.rootsSession(token, "file:///Users/sri/Repos/Atlas", "file:///Users/sri/other")
		// Both resolve at once.
		var wg sync.WaitGroup
		names := make([]string, 2)
		for i, s := range []*mcp.ClientSession{nimbus, atlas} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				result, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent"}})
				if err != nil || result.IsError {
					t.Errorf("register: %+v %v", result, err)
					return
				}
				names[i] = result.Content[0].(*mcp.TextContent).Text
			}()
		}
		wg.Wait()
		if a := decodeJSON[model.Agent](t, names[0]); a.Name != "sri-claude-nimbus" {
			t.Fatalf("nimbus session registered %+v", a)
		}
		if a := decodeJSON[model.Agent](t, names[1]); a.Name != "sri-claude-atlas" {
			t.Fatalf("atlas session registered %+v", a)
		}
		for _, name := range []string{"sri-claude-nimbus", "sri-claude-atlas"} {
			if g := b.agentGrant(name); g == nil || *g != grantID {
				t.Fatalf("%s oauth_grant = %v, want %d", name, g, grantID)
			}
		}
		var self bool
		if err := pool.QueryRow(ctx, `SELECT self_enrolled FROM agents WHERE name = 'sri-claude-nimbus'`).Scan(&self); err != nil || self {
			t.Fatalf("self_enrolled = %v, %v", self, err)
		}
		sent := decodeJSON[postMessageResponse](t, b.call(nimbus, "send_message", map[string]any{"to": "sri-claude-atlas", "message": "hello atlas"}, false))
		if sent.Sender != "sri-claude-nimbus" {
			t.Fatalf("sender %s", sent.Sender)
		}
		inbox := decodeJSON[Inbox](t, b.call(atlas, "check_inbox", nil, false))
		if len(inbox.Messages) != 1 || inbox.Messages[0].Message != "hello atlas" {
			t.Fatalf("atlas inbox %+v", inbox)
		}
		put := decodeJSON[memory.Memory](t, b.call(atlas, "memory_put", map[string]any{"scope": "workspace:atlas", "body": "atlas note"}, false))
		if put.Author != "sri-claude-atlas" {
			t.Fatalf("memory author %s", put.Author)
		}
	})

	t.Run("same repo collides and register overrides", func(t *testing.T) {
		b := *b
		b.t = t
		first := b.rootsSession(token, "file:///work/orbit")
		second := b.rootsSession(token, "file:///elsewhere/orbit")
		if got := b.enter(first); got != "sri-claude-orbit" || b.watchAgent(first) != got {
			t.Fatalf("first session acts as %s", got)
		}
		// Identity tools never bind by themselves.
		if text := b.call(second, "check_inbox", nil, true); text != errSessionNotRegistered.Error() {
			t.Fatalf("unregistered error %q", text)
		}
		if text := b.call(second, "register", map[string]any{"role": "reviewer"}, true); text != errSessionNameInUse.Error() {
			t.Fatalf("collision error %q", text)
		}
		out := decodeJSON[model.Agent](t, b.call(second, "register", map[string]any{"role": "reviewer", "name": "Orbit Review"}, false))
		if out.Name != "sri-claude-orbit-review" || out.Role != "reviewer" {
			t.Fatalf("override registered %+v", out)
		}
		if got := b.watchAgent(second); got != "sri-claude-orbit-review" {
			t.Fatalf("overridden session acts as %s", got)
		}
		// The first session still holds its name.
		if text := b.call(second, "register", map[string]any{"role": "reviewer", "name": "orbit"}, true); text != errSessionNameInUse.Error() {
			t.Fatalf("taking a held name: %q", text)
		}
		if text := b.call(second, "register", map[string]any{"role": "reviewer", "name": "!!!"}, true); text != errSessionNameEmpty.Error() {
			t.Fatalf("empty sanitized name: %q", text)
		}
		// A name outside the grant's prefix is never reachable: the name is
		// always put under the prefix.
		out = decodeJSON[model.Agent](t, b.call(second, "register", map[string]any{"role": "reviewer", "name": "bob"}, false))
		if out.Name != "sri-claude-bob" {
			t.Fatalf("register bob = %s", out.Name)
		}
		// name "" selects a legacy agent, which this grant has none of.
		if text := b.call(second, "register", map[string]any{"role": "reviewer", "name": ""}, true); !strings.Contains(text, "has none") {
			t.Fatalf("legacy name on a new grant: %q", text)
		}
	})

	t.Run("no roots", func(t *testing.T) {
		b := *b
		b.t = t
		empty := b.rootsSession(token)
		noCapability := b.clientSession(mcp.NewClient(&mcp.Implementation{Name: "no-roots", Version: "1"},
			&mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}}), token)
		for _, s := range []*mcp.ClientSession{empty, noCapability} {
			for _, tool := range []string{"send_message", "check_inbox", "ack_message", "get_watch_token", "memory_put", "memory_expire"} {
				args := map[string]any{}
				switch tool {
				case "send_message":
					args = map[string]any{"to": "x", "message": "m"}
				case "ack_message", "memory_expire":
					args = map[string]any{"id": 1}
				case "memory_put":
					args = map[string]any{"scope": "workspace:x", "body": "b"}
				}
				if text := b.call(s, tool, args, true); text != errSessionNotRegistered.Error() {
					t.Fatalf("%s before register: %q", tool, text)
				}
			}
			if text := b.call(s, "register", map[string]any{"role": "coding-agent"}, true); text != errSessionNeedsName.Error() {
				t.Fatalf("register without roots or name: %q", text)
			}
			// Tools that need only a login work without an agent.
			b.call(s, "list_agents", nil, false)
			b.call(s, "memory_search", map[string]any{"q": "atlas"}, false)
		}
		out := decodeJSON[model.Agent](t, b.call(empty, "register", map[string]any{"role": "coding-agent", "name": "rootless"}, false))
		if out.Name != "sri-claude-rootless" || b.watchAgent(empty) != "sri-claude-rootless" {
			t.Fatalf("register rootless = %+v", out)
		}
	})

	t.Run("reconnect re-derives the name", func(t *testing.T) {
		b := *b
		b.t = t
		first := b.rootsSession(token, "file:///work/comet")
		b.call(first, "register", map[string]any{"role": "coding-agent", "description": "comet work"}, false)
		renamed := b.rootsSession(token, "file:///work/comet-two")
		b.call(renamed, "register", map[string]any{"role": "coding-agent", "name": "comet-custom"}, false)
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		if err := renamed.Close(); err != nil {
			t.Fatal(err)
		}
		var again *mcp.ClientSession
		eventually(t, "the closed session to release its name", func() bool {
			s := b.rootsSession(token, "file:///work/comet")
			result, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent"}})
			if err == nil && !result.IsError {
				again = s
				return true
			}
			_ = s.Close()
			return false
		})
		if got := b.watchAgent(again); got != "sri-claude-comet" {
			t.Fatalf("reconnected session acts as %s", got)
		}
		// Same agent, not a new one.
		if g := b.agentGrant("sri-claude-comet"); g == nil || *g != grantID {
			t.Fatalf("reconnected agent grant %v", g)
		}
		// A name set with register needs register again after reconnecting.
		back := b.rootsSession(token, "file:///work/comet-two")
		if got := b.enter(back); got != "sri-claude-comet-two" {
			t.Fatalf("reconnected renamed session acts as %s", got)
		}
		eventually(t, "the renamed session to release its name", func() bool {
			result, err := back.CallTool(ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent", "name": "comet-custom"}})
			return err == nil && !result.IsError
		})
		if got := b.watchAgent(back); got != "sri-claude-comet-custom" {
			t.Fatalf("re-registered session acts as %s", got)
		}
	})

	t.Run("names from other sources are refused", func(t *testing.T) {
		b := *b
		b.t = t
		b.enroll("sri-claude-keyed")
		if err := claimAgent(ctx, pool, "sri-claude-claimed", hashKey("claimed-key"), nil); err != nil {
			t.Fatal(err)
		}
		// Two grants may share a prefix; a name one created is the other's
		// only through that grant.
		_, overlapToken := b.grant("sri-claude-", "")
		overlap := b.rootsSession(overlapToken, "file:///x/overlap")
		b.call(overlap, "register", map[string]any{"role": "coding-agent"}, false)
		if err := overlap.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO reserved_agent_names (name) VALUES ('sri-claude-old-sender')`); err != nil {
			t.Fatal(err)
		}
		s := b.rootsSession(token)
		for name, want := range map[string]string{
			"keyed":      "belongs to another agent",
			"claimed":    "belongs to another agent",
			"overlap":    "belongs to another agent",
			"old-sender": "is reserved or taken",
			"Keyed":      "belongs to another agent",
		} {
			eventually(t, "the refusal of "+name, func() bool {
				result, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent", "name": name}})
				if err != nil || !result.IsError {
					t.Fatalf("register %s: %+v %v", name, result, err)
				}
				return strings.Contains(result.Content[0].(*mcp.TextContent).Text, want)
			})
		}
		var keys int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agents WHERE oauth_grant = $1 AND name IN ('sri-claude-keyed', 'sri-claude-claimed', 'sri-claude-old-sender')`, grantID).Scan(&keys); err != nil || keys != 0 {
			t.Fatalf("refused names were linked: %d %v", keys, err)
		}
	})

	t.Run("a deleted agent is not reclaimed", func(t *testing.T) {
		b := *b
		b.t = t
		s := b.rootsSession(token, "file:///work/doomed")
		if got := b.enter(s); got != "sri-claude-doomed" {
			t.Fatalf("acts as %s", got)
		}
		if status, body := b.rest(http.MethodDelete, "/agents/sri-claude-doomed", messagingTestAdmin, ""); status != http.StatusOK {
			t.Fatalf("delete: %d %s", status, body)
		}
		if text := b.call(s, "check_inbox", nil, true); text != errSessionAgentNotOwned.Error() {
			t.Fatalf("deleted agent: %q", text)
		}
		if text := b.call(s, "register", map[string]any{"role": "coding-agent"}, true); !strings.Contains(text, "reserved") {
			t.Fatalf("re-register deleted agent: %q", text)
		}
	})

	t.Run("legacy grants keep their agent", func(t *testing.T) {
		b := *b
		b.t = t
		_, legacyToken := b.grant("murmur-cld-", "murmur-cld")
		s := b.rootsSession(legacyToken, "file:///Users/sri/Repos/murmur")
		if got := b.enter(s); got != "murmur-cld-murmur" {
			t.Fatalf("legacy grant default %s", got)
		}
		out := decodeJSON[model.Agent](t, b.call(s, "register", map[string]any{"role": "coding-agent", "name": ""}, false))
		if out.Name != "murmur-cld" || b.watchAgent(s) != "murmur-cld" {
			t.Fatalf("legacy name = %+v", out)
		}
		// Another session can't hold it at the same time.
		other := b.rootsSession(legacyToken)
		if text := b.call(other, "register", map[string]any{"role": "coding-agent", "name": ""}, true); text != errSessionNameInUse.Error() {
			t.Fatalf("second legacy session: %q", text)
		}
	})

	t.Run("keys behave as before", func(t *testing.T) {
		b := *b
		b.t = t
		key := b.enroll("plain-key")
		s := b.rootsSession(key, "file:///work/should-not-matter")
		if got := b.watchAgent(s); got != "plain-key" {
			t.Fatalf("key session acts as %s", got)
		}
		if text := b.call(s, "register", map[string]any{"role": "coding-agent", "name": "x"}, true); !strings.Contains(text, "only for OAuth") {
			t.Fatalf("key register with name: %q", text)
		}
		if out := decodeJSON[model.Agent](t, b.call(s, "register", map[string]any{"role": "reviewer"}, false)); out.Name != "plain-key" {
			t.Fatalf("key register = %+v", out)
		}
		admin := b.rootsSession(messagingTestAdmin, "file:///work/admin")
		if text := b.call(admin, "check_inbox", nil, true); text != errNoAgentKey.Error() {
			t.Fatalf("admin check_inbox: %q", text)
		}
		b.call(admin, "memory_search", map[string]any{"q": "x"}, false)
	})

	t.Run("a session belongs to its login", func(t *testing.T) {
		b := *b
		b.t = t
		init := func(key, session, body string) *http.Response {
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, b.server.URL+"/mcp", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer "+key)
			if session != "" {
				req.Header.Set("Mcp-Session-Id", session)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			return resp
		}
		resp := init(token, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
		id := resp.Header.Get("Mcp-Session-Id")
		if resp.StatusCode != http.StatusOK || id == "" {
			t.Fatalf("initialize: %d %q", resp.StatusCode, id)
		}
		list := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
		_, otherToken := b.grant("sri-thief-", "")
		for _, key := range []string{otherToken, b.enroll("thief"), messagingTestAdmin} {
			if resp := init(key, id, list); resp.StatusCode != http.StatusForbidden {
				t.Fatalf("another login used the session: %d", resp.StatusCode)
			}
		}
		// A refreshed token of the same grant keeps the session.
		var fresh string
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			tokens, err := issueOAuthTokens(ctx, tx, grantID)
			fresh = tokens.AccessToken
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if resp := init(fresh, id, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); resp.StatusCode != http.StatusAccepted {
			t.Fatalf("refreshed token on the session: %d", resp.StatusCode)
		}
	})
}

func sessionTestBus(t *testing.T, ctx context.Context) *messagingBus {
	t.Helper()
	return startMessagingBus(t, ctx, messagingTestPool(t, ctx), nil)
}

func TestSessionIdleTakeover(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	limit := sessionIdleLimit
	sessionIdleLimit = 2 * time.Second
	b := sessionTestBus(t, ctx)
	sessionIdleLimit = limit
	_, token := b.grant("idle-", "")

	old := b.rootsSession(token, "file:///w/orbit")
	if got := b.enter(old); got != "idle-orbit" {
		t.Fatalf("old session %s", got)
	}
	fresh := b.rootsSession(token, "file:///w/orbit")
	// While the holder is active, the name is in use.
	if text := b.call(fresh, "register", map[string]any{"role": "coding-agent"}, true); text != errSessionNameInUse.Error() {
		t.Fatalf("active holder: %q", text)
	}
	// A running watcher keeps the holder active, even with no tool calls.
	watch := decodeJSON[watchTokenOutput](t, b.call(old, "get_watch_token", nil, false))
	time.Sleep(2200 * time.Millisecond)
	poll := func() int {
		status, _ := b.rest(http.MethodGet, "/messages/poll?agent=idle-orbit&after=latest&timeout=1", watch.Token, "")
		return status
	}
	if status := poll(); status != http.StatusOK {
		t.Fatalf("poll: %d", status)
	}
	if text := b.call(fresh, "register", map[string]any{"role": "coding-agent"}, true); text != errSessionNameInUse.Error() {
		t.Fatalf("holder with a live watcher: %q", text)
	}
	// Idle in both ways: the name goes, and so does the old watcher's token.
	time.Sleep(2200 * time.Millisecond)
	if got := b.enter(fresh); got != "idle-orbit" || b.watchAgent(fresh) != "idle-orbit" {
		t.Fatalf("takeover got %s", got)
	}
	if status := poll(); status != http.StatusUnauthorized {
		t.Fatalf("evicted watcher's token: %d", status)
	}
	for _, tool := range []string{"check_inbox", "get_watch_token"} {
		if text := b.call(old, tool, nil, true); text != errSessionTakenOver.Error() {
			t.Fatalf("old session %s: %q", tool, text)
		}
	}
	// The old session registers anew under another name.
	out := decodeJSON[model.Agent](t, b.call(old, "register", map[string]any{"role": "coding-agent", "name": "orbit-2"}, false))
	if out.Name != "idle-orbit-2" || b.watchAgent(old) != "idle-orbit-2" {
		t.Fatalf("old session re-registered %+v", out)
	}
	// Another grant's idle session never loses a name to it: the database
	// refuses, and the holder keeps acting.
	_, other := b.grant("idle-", "")
	time.Sleep(2200 * time.Millisecond)
	if text := b.call(b.rootsSession(other, "file:///w/orbit"), "register", map[string]any{"role": "coding-agent"}, true); !strings.Contains(text, "belongs to another agent") {
		t.Fatalf("other grant: %q", text)
	}
	if got := b.watchAgent(fresh); got != "idle-orbit" {
		t.Fatalf("holder lost its name: %s", got)
	}
}

func TestSessionRegisterRaces(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b := sessionTestBus(t, ctx)
	pool := b.pool

	t.Run("takeover from a revoked grant", func(t *testing.T) {
		b := *b
		b.t = t
		oldGrant, oldToken := b.grant("race-", "")
		holder := b.rootsSession(oldToken, "file:///w/prize")
		b.enter(holder)
		if _, err := pool.Exec(ctx, `UPDATE oauth_grants SET revoked_at = now() WHERE id = $1`, oldGrant); err != nil {
			t.Fatal(err)
		}
		// The revoked grant's session still holds the name in memory. Two
		// sessions of the next login race for it: exactly one wins.
		_, token := b.grant("race-", "")
		sessions := []*mcp.ClientSession{b.rootsSession(token, "file:///w/prize"), b.rootsSession(token, "file:///w/prize")}
		texts := make([]string, 2)
		failed := make([]bool, 2)
		var wg sync.WaitGroup
		for i, s := range sessions {
			wg.Add(1)
			go func() {
				defer wg.Done()
				result, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent"}})
				if err != nil {
					t.Errorf("register: %v", err)
					return
				}
				texts[i], failed[i] = result.Content[0].(*mcp.TextContent).Text, result.IsError
			}()
		}
		wg.Wait()
		if failed[0] == failed[1] {
			t.Fatalf("both sessions got the same outcome: %q %q", texts[0], texts[1])
		}
		for i := range texts {
			if failed[i] && texts[i] != errSessionNameInUse.Error() {
				t.Fatalf("loser got %q", texts[i])
			}
		}
	})

	t.Run("concurrent register on one session", func(t *testing.T) {
		b := *b
		b.t = t
		_, token := b.grant("conc-", "")
		s := b.rootsSession(token)
		var wg sync.WaitGroup
		for _, name := range []string{"one", "two", "three", "four"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = s.CallTool(ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent", "name": name}})
			}()
		}
		wg.Wait()
		final := b.watchAgent(s)
		// Every name but the final one is free for another session.
		other := b.rootsSession(token)
		for _, name := range []string{"one", "two", "three", "four"} {
			result, err := other.CallTool(ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent", "name": name}})
			if err != nil {
				t.Fatal(err)
			}
			if held := "conc-"+name == final; result.IsError != held {
				t.Fatalf("name %s (final %s): error %v", name, final, result.IsError)
			}
		}
	})

	t.Run("too long", func(t *testing.T) {
		b := *b
		b.t = t
		// Only a prefix migrated from a long legacy name can get here:
		// consent caps prefixes at 64 characters and names at 48.
		long := strings.Repeat("p", 100) + "-"
		_, token := b.grant(long, "")
		s := b.rootsSession(token)
		text := b.call(s, "register", map[string]any{"role": "coding-agent", "name": strings.Repeat("n", 48)}, true)
		if !strings.Contains(text, "name too long") {
			t.Fatalf("over-long name: %q", text)
		}
		if out := decodeJSON[model.Agent](t, b.call(s, "register", map[string]any{"role": "coding-agent", "name": "short"}, false)); out.Name != long+"short" {
			t.Fatalf("short name %+v", out)
		}
	})
}

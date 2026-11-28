package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/model"
)

// startWatchBus serves the chat routes, the long poll and /mcp behind the
// real auth middleware in required mode. /memories is a stub that answers
// 200, so a refusal there comes from the middleware.
func startWatchBus(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *messagingBus {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/keys", Keys(pool, messagingTestAdmin))
	mux.Handle("/agents", Agents(pool))
	mux.Handle("/agents/", Agents(pool))
	mux.Handle("/messages", Messages(pool))
	mux.Handle("/messages/", Messages(pool))
	mux.Handle("/messages/poll", Poll(pool, NewNotifier()))
	mux.Handle("/messages/stream", Stream(pool))
	mux.HandleFunc("GET /identity", Identity("required"))
	mux.HandleFunc("/memories", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("/mcp", MCP(pool, nil, "required"))
	installMachineCredentialRoutes(mux, pool, messagingTestAdmin, &claimLimiter{limit: 1000, window: time.Minute, now: time.Now})
	server := httptest.NewServer(AuthMiddleware(pool, "required", messagingTestAdmin, mux))
	t.Cleanup(server.Close)
	return &messagingBus{t: t, ctx: ctx, pool: pool, server: server}
}

// watchRequest sends a request with the token in X-Murmur-Key, as the
// watcher does.
func (b *messagingBus) watchRequest(method, path, token, body string) (int, []byte) {
	b.t.Helper()
	req, err := http.NewRequestWithContext(b.ctx, method, b.server.URL+path, strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("X-Murmur-Key", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return resp.StatusCode, out
}

func (b *messagingBus) watchToken(key string) watchTokenOutput {
	b.t.Helper()
	return decodeJSON[watchTokenOutput](b.t, b.call(b.session(key), "get_watch_token", map[string]any{}, false))
}

func (b *messagingBus) watchTokenCount(agent string) int {
	b.t.Helper()
	var n int
	if err := b.pool.QueryRow(b.ctx, `SELECT count(*) FROM watch_tokens WHERE agent = $1`, agent).Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return n
}

func TestWatchTokens(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	bus := startWatchBus(t, ctx, pool)
	aliceKey, bobKey := bus.enroll("alice"), bus.enroll("bob")

	before := time.Now()
	tok := bus.watchToken(aliceKey)
	if !strings.HasPrefix(tok.Token, watchTokenPrefix) || len(tok.Token) != len(watchTokenPrefix)+64 {
		t.Fatalf("token format: %q", tok.Token)
	}
	if tok.Agent != "alice" || tok.PollURL != bus.server.URL+"/messages/poll" {
		t.Fatalf("get_watch_token: %+v", tok)
	}
	if d := tok.ExpiresAt.Sub(before); d < 12*time.Hour-time.Minute || d > 12*time.Hour+time.Minute {
		t.Fatalf("expires_at %v is not 12 hours after issue", tok.ExpiresAt)
	}
	var storedHash string
	if err := pool.QueryRow(ctx, `SELECT token_hash FROM watch_tokens WHERE agent = 'alice'`).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if storedHash != hashKey(tok.Token) || strings.Contains(storedHash, tok.Token) {
		t.Fatalf("stored %q, want the SHA-256 hash of the token", storedHash)
	}
	if text := bus.call(bus.session(aliceKey), "get_watch_token", map[string]any{"agent": "bob"}, true); text == "" {
		t.Fatal("get_watch_token accepted an agent argument")
	}

	t.Run("poll and ack", func(t *testing.T) {
		id := bus.restSend(bobKey, `{"sender":"bob","to":"alice","message":"for the watcher"}`)
		status, body := bus.watchRequest(http.MethodGet, "/messages/poll?agent=alice&after="+strconv.Itoa(id-1)+"&timeout=1", tok.Token, "")
		if status != http.StatusOK {
			t.Fatalf("poll: %d %s", status, body)
		}
		var polled pollResponse
		if err := json.Unmarshal(body, &polled); err != nil {
			t.Fatal(err)
		}
		if len(polled.Messages) != 1 || polled.Messages[0].ID != id || polled.LastID != id {
			t.Fatalf("poll: %s", body)
		}
		status, body = bus.watchRequest(http.MethodPost, "/messages/"+strconv.Itoa(id)+"/ack", tok.Token, `{"agent":"alice"}`)
		if status != http.StatusOK {
			t.Fatalf("ack: %d %s", status, body)
		}
		if got := bus.stored(id).Status; got != "acked" {
			t.Fatalf("status after ack: %s", got)
		}
		// Bearer works too, and after=latest is accepted.
		status, body = bus.rest(http.MethodGet, "/messages/poll?agent=alice&after=latest&timeout=1", tok.Token, "")
		if status != http.StatusOK {
			t.Fatalf("bearer poll: %d %s", status, body)
		}
	})

	t.Run("other agent", func(t *testing.T) {
		id := bus.restSend(aliceKey, `{"sender":"alice","to":"bob","message":"for bob"}`)
		if status, body := bus.watchRequest(http.MethodGet, "/messages/poll?agent=bob&after=0&timeout=1", tok.Token, ""); status != http.StatusForbidden {
			t.Fatalf("poll as bob: %d %s", status, body)
		}
		if status, body := bus.watchRequest(http.MethodPost, "/messages/"+strconv.Itoa(id)+"/ack", tok.Token, `{"agent":"bob"}`); status != http.StatusForbidden {
			t.Fatalf("ack as bob: %d %s", status, body)
		}
		if got := bus.stored(id).Status; got == "acked" {
			t.Fatal("bob's message was acked with alice's watch token")
		}
	})

	t.Run("other routes", func(t *testing.T) {
		for _, tc := range []struct{ method, path, body string }{
			{http.MethodPost, "/messages", `{"sender":"alice","to":"bob","message":"sent with a watch token"}`},
			{http.MethodGet, "/messages", ""},
			{http.MethodGet, "/messages/1", ""},
			{http.MethodGet, "/messages/stream?agent=alice", ""},
			{http.MethodPost, "/messages/poll?agent=alice", ""},
			{http.MethodGet, "/messages/1/ack", ""},
			{http.MethodGet, "/agents", ""},
			{http.MethodPost, "/agents", `{"name":"alice","role":"lead"}`},
			{http.MethodPost, "/agents/alice/heartbeat", ""},
			{http.MethodDelete, "/agents/alice", ""},
			{http.MethodPost, "/keys", `{"agent":"alice"}`},
			{http.MethodGet, "/identity", ""},
			{http.MethodGet, "/memories", ""},
			{http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`},
		} {
			if status, body := bus.watchRequest(tc.method, tc.path, tok.Token, tc.body); status != http.StatusUnauthorized {
				t.Errorf("%s %s with a watch token: %d %s, want 401", tc.method, tc.path, status, body)
			}
		}
		if _, err := bus.connect(tok.Token); err == nil {
			t.Error("MCP connection with a watch token succeeded")
		}
		if n := bus.countMessages("sent with a watch token"); n != 0 {
			t.Errorf("watch token sent %d messages", n)
		}
		// Agent keys and the admin key keep working on the same routes.
		if status, body := bus.rest(http.MethodGet, "/memories", aliceKey, ""); status != http.StatusOK {
			t.Errorf("alice key on /memories stub: %d %s", status, body)
		}
		if status, body := bus.rest(http.MethodGet, "/messages/poll?agent=alice&after=latest&timeout=1", aliceKey, ""); status != http.StatusOK {
			t.Errorf("alice key poll: %d %s", status, body)
		}
		if status, body := bus.rest(http.MethodGet, "/messages/poll?agent=bob&after=latest&timeout=1", aliceKey, ""); status != http.StatusForbidden {
			t.Errorf("alice key poll as bob: %d %s", status, body)
		}
		if status, body := bus.rest(http.MethodGet, "/messages/poll?agent=bob&after=latest&timeout=1", messagingTestAdmin, ""); status != http.StatusOK {
			t.Errorf("admin poll as bob: %d %s", status, body)
		}
	})

	t.Run("last used and watcher_last_seen", func(t *testing.T) {
		var first time.Time
		if err := pool.QueryRow(ctx, `SELECT last_used_at FROM watch_tokens WHERE token_hash = $1`, hashKey(tok.Token)).Scan(&first); err != nil {
			t.Fatalf("last_used_at after polls: %v", err)
		}
		bus.watchRequest(http.MethodGet, "/messages/poll?agent=alice&after=latest&timeout=1", tok.Token, "")
		var again time.Time
		if err := pool.QueryRow(ctx, `SELECT last_used_at FROM watch_tokens WHERE token_hash = $1`, hashKey(tok.Token)).Scan(&again); err != nil {
			t.Fatal(err)
		}
		if !again.Equal(first) {
			t.Fatalf("last_used_at moved within a minute: %v then %v", first, again)
		}
		if _, err := pool.Exec(ctx, `UPDATE watch_tokens SET last_used_at = now() - interval '2 minutes' WHERE token_hash = $1`, hashKey(tok.Token)); err != nil {
			t.Fatal(err)
		}
		bus.watchRequest(http.MethodGet, "/messages/poll?agent=alice&after=latest&timeout=1", tok.Token, "")
		if err := pool.QueryRow(ctx, `SELECT last_used_at FROM watch_tokens WHERE token_hash = $1`, hashKey(tok.Token)).Scan(&again); err != nil {
			t.Fatal(err)
		}
		if time.Since(again) > 30*time.Second {
			t.Fatalf("last_used_at not refreshed after a minute: %v", again)
		}

		roster := func(key string) map[string]map[string]any {
			t.Helper()
			status, body := bus.rest(http.MethodGet, "/agents", key, "")
			if status != http.StatusOK {
				t.Fatalf("GET /agents: %d %s", status, body)
			}
			var agents []map[string]any
			if err := json.Unmarshal(body, &agents); err != nil {
				t.Fatal(err)
			}
			out := map[string]map[string]any{}
			for _, a := range agents {
				out[a["name"].(string)] = a
			}
			return out
		}
		admin := roster(messagingTestAdmin)
		if seen, ok := admin["alice"]["watcher_last_seen"].(string); !ok || seen == "" {
			t.Fatalf("admin alice watcher_last_seen: %v", admin["alice"])
		}
		if seen, ok := admin["bob"]["watcher_last_seen"]; !ok || seen != nil {
			t.Fatalf("admin bob watcher_last_seen: %v, want null", admin["bob"])
		}
		for name, a := range roster(aliceKey) {
			if _, ok := a["watcher_last_seen"]; ok {
				t.Fatalf("non-admin roster shows watcher_last_seen for %s", name)
			}
		}
		var typed []model.Agent
		_, body := bus.rest(http.MethodGet, "/agents", messagingTestAdmin, "")
		if err := json.Unmarshal(body, &typed); err != nil {
			t.Fatalf("decode model.Agent: %v", err)
		}
	})

	t.Run("expiry", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `UPDATE watch_tokens SET expires_at = now() - interval '1 second' WHERE token_hash = $1`, hashKey(tok.Token)); err != nil {
			t.Fatal(err)
		}
		status, body := bus.watchRequest(http.MethodGet, "/messages/poll?agent=alice&after=latest&timeout=1", tok.Token, "")
		if status != http.StatusUnauthorized || string(body) != `{"error":"watch_token_expired"}` {
			t.Fatalf("expired poll: %d %q", status, body)
		}
		status, body = bus.watchRequest(http.MethodPost, "/messages/1/ack", tok.Token, `{"agent":"alice"}`)
		if status != http.StatusUnauthorized || string(body) != `{"error":"watch_token_expired"}` {
			t.Fatalf("expired ack: %d %q", status, body)
		}
		status, body = bus.rest(http.MethodGet, "/agents", messagingTestAdmin, "")
		var agents []map[string]any
		if err := json.Unmarshal(body, &agents); status != http.StatusOK || err != nil {
			t.Fatalf("GET /agents: %d %v", status, err)
		}
		for _, a := range agents {
			if a["name"] == "alice" && a["watcher_last_seen"] != nil {
				t.Fatalf("watcher_last_seen counts an expired token: %v", a)
			}
		}
		// A fresh token works; the old one stays expired.
		fresh := bus.watchToken(aliceKey)
		if fresh.Token == tok.Token {
			t.Fatal("get_watch_token returned the same token twice")
		}
		if status, body := bus.watchRequest(http.MethodGet, "/messages/poll?agent=alice&after=latest&timeout=1", fresh.Token, ""); status != http.StatusOK {
			t.Fatalf("fresh token poll: %d %s", status, body)
		}
	})

	t.Run("revoked while polling", func(t *testing.T) {
		live := bus.watchToken(aliceKey)
		done := make(chan int, 1)
		go func() {
			status, _ := bus.watchRequest(http.MethodGet, "/messages/poll?agent=alice&after=latest&timeout=3", live.Token, "")
			done <- status
		}()
		time.Sleep(300 * time.Millisecond)
		if _, err := pool.Exec(ctx, `DELETE FROM watch_tokens WHERE token_hash = $1`, hashKey(live.Token)); err != nil {
			t.Fatal(err)
		}
		if status := <-done; status != http.StatusUnauthorized {
			t.Fatalf("poll after revocation: %d, want 401", status)
		}
	})

	t.Run("reclaim revokes", func(t *testing.T) {
		carolKey := bus.enroll("carol")
		carol := bus.watchToken(carolKey)
		if _, err := pool.Exec(ctx, `UPDATE agents SET self_enrolled = true WHERE name = 'carol'`); err != nil {
			t.Fatal(err)
		}
		if status, body := bus.rest(http.MethodPost, "/keys", messagingTestAdmin, `{"agent":"carol","reclaim":true}`); status != http.StatusCreated {
			t.Fatalf("reclaim carol: %d %s", status, body)
		}
		if n := bus.watchTokenCount("carol"); n != 0 {
			t.Fatalf("carol has %d watch tokens after reclaim", n)
		}
		if status, body := bus.watchRequest(http.MethodGet, "/messages/poll?agent=carol&after=latest&timeout=1", carol.Token, ""); status != http.StatusUnauthorized {
			t.Fatalf("poll after reclaim: %d %s", status, body)
		}
	})

	t.Run("delete revokes", func(t *testing.T) {
		live := bus.watchToken(aliceKey)
		if status, body := bus.rest(http.MethodDelete, "/agents/alice", messagingTestAdmin, ""); status != http.StatusOK {
			t.Fatalf("delete alice: %d %s", status, body)
		}
		if n := bus.watchTokenCount("alice"); n != 0 {
			t.Fatalf("alice has %d watch tokens after deletion", n)
		}
		if status, body := bus.watchRequest(http.MethodGet, "/messages/poll?agent=alice&after=latest&timeout=1", live.Token, ""); status != http.StatusUnauthorized {
			t.Fatalf("poll after delete: %d %s", status, body)
		}
	})
}

func TestMachineRevocationDeletesWatchTokens(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	bus := startWatchBus(t, ctx, pool)
	postJSON := func(path, key, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, bus.server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, out
	}
	status, body := postJSON("/machine-credentials", messagingTestAdmin, `{"prefix":"wt-","description":"watch test"}`)
	if status != http.StatusCreated {
		t.Fatalf("create machine credential: %d %s", status, body)
	}
	cred := decodeJSON[struct {
		ID     int64  `json:"id"`
		Secret string `json:"secret"`
	}](t, string(body))
	const agentKey = "wt-machine-agent-key"
	if status, body := postJSON("/enroll", cred.Secret, `{"agent":"wt-one","key_hash":"`+hashKey(agentKey)+`"}`); status != http.StatusOK {
		t.Fatalf("claim wt-one: %d %s", status, body)
	}
	tok := bus.watchToken(agentKey)
	other := bus.watchToken(bus.enroll("bystander"))

	if status, body := bus.rest(http.MethodDelete, "/machine-credentials/"+strconv.FormatInt(cred.ID, 10)+"?agents=true", messagingTestAdmin, ""); status != http.StatusOK {
		t.Fatalf("revoke machine credential: %d %s", status, body)
	}
	if n := bus.watchTokenCount("wt-one"); n != 0 {
		t.Fatalf("wt-one has %d watch tokens after machine revocation", n)
	}
	if status, body := bus.watchRequest(http.MethodGet, "/messages/poll?agent=wt-one&after=latest&timeout=1", tok.Token, ""); status != http.StatusUnauthorized {
		t.Fatalf("poll after machine revocation: %d %s", status, body)
	}
	if status, body := bus.watchRequest(http.MethodGet, "/messages/poll?agent=bystander&after=latest&timeout=1", other.Token, ""); status != http.StatusOK {
		t.Fatalf("unrelated watch token after machine revocation: %d %s", status, body)
	}
}

func TestWatchTokenCascadesWithAgentRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	bus := startWatchBus(t, ctx, pool)
	bus.watchToken(bus.enroll("dave"))
	// Any path that removes the agent row, such as the reaper, drops its
	// tokens through the foreign key.
	if _, err := pool.Exec(ctx, `DELETE FROM api_keys WHERE agent = 'dave'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM agents WHERE name = 'dave'`); err != nil {
		t.Fatal(err)
	}
	if n := bus.watchTokenCount("dave"); n != 0 {
		t.Fatalf("dave has %d watch tokens after the row was deleted", n)
	}
}

func TestWatchTokenRoute(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/messages/poll", true},
		{http.MethodPost, "/messages/12/ack", true},
		{http.MethodHead, "/messages/poll", false},
		{http.MethodPost, "/messages/poll", false},
		{http.MethodGet, "/messages/12/ack", false},
		{http.MethodPost, "/messages/x/ack", false},
		{http.MethodPost, "/messages/12/ack/", false},
		{http.MethodPost, "/messages/1/2/ack", false},
		{http.MethodPost, "/messages", false},
		{http.MethodGet, "/messages/stream", false},
		{http.MethodPost, "/mcp", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if got := watchTokenRoute(r); got != tc.want {
			t.Errorf("%s %s: %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

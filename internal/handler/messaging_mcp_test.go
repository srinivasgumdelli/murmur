package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/srinivasgumdelli/murmur/internal/memory"
	"github.com/srinivasgumdelli/murmur/internal/memory/pgstore"
	"github.com/srinivasgumdelli/murmur/internal/model"
	"github.com/srinivasgumdelli/murmur/internal/schema"
)

const messagingTestAdmin = "messaging-test-admin"

// messagingTestPool returns a pool on a fresh schema in MURMUR_TEST_PG_URL.
func messagingTestPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	dbURL := os.Getenv("MURMUR_TEST_PG_URL")
	if dbURL == "" {
		t.Skip("set MURMUR_TEST_PG_URL to run this Postgres integration test")
	}
	db, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	schemaName := fmt.Sprintf("messaging_mcp_test_%d", time.Now().UnixNano())
	identifier := pgx.Identifier{schemaName}.Sanitize()
	if _, err := db.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(context.Background(), "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	config := db.Config()
	config.ConnConfig.RuntimeParams["search_path"] = schemaName
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := schema.Apply(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

type messagingBus struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	server *httptest.Server
}

// startMessagingBus serves the REST chat routes and /mcp behind the real
// auth middleware in required mode.
func startMessagingBus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, svc *memory.Service) *messagingBus {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/keys", Keys(pool, messagingTestAdmin))
	mux.Handle("/agents", Agents(pool))
	mux.Handle("/agents/", Agents(pool))
	mux.Handle("/messages", Messages(pool))
	mux.Handle("/messages/", Messages(pool))
	mux.HandleFunc("/messages/poll", Poll(pool, NewNotifier()))
	mux.Handle("/mcp", MCP(pool, svc, "required"))
	installOAuthRevocationRoutes(mux, pool, "required", messagingTestAdmin, &claimLimiter{limit: 1000, window: time.Minute, now: time.Now})
	server := httptest.NewServer(AuthMiddleware(pool, "required", messagingTestAdmin, mux))
	t.Cleanup(server.Close)
	return &messagingBus{t: t, ctx: ctx, pool: pool, server: server}
}

func (b *messagingBus) rest(method, path, key, body string) (int, []byte) {
	b.t.Helper()
	req, err := http.NewRequestWithContext(b.ctx, method, b.server.URL+path, strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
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

func (b *messagingBus) enroll(agent string) string {
	b.t.Helper()
	status, body := b.rest(http.MethodPost, "/keys", messagingTestAdmin, `{"agent":"`+agent+`","enroll":true}`)
	if status != http.StatusCreated {
		b.t.Fatalf("enroll %s: %d %s", agent, status, body)
	}
	var out createKeyResponse
	if err := json.Unmarshal(body, &out); err != nil {
		b.t.Fatal(err)
	}
	return out.Key
}

// restSend posts a message over REST and returns its id.
func (b *messagingBus) restSend(key, body string) int {
	b.t.Helper()
	status, out := b.rest(http.MethodPost, "/messages", key, body)
	if status != http.StatusCreated {
		b.t.Fatalf("POST /messages %s: %d %s", body, status, out)
	}
	var msg model.Message
	if err := json.Unmarshal(out, &msg); err != nil {
		b.t.Fatal(err)
	}
	return msg.ID
}

type bearerTransport struct{ key string }

func (tr bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if tr.key != "" {
		r.Header.Set("Authorization", "Bearer "+tr.key)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func (b *messagingBus) connect(key string) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "murmur-test", Version: "1"}, nil)
	return client.Connect(b.ctx, &mcp.StreamableClientTransport{
		Endpoint: b.server.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{key: key}},
	}, nil)
}

func (b *messagingBus) session(key string) *mcp.ClientSession {
	b.t.Helper()
	session, err := b.connect(key)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = session.Close() })
	return session
}

// call runs a tool and returns its text content. It fails the test unless
// the tool error state matches wantError.
func (b *messagingBus) call(session *mcp.ClientSession, tool string, args map[string]any, wantError bool) string {
	b.t.Helper()
	result, err := session.CallTool(b.ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		b.t.Fatalf("%s %v: %v", tool, args, err)
	}
	var text string
	if len(result.Content) > 0 {
		if c, ok := result.Content[0].(*mcp.TextContent); ok {
			text = c.Text
		}
	}
	if result.IsError != wantError {
		b.t.Fatalf("%s %v: got error %v (%s), want error %v", tool, args, result.IsError, text, wantError)
	}
	return text
}

func decodeJSON[T any](t *testing.T, data string) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(data), &out); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return out
}

// withoutIdentity drops the id and created_at fields at every level, which
// always differ between two otherwise equivalent messages.
func withoutIdentity(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range v {
			if k != "id" && k != "created_at" {
				out[k] = withoutIdentity(val)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = withoutIdentity(v[i])
		}
		return out
	default:
		return v
	}
}

type storedMessage struct {
	Sender, SessionID, Channel, Message, Metadata, Status string
	To                                                    *string
	ReplyTo                                               *int
}

func (b *messagingBus) stored(id int) storedMessage {
	b.t.Helper()
	var m storedMessage
	if err := b.pool.QueryRow(b.ctx,
		`SELECT sender, COALESCE(session_id, ''), channel, "to", reply_to, message, metadata::text, status FROM messages WHERE id = $1`, id,
	).Scan(&m.Sender, &m.SessionID, &m.Channel, &m.To, &m.ReplyTo, &m.Message, &m.Metadata, &m.Status); err != nil {
		b.t.Fatalf("load message %d: %v", id, err)
	}
	return m
}

func (b *messagingBus) countMessages(text string) int {
	b.t.Helper()
	var n int
	if err := b.pool.QueryRow(b.ctx, `SELECT count(*) FROM messages WHERE message = $1`, text).Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return n
}

func toolNames(t *testing.T, ctx context.Context, session *mcp.ClientSession) []string {
	t.Helper()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

var messagingToolNames = []string{"ack_message", "check_inbox", "get_watch_token", "list_agents", "register", "send_message"}

func TestMessagingMCPWithoutMemory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	bus := startMessagingBus(t, ctx, messagingTestPool(t, ctx), nil)
	aliceKey, bobKey := bus.enroll("alice"), bus.enroll("bob")
	bus.enroll("carol")
	alice := bus.session(aliceKey)

	if got := toolNames(t, ctx, alice); !slices.Equal(got, messagingToolNames) {
		t.Fatalf("tools without memory: %v, want %v", got, messagingToolNames)
	}
	if _, err := bus.connect(""); err == nil {
		t.Fatal("MCP connection without a key succeeded")
	}
	if _, err := bus.connect("mmr_not_a_key"); err == nil {
		t.Fatal("MCP connection with an unknown key succeeded")
	}
	admin := bus.session(messagingTestAdmin)
	for _, tool := range messagingToolNames {
		args := map[string]any{}
		switch tool {
		case "send_message":
			args = map[string]any{"to": "bob", "message": "from admin"}
		case "ack_message":
			args = map[string]any{"id": 1}
		case "register":
			args = map[string]any{"role": "lead"}
		}
		if text := bus.call(admin, tool, args, true); !strings.Contains(text, "agent key") {
			t.Errorf("admin %s: got %q, want an agent key error", tool, text)
		}
	}

	t.Run("send_message", func(t *testing.T) {
		out := decodeJSON[postMessageResponse](t, bus.call(alice, "send_message", map[string]any{
			"to": "bob", "message": "hello bob", "metadata": map[string]any{"kind": "greeting"},
		}, false))
		if out.ID == 0 || out.Sender != "alice" || out.To == nil || *out.To != "bob" || out.Channel != "general" ||
			out.Status != "sent" || string(out.Metadata) != `{"kind":"greeting"}` || out.Inbox == nil {
			t.Fatalf("send_message to bob: %+v", out)
		}
		reply := decodeJSON[postMessageResponse](t, bus.call(alice, "send_message", map[string]any{
			"channel": "ops", "message": "deploying", "reply_to": out.ID,
		}, false))
		if stored := bus.stored(reply.ID); stored.Sender != "alice" || stored.Channel != "ops" || stored.To != nil ||
			stored.ReplyTo == nil || *stored.ReplyTo != out.ID || stored.Metadata != "{}" {
			t.Fatalf("channel message stored as %+v", stored)
		}
		group := decodeJSON[postMessageResponse](t, bus.call(alice, "send_message", map[string]any{"to": "@reviewers", "message": "group note"}, false))
		if group.To == nil || *group.To != "@reviewers" {
			t.Fatalf("group message: %+v", group)
		}

		for _, tc := range []struct {
			args map[string]any
			want string
		}{
			{map[string]any{"message": "nowhere"}, "exactly one of to"},
			{map[string]any{"to": "bob", "channel": "ops", "message": "both"}, "exactly one of to"},
			{map[string]any{"to": "bob", "message": ""}, "message is required"},
			{map[string]any{"to": "bob"}, "message"},
		} {
			if text := bus.call(alice, "send_message", tc.args, true); !strings.Contains(text, tc.want) {
				t.Errorf("send_message %v: got %q, want %q", tc.args, text, tc.want)
			}
		}
	})

	t.Run("sender comes from the key", func(t *testing.T) {
		for _, sender := range []string{"bob", "alice"} {
			text := bus.call(alice, "send_message", map[string]any{"sender": sender, "to": "carol", "message": "spoofed " + sender}, true)
			if !strings.Contains(text, "sender") {
				t.Errorf("sender %s refused with %q", sender, text)
			}
			if n := bus.countMessages("spoofed " + sender); n != 0 {
				t.Errorf("message with sender argument %s was stored %d times", sender, n)
			}
		}
		// The bob key always sends as bob.
		bob := bus.session(bobKey)
		out := decodeJSON[postMessageResponse](t, bus.call(bob, "send_message", map[string]any{"to": "carol", "message": "from bob"}, false))
		if bus.stored(out.ID).Sender != "bob" {
			t.Fatalf("bob's key sent as %q", bus.stored(out.ID).Sender)
		}
	})

	t.Run("MCP and REST sends match", func(t *testing.T) {
		parent := bus.restSend(bobKey, `{"sender":"bob","to":"alice","message":"question"}`)
		// Drain alice's inbox, then queue the same message for each send.
		bus.call(alice, "check_inbox", nil, false)

		bus.restSend(bobKey, `{"sender":"bob","to":"alice","message":"pending"}`)
		status, restBody := bus.rest(http.MethodPost, "/messages", aliceKey,
			fmt.Sprintf(`{"sender":"alice","to":"bob","message":"answer","reply_to":%d,"metadata":{"n":1}}`, parent))
		if status != http.StatusCreated {
			t.Fatalf("REST send: %d %s", status, restBody)
		}
		// Load each stored row before bob's next send reads his inbox.
		restStored := bus.stored(decodeJSON[model.Message](t, string(restBody)).ID)
		bus.restSend(bobKey, `{"sender":"bob","to":"alice","message":"pending"}`)
		mcpBody := bus.call(alice, "send_message", map[string]any{
			"to": "bob", "message": "answer", "reply_to": parent, "metadata": map[string]any{"n": 1},
		}, false)
		mcpStored := bus.stored(decodeJSON[model.Message](t, mcpBody).ID)

		restOut := decodeJSON[map[string]any](t, string(restBody))
		mcpOut := decodeJSON[map[string]any](t, mcpBody)
		if !reflect.DeepEqual(withoutIdentity(restOut), withoutIdentity(mcpOut)) {
			t.Fatalf("responses differ:\nREST %s\nMCP  %s", restBody, mcpBody)
		}
		inbox, _ := mcpOut["inbox"].(map[string]any)
		if inbox == nil || inbox["count"] != float64(1) {
			t.Fatalf("MCP send returned inbox %v, want the pending message", mcpOut["inbox"])
		}
		if !reflect.DeepEqual(restStored, mcpStored) {
			t.Fatalf("stored messages differ:\nREST %+v\nMCP  %+v", restStored, mcpStored)
		}
	})

	t.Run("check_inbox", func(t *testing.T) {
		bus.call(alice, "check_inbox", nil, false)
		var ids []int
		for i := range 5 {
			ids = append(ids, bus.restSend(bobKey, fmt.Sprintf(`{"sender":"bob","to":"alice","message":"inbox %d"}`, i)))
		}
		start := time.Now()
		first := decodeJSON[Inbox](t, bus.call(alice, "check_inbox", map[string]any{"limit": 2}, false))
		if time.Since(start) > 2*time.Second {
			t.Errorf("check_inbox took %v", time.Since(start))
		}
		if first.Count != 2 || first.Messages[0].ID != ids[0] || first.Messages[1].ID != ids[1] ||
			first.Messages[0].Status != "delivered" || first.Messages[0].Sender != "bob" {
			t.Fatalf("first page: %+v", first)
		}
		if got := bus.stored(ids[0]).Status; got != "delivered" {
			t.Fatalf("checked message status %q", got)
		}
		skipped := decodeJSON[Inbox](t, bus.call(alice, "check_inbox", map[string]any{"after": ids[3]}, false))
		if skipped.Count != 1 || skipped.Messages[0].ID != ids[4] {
			t.Fatalf("after %d: %+v", ids[3], skipped)
		}
		rest := decodeJSON[Inbox](t, bus.call(alice, "check_inbox", map[string]any{}, false))
		if rest.Count != 2 || rest.Messages[0].ID != ids[2] || rest.Messages[1].ID != ids[3] {
			t.Fatalf("remaining: %+v", rest)
		}
		empty := bus.call(alice, "check_inbox", nil, false)
		if out := decodeJSON[Inbox](t, empty); out.Count != 0 || out.Messages == nil {
			t.Fatalf("empty inbox: %s", empty)
		}
		if text := bus.call(alice, "check_inbox", map[string]any{"agent": "bob"}, true); !strings.Contains(text, "agent") {
			t.Fatalf("check_inbox with an agent argument: %q", text)
		}
	})

	t.Run("ack_message", func(t *testing.T) {
		mine := bus.restSend(bobKey, `{"sender":"bob","to":"alice","message":"ack me"}`)
		acked := decodeJSON[model.Message](t, bus.call(alice, "ack_message", map[string]any{"id": mine}, false))
		if acked.ID != mine || acked.Status != "acked" || bus.stored(mine).Status != "acked" {
			t.Fatalf("ack: %+v, stored %q", acked, bus.stored(mine).Status)
		}
		broadcast := bus.restSend(bobKey, `{"sender":"bob","message":"everyone"}`)
		bus.call(alice, "ack_message", map[string]any{"id": broadcast}, false)

		// REST and MCP refuse an ack of a message for another agent alike.
		other := bus.restSend(bobKey, `{"sender":"bob","to":"carol","message":"for carol"}`)
		if text := bus.call(alice, "ack_message", map[string]any{"id": other}, true); text != "message not found" {
			t.Fatalf("MCP ack of carol's message: %q", text)
		}
		status, body := bus.rest(http.MethodPost, fmt.Sprintf("/messages/%d/ack", other), aliceKey, `{"agent":"alice"}`)
		if status != http.StatusNotFound || strings.TrimSpace(string(body)) != "message not found" {
			t.Fatalf("REST ack of carol's message: %d %s", status, body)
		}
		if got := bus.stored(other).Status; got != "sent" {
			t.Fatalf("carol's message status %q", got)
		}
		if text := bus.call(alice, "ack_message", map[string]any{"id": 999999}, true); text != "message not found" {
			t.Fatalf("ack of a missing message: %q", text)
		}
	})

	t.Run("register", func(t *testing.T) {
		a := decodeJSON[model.Agent](t, bus.call(alice, "register", map[string]any{
			"role": "reviewer", "description": "reviews Go", "capabilities": []string{"go"}, "groups": []string{"team"},
		}, false))
		if a.Name != "alice" || a.Role != "reviewer" || a.Description == nil || *a.Description != "reviews Go" ||
			!slices.Equal(a.Groups, []string{"team"}) || !slices.Equal(a.Capabilities, []string{"go"}) || a.Status != "online" {
			t.Fatalf("register: %+v", a)
		}
		if n := bus.countMessages("alice joined — reviews Go"); n != 1 {
			t.Fatalf("join message posted %d times", n)
		}
		var sender string
		if err := bus.pool.QueryRow(ctx, `SELECT sender FROM messages WHERE message = 'alice joined — reviews Go'`).Scan(&sender); err != nil || sender != "system" {
			t.Fatalf("join message sender %q, %v", sender, err)
		}
		// Group messages now reach alice.
		group := bus.restSend(bobKey, `{"sender":"bob","to":"@team","message":"team update"}`)
		inbox := decodeJSON[Inbox](t, bus.call(alice, "check_inbox", nil, false))
		if inbox.Count != 1 || inbox.Messages[0].ID != group {
			t.Fatalf("group inbox: %+v", inbox)
		}

		for _, args := range []map[string]any{{"name": "bob", "role": "lead"}, {"name": "alice", "role": "lead"}} {
			if text := bus.call(alice, "register", args, true); !strings.Contains(text, "name") {
				t.Errorf("register %v refused with %q", args, text)
			}
		}
		if text := bus.call(alice, "register", map[string]any{"role": ""}, true); text != "role is required" {
			t.Errorf("empty role: %q", text)
		}
		var bobRole, aliceRole string
		if err := bus.pool.QueryRow(ctx, `SELECT (SELECT role FROM agents WHERE name = 'bob'), (SELECT role FROM agents WHERE name = 'alice')`).Scan(&bobRole, &aliceRole); err != nil {
			t.Fatal(err)
		}
		if bobRole != "coding-agent" || aliceRole != "reviewer" {
			t.Fatalf("roles after refused registrations: bob %q, alice %q", bobRole, aliceRole)
		}
	})

	t.Run("list_agents", func(t *testing.T) {
		text := bus.call(alice, "list_agents", nil, false)
		status, body := bus.rest(http.MethodGet, "/agents", aliceKey, "")
		if status != http.StatusOK {
			t.Fatalf("GET /agents: %d %s", status, body)
		}
		mcpOut := decodeJSON[map[string]any](t, text)
		restOut := decodeJSON[[]any](t, string(body))
		if !reflect.DeepEqual(mcpOut["agents"], restOut) {
			t.Fatalf("rosters differ:\nMCP  %s\nREST %s", text, body)
		}
		if strings.Contains(text, "key_enrolled") || strings.Contains(text, "self_enrolled") {
			t.Fatalf("roster shows admin-only fields: %s", text)
		}
		if len(restOut) != 3 {
			t.Fatalf("roster has %d agents", len(restOut))
		}
		for _, g := range []string{"team", "@team"} {
			out := decodeJSON[listAgentsOutput](t, bus.call(alice, "list_agents", map[string]any{"group": g}, false))
			if len(out.Agents) != 1 || out.Agents[0].Name != "alice" {
				t.Fatalf("group %s: %+v", g, out.Agents)
			}
		}
		if out := decodeJSON[listAgentsOutput](t, bus.call(alice, "list_agents", map[string]any{"group": "nobody"}, false)); out.Agents == nil || len(out.Agents) != 0 {
			t.Fatalf("empty group: %+v", out)
		}
	})
}

func TestMCPCarriesMemoryToolsWhenMemoryIsOn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	store := pgstore.New(pool)
	if err := store.Apply(ctx); err != nil {
		t.Fatal(err)
	}
	bus := startMessagingBus(t, ctx, pool, memory.NewService(store, memory.Config{AuthMode: "required", TTLDays: 90, ScopeCap: 1000}))
	aliceKey := bus.enroll("alice")
	bus.enroll("bob")
	alice := bus.session(aliceKey)

	want := append([]string{"memory_expire", "memory_put", "memory_search"}, messagingToolNames...)
	slices.Sort(want)
	if got := toolNames(t, ctx, alice); !slices.Equal(got, want) {
		t.Fatalf("tools with memory: %v, want %v", got, want)
	}
	put := decodeJSON[memory.Memory](t, bus.call(alice, "memory_put", map[string]any{"scope": "workspace:repo", "body": "run make test"}, false))
	if put.Author != "alice" {
		t.Fatalf("memory_put: %+v", put)
	}
	sent := decodeJSON[postMessageResponse](t, bus.call(alice, "send_message", map[string]any{"to": "bob", "message": "memory saved"}, false))
	if sent.Sender != "alice" {
		t.Fatalf("send_message: %+v", sent)
	}
}

func TestMCPRequiresRequiredAuth(t *testing.T) {
	for _, mode := range []string{"off", "optional"} {
		rec := httptest.NewRecorder()
		MCP(&pgxpool.Pool{}, nil, mode).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "MURMUR_AUTH=required") {
			t.Fatalf("auth %s: %d %s", mode, rec.Code, rec.Body)
		}
	}
}

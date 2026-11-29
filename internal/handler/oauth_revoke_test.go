package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestOAuthRevocationAndReaping(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	const admin = "revoke-test-admin"

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	newMux := func(limiter *claimLimiter) *http.ServeMux {
		mux := http.NewServeMux()
		mux.Handle("/keys", Keys(pool, admin))
		mux.Handle("/agents", Agents(pool))
		mux.Handle("/agents/", Agents(pool))
		installMachineCredentialRoutes(mux, pool, admin, &claimLimiter{limit: 1000, window: time.Minute, now: time.Now})
		installOAuthRevocationRoutes(mux, pool, "required", admin, limiter)
		return mux
	}
	unlimited := &claimLimiter{limit: 1000, window: time.Minute, now: time.Now}
	h := WithPublicURL("", AuthMiddleware(pool, "required", admin, newMux(unlimited)))

	do := func(h http.Handler, method, path, key, contentType, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Host = "localhost:4444"
		req.RemoteAddr = "192.0.2.1:5000"
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	revoke := func(h http.Handler, token, hint, clientID string) *httptest.ResponseRecorder {
		t.Helper()
		form := url.Values{"token": {token}}
		if hint != "" {
			form.Set("token_type_hint", hint)
		}
		if clientID != "" {
			form.Set("client_id", clientID)
		}
		return do(h, http.MethodPost, "/oauth/revoke", "", "application/x-www-form-urlencoded", form.Encode())
	}

	for _, c := range []string{"mmcl_a", "mmcl_b"} {
		exec(`INSERT INTO oauth_clients (client_id, client_name, redirect_uris, metadata, source)
			VALUES ($1, $2, ARRAY['http://localhost/cb'], '{}', 'dcr')`, c, "client "+c)
	}
	// newGrant makes a grant with an access and a refresh token and returns
	// the grant id.
	newGrant := func(client, agent, tag string) int64 {
		t.Helper()
		exec(`INSERT INTO agents (name, session_id, role) VALUES ($1, 's', 'coding-agent') ON CONFLICT DO NOTHING`, agent)
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO oauth_grants (client_id, agent) VALUES ($1, $2) RETURNING id`, client, agent).Scan(&id); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO oauth_tokens (token_hash, grant_id, kind, expires_at) VALUES ($1, $2, 'access', now() + interval '1 hour')`, hashKey("mmo_"+tag), id)
		exec(`INSERT INTO oauth_tokens (token_hash, grant_id, kind, expires_at) VALUES ($1, $2, 'refresh', now() + interval '30 days')`, hashKey("mmr2_"+tag), id)
		return id
	}
	revoked := func(id int64) bool {
		return count(`SELECT count(*) FROM oauth_grants WHERE id = $1 AND revoked_at IS NOT NULL`, id) == 1
	}
	tokens := func(id int64) int {
		return count(`SELECT count(*) FROM oauth_tokens WHERE grant_id = $1`, id)
	}

	t.Run("revoke by access and refresh token", func(t *testing.T) {
		for _, tc := range []struct{ token, hint string }{
			{"mmo_acc", "access_token"}, {"mmr2_acc", "refresh_token"},
			// A wrong or missing hint still finds the token.
			{"mmo_hint", "refresh_token"}, {"mmr2_hint", ""},
		} {
			tag := strings.SplitN(tc.token, "_", 2)[1]
			id := newGrant("mmcl_a", "rev-"+tag+tc.hint, tag)
			rec := revoke(h, tc.token, tc.hint, "mmcl_a")
			if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("revoke %s: %d %q", tc.token, rec.Code, rec.Body)
			}
			if !revoked(id) || tokens(id) != 0 {
				t.Errorf("revoke %s left the grant live (revoked=%v tokens=%d)", tc.token, revoked(id), tokens(id))
			}
			// The agent survives, and repeating the call is still 200.
			if count(`SELECT count(*) FROM agents WHERE name = $1`, "rev-"+tag+tc.hint) != 1 {
				t.Errorf("revoking %s removed the agent", tc.token)
			}
			if rec := revoke(h, tc.token, tc.hint, "mmcl_a"); rec.Code != http.StatusOK {
				t.Errorf("repeat revoke returned %d", rec.Code)
			}
		}
	})

	t.Run("client binding and unknown tokens", func(t *testing.T) {
		id := newGrant("mmcl_a", "bound", "bound")
		for _, client := range []string{"mmcl_b", "mmcl_unknown"} {
			if rec := revoke(h, "mmo_bound", "", client); rec.Code != http.StatusOK || rec.Body.Len() != 0 {
				t.Fatalf("other client %s: %d %q", client, rec.Code, rec.Body)
			}
			if revoked(id) || tokens(id) != 2 {
				t.Fatalf("client %s revoked another client's grant", client)
			}
		}
		for _, token := range []string{"mmo_nope", "mmr2_nope", "garbage", "mmo_", "bound"} {
			if rec := revoke(h, token, "", "mmcl_a"); rec.Code != http.StatusOK || rec.Body.Len() != 0 {
				t.Errorf("unknown token %q: %d %q", token, rec.Code, rec.Body)
			}
		}
		if revoked(id) {
			t.Fatal("an unknown token revoked a grant")
		}
		// Hashes are not tokens.
		if rec := revoke(h, hashKey("mmo_bound"), "", "mmcl_a"); rec.Code != http.StatusOK || revoked(id) {
			t.Fatal("a stored hash revoked a grant")
		}
		// Malformed requests are refused, and the query string is ignored.
		for name, rec := range map[string]*httptest.ResponseRecorder{
			"no token":     do(h, http.MethodPost, "/oauth/revoke", "", "application/x-www-form-urlencoded", "client_id=mmcl_a"),
			"no client_id": do(h, http.MethodPost, "/oauth/revoke", "", "application/x-www-form-urlencoded", "token=mmo_bound"),
			"json":         do(h, http.MethodPost, "/oauth/revoke", "", "application/json", `{"token":"mmo_bound","client_id":"mmcl_a"}`),
			"query only":   do(h, http.MethodPost, "/oauth/revoke?token=mmo_bound&client_id=mmcl_a", "", "application/x-www-form-urlencoded", ""),
		} {
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s: %d, want 400", name, rec.Code)
			}
		}
		if revoked(id) {
			t.Fatal("a malformed request revoked a grant")
		}
		if rec := do(h, http.MethodGet, "/oauth/revoke", "", "", ""); rec.Code == http.StatusOK {
			t.Errorf("GET /oauth/revoke returned 200")
		}
		// Responses carry no token.
		if rec := revoke(h, "mmo_bound", "", "mmcl_a"); strings.Contains(rec.Body.String(), "mmo_") || !revoked(id) {
			t.Errorf("owner revoke: %q revoked=%v", rec.Body, revoked(id))
		}
	})

	t.Run("not advertised and rate limited", func(t *testing.T) {
		id := newGrant("mmcl_a", "remote", "remote")
		req := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader("token=mmo_remote&client_id=mmcl_a")).WithContext(ctx)
		req.Host = "murmur:4444"
		req.RemoteAddr = "192.0.2.1:5000"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || revoked(id) {
			t.Fatalf("plain-HTTP remote origin: %d revoked=%v", rec.Code, revoked(id))
		}

		limited := WithPublicURL("", AuthMiddleware(pool, "required", admin, newMux(&claimLimiter{limit: 3, window: time.Minute, now: time.Now})))
		for i := 0; i < 3; i++ {
			if rec := revoke(limited, "mmo_x", "", "mmcl_a"); rec.Code != http.StatusOK {
				t.Fatalf("request %d: %d", i, rec.Code)
			}
		}
		rec = revoke(limited, "mmo_remote", "", "mmcl_a")
		if rec.Code != http.StatusTooManyRequests || revoked(id) {
			t.Fatalf("over the limit: %d revoked=%v", rec.Code, revoked(id))
		}
		other := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader("token=mmo_remote&client_id=mmcl_a")).WithContext(ctx)
		other.Host = "localhost:4444"
		other.RemoteAddr = "192.0.2.77:1"
		other.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec = httptest.NewRecorder()
		limited.ServeHTTP(rec, other)
		if rec.Code != http.StatusOK || !revoked(id) {
			t.Fatalf("other source: %d revoked=%v", rec.Code, revoked(id))
		}
	})

	t.Run("admin routes", func(t *testing.T) {
		exec(`TRUNCATE oauth_grants CASCADE`)
		id := newGrant("mmcl_a", "admin-agent", "adm")
		other := newGrant("mmcl_b", "admin-other", "adm2")
		exec(`INSERT INTO api_keys (key_hash, agent) VALUES ($1, 'admin-agent')`, hashKey("agent-key"))

		for _, key := range []string{"", "agent-key", "wrong"} {
			want := http.StatusForbidden
			if key == "" || key == "wrong" {
				want = http.StatusUnauthorized
			}
			if rec := do(h, http.MethodGet, "/oauth/grants", key, "", ""); rec.Code != want {
				t.Errorf("list with key %q: %d, want %d", key, rec.Code, want)
			}
			if rec := do(h, http.MethodDelete, "/oauth/grants/1", key, "", ""); rec.Code != want {
				t.Errorf("delete with key %q: %d, want %d", key, rec.Code, want)
			}
		}
		if revoked(id) {
			t.Fatal("a non-admin revoked a grant")
		}
		// An operator session, an OAuth access token and a machine secret
		// are not the admin key.
		sessionMux := newMux(unlimited)
		installOperatorSessionRoutes(sessionMux, pool, admin, unlimited)
		withSessions := OperatorSessions(pool, admin, AuthMiddleware(pool, "required", admin, sessionMux))
		signIn := do(withSessions, http.MethodPost, "/operator/session", "", "application/json", `{"admin_key":"`+admin+`"}`)
		var cookie *http.Cookie
		for _, c := range signIn.Result().Cookies() {
			if c.Name == operatorSessionCookie {
				cookie = c
			}
		}
		if cookie == nil {
			t.Fatalf("operator sign-in: %d %s", signIn.Code, signIn.Body)
		}
		mccRec := do(h, http.MethodPost, "/machine-credentials", admin, "application/json", `{"prefix":"grantm-","description":"t"}`)
		var mcc struct {
			Secret string `json:"secret"`
		}
		if mccRec.Code != http.StatusCreated || json.Unmarshal(mccRec.Body.Bytes(), &mcc) != nil || mcc.Secret == "" {
			t.Fatalf("create machine credential: %d %s", mccRec.Code, mccRec.Body)
		}
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			path := "/oauth/grants"
			if method == http.MethodDelete {
				path += "/" + itoa(id)
			}
			req := httptest.NewRequest(method, path, nil).WithContext(ctx)
			req.Host = "localhost:4444"
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			withSessions.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK || rec.Code == http.StatusNoContent {
				t.Errorf("%s %s with an operator session returned %d", method, path, rec.Code)
			}
			for _, key := range []string{"mmo_adm", mcc.Secret} {
				if rec := do(h, method, path, key, "", ""); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
					t.Errorf("%s %s with %.4s... returned %d", method, path, key, rec.Code)
				}
			}
		}
		if revoked(id) {
			t.Fatal("a non-admin credential revoked a grant")
		}
		// Open the routes to the admin only, whatever the origin.
		req := httptest.NewRequest(http.MethodGet, "/oauth/grants", nil).WithContext(ctx)
		req.Host = "murmur:4444"
		req.Header.Set("Authorization", "Bearer "+admin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("admin list from a remote origin: %d", rec.Code)
		}

		rec = do(h, http.MethodGet, "/oauth/grants", admin, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rec.Code, rec.Body)
		}
		for _, secret := range []string{"mmo_", "mmr2_", hashKey("mmo_adm")} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Errorf("list contains %q", secret)
			}
		}
		var list []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 2 {
			t.Fatalf("list body %s (%v)", rec.Body, err)
		}
		first := list[0]
		if first["id"] != float64(id) || first["client_id"] != "mmcl_a" || first["client_name"] != "client mmcl_a" ||
			first["agent"] != "admin-agent" || first["prefix"] != "admin-agent-" || len(first["agents"].([]any)) != 0 ||
			first["revoked_at"] != nil || first["last_used_at"] != nil || first["created_at"] == nil ||
			len(first["redirect_uris"].([]any)) != 1 || len(first) != 10 {
			t.Errorf("list entry %v", first)
		}

		if rec := do(h, http.MethodDelete, "/oauth/grants/"+itoa(id), admin, "", ""); rec.Code != http.StatusNoContent {
			t.Fatalf("delete: %d %s", rec.Code, rec.Body)
		}
		if !revoked(id) || tokens(id) != 0 {
			t.Fatal("delete left the grant live")
		}
		var firstRevoked time.Time
		if err := pool.QueryRow(ctx, `SELECT revoked_at FROM oauth_grants WHERE id = $1`, id).Scan(&firstRevoked); err != nil {
			t.Fatal(err)
		}
		if revoked(other) || tokens(other) != 2 {
			t.Fatal("delete touched another grant")
		}
		// The agent and its key stay, and a repeat succeeds without moving revoked_at.
		if count(`SELECT count(*) FROM api_keys WHERE agent = 'admin-agent'`) != 1 {
			t.Fatal("grant revocation removed the agent's key")
		}
		if rec := do(h, http.MethodDelete, "/oauth/grants/"+itoa(id), admin, "", ""); rec.Code != http.StatusNoContent {
			t.Fatalf("repeat delete: %d", rec.Code)
		}
		var again time.Time
		_ = pool.QueryRow(ctx, `SELECT revoked_at FROM oauth_grants WHERE id = $1`, id).Scan(&again)
		if !again.Equal(firstRevoked) {
			t.Error("repeat delete moved revoked_at")
		}
		if rec := do(h, http.MethodDelete, "/oauth/grants/999999", admin, "", ""); rec.Code != http.StatusNotFound {
			t.Errorf("unknown grant: %d", rec.Code)
		}
		if rec := do(h, http.MethodDelete, "/oauth/grants/abc", admin, "", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("bad id: %d", rec.Code)
		}
		rec = do(h, http.MethodGet, "/oauth/grants", admin, "", "")
		_ = json.Unmarshal(rec.Body.Bytes(), &list)
		if list[0]["revoked_at"] == nil {
			t.Error("list does not show revoked_at")
		}
	})

	t.Run("agent deletion, machine revocation and reclaim revoke grants", func(t *testing.T) {
		// DELETE /agents/{name}
		id := newGrant("mmcl_a", "del-agent", "del")
		exec(`INSERT INTO api_keys (key_hash, agent) VALUES ($1, 'del-agent')`, hashKey("del-key"))
		if rec := do(h, http.MethodDelete, "/agents/del-agent", admin, "", ""); rec.Code != http.StatusOK {
			t.Fatalf("delete agent: %d %s", rec.Code, rec.Body)
		}
		if tokens(id) != 0 {
			t.Error("agent deletion left tokens")
		}

		// DELETE /machine-credentials/{id}?agents=true
		rec := do(h, http.MethodPost, "/machine-credentials", admin, "application/json", `{"prefix":"oauthm-","description":"t"}`)
		var cred struct {
			ID int64 `json:"id"`
		}
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &cred) != nil {
			t.Fatalf("create credential: %d %s", rec.Code, rec.Body)
		}
		exec(`INSERT INTO agents (name, session_id, role, self_enrolled, enrolled_by) VALUES ('oauthm-1', 's', 'coding-agent', true, $1)`, cred.ID)
		mid := newGrant("mmcl_b", "oauthm-1", "mach")
		kept := newGrant("mmcl_b", "kept-agent", "kept")
		if rec := do(h, http.MethodDelete, "/machine-credentials/"+itoa(cred.ID)+"?agents=true", admin, "", ""); rec.Code != http.StatusOK {
			t.Fatalf("revoke machine: %d %s", rec.Code, rec.Body)
		}
		if !revoked(mid) || tokens(mid) != 0 {
			t.Error("machine revocation left the grant live")
		}
		if revoked(kept) || tokens(kept) != 2 {
			t.Error("machine revocation touched an unrelated grant")
		}

		// A machine revocation without ?agents=true leaves grants alone.
		rec = do(h, http.MethodPost, "/machine-credentials", admin, "application/json", `{"prefix":"oauthn-","description":"t"}`)
		_ = json.Unmarshal(rec.Body.Bytes(), &cred)
		exec(`INSERT INTO agents (name, session_id, role, self_enrolled, enrolled_by) VALUES ('oauthn-1', 's', 'coding-agent', true, $1)`, cred.ID)
		nid := newGrant("mmcl_b", "oauthn-1", "nomach")
		if rec := do(h, http.MethodDelete, "/machine-credentials/"+itoa(cred.ID), admin, "", ""); rec.Code != http.StatusOK {
			t.Fatalf("revoke machine without agents: %d", rec.Code)
		}
		if revoked(nid) {
			t.Error("revoking only the machine revoked the agent's grant")
		}

		// POST /keys reclaim
		exec(`INSERT INTO agents (name, session_id, role, self_enrolled) VALUES ('reclaimed', 's', 'coding-agent', true)`)
		exec(`INSERT INTO api_keys (key_hash, agent) VALUES ($1, 'reclaimed')`, hashKey("self-key"))
		rid := newGrant("mmcl_a", "reclaimed", "recl")
		if rec := do(h, http.MethodPost, "/keys", admin, "application/json", `{"agent":"reclaimed","reclaim":true}`); rec.Code != http.StatusCreated {
			t.Fatalf("reclaim: %d %s", rec.Code, rec.Body)
		}
		if !revoked(rid) || tokens(rid) != 0 {
			t.Error("reclaim left the grant live")
		}
	})

	t.Run("reaper removes exactly the stale rows", func(t *testing.T) {
		exec(`TRUNCATE oauth_clients CASCADE`)
		client := func(id, age string) {
			exec(`INSERT INTO oauth_clients (client_id, client_name, redirect_uris, metadata, source, created_at)
				VALUES ($1, $1, ARRAY['http://localhost/cb'], '{}', 'dcr', now() - $2::interval)`, id, age)
		}
		request := func(id, client, expires, decided string) {
			var d any
			if decided != "" {
				d = decided
			}
			exec(`INSERT INTO oauth_requests (request_id, client_id, redirect_uri, state, code_challenge, resource, source, expires_at, decided_at)
				VALUES ($1, $2, 'http://localhost/cb', 's', 'c', 'r', '127.0.0.1', now() - $3::interval, now() - $4::interval)`, id, client, expires, d)
		}
		client("old-bare", "40 days")
		client("old-granted", "40 days")
		client("old-pending", "40 days")
		client("old-decided", "40 days")
		client("young-bare", "1 day")
		exec(`INSERT INTO agents (name, session_id, role) VALUES ('reap-agent', 's', 'coding-agent') ON CONFLICT DO NOTHING`)
		var grant int64
		if err := pool.QueryRow(ctx, `INSERT INTO oauth_grants (client_id, agent) VALUES ('old-granted', 'reap-agent') RETURNING id`).Scan(&grant); err != nil {
			t.Fatal(err)
		}
		// Requests: negative intervals put expiry in the future.
		request("req-expired-old", "young-bare", "2 days", "")
		request("req-expired-recent", "young-bare", "1 hour", "")
		request("req-decided-old", "young-bare", "-1 hour", "2 days")
		request("req-decided-recent", "young-bare", "-1 hour", "1 hour")
		request("req-pending", "old-pending", "-5 minutes", "")
		request("req-old-decided", "old-decided", "2 days", "2 days")
		tok := func(hash, kind, expires string) {
			exec(`INSERT INTO oauth_tokens (token_hash, grant_id, kind, expires_at) VALUES ($1, $2, $3, now() - $4::interval)`, hash, grant, kind, expires)
		}
		tok("t-expired-access", "access", "1 minute")
		tok("t-expired-refresh", "refresh", "1 day")
		tok("t-live-access", "access", "-1 hour")
		tok("t-live-refresh", "refresh", "-10 days")

		if err := reapOAuth(ctx, pool); err != nil {
			t.Fatal(err)
		}
		names := func(sql string) string {
			rows, err := pool.Query(ctx, sql)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					t.Fatal(err)
				}
				out = append(out, s)
			}
			return strings.Join(out, ",")
		}
		if got, want := names(`SELECT client_id FROM oauth_clients ORDER BY client_id`), "old-granted,old-pending,young-bare"; got != want {
			t.Errorf("clients = %s, want %s", got, want)
		}
		if got, want := names(`SELECT request_id FROM oauth_requests ORDER BY request_id`), "req-decided-recent,req-expired-recent,req-pending"; got != want {
			t.Errorf("requests = %s, want %s", got, want)
		}
		if got, want := names(`SELECT token_hash FROM oauth_tokens ORDER BY token_hash`), "t-live-access,t-live-refresh"; got != want {
			t.Errorf("tokens = %s, want %s", got, want)
		}
		if count(`SELECT count(*) FROM oauth_grants`) != 1 {
			t.Error("reaper removed a grant")
		}
	})
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

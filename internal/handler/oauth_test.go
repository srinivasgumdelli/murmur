package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/schema"
)

func TestOAuthOriginRule(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"http://localhost:4444", true},
		{"http://LOCALHOST:4444", true},
		{"http://127.0.0.1:4444", true},
		{"http://[::1]:4444", true},
		{"http://localhost", true},
		{"https://murmur.example", true},
		{"https://10.0.0.5:8443", true},
		{"http://murmur:4444", false},
		{"http://host.docker.internal:4444", false},
		{"http://10.0.0.5:4444", false},
		{"http://127.0.0.2:4444", false},
		{"http://localhost.evil.example", false},
		{"ftp://localhost", false},
		{"https://", false},
	} {
		if got := httpsOrLoopback(tc.url); got != tc.want {
			t.Errorf("httpsOrLoopback(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}

func TestRedirectURIRules(t *testing.T) {
	for _, ok := range []string{
		"http://localhost/callback",
		"http://localhost:53682/callback",
		"http://127.0.0.1:1/cb?x=1",
		"http://[::1]:65535/",
		"https://app.example/oauth/callback",
	} {
		if !validRedirectURI(ok) {
			t.Errorf("refused %q", ok)
		}
	}
	for _, bad := range []string{
		"",
		"com.example.app:/callback",
		"myapp://callback",
		"http://app.example/callback",
		"http://10.0.0.5:3000/callback",
		"http://localhost:3000/callback#frag",
		"http://localhost:3000/callback#",
		"https://user:pass@app.example/cb",
		"https://user@app.example/cb",
		"http://localhost:3000/call back",
		"http://localhost:3000/‮cb",
		"https:///cb",
		"javascript:alert(1)",
		"https://app.example/" + strings.Repeat("a", maxOAuthRedirectURILen),
		"http://a@localhost/cb",
		"http://127.0.0.1.nip.io/cb",
		"http://[::ffff:127.0.0.1]/cb",
		"http://localhost.evil.com/cb",
		"http://localhost:99999/cb",
		"http://localhost:65536/cb",
		"http://localhost:0/cb",
		"http://localhost:/cb",
		"https://app.example:/cb",
		"https://app.example:70000/cb",
	} {
		if validRedirectURI(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

// oauthTestHandler serves the OAuth routes and /mcp behind the auth
// middleware, as cmd/murmur does.
func oauthTestHandler(pool *pgxpool.Pool, authMode, publicURL string, limiter *claimLimiter) http.Handler {
	return oauthTestHandlerWithAdmin(pool, authMode, oauthTestAdmin, publicURL, limiter)
}

const oauthTestAdmin = "oauth-test-admin"

func oauthTestHandlerWithAdmin(pool *pgxpool.Pool, authMode, adminKey, publicURL string, limiter *claimLimiter) http.Handler {
	mux := http.NewServeMux()
	if limiter == nil {
		limiter = &claimLimiter{limit: 1000, window: time.Minute, now: time.Now}
	}
	installOAuthRoutes(mux, pool, authMode, adminKey, limiter)
	mux.Handle("/mcp", MCP(nil, nil, authMode))
	mux.Handle("/messages", Messages(pool))
	return WithPublicURL(publicURL, AuthMiddleware(pool, authMode, adminKey, mux))
}

func TestOAuthMetadata(t *testing.T) {
	for _, mode := range []string{"required"} {
		for _, tc := range []struct {
			host, publicURL, base string
		}{
			{"localhost:4444", "", "http://localhost:4444"},
			{"127.0.0.1:4444", "", "http://127.0.0.1:4444"},
			{"[::1]:4444", "", "http://[::1]:4444"},
			{"10.0.0.5:4444", "https://murmur.example:8443", "https://murmur.example:8443"},
		} {
			h := oauthTestHandler(nil, mode, tc.publicURL, nil)
			get := func(path string) map[string]any {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Host = tc.host
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s on %s returned %d: %s", mode, path, tc.host, rec.Code, rec.Body)
				}
				if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
					t.Fatalf("%s Content-Type %q", path, ct)
				}
				var doc map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
					t.Fatal(err)
				}
				return doc
			}
			wantResource := map[string]any{
				"resource":                 tc.base + "/mcp",
				"authorization_servers":    []any{tc.base},
				"bearer_methods_supported": []any{"header"},
				"scopes_supported":         []any{"mcp"},
			}
			for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
				if doc := get(path); !jsonEqual(doc, wantResource) {
					t.Errorf("%s %s = %v, want %v", mode, path, doc, wantResource)
				}
			}
			wantServer := map[string]any{
				"issuer":                                tc.base,
				"authorization_endpoint":                tc.base + "/oauth/authorize",
				"token_endpoint":                        tc.base + "/oauth/token",
				"registration_endpoint":                 tc.base + "/oauth/register",
				"revocation_endpoint":                   tc.base + "/oauth/revoke",
				"response_types_supported":              []any{"code"},
				"grant_types_supported":                 []any{"authorization_code", "refresh_token"},
				"code_challenge_methods_supported":      []any{"S256"},
				"token_endpoint_auth_methods_supported": []any{"none"},
				"scopes_supported":                      []any{"mcp"},
			}
			for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
				if doc := get(path); !jsonEqual(doc, wantServer) {
					t.Errorf("%s %s = %v, want %v", mode, path, doc, wantServer)
				}
			}
		}
	}

	// A plain-HTTP origin that isn't loopback gets no OAuth at all, even
	// when the request reached the bus on loopback.
	// Nor does a bus without MURMUR_AUTH=required or an admin key, where
	// /mcp or the consent page can't work.
	for _, tc := range []struct{ mode, admin, host, publicURL string }{
		{"required", oauthTestAdmin, "murmur:4444", ""},
		{"required", oauthTestAdmin, "10.0.0.5:4444", ""},
		{"required", oauthTestAdmin, "host.docker.internal:4444", ""},
		{"required", oauthTestAdmin, "localhost:4444", "http://murmur.example:4444"},
		{"optional", oauthTestAdmin, "localhost:4444", ""},
		{"off", oauthTestAdmin, "localhost:4444", ""},
		{"", oauthTestAdmin, "localhost:4444", ""},
		{"optional", oauthTestAdmin, "10.0.0.5:4444", "https://murmur.example"},
		{"required", "", "localhost:4444", ""},
		{"required", "", "10.0.0.5:4444", "https://murmur.example"},
	} {
		h := oauthTestHandlerWithAdmin(nil, tc.mode, tc.admin, tc.publicURL, nil)
		for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp",
			"/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%+v: %s returned %d, want 404", tc, path, rec.Code)
			}
		}
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{}`))
		req.Host = tc.host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%+v: register returned %d, want 404", tc, rec.Code)
		}
	}
}

func jsonEqual(got, want map[string]any) bool {
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	return string(a) == string(b)
}

func TestMCPUnauthorizedPointsAtResourceMetadata(t *testing.T) {
	const body = "unauthorized: valid Murmur key required; GET /connect for setup instructions\n"
	post := func(h http.Handler, host, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := post(oauthTestHandler(nil, "required", "", nil), "localhost:4444", "/mcp")
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != body {
		t.Fatalf("/mcp returned %d %q", rec.Code, rec.Body)
	}
	if got, want := rec.Header().Get("WWW-Authenticate"), `Bearer resource_metadata="http://localhost:4444/.well-known/oauth-protected-resource", scope="mcp"`; got != want {
		t.Fatalf("WWW-Authenticate = %q, want %q", got, want)
	}

	rec = post(oauthTestHandler(nil, "required", "https://murmur.example", nil), "10.0.0.5:4444", "/mcp")
	if got, want := rec.Header().Get("WWW-Authenticate"), `Bearer resource_metadata="https://murmur.example/.well-known/oauth-protected-resource", scope="mcp"`; rec.Code != http.StatusUnauthorized || got != want {
		t.Fatalf("/mcp behind MURMUR_PUBLIC_URL returned %d, WWW-Authenticate %q", rec.Code, got)
	}

	// A plain-HTTP non-loopback origin keeps the bare 401.
	rec = post(oauthTestHandler(nil, "required", "", nil), "murmur:4444", "/mcp")
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != body || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("/mcp on a remote HTTP origin returned %d %q with WWW-Authenticate %q", rec.Code, rec.Body, rec.Header().Get("WWW-Authenticate"))
	}

	// Without an admin key no login can be approved, so no challenge.
	rec = post(oauthTestHandlerWithAdmin(nil, "required", "", "", nil), "localhost:4444", "/mcp")
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != body || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("/mcp without an admin key returned %d %q with WWW-Authenticate %q", rec.Code, rec.Body, rec.Header().Get("WWW-Authenticate"))
	}

	// Other routes are not OAuth resources.
	rec = post(oauthTestHandler(nil, "required", "", nil), "localhost:4444", "/messages")
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("/messages returned %d with WWW-Authenticate %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	// Without chat auth, /mcp is unavailable rather than unauthorized.
	rec = post(oauthTestHandler(nil, "off", "", nil), "localhost:4444", "/mcp")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("/mcp with auth off returned %d with WWW-Authenticate %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
}

func TestOAuthClientRegistration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)

	register := func(h http.Handler, remote, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(body)).WithContext(ctx)
		req.Host = "localhost:4444"
		req.RemoteAddr = remote + ":5000"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, mode := range []string{"required"} {
		h := oauthTestHandler(pool, mode, "", nil)
		rec := register(h, "192.0.2.1", `{"client_name":"  Claude Code (murmur)  ","redirect_uris":["http://localhost:53682/callback"],
			"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none","scope":"mcp"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s: register returned %d: %s", mode, rec.Code, rec.Body)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("register Cache-Control = %q", rec.Header().Get("Cache-Control"))
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		clientID, _ := out["client_id"].(string)
		if !regexp.MustCompile(`^mmcl_[0-9a-f]{32}$`).MatchString(clientID) {
			t.Fatalf("client_id %q", clientID)
		}
		if _, ok := out["client_secret"]; ok {
			t.Fatalf("registration returned a secret: %s", rec.Body)
		}
		if _, ok := out["client_id_issued_at"].(float64); !ok {
			t.Errorf("client_id_issued_at missing: %s", rec.Body)
		}
		if out["client_name"] != "Claude Code (murmur)" || out["token_endpoint_auth_method"] != "none" ||
			fmt.Sprint(out["redirect_uris"]) != "[http://localhost:53682/callback]" ||
			fmt.Sprint(out["grant_types"]) != "[authorization_code refresh_token]" || fmt.Sprint(out["response_types"]) != "[code]" {
			t.Fatalf("registered metadata: %s", rec.Body)
		}

		c, err := lookupOAuthClient(ctx, pool, clientID)
		if err != nil {
			t.Fatal(err)
		}
		if c.ID != clientID || c.Name != "Claude Code (murmur)" || c.Source != "dcr" ||
			!slices.Equal(c.RedirectURIs, []string{"http://localhost:53682/callback"}) ||
			c.Metadata.ClientName != c.Name || c.Metadata.TokenEndpointAuthMethod != "none" || c.CreatedAt.IsZero() {
			t.Fatalf("stored client %+v", c)
		}
	}

	if _, err := lookupOAuthClient(ctx, pool, "mmcl_"+strings.Repeat("0", 32)); err != errOAuthClientNotFound {
		t.Fatalf("lookup of an unknown client: %v", err)
	}
	if _, err := lookupOAuthClient(ctx, pool, "not-a-client"); err != errOAuthClientNotFound {
		t.Fatalf("lookup of a malformed client id: %v", err)
	}

	t.Run("unknown key on mcp", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`)).WithContext(ctx)
		req.Host = "127.0.0.1:4444"
		req.Header.Set("Authorization", "Bearer mmr_unknown")
		rec := httptest.NewRecorder()
		oauthTestHandler(pool, "required", "", nil).ServeHTTP(rec, req)
		if got, want := rec.Header().Get("WWW-Authenticate"), `Bearer resource_metadata="http://127.0.0.1:4444/.well-known/oauth-protected-resource", scope="mcp"`; rec.Code != http.StatusUnauthorized || got != want {
			t.Fatalf("/mcp with an unknown key returned %d, WWW-Authenticate %q", rec.Code, got)
		}
	})

	t.Run("loopback redirects on any port", func(t *testing.T) {
		h := oauthTestHandler(pool, "required", "", nil)
		uris := []string{"http://127.0.0.1:1/cb", "http://[::1]:65535/oauth/callback?x=1", "http://localhost/callback", "https://app.example/cb"}
		body, _ := json.Marshal(map[string]any{"client_name": "Codex", "redirect_uris": uris})
		rec := register(h, "192.0.2.2", string(body))
		if rec.Code != http.StatusCreated {
			t.Fatalf("register returned %d: %s", rec.Code, rec.Body)
		}
		var out struct {
			ClientID      string   `json:"client_id"`
			GrantTypes    []string `json:"grant_types"`
			ResponseTypes []string `json:"response_types"`
			AuthMethod    string   `json:"token_endpoint_auth_method"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		// RFC 7591 defaults for omitted fields.
		if !slices.Equal(out.GrantTypes, []string{"authorization_code"}) || !slices.Equal(out.ResponseTypes, []string{"code"}) || out.AuthMethod != "none" {
			t.Fatalf("defaults: %s", rec.Body)
		}
		c, err := lookupOAuthClient(ctx, pool, out.ClientID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.RedirectURIs, uris) {
			t.Fatalf("stored redirect URIs %v, want %v", c.RedirectURIs, uris)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		h := oauthTestHandler(pool, "required", "", nil)
		var before int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM oauth_clients`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		const redirect = `"redirect_uris":["http://localhost:3000/cb"]`
		for _, tc := range []struct {
			name, body, code string
			status           int
		}{
			{"confidential client", `{"client_name":"x",` + redirect + `,"token_endpoint_auth_method":"client_secret_basic"}`, "invalid_client_metadata", 400},
			{"client secret post", `{"client_name":"x",` + redirect + `,"token_endpoint_auth_method":"client_secret_post"}`, "invalid_client_metadata", 400},
			{"private key jwt", `{"client_name":"x",` + redirect + `,"token_endpoint_auth_method":"private_key_jwt"}`, "invalid_client_metadata", 400},
			{"client credentials grant", `{"client_name":"x",` + redirect + `,"grant_types":["client_credentials"]}`, "invalid_client_metadata", 400},
			{"implicit grant", `{"client_name":"x",` + redirect + `,"grant_types":["authorization_code","implicit"]}`, "invalid_client_metadata", 400},
			{"token response", `{"client_name":"x",` + redirect + `,"response_types":["code","token"]}`, "invalid_client_metadata", 400},
			{"no redirect", `{"client_name":"x"}`, "invalid_redirect_uri", 400},
			{"empty redirects", `{"client_name":"x","redirect_uris":[]}`, "invalid_redirect_uri", 400},
			{"custom scheme", `{"client_name":"x","redirect_uris":["com.example.app:/cb"]}`, "invalid_redirect_uri", 400},
			{"plain http remote", `{"client_name":"x","redirect_uris":["http://app.example/cb"]}`, "invalid_redirect_uri", 400},
			{"one bad among good", `{"client_name":"x","redirect_uris":["http://localhost:3000/cb","myapp://cb"]}`, "invalid_redirect_uri", 400},
			{"fragment", `{"client_name":"x","redirect_uris":["http://localhost:3000/cb#x"]}`, "invalid_redirect_uri", 400},
			{"userinfo", `{"client_name":"x","redirect_uris":["https://me@app.example/cb"]}`, "invalid_redirect_uri", 400},
			{"no name", `{` + redirect + `}`, "invalid_client_metadata", 400},
			{"blank name", `{"client_name":"   ",` + redirect + `}`, "invalid_client_metadata", 400},
			{"long name", `{"client_name":"` + strings.Repeat("é", 101) + `",` + redirect + `}`, "invalid_client_metadata", 400},
			{"control character", `{"client_name":"Claude\u0007",` + redirect + `}`, "invalid_client_metadata", 400},
			{"newline", `{"client_name":"Claude\nCode",` + redirect + `}`, "invalid_client_metadata", 400},
			{"bidi override", `{"client_name":"Claude ‮edoC",` + redirect + `}`, "invalid_client_metadata", 400},
			{"zero width", `{"client_name":"Cla​ude",` + redirect + `}`, "invalid_client_metadata", 400},
			{"malformed json", `{"client_name":`, "invalid_client_metadata", 400},
			{"trailing data", `{"client_name":"x",` + redirect + `} {}`, "invalid_client_metadata", 400},
			{"wrong type", `{"client_name":"x","redirect_uris":"http://localhost:3000/cb"}`, "invalid_client_metadata", 400},
			{"too large", `{"client_name":"x",` + redirect + `,"client_uri":"https://app.example/` + strings.Repeat("a", maxOAuthRegistrationBody) + `"}`, "invalid_client_metadata", 413},
		} {
			rec := register(h, "192.0.2.3", tc.body)
			var out struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			if rec.Code != tc.status || out.Error != tc.code {
				t.Errorf("%s: returned %d %s, want %d %s", tc.name, rec.Code, rec.Body, tc.status, tc.code)
			}
		}
		// A 100-character name is the limit, not over it.
		if rec := register(h, "192.0.2.3", `{"client_name":"`+strings.Repeat("é", 100)+`",`+redirect+`}`); rec.Code != http.StatusCreated {
			t.Errorf("100-character name returned %d: %s", rec.Code, rec.Body)
		}
		var after int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM oauth_clients`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != before+1 {
			t.Fatalf("refused registrations stored clients: %d before, %d after", before, after)
		}

		// Other methods are not registration.
		req := httptest.NewRequest(http.MethodGet, "/oauth/register", nil).WithContext(ctx)
		req.Host = "localhost:4444"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("GET /oauth/register returned %d", rec.Code)
		}
	})

	t.Run("rate limit", func(t *testing.T) {
		now := time.Now()
		limiter := &claimLimiter{limit: oauthRegistrationLimit, window: oauthRegistrationWindow, now: func() time.Time { return now }}
		h := oauthTestHandler(pool, "required", "", limiter)
		const body = `{"client_name":"Claude Code","redirect_uris":["http://localhost:3000/cb"]}`
		for i := 0; i < oauthRegistrationLimit; i++ {
			if rec := register(h, "198.51.100.7", body); rec.Code != http.StatusCreated {
				t.Fatalf("registration %d returned %d: %s", i+1, rec.Code, rec.Body)
			}
		}
		rec := register(h, "198.51.100.7", body)
		if rec.Code != http.StatusTooManyRequests || strings.TrimSpace(rec.Body.String()) != `{"error":"slow_down"}` {
			t.Fatalf("registration over the limit returned %d %s", rec.Code, rec.Body)
		}
		// Refused requests count too, so a bad client can't probe forever.
		if rec := register(h, "198.51.100.7", `{}`); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("invalid registration over the limit returned %d", rec.Code)
		}
		if rec := register(h, "198.51.100.8", body); rec.Code != http.StatusCreated {
			t.Fatalf("another source returned %d", rec.Code)
		}
		now = now.Add(oauthRegistrationWindow)
		if rec := register(h, "198.51.100.7", body); rec.Code != http.StatusCreated {
			t.Fatalf("registration after the window returned %d", rec.Code)
		}
	})
}

func TestOAuthSchemaCascades(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO agents (name, session_id, role) VALUES ('oauth-agent', 's', 'coding-agent')`)
	exec(`INSERT INTO oauth_clients (client_id, client_name, redirect_uris, metadata, source)
		VALUES ('mmcl_x', 'x', ARRAY['http://localhost/cb'], '{}', 'dcr')`)
	var grant int64
	if err := pool.QueryRow(ctx, `INSERT INTO oauth_grants (client_id, agent) VALUES ('mmcl_x', 'oauth-agent') RETURNING id`).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO oauth_tokens (token_hash, grant_id, kind, expires_at) VALUES ('h', $1, 'access', now() + interval '1 hour')`, grant)
	exec(`INSERT INTO oauth_requests (request_id, client_id, redirect_uri, state, code_challenge, resource, source, expires_at, grant_id)
		VALUES ('r', 'mmcl_x', 'http://localhost/cb', 's', 'c', 'http://localhost:4444/mcp', '127.0.0.1', now(), $1)`, grant)

	// Applying the schema again keeps the rows.
	if err := schema.Apply(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM oauth_clients) + (SELECT count(*) FROM oauth_grants) + (SELECT count(*) FROM oauth_tokens) + (SELECT count(*) FROM oauth_requests)`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 4 {
		t.Fatalf("schema.Apply kept %d of 4 OAuth rows", kept)
	}
	exec(`DELETE FROM agents WHERE name = 'oauth-agent'`)
	var left int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM oauth_grants) + (SELECT count(*) FROM oauth_tokens) + (SELECT count(*) FROM oauth_requests)`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("deleting the agent left %d grant, token or request rows", left)
	}
}

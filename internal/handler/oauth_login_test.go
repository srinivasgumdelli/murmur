package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/pashagolub/pgxmock/v4"
)

const oauthLoginTestAdmin = "oauth-login-test-admin"

func TestMatchRedirectURI(t *testing.T) {
	registered := []string{
		"http://localhost:53682/callback",
		"http://127.0.0.1/cb?x=1",
		"http://[::1]:8000/cb",
		"https://app.example/cb",
	}
	for uri, want := range map[string]bool{
		"http://localhost:53682/callback":   true,
		"http://localhost:1/callback":       true, // loopback port may vary
		"http://localhost/callback":         true,
		"http://127.0.0.1:9999/cb?x=1":      true,
		"http://[::1]/cb":                   true,
		"http://[::1]:1234/cb":              true,
		"https://app.example/cb":            true,
		"https://app.example:8443/cb":       false, // only loopback ports vary
		"http://localhost:53682/callback/":  false,
		"http://localhost:53682/Callback":   false,
		"http://127.0.0.1:53682/callback":   false, // another loopback host
		"http://LOCALHOST:53682/callback":   false,
		"http://localhost:53682/callback?a": false,
		"http://127.0.0.1:9999/cb?x=2":      false,
		"http://127.0.0.1:9999/cb":          false,
		"http://localhost:53682/callback#f": false,
		"http://u@localhost:53682/callback": false,
		"https://evil.example/cb":           false,
		"":                                  false,
	} {
		if got := matchRedirectURI(registered, uri); got != want {
			t.Errorf("matchRedirectURI(%q) = %v, want %v", uri, got, want)
		}
	}
}

func TestSuggestedAgentBase(t *testing.T) {
	for in, want := range map[string]string{
		"Claude Code":                  "claude-code",
		"Claude Code (murmur)":         "claude-code-murmur",
		"  codex  --  mcp  ":           "codex-mcp",
		"Murmur.Test_Client":           "murmur.test_client",
		"..hidden":                     "hidden",
		"日本語":                          "mcp-client",
		"---":                          "mcp-client",
		strings.Repeat("abcdefg-", 10): "abcdefg-abcdefg-abcdefg-abcdefg-abcdefg-abcdefg",
	} {
		if got := suggestedAgentBase(in); got != want {
			t.Errorf("suggestedAgentBase(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKeyRevokedOAuthToken(t *testing.T) {
	db, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := principal{agent: "alice", oauthTokenHash: "hash"}
	db.ExpectQuery("SELECT EXISTS .*oauth_tokens.*t.expires_at > now\\(\\).*revoked_at IS NULL").WithArgs("hash").
		WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(false))
	if revoked, err := keyRevoked(context.Background(), db, p); err != nil || !revoked {
		t.Fatalf("revoked grant = (%v, %v), want revoked", revoked, err)
	}
	db.ExpectQuery("SELECT EXISTS").WithArgs("hash").WillReturnRows(pgxmock.NewRows([]string{"exists"}).AddRow(true))
	if revoked, err := keyRevoked(context.Background(), db, p); err != nil || revoked {
		t.Fatalf("live token = (%v, %v), want not revoked", revoked, err)
	}
	db.ExpectQuery("SELECT EXISTS").WithArgs("hash").WillReturnError(errors.New("database unavailable"))
	if revoked, err := keyRevoked(context.Background(), db, p); err == nil || revoked {
		t.Fatalf("lookup failure = (%v, %v), want an error", revoked, err)
	}
	if err := db.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// oauthLoginBus serves every route an OAuth login touches behind the
// operator session and auth middleware, as cmd/murmur does.
type oauthLoginBus struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	server  *httptest.Server
	handler http.Handler
}

func oauthLoginMux(pool *pgxpool.Pool, authMode, adminKey string, limiter *claimLimiter) *http.ServeMux {
	unlimited := func() *claimLimiter { return &claimLimiter{limit: 1000, window: time.Minute, now: time.Now} }
	if limiter == nil {
		limiter = unlimited()
	}
	mux := http.NewServeMux()
	mux.Handle("/keys", Keys(pool, adminKey))
	mux.Handle("/agents", Agents(pool))
	mux.Handle("/agents/", Agents(pool))
	mux.Handle("/messages", Messages(pool))
	mux.Handle("/messages/", Messages(pool))
	mux.HandleFunc("/messages/poll", Poll(pool, NewNotifier()))
	mux.HandleFunc("GET /identity", Identity(authMode))
	mux.Handle("/mcp", MCP(pool, nil, authMode))
	installMachineCredentialRoutes(mux, pool, adminKey, unlimited())
	installOperatorSessionRoutes(mux, pool, adminKey, unlimited())
	installOAuthRoutes(mux, pool, authMode, adminKey, unlimited())
	installOAuthLoginRoutes(mux, pool, authMode, adminKey, limiter)
	installOAuthRevocationRoutes(mux, pool, authMode, adminKey, unlimited())
	return mux
}

func startOAuthLoginBus(t *testing.T, ctx context.Context) *oauthLoginBus {
	t.Helper()
	pool := messagingTestPool(t, ctx)
	h := OperatorSessions(pool, oauthLoginTestAdmin,
		AuthMiddleware(pool, "required", oauthLoginTestAdmin, oauthLoginMux(pool, "required", oauthLoginTestAdmin, nil)))
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	return &oauthLoginBus{t: t, ctx: ctx, pool: pool, server: server, handler: h}
}

// noRedirect is a client that reports redirects instead of following them.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type oauthCall struct {
	method, path, body, contentType, key, csrf, cookie string
}

func (b *oauthLoginBus) do(c oauthCall) (*http.Response, string) {
	b.t.Helper()
	target := c.path
	if !strings.HasPrefix(target, "http") {
		target = b.server.URL + target
	}
	req, err := http.NewRequestWithContext(b.ctx, c.method, target, strings.NewReader(c.body))
	if err != nil {
		b.t.Fatal(err)
	}
	if c.body != "" {
		ct := c.contentType
		if ct == "" {
			ct = "application/json"
		}
		req.Header.Set("Content-Type", ct)
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	if strings.HasPrefix(c.path, "/mcp") {
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	if c.csrf != "" {
		req.Header.Set(operatorCSRFHeader, c.csrf)
	}
	if c.cookie != "" {
		req.AddCookie(&http.Cookie{Name: operatorSessionCookie, Value: c.cookie})
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	if strings.Contains(string(body), oauthLoginTestAdmin) {
		b.t.Fatalf("%s %s: response contains the admin key", c.method, c.path)
	}
	return resp, string(body)
}

func (b *oauthLoginBus) expect(c oauthCall, want int) (*http.Response, string) {
	b.t.Helper()
	resp, body := b.do(c)
	if resp.StatusCode != want {
		b.t.Fatalf("%s %s returned %d, want %d: %s", c.method, c.path, resp.StatusCode, want, body)
	}
	return resp, body
}

func (b *oauthLoginBus) register(name string, redirects ...string) string {
	b.t.Helper()
	body, _ := json.Marshal(map[string]any{
		"client_name": name, "redirect_uris": redirects,
		"grant_types": []string{"authorization_code", "refresh_token"},
	})
	_, out := b.expect(oauthCall{method: http.MethodPost, path: "/oauth/register", body: string(body)}, http.StatusCreated)
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal([]byte(out), &reg); err != nil {
		b.t.Fatal(err)
	}
	return reg.ClientID
}

const testVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"

// authorizeParams is a valid authorization request for clientID.
func (b *oauthLoginBus) authorizeParams(clientID, redirect string) url.Values {
	return url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirect},
		"code_challenge": {pkceS256(testVerifier)}, "code_challenge_method": {"S256"},
		"state": {"state-123"}, "resource": {b.server.URL + "/mcp"}, "scope": {"mcp"},
	}
}

func (b *oauthLoginBus) authorize(q url.Values) (*http.Response, string) {
	b.t.Helper()
	return b.do(oauthCall{method: http.MethodGet, path: "/oauth/authorize?" + q.Encode()})
}

// startLogin runs /oauth/authorize and returns the pending request ID.
func (b *oauthLoginBus) startLogin(q url.Values) string {
	b.t.Helper()
	resp, body := b.authorize(q)
	if resp.StatusCode != http.StatusFound {
		b.t.Fatalf("authorize returned %d: %s", resp.StatusCode, body)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Path != "/oauth/consent" || !validOAuthRequestID(loc.Query().Get("request")) {
		b.t.Fatalf("authorize redirected to %q", resp.Header.Get("Location"))
	}
	return loc.Query().Get("request")
}

// authorizeError runs /oauth/authorize, expects an error redirect to
// redirect, and returns its query.
func (b *oauthLoginBus) authorizeError(q url.Values, redirect string) url.Values {
	b.t.Helper()
	resp, body := b.authorize(q)
	if resp.StatusCode != http.StatusFound {
		b.t.Fatalf("authorize returned %d: %s", resp.StatusCode, body)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, redirect+"?") && !strings.HasPrefix(loc, redirect+"&") {
		b.t.Fatalf("authorize redirected to %q, want %s", loc, redirect)
	}
	u, _ := url.Parse(loc)
	return u.Query()
}

type consentDecision struct {
	RedirectTo string `json:"redirect_to"`
	Agent      string `json:"agent"`
	Denied     bool   `json:"denied"`
}

// decide approves or denies with the admin key header and returns the
// decoded result, or the status and body on failure.
func (b *oauthLoginBus) decide(action string, body map[string]any, want int) (consentDecision, string) {
	b.t.Helper()
	raw, _ := json.Marshal(body)
	_, out := b.expect(oauthCall{method: http.MethodPost, path: "/oauth/consent/" + action, body: string(raw), key: oauthLoginTestAdmin}, want)
	var d consentDecision
	if want == http.StatusOK {
		if err := json.Unmarshal([]byte(out), &d); err != nil {
			b.t.Fatal(err)
		}
	}
	return d, out
}

// approve approves request with a name prefix and returns the code.
func (b *oauthLoginBus) approve(request, prefix string) string {
	b.t.Helper()
	d, _ := b.decide("approve", map[string]any{"request": request, "prefix": prefix}, http.StatusOK)
	u, err := url.Parse(d.RedirectTo)
	if err != nil || u.Query().Get("state") != "state-123" || u.Query().Get("code") == "" {
		b.t.Fatalf("approve redirect_to %q", d.RedirectTo)
	}
	return u.Query().Get("code")
}

func (b *oauthLoginBus) token(form url.Values) (int, map[string]any) {
	b.t.Helper()
	resp, body := b.do(oauthCall{method: http.MethodPost, path: "/oauth/token", body: form.Encode(), contentType: "application/x-www-form-urlencoded"})
	if resp.Header.Get("Cache-Control") != "no-store" {
		b.t.Fatalf("token Cache-Control = %q", resp.Header.Get("Cache-Control"))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		b.t.Fatalf("token body %q: %v", body, err)
	}
	return resp.StatusCode, out
}

func (b *oauthLoginBus) expectTokenError(form url.Values, code string) {
	b.t.Helper()
	status, out := b.token(form)
	if status != http.StatusBadRequest || out["error"] != code {
		b.t.Fatalf("token %v = %d %v, want 400 %s", form, status, out, code)
	}
}

func (b *oauthLoginBus) codeForm(clientID, redirect, code string) url.Values {
	return url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {testVerifier},
		"client_id": {clientID}, "redirect_uri": {redirect}, "resource": {b.server.URL + "/mcp"},
	}
}

type tokenPair struct{ access, refresh string }

func (b *oauthLoginBus) expectTokens(form url.Values) tokenPair {
	b.t.Helper()
	status, out := b.token(form)
	if status != http.StatusOK {
		b.t.Fatalf("token returned %d %v", status, out)
	}
	access, _ := out["access_token"].(string)
	refresh, _ := out["refresh_token"].(string)
	if !regexp.MustCompile(`^mmo_[0-9a-f]{64}$`).MatchString(access) || !regexp.MustCompile(`^mmr2_[0-9a-f]{64}$`).MatchString(refresh) ||
		out["token_type"] != "Bearer" || out["expires_in"] != float64(3600) || out["scope"] != "mcp" || len(out) != 5 {
		b.t.Fatalf("token response %v", out)
	}
	return tokenPair{access, refresh}
}

// login runs a whole login with a name prefix and returns the tokens.
func (b *oauthLoginBus) login(clientID, redirect, prefix string) tokenPair {
	b.t.Helper()
	code := b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), prefix)
	return b.expectTokens(b.codeForm(clientID, redirect, code))
}

// mcpStatus posts an MCP initialize with key and returns the status.
func (b *oauthLoginBus) mcpStatus(key string) (*http.Response, string) {
	b.t.Helper()
	return b.do(oauthCall{method: http.MethodPost, path: "/mcp", key: key,
		body: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`})
}

func (b *oauthLoginBus) expectMCP(key string, want int) {
	b.t.Helper()
	if resp, body := b.mcpStatus(key); resp.StatusCode != want {
		b.t.Fatalf("/mcp returned %d, want %d: %s", resp.StatusCode, want, body)
	}
}

func (b *oauthLoginBus) exec(sql string, args ...any) {
	b.t.Helper()
	if _, err := b.pool.Exec(b.ctx, sql, args...); err != nil {
		b.t.Fatal(err)
	}
}

// grantRevoked reports whether the grant with prefix is revoked.
func (b *oauthLoginBus) grantRevoked(prefix string) bool {
	b.t.Helper()
	var revoked bool
	if err := b.pool.QueryRow(b.ctx, `SELECT revoked_at IS NOT NULL FROM oauth_grants WHERE prefix = $1`, prefix).Scan(&revoked); err != nil {
		b.t.Fatal(err)
	}
	return revoked
}

// with returns b reporting through t, for subtests.
func (b *oauthLoginBus) with(t *testing.T) *oauthLoginBus {
	c := *b
	c.t = t
	return &c
}

// signIn creates an operator session and returns its cookie and CSRF token.
func (b *oauthLoginBus) signIn() (cookie, csrf string) {
	b.t.Helper()
	req, _ := http.NewRequestWithContext(b.ctx, http.MethodPost, b.server.URL+"/operator/session", strings.NewReader(`{"admin_key":"`+oauthLoginTestAdmin+`"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		b.t.Fatal(err)
	}
	for _, c := range resp.Cookies() {
		if c.Name == operatorSessionCookie {
			cookie = c.Value
		}
	}
	if cookie == "" || out.CSRF == "" {
		b.t.Fatalf("sign-in returned %d without a session", resp.StatusCode)
	}
	return cookie, out.CSRF
}

func TestOAuthLoginEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	b := startOAuthLoginBus(t, ctx)
	const redirect = "http://localhost:53682/callback"

	var consentSeen string
	// The fetcher plays the browser and the operator: it follows the
	// authorization redirect to the consent page, signs in, reads the page
	// and approves with the admin key.
	fetcher := func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
		resp, body := b.do(oauthCall{method: http.MethodGet, path: args.URL})
		if resp.StatusCode != http.StatusFound {
			return nil, errors.New("authorize: " + resp.Status + " " + body)
		}
		consent := resp.Header.Get("Location")
		cookie, csrf := b.signIn()
		_, page := b.expect(oauthCall{method: http.MethodGet, path: consent, cookie: cookie}, http.StatusOK)
		consentSeen = page
		request, _ := url.Parse(consent)
		body2, _ := json.Marshal(map[string]any{"request": request.Query().Get("request"), "prefix": "go-sdk-test-", "admin_key": oauthLoginTestAdmin})
		_, decided := b.expect(oauthCall{method: http.MethodPost, path: "/oauth/consent/approve", body: string(body2), cookie: cookie, csrf: csrf}, http.StatusOK)
		var d consentDecision
		if err := json.Unmarshal([]byte(decided), &d); err != nil {
			return nil, err
		}
		back, err := url.Parse(d.RedirectTo)
		if err != nil || !strings.HasPrefix(d.RedirectTo, redirect+"?") {
			return nil, errors.New("approve redirected to " + d.RedirectTo)
		}
		return &auth.AuthorizationResult{Code: back.Query().Get("code"), State: back.Query().Get("state")}, nil
	}
	handler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			ClientName:   "Go SDK Test",
			RedirectURIs: []string{redirect},
			GrantTypes:   []string{"authorization_code", "refresh_token"},
		}},
		AuthorizationCodeFetcher: fetcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "oauth-test", Version: "1"}, nil)
	client.AddRoots(&mcp.Root{URI: "file:///Users/sri/Repos/nimbus"})
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: b.server.URL + "/mcp", OAuthHandler: handler}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	for _, want := range []string{"Go SDK Test", redirect, "127.0.0.1", "go-sdk-test", "Approve only a login you just started"} {
		if !strings.Contains(consentSeen, want) {
			t.Errorf("consent page lacks %q", want)
		}
	}
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) == 0 {
		t.Fatal("tools/list returned no tools")
	}
	// A second session on the same OAuth token, in another checkout. Both
	// resolve their agents at once, from their own roots.
	ts, err := handler.TokenSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := ts.Token()
	if err != nil {
		t.Fatal(err)
	}
	atlas := b.mcpSession(tok.AccessToken, "file:///Users/sri/Repos/atlas")
	results := make([]*mcp.CallToolResult, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, s := range []*mcp.ClientSession{session, atlas} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Identity comes from register; then the watch token.
			if results[i], errs[i] = s.CallTool(ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent"}}); errs[i] != nil || results[i].IsError {
				return
			}
			results[i], errs[i] = s.CallTool(ctx, &mcp.CallToolParams{Name: "get_watch_token"})
		}()
	}
	wg.Wait()
	for i := range results {
		if errs[i] != nil || results[i].IsError {
			t.Fatalf("get_watch_token %d = %+v, %v", i, results[i], errs[i])
		}
	}
	watch, _ := json.Marshal(results[0].StructuredContent)
	var w watchTokenOutput
	// The session acts as the login's prefix plus its root's basename.
	if err := json.Unmarshal(watch, &w); err != nil || w.Agent != "go-sdk-test-nimbus" || !strings.HasPrefix(w.Token, watchTokenPrefix) {
		t.Fatalf("watch token %s", watch)
	}
	second, _ := json.Marshal(results[1].StructuredContent)
	if !strings.Contains(string(second), `"agent":"go-sdk-test-atlas"`) {
		t.Fatalf("second session's watch token %s", second)
	}
	// The watch token works as it does for an agent key.
	b.expect(oauthCall{method: http.MethodGet, path: "/messages/poll?agent=go-sdk-test-nimbus&timeout=1", key: w.Token}, http.StatusOK)

	var self bool
	if err := b.pool.QueryRow(ctx, `SELECT self_enrolled FROM agents WHERE name = 'go-sdk-test-nimbus'`).Scan(&self); err != nil || self {
		t.Fatalf("agent self_enrolled = %v, %v; want an operator-made agent", self, err)
	}

	// Refresh with the token the SDK holds, as a client does on expiry.
	var clientID string
	if err := b.pool.QueryRow(ctx, `SELECT client_id FROM oauth_clients WHERE client_name = 'Go SDK Test'`).Scan(&clientID); err != nil {
		t.Fatal(err)
	}
	fresh := b.expectTokens(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.RefreshToken}, "client_id": {clientID}})
	resp, body := b.mcpStatus(fresh.access)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/mcp with the refreshed token returned %d: %s", resp.StatusCode, body)
	}
	// The old access token still works until it expires.
	b.expectMCP(tok.AccessToken, http.StatusOK)

	var lastUsed *time.Time
	if err := b.pool.QueryRow(ctx, `SELECT last_used_at FROM oauth_grants WHERE prefix = 'go-sdk-test-'`).Scan(&lastUsed); err != nil || lastUsed == nil {
		t.Fatalf("grant last_used_at = %v, %v", lastUsed, err)
	}
}

func TestOAuthAuthorizeValidation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	b := startOAuthLoginBus(t, ctx)
	const redirect = "http://localhost:53682/callback"
	clientID := b.register("Validation", redirect, "https://app.example/cb")

	errorPage := func(q url.Values) {
		t.Helper()
		resp, body := b.authorize(q)
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" || !strings.Contains(body, "<html") {
			t.Fatalf("authorize %v = %d %q, want an error page", q, resp.StatusCode, resp.Header.Get("Location"))
		}
		if resp.Header.Get("Content-Security-Policy") == "" {
			t.Fatal("error page has no CSP")
		}
	}
	// Before the redirect URI is trusted: an error page, never a redirect.
	q := b.authorizeParams(clientID, redirect)
	q.Set("client_id", "mmcl_00000000000000000000000000000000")
	errorPage(q)
	q.Set("client_id", "unknown")
	errorPage(q)
	for _, uri := range []string{"", "http://localhost:53682/other", "https://app.example:8443/cb", "https://evil.example/cb",
		"http://127.0.0.1:53682/callback", "http://localhost:53682/callback#x"} {
		q := b.authorizeParams(clientID, redirect)
		q.Set("redirect_uri", uri)
		errorPage(q)
	}
	q = b.authorizeParams(clientID, redirect)
	q.Add("redirect_uri", redirect)
	errorPage(q)

	// The loopback port may vary; the request remembers the exact URI.
	other := "http://localhost:1234/callback"
	id := b.startLogin(b.authorizeParams(clientID, other))
	var stored string
	if err := b.pool.QueryRow(ctx, `SELECT redirect_uri FROM oauth_requests WHERE request_id = $1`, id).Scan(&stored); err != nil || stored != other {
		t.Fatalf("stored redirect %q, %v", stored, err)
	}
	b.startLogin(b.authorizeParams(clientID, "https://app.example/cb"))

	// After it: a redirect with error and state.
	for _, tc := range []struct {
		change func(url.Values)
		code   string
	}{
		{func(q url.Values) { q.Set("response_type", "token") }, "unsupported_response_type"},
		{func(q url.Values) { q.Del("code_challenge") }, "invalid_request"},
		{func(q url.Values) { q.Del("code_challenge_method") }, "invalid_request"},
		{func(q url.Values) { q.Set("code_challenge_method", "plain") }, "invalid_request"},
		{func(q url.Values) { q.Set("code_challenge", "short") }, "invalid_request"},
		{func(q url.Values) { q.Set("resource", b.server.URL) }, "invalid_target"},
		{func(q url.Values) { q.Set("resource", "https://other.example/mcp") }, "invalid_target"},
		{func(q url.Values) { q.Set("scope", "mcp admin") }, "invalid_scope"},
		{func(q url.Values) { q.Add("scope", "mcp") }, "invalid_request"},
	} {
		q := b.authorizeParams(clientID, redirect)
		tc.change(q)
		got := b.authorizeError(q, redirect)
		if got.Get("error") != tc.code || got.Get("state") != "state-123" {
			t.Errorf("authorize %v redirected with %v, want %s", q, got, tc.code)
		}
	}
	q = b.authorizeParams(clientID, redirect)
	q.Del("state")
	if got := b.authorizeError(q, redirect); got.Get("error") != "invalid_request" || got.Has("state") {
		t.Errorf("missing state redirected with %v", got)
	}
	// A registered query is kept.
	qc := b.register("Query", "http://127.0.0.1/cb?x=1")
	q = b.authorizeParams(qc, "http://127.0.0.1:999/cb?x=1")
	q.Set("response_type", "none")
	if got := b.authorizeError(q, "http://127.0.0.1:999/cb?x=1"); got.Get("x") != "1" || got.Get("error") != "unsupported_response_type" {
		t.Errorf("redirect with a query got %v", got)
	}
	// No scope is fine.
	q = b.authorizeParams(clientID, redirect)
	q.Del("scope")
	b.startLogin(q)
	// No resource means this server's /mcp.
	q = b.authorizeParams(clientID, redirect)
	q.Del("resource")
	id = b.startLogin(q)
	if err := b.pool.QueryRow(ctx, `SELECT resource FROM oauth_requests WHERE request_id = $1`, id).Scan(&stored); err != nil || stored != b.server.URL+"/mcp" {
		t.Fatalf("stored resource %q, %v", stored, err)
	}

	var pending int
	if err := b.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_requests`).Scan(&pending); err != nil || pending != 4 {
		t.Fatalf("%d requests stored, want 4", pending)
	}
}

func TestOAuthAuthorizeRateLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	now := time.Now()
	limiter := &claimLimiter{limit: 20, window: 10 * time.Minute, now: func() time.Time { return now }}
	server := httptest.NewServer(AuthMiddleware(pool, "required", oauthLoginTestAdmin, oauthLoginMux(pool, "required", oauthLoginTestAdmin, limiter)))
	defer server.Close()
	b := &oauthLoginBus{t: t, ctx: ctx, pool: pool, server: server}
	clientID := b.register("Limited", "http://localhost/cb")
	for i := 0; i < 20; i++ {
		b.startLogin(b.authorizeParams(clientID, "http://localhost/cb"))
	}
	if resp, _ := b.authorize(b.authorizeParams(clientID, "http://localhost/cb")); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("21st authorize returned %d, want 429", resp.StatusCode)
	}
	now = now.Add(10 * time.Minute)
	b.startLogin(b.authorizeParams(clientID, "http://localhost/cb"))
}

func TestOAuthLoginOnlyWhereOffered(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := messagingTestPool(t, ctx)
	for _, tc := range []struct {
		mode, admin, host, publicURL string
	}{
		{"optional", oauthLoginTestAdmin, "localhost:4444", ""},
		{"off", oauthLoginTestAdmin, "localhost:4444", ""},
		{"required", "", "localhost:4444", ""},
		{"required", oauthLoginTestAdmin, "murmur:4444", ""},
		{"required", oauthLoginTestAdmin, "localhost:4444", "http://murmur.example:4444"},
	} {
		h := WithPublicURL(tc.publicURL, OperatorSessions(pool, tc.admin, AuthMiddleware(pool, tc.mode, tc.admin, oauthLoginMux(pool, tc.mode, tc.admin, nil))))
		for _, c := range []struct{ method, path, body, ct string }{
			{http.MethodGet, "/oauth/authorize?response_type=code", "", ""},
			{http.MethodGet, "/oauth/consent?request=" + strings.Repeat("a", 64), "", ""},
			{http.MethodPost, "/oauth/consent/approve", `{}`, "application/json"},
			{http.MethodPost, "/oauth/consent/deny", `{}`, "application/json"},
			{http.MethodPost, "/oauth/token", "grant_type=refresh_token", "application/x-www-form-urlencoded"},
		} {
			req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)).WithContext(ctx)
			req.Host = tc.host
			if c.ct != "" {
				req.Header.Set("Content-Type", c.ct)
			}
			if tc.admin != "" {
				req.Header.Set("X-Murmur-Key", tc.admin)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%+v: %s %s returned %d, want 404", tc, c.method, c.path, rec.Code)
			}
		}
	}
}

func TestOAuthConsent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	b := startOAuthLoginBus(t, ctx)
	const redirect = "http://localhost:53682/callback"
	clientID := b.register("Claude <b>Code</b>", redirect)

	t.Run("page", func(t *testing.T) {
		b := b.with(t)
		id := b.startLogin(b.authorizeParams(clientID, redirect))
		// Signed out: a sign-in form that carries the request back.
		_, page := b.expect(oauthCall{method: http.MethodGet, path: "/oauth/consent?request=" + id}, http.StatusOK)
		if !strings.Contains(page, `name="request" value="`+id+`"`) || strings.Contains(page, "Claude") {
			t.Fatalf("signed-out consent page:\n%s", page)
		}
		resp, _ := b.expect(oauthCall{method: http.MethodPost, path: "/operator/session", contentType: "application/x-www-form-urlencoded",
			body: url.Values{"admin_key": {"wrong"}, "request": {id}}.Encode()}, http.StatusSeeOther)
		if loc := resp.Header.Get("Location"); loc != "/oauth/consent?request="+id+"&signin=failed" {
			t.Fatalf("failed sign-in redirected to %q", loc)
		}
		resp, _ = b.expect(oauthCall{method: http.MethodPost, path: "/operator/session", contentType: "application/x-www-form-urlencoded",
			body: url.Values{"admin_key": {oauthLoginTestAdmin}, "request": {id}}.Encode()}, http.StatusSeeOther)
		if loc := resp.Header.Get("Location"); loc != "/oauth/consent?request="+id {
			t.Fatalf("sign-in redirected to %q", loc)
		}
		// A forged request value is dropped.
		resp, _ = b.expect(oauthCall{method: http.MethodPost, path: "/operator/session", contentType: "application/x-www-form-urlencoded",
			body: url.Values{"admin_key": {oauthLoginTestAdmin}, "request": {"//evil.example"}}.Encode()}, http.StatusSeeOther)
		if loc := resp.Header.Get("Location"); loc != "/approve" {
			t.Fatalf("sign-in with a bad request redirected to %q", loc)
		}

		cookie, _ := b.signIn()
		resp, page = b.expect(oauthCall{method: http.MethodGet, path: "/oauth/consent?request=" + id, cookie: cookie}, http.StatusOK)
		for _, want := range []string{"Claude &lt;b&gt;Code&lt;/b&gt;", redirect, clientID, "127.0.0.1", "Approve only a login you just started",
			`value="claude-b-code-b-"`, "Sessions will act as agents named", `id="approve-key" type="password"`} {
			if !strings.Contains(page, want) {
				t.Errorf("consent page lacks %q", want)
			}
		}
		if strings.Contains(page, "<b>Code") || regexp.MustCompile(`name="admin_key"`).MatchString(page) {
			t.Fatal("consent page renders markup or a named admin key field")
		}
		if resp.Header.Get("Content-Security-Policy") == "" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("consent page headers")
		}
		// A checked prefix is shown, and an invalid one explains the rules.
		_, page = b.expect(oauthCall{method: http.MethodGet, path: "/oauth/consent?request=" + id + "&prefix=sri-claude-", cookie: cookie}, http.StatusOK)
		if !strings.Contains(page, `value="sri-claude-"`) || !strings.Contains(page, "<code>sri-claude-nimbus</code>") {
			t.Fatal("checked prefix not shown")
		}
		_, page = b.expect(oauthCall{method: http.MethodGet, path: "/oauth/consent?request=" + id + "&prefix=no-dash", cookie: cookie}, http.StatusOK)
		if !strings.Contains(page, `id="prefix-status" class="error"`) || !strings.Contains(page, "ends in") {
			t.Fatal("invalid prefix lacks the notice")
		}
		// Unknown request, and the cookie on the page only.
		_, page = b.expect(oauthCall{method: http.MethodGet, path: "/oauth/consent?request=" + strings.Repeat("0", 64), cookie: cookie}, http.StatusOK)
		if !strings.Contains(page, "No pending login") {
			t.Fatal("unknown request page")
		}
		b.expect(oauthCall{method: http.MethodGet, path: "/messages", cookie: cookie}, http.StatusUnauthorized)
	})

	t.Run("cookie and CSRF without the admin key cannot approve", func(t *testing.T) {
		b := b.with(t)
		id := b.startLogin(b.authorizeParams(clientID, redirect))
		cookie, csrf := b.signIn()
		for _, body := range []string{
			`{"request":"` + id + `","prefix":"sneaky-"}`,
			`{"request":"` + id + `","prefix":"sneaky-","admin_key":"wrong"}`,
			`{"request":"` + id + `","prefix":"sneaky-","admin_key":""}`,
		} {
			b.expect(oauthCall{method: http.MethodPost, path: "/oauth/consent/approve", body: body, cookie: cookie, csrf: csrf}, http.StatusForbidden)
		}
		// Without CSRF the session is refused; without any credential, 401;
		// an agent key is not the operator.
		b.expect(oauthCall{method: http.MethodPost, path: "/oauth/consent/approve", body: `{"request":"` + id + `","admin_key":"` + oauthLoginTestAdmin + `"}`, cookie: cookie}, http.StatusForbidden)
		b.expect(oauthCall{method: http.MethodPost, path: "/oauth/consent/approve", body: `{"request":"` + id + `","admin_key":"` + oauthLoginTestAdmin + `"}`}, http.StatusUnauthorized)
		agentKey := b.enrollKey("bystander")
		b.expect(oauthCall{method: http.MethodPost, path: "/oauth/consent/approve", body: `{"request":"` + id + `"}`, key: agentKey}, http.StatusForbidden)
		var exists bool
		if err := b.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agents WHERE name = 'sneaky') OR EXISTS (SELECT 1 FROM oauth_grants)`).Scan(&exists); err != nil || exists {
			t.Fatalf("a refused approval created state: %v %v", exists, err)
		}
		// With the key in the body, the same session approves.
		body, _ := json.Marshal(map[string]any{"request": id, "prefix": "session-approved-", "admin_key": oauthLoginTestAdmin})
		_, out := b.expect(oauthCall{method: http.MethodPost, path: "/oauth/consent/approve", body: string(body), cookie: cookie, csrf: csrf}, http.StatusOK)
		if !strings.Contains(out, "code=") {
			t.Fatalf("approve %s", out)
		}
		// Single use.
		b.expect(oauthCall{method: http.MethodPost, path: "/oauth/consent/approve", body: string(body), cookie: cookie, csrf: csrf}, http.StatusConflict)
	})

	t.Run("deny", func(t *testing.T) {
		b := b.with(t)
		id := b.startLogin(b.authorizeParams(clientID, redirect))
		cookie, csrf := b.signIn()
		// Denying needs only the session.
		_, out := b.expect(oauthCall{method: http.MethodPost, path: "/oauth/consent/deny", body: `{"request":"` + id + `"}`, cookie: cookie, csrf: csrf}, http.StatusOK)
		var d consentDecision
		if err := json.Unmarshal([]byte(out), &d); err != nil || !d.Denied || d.RedirectTo != redirect+"?error=access_denied&state=state-123" {
			t.Fatalf("deny = %s", out)
		}
		b.decide("approve", map[string]any{"request": id, "prefix": "late-"}, http.StatusConflict)
		b.decide("deny", map[string]any{"request": id}, http.StatusConflict)
		b.decide("deny", map[string]any{"request": strings.Repeat("1", 64)}, http.StatusNotFound)
		b.decide("deny", map[string]any{"request": "bad"}, http.StatusBadRequest)
	})

	t.Run("prefixes", func(t *testing.T) {
		b := b.with(t)
		b.expect(oauthCall{method: http.MethodPost, path: "/keys", key: oauthLoginTestAdmin, body: `{"agent":"alice","enroll":true}`}, http.StatusCreated)
		id := b.startLogin(b.authorizeParams(clientID, redirect))
		// Prefixes follow the machine-credential rules.
		for _, prefix := range []string{"no-dash", "-bad-", "system-", "System-", "", "-", strings.Repeat("a", 64) + "-", "sp ace-"} {
			b.decide("approve", map[string]any{"request": id, "prefix": prefix}, http.StatusBadRequest)
		}
		// The agent-name fields are gone.
		b.decide("approve", map[string]any{"request": id, "agent": "alice", "bind_existing": true}, http.StatusBadRequest)
		var grants int
		if err := b.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_grants`).Scan(&grants); err != nil || grants != 1 {
			// The "cookie and CSRF" subtest made the one grant.
			t.Fatalf("refused prefixes made grants: %d %v", grants, err)
		}
		// The request is still pending. Approving stores the prefix and
		// creates no agent.
		d, _ := b.decide("approve", map[string]any{"request": id, "prefix": "alice-"}, http.StatusOK)
		u, _ := url.Parse(d.RedirectTo)
		var agent *string
		var prefix string
		if err := b.pool.QueryRow(ctx, `SELECT agent, prefix FROM oauth_grants WHERE prefix = 'alice-'`).Scan(&agent, &prefix); err != nil || agent != nil {
			t.Fatalf("grant agent %v, %v", agent, err)
		}
		tokens := b.expectTokens(b.codeForm(clientID, redirect, u.Query().Get("code")))
		// A session acts under the prefix; alice herself is out of reach.
		session := b.mcpSession(tokens.access, "file:///work/nimbus")
		if got := b.toolAgent(session); got != "alice-nimbus" {
			t.Fatalf("session acts as %s", got)
		}
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent", "name": ""}})
		if err != nil || !result.IsError {
			t.Fatalf("legacy name on a prefix grant: %+v %v", result, err)
		}
		var keys int
		if err := b.pool.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE agent = 'alice'`).Scan(&keys); err != nil || keys != 1 {
			t.Fatalf("alice has %d keys", keys)
		}

		// One live grant per prefix: no equal, containing or contained one.
		next := b.startLogin(b.authorizeParams(clientID, redirect))
		cookie, _ := b.signIn()
		_, page := b.expect(oauthCall{method: http.MethodGet, path: "/oauth/consent?request=" + next + "&prefix=alice-", cookie: cookie}, http.StatusOK)
		if !strings.Contains(page, "Another live login uses the prefix alice-") {
			t.Fatal("consent page does not flag a taken prefix")
		}
		for _, prefix := range []string{"alice-", "ALICE-", "alice-x-", "Alice-Team-"} {
			if _, out := b.decide("approve", map[string]any{"request": next, "prefix": prefix}, http.StatusConflict); !strings.Contains(out, "overlaps") {
				t.Fatalf("prefix %s: %s", prefix, out)
			}
		}
		// Revoking the grant frees its prefix.
		b.exec(`UPDATE oauth_grants SET revoked_at = now() WHERE prefix = 'alice-'`)
		b.approve(next, "alice-")
		// Only prefixes that start one another overlap: claude- and
		// sri-claude- coexist, and so do names under them.
		b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), "sri-claude-")
		b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), "claude-")
		b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), "lice-")
		sri := b.startLogin(b.authorizeParams(clientID, redirect))
		if _, out := b.decide("approve", map[string]any{"request": sri, "prefix": "sri-"}, http.StatusConflict); !strings.Contains(out, "sri-claude-") {
			t.Fatalf("sri- next to sri-claude-: %s", out)
		}
	})

	t.Run("expired request", func(t *testing.T) {
		b := b.with(t)
		id := b.startLogin(b.authorizeParams(clientID, redirect))
		b.exec(`UPDATE oauth_requests SET expires_at = now() - interval '1 second' WHERE request_id = $1`, id)
		b.decide("approve", map[string]any{"request": id, "prefix": "too-late-"}, http.StatusConflict)
		b.decide("deny", map[string]any{"request": id}, http.StatusConflict)
	})
}

// mcpSession connects with token, advertising roots.
func (b *oauthLoginBus) mcpSession(token string, roots ...string) *mcp.ClientSession {
	b.t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "oauth-session", Version: "1"}, nil)
	for _, root := range roots {
		client.AddRoots(&mcp.Root{URI: root})
	}
	session, err := client.Connect(b.ctx, &mcp.StreamableClientTransport{
		Endpoint: b.server.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{key: token}},
	}, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = session.Close() })
	return session
}

// toolAgent registers session with its default name and returns the agent
// it then acts as, from get_watch_token.
func (b *oauthLoginBus) toolAgent(session *mcp.ClientSession) string {
	b.t.Helper()
	if result, err := session.CallTool(b.ctx, &mcp.CallToolParams{Name: "register", Arguments: map[string]any{"role": "coding-agent"}}); err != nil || result.IsError {
		b.t.Fatalf("register: %+v %v", result, err)
	}
	result, err := session.CallTool(b.ctx, &mcp.CallToolParams{Name: "get_watch_token"})
	if err != nil || result.IsError {
		b.t.Fatalf("get_watch_token: %+v %v", result, err)
	}
	out, _ := json.Marshal(result.StructuredContent)
	var w watchTokenOutput
	if err := json.Unmarshal(out, &w); err != nil {
		b.t.Fatal(err)
	}
	return w.Agent
}

func (b *oauthLoginBus) enrollKey(agent string) string {
	b.t.Helper()
	_, out := b.expect(oauthCall{method: http.MethodPost, path: "/keys", key: oauthLoginTestAdmin, body: `{"agent":"` + agent + `","enroll":true}`}, http.StatusCreated)
	var key createKeyResponse
	if err := json.Unmarshal([]byte(out), &key); err != nil {
		b.t.Fatal(err)
	}
	return key.Key
}

func TestOAuthTokenEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	b := startOAuthLoginBus(t, ctx)
	const redirect = "http://localhost:53682/callback"
	clientID := b.register("Token Client", redirect)
	otherClient := b.register("Other Client", redirect)
	n := 0
	agent := func() string { n++; return "token-agent-" + string(rune('a'+n)) + "-" }

	t.Run("request errors", func(t *testing.T) {
		b := b.with(t)
		code := b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), agent())
		form := b.codeForm(clientID, redirect, code)
		b.expectTokenError(url.Values{"code": {code}, "client_id": {clientID}}, "invalid_request")
		f := url.Values{}
		for k, v := range form {
			f[k] = v
		}
		f.Set("grant_type", "password")
		b.expectTokenError(f, "unsupported_grant_type")
		f.Set("grant_type", "authorization_code")
		f.Set("client_id", "mmcl_00000000000000000000000000000000")
		b.expectTokenError(f, "invalid_client")
		f.Del("client_id")
		b.expectTokenError(f, "invalid_request")
		f.Set("client_id", clientID)
		f.Add("code", code)
		b.expectTokenError(f, "invalid_request")
		// JSON is not a token request.
		resp, _ := b.do(oauthCall{method: http.MethodPost, path: "/oauth/token", body: `{"grant_type":"authorization_code"}`})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("JSON token request returned %d", resp.StatusCode)
		}
		// None of these spent the code.
		b.expectTokens(form)
	})

	t.Run("PKCE and binding failures spend the code", func(t *testing.T) {
		b := b.with(t)
		for _, change := range []func(url.Values){
			func(f url.Values) { f.Set("code_verifier", strings.Repeat("a", 43)) },
			func(f url.Values) { f.Set("client_id", otherClient) },
			func(f url.Values) { f.Set("redirect_uri", "http://localhost:9/callback") },
		} {
			code := b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), agent())
			form := b.codeForm(clientID, redirect, code)
			bad := url.Values{}
			for k, v := range form {
				bad[k] = v
			}
			change(bad)
			b.expectTokenError(bad, "invalid_grant")
			b.expectTokenError(form, "invalid_grant")
		}
		code := b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), agent())
		form := b.codeForm(clientID, redirect, code)
		form.Del("code_verifier")
		b.expectTokenError(form, "invalid_request")
		form = b.codeForm(clientID, redirect, code)
		form.Set("code_verifier", "short")
		b.expectTokenError(form, "invalid_grant")
		form = b.codeForm(clientID, redirect, code)
		form.Set("resource", b.server.URL+"/other")
		b.expectTokenError(form, "invalid_target")
		form = b.codeForm(clientID, redirect, code)
		form.Set("scope", "admin")
		b.expectTokenError(form, "invalid_scope")
		// Resource may be left out at the token endpoint; the request bound it.
		form = b.codeForm(clientID, redirect, code)
		form.Del("resource")
		b.expectTokens(form)
	})

	t.Run("the redirect must match the request, not just the client", func(t *testing.T) {
		b := b.with(t)
		other := "http://localhost:4000/callback"
		code := b.approve(b.startLogin(b.authorizeParams(clientID, other)), agent())
		b.expectTokenError(b.codeForm(clientID, redirect, code), "invalid_grant")
		code = b.approve(b.startLogin(b.authorizeParams(clientID, other)), agent())
		b.expectTokens(b.codeForm(clientID, other, code))
	})

	t.Run("code reuse revokes the grant", func(t *testing.T) {
		b := b.with(t)
		code := b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), agent())
		form := b.codeForm(clientID, redirect, code)
		tokens := b.expectTokens(form)
		b.expectMCP(tokens.access, http.StatusOK)
		b.expectTokenError(form, "invalid_grant")
		b.expectMCP(tokens.access, http.StatusUnauthorized)
		b.expectTokenError(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refresh}, "client_id": {clientID}}, "invalid_grant")
		var revoked int
		if err := b.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_grants WHERE revoked_at IS NOT NULL
			AND id = (SELECT grant_id FROM oauth_requests WHERE code_hash = $1)`, hashKey(code)).Scan(&revoked); err != nil || revoked != 1 {
			t.Fatalf("grant not revoked: %d %v", revoked, err)
		}
	})

	t.Run("expired code", func(t *testing.T) {
		b := b.with(t)
		code := b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), agent())
		b.exec(`UPDATE oauth_requests SET code_expires_at = now() - interval '1 second' WHERE code_hash = $1`, hashKey(code))
		b.expectTokenError(b.codeForm(clientID, redirect, code), "invalid_grant")
		b.expectTokenError(b.codeForm(clientID, redirect, "not-a-code"), "invalid_grant")
	})

	t.Run("refresh rotation and reuse", func(t *testing.T) {
		b := b.with(t)
		first := b.login(clientID, redirect, agent())
		refreshForm := func(token, client string) url.Values {
			return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}, "client_id": {client}}
		}
		b.expectTokenError(refreshForm(first.refresh, otherClient), "invalid_grant")
		b.expectTokenError(refreshForm(first.access, clientID), "invalid_grant")
		f := refreshForm(first.refresh, clientID)
		f.Set("scope", "mcp")
		f.Set("resource", b.server.URL+"/mcp")
		second := b.expectTokens(f)
		if second.access == first.access || second.refresh == first.refresh {
			t.Fatal("refresh did not rotate")
		}
		third := b.expectTokens(refreshForm(second.refresh, clientID))
		b.expectMCP(third.access, http.StatusOK)
		// Reusing a spent refresh token after the grace window revokes
		// the whole grant.
		b.exec(`UPDATE oauth_tokens SET used_at = now() - interval '61 seconds' WHERE token_hash = $1`, hashKey(first.refresh))
		b.expectTokenError(refreshForm(first.refresh, clientID), "invalid_grant")
		b.expectMCP(third.access, http.StatusUnauthorized)
		b.expectMCP(first.access, http.StatusUnauthorized)
		b.expectTokenError(refreshForm(third.refresh, clientID), "invalid_grant")
		var stored int
		if err := b.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_tokens WHERE token_hash = ANY($1)`,
			[]string{hashKey(first.access), hashKey(second.access), hashKey(third.access), hashKey(third.refresh)}).Scan(&stored); err != nil || stored != 0 {
			t.Fatalf("%d tokens of a revoked grant remain", stored)
		}
	})

	t.Run("refresh for a client registered without the refresh grant", func(t *testing.T) {
		b := b.with(t)
		body := `{"client_name":"No Refresh","redirect_uris":["` + redirect + `"]}`
		_, out := b.expect(oauthCall{method: http.MethodPost, path: "/oauth/register", body: body}, http.StatusCreated)
		var reg struct {
			ClientID string `json:"client_id"`
		}
		_ = json.Unmarshal([]byte(out), &reg)
		tokens := b.login(reg.ClientID, redirect, agent())
		b.expectTokens(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refresh}, "client_id": {reg.ClientID}})
	})

	t.Run("expired refresh token", func(t *testing.T) {
		b := b.with(t)
		tokens := b.login(clientID, redirect, agent())
		b.exec(`UPDATE oauth_tokens SET expires_at = now() - interval '1 second' WHERE token_hash = $1`, hashKey(tokens.refresh))
		b.expectTokenError(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refresh}, "client_id": {clientID}}, "invalid_grant")
	})

	t.Run("resource is bound to the authorization request", func(t *testing.T) {
		b := b.with(t)
		code := b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), agent())
		b.exec(`UPDATE oauth_requests SET resource = 'https://other.example/mcp' WHERE code_hash = $1`, hashKey(code))
		b.expectTokenError(b.codeForm(clientID, redirect, code), "invalid_target")
		// Left out, the stored binding stands.
		code = b.approve(b.startLogin(b.authorizeParams(clientID, redirect)), agent())
		form := b.codeForm(clientID, redirect, code)
		form.Del("resource")
		b.expectTokens(form)
	})

	t.Run("concurrent refreshes with one token", func(t *testing.T) {
		b := b.with(t)
		name := agent()
		tokens := b.login(clientID, redirect, name)
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refresh}, "client_id": {clientID}}.Encode()
		type result struct {
			status int
			body   string
		}
		results := make(chan result, 2)
		start := make(chan struct{})
		for i := 0; i < 2; i++ {
			go func() {
				<-start
				req, _ := http.NewRequestWithContext(ctx, http.MethodPost, b.server.URL+"/oauth/token", strings.NewReader(form))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					results <- result{0, err.Error()}
					return
				}
				defer resp.Body.Close()
				raw, _ := io.ReadAll(resp.Body)
				results <- result{resp.StatusCode, string(raw)}
			}()
		}
		close(start)
		var ok, failed int
		var issued string
		for i := 0; i < 2; i++ {
			r := <-results
			switch {
			case r.status == http.StatusOK:
				ok++
				var out map[string]any
				_ = json.Unmarshal([]byte(r.body), &out)
				issued, _ = out["access_token"].(string)
			case r.status == http.StatusBadRequest && strings.Contains(r.body, `"invalid_grant"`):
				failed++
			default:
				t.Fatalf("refresh returned %d: %s", r.status, r.body)
			}
		}
		if ok != 1 || failed != 1 {
			t.Fatalf("%d succeeded and %d failed, want one each", ok, failed)
		}
		// The loser presented a token spent moments ago by the same
		// client, so the login survives and the winner's tokens work.
		b.expectMCP(issued, http.StatusOK)
		if revoked := b.grantRevoked(name); revoked {
			t.Fatal("a concurrent refresh revoked the grant")
		}
	})

	t.Run("reuse after the grace window revokes the grant", func(t *testing.T) {
		b := b.with(t)
		name := agent()
		tokens := b.login(clientID, redirect, name)
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refresh}, "client_id": {clientID}}
		next := b.expectTokens(form)
		b.exec(`UPDATE oauth_tokens SET used_at = now() - interval '61 seconds' WHERE token_hash = $1`, hashKey(tokens.refresh))
		b.expectTokenError(form, "invalid_grant")
		b.expectMCP(next.access, http.StatusUnauthorized)
		if !b.grantRevoked(name) {
			t.Fatal("late reuse left the grant live")
		}
	})

	t.Run("reuse by another client within the grace window revokes the grant", func(t *testing.T) {
		b := b.with(t)
		name := agent()
		tokens := b.login(clientID, redirect, name)
		next := b.expectTokens(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refresh}, "client_id": {clientID}})
		b.expectTokenError(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refresh}, "client_id": {otherClient}}, "invalid_grant")
		b.expectMCP(next.access, http.StatusUnauthorized)
		if !b.grantRevoked(name) {
			t.Fatal("reuse by another client left the grant live")
		}
	})

	t.Run("reuse within the grace window does not hand out the successor", func(t *testing.T) {
		b := b.with(t)
		name := agent()
		tokens := b.login(clientID, redirect, name)
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refresh}, "client_id": {clientID}}
		next := b.expectTokens(form)
		status, out := b.token(form)
		if status != http.StatusBadRequest || out["error"] != "invalid_grant" || out["access_token"] != nil || out["refresh_token"] != nil {
			t.Fatalf("reuse = %d %v", status, out)
		}
		b.expectMCP(next.access, http.StatusOK)
		b.expectTokens(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {next.refresh}, "client_id": {clientID}})
	})

	t.Run("refresh failures look alike", func(t *testing.T) {
		b := b.with(t)
		tokens := b.login(clientID, redirect, agent())
		descriptions := map[string]bool{}
		check := func(token, client string) {
			t.Helper()
			status, out := b.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}, "client_id": {client}})
			if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
				t.Fatalf("refresh = %d %v", status, out)
			}
			descriptions[out["error_description"].(string)] = true
		}
		check(tokens.refresh, otherClient)
		check("mmr2_"+strings.Repeat("0", 64), clientID)
		check(tokens.access, clientID)
		next := b.expectTokens(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refresh}, "client_id": {clientID}})
		// Reuse is detected even from another client, and revokes the grant.
		check(tokens.refresh, otherClient)
		b.expectMCP(next.access, http.StatusUnauthorized)
		check(next.refresh, clientID)
		if len(descriptions) != 1 {
			t.Fatalf("refresh failures differ: %v", descriptions)
		}
	})

	t.Run("hashes only at rest", func(t *testing.T) {
		b := b.with(t)
		tokens := b.login(clientID, redirect, agent())
		var leaked bool
		err := b.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM oauth_tokens WHERE token_hash IN ($1, $2))
			OR EXISTS (SELECT 1 FROM oauth_requests WHERE code_hash LIKE 'mm%')`, tokens.access, tokens.refresh).Scan(&leaked)
		if err != nil || leaked {
			t.Fatalf("plain tokens stored: %v %v", leaked, err)
		}
	})
}

func TestOAuthAccessTokenScope(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	b := startOAuthLoginBus(t, ctx)
	const redirect = "http://localhost:53682/callback"
	clientID := b.register("Scope Client", redirect)
	tokens := b.login(clientID, redirect, "scoped-a-")
	b.expectMCP(tokens.access, http.StatusOK)

	// REST and admin routes refuse it in every auth mode.
	for _, c := range []oauthCall{
		{method: http.MethodGet, path: "/messages"},
		{method: http.MethodPost, path: "/messages", body: `{"sender":"scoped","message":"hi","channel":"general"}`},
		{method: http.MethodGet, path: "/agents"},
		{method: http.MethodGet, path: "/identity"},
		{method: http.MethodGet, path: "/messages/poll?timeout=1"},
		{method: http.MethodPost, path: "/keys", body: `{"agent":"x","enroll":true}`},
		{method: http.MethodGet, path: "/machine-credentials"},
		{method: http.MethodDelete, path: "/agents/scoped"},
		{method: http.MethodGet, path: "/health"},
		{method: http.MethodGet, path: "/mcp/"},
		{method: http.MethodPost, path: "/mcp/"},
		{method: http.MethodPost, path: "//mcp"},
		{method: http.MethodPost, path: "/mcp%2F"},
		{method: http.MethodPost, path: "/MCP"},
	} {
		c.key = tokens.access
		b.expect(c, http.StatusUnauthorized)
	}
	for _, mode := range []string{"optional", "off"} {
		h := AuthMiddleware(b.pool, mode, oauthLoginTestAdmin, oauthLoginMux(b.pool, mode, oauthLoginTestAdmin, nil))
		for _, path := range []string{"/messages", "/agents", "/keys"} {
			req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+tokens.access)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with an access token returned %d, want 401", mode, path, rec.Code)
			}
		}
	}
	// A refresh token authenticates nothing.
	b.expectMCP(tokens.refresh, http.StatusUnauthorized)
	b.expect(oauthCall{method: http.MethodGet, path: "/messages", key: tokens.refresh}, http.StatusUnauthorized)
	// An unknown mmo_ token on /mcp gets the generic challenge.
	resp, _ := b.mcpStatus("mmo_" + strings.Repeat("0", 64))
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("unknown token: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	// An expired token gets invalid_token with the metadata pointer.
	b.exec(`UPDATE oauth_tokens SET expires_at = now() - interval '1 second' WHERE token_hash = $1`, hashKey(tokens.access))
	resp, _ = b.mcpStatus(tokens.access)
	want := `Bearer error="invalid_token", error_description="The access token expired or was revoked", resource_metadata="` + b.server.URL + `/.well-known/oauth-protected-resource"`
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") != want {
		t.Fatalf("expired token: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	// Still refused off /mcp.
	b.expect(oauthCall{method: http.MethodGet, path: "/messages", key: tokens.access}, http.StatusUnauthorized)

	// A revoked grant, and a deleted agent, end its tokens.
	fresh := b.login(clientID, redirect, "scoped-b-")
	b.expectMCP(fresh.access, http.StatusOK)
	b.exec(`UPDATE oauth_grants SET revoked_at = now() WHERE prefix = 'scoped-b-'`)
	b.expectMCP(fresh.access, http.StatusUnauthorized)
	// So does revoking it through the admin route.
	gone := b.login(clientID, redirect, "scoped-c-")
	b.expectMCP(gone.access, http.StatusOK)
	var goneID int64
	if err := b.pool.QueryRow(ctx, `SELECT id FROM oauth_grants WHERE prefix = 'scoped-c-'`).Scan(&goneID); err != nil {
		t.Fatal(err)
	}
	b.expect(oauthCall{method: http.MethodDelete, path: "/oauth/grants/" + strconv.FormatInt(goneID, 10), key: oauthLoginTestAdmin}, http.StatusNoContent)
	b.expectMCP(gone.access, http.StatusUnauthorized)

	// Any method on the exact /mcp path is authenticated.
	if resp, _ := b.do(oauthCall{method: http.MethodHead, path: "/mcp", key: b.login(clientID, redirect, "scoped-d-").access}); resp.StatusCode == http.StatusUnauthorized {
		t.Fatal("HEAD /mcp with a valid access token returned 401")
	}

	// A stale bearer on the OAuth routes, which ignore the header, is still
	// served.
	stale := tokens.access
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
		b.expect(oauthCall{method: http.MethodGet, path: path, key: stale}, http.StatusOK)
	}
	renewed := b.login(clientID, redirect, "scoped-e-")
	resp, body := b.do(oauthCall{method: http.MethodPost, path: "/oauth/token", key: stale, contentType: "application/x-www-form-urlencoded",
		body: url.Values{"grant_type": {"refresh_token"}, "refresh_token": {renewed.refresh}, "client_id": {clientID}}.Encode()})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("token with a stale bearer returned %d: %s", resp.StatusCode, body)
	}
	b.expect(oauthCall{method: http.MethodPost, path: "/oauth/register", key: stale,
		body: `{"client_name":"Stale","redirect_uris":["` + redirect + `"]}`}, http.StatusCreated)
	b.expect(oauthCall{method: http.MethodPost, path: "/oauth/token", key: renewed.refresh, contentType: "application/x-www-form-urlencoded",
		body: "grant_type=password&client_id=" + clientID}, http.StatusBadRequest)

	// keyRevoked ends an expired token, so a long-lived request stops then.
	live := b.login(clientID, redirect, "scoped-f-")
	p := principal{agent: "scoped-5", oauthTokenHash: hashKey(live.access)}
	if revoked, err := keyRevoked(ctx, b.pool, p); err != nil || revoked {
		t.Fatalf("live token keyRevoked = %v, %v", revoked, err)
	}
	b.exec(`UPDATE oauth_tokens SET expires_at = now() - interval '1 second' WHERE token_hash = $1`, hashKey(live.access))
	if revoked, err := keyRevoked(ctx, b.pool, p); err != nil || !revoked {
		t.Fatalf("expired token keyRevoked = %v, %v", revoked, err)
	}

	// The admin key and agent keys keep working on /mcp and REST.
	key := b.enrollKey("keyed")
	b.expectMCP(key, http.StatusOK)
	b.expect(oauthCall{method: http.MethodGet, path: "/agents", key: key}, http.StatusOK)
}

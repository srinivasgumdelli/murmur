package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/schema"
)

func TestUserCodes(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		code, err := generateUserCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != 9 || code[4] != '-' {
			t.Fatalf("code %q is not XXXX-XXXX", code)
		}
		for _, c := range strings.ReplaceAll(code, "-", "") {
			if !strings.ContainsRune(userCodeAlphabet, c) {
				t.Fatalf("code %q uses %q outside the alphabet", code, c)
			}
		}
		if got, ok := normalizeUserCode(code); !ok || got != code {
			t.Fatalf("normalizeUserCode(%q) = %q, %v", code, got, ok)
		}
		seen[code] = true
	}
	if len(seen) < 190 {
		t.Fatalf("only %d distinct codes in 200", len(seen))
	}
	for in, want := range map[string]string{
		"bcdf-ghjk":   "BCDF-GHJK",
		"BCDFGHJK":    "BCDF-GHJK",
		" bcdf ghjk ": "BCDF-GHJK",
		"BCDF-GHJ":    "",
		"BCDF-GHJKL":  "",
		"ABCD-GHJK":   "", // vowels are not in the alphabet
		"BCD1-GHJK":   "",
		"BCDF<GHJK":   "",
		"":            "",
	} {
		got, ok := normalizeUserCode(in)
		if got != want || ok != (want != "") {
			t.Errorf("normalizeUserCode(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for in, want := range map[string]bool{
		"sri MacBook <script>":   true,
		"":                       false,
		"line\nbreak":            false,
		"bidi \u202e override":   false,
		"zero\u200bwidth":        false,
		strings.Repeat("d", 257): false,
	} {
		if got := validDeviceDescription(in); got != want {
			t.Errorf("validDeviceDescription(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestDeviceApproval(root *testing.T) {
	// The helpers below report through t, which run points at the current
	// subtest, so a failure inside a subtest fails that subtest.
	t := root
	run := func(name string, f func()) {
		root.Run(name, func(sub *testing.T) {
			t = sub
			defer func() { t = root }()
			f()
		})
	}
	dbURL := os.Getenv("MURMUR_TEST_PG_URL")
	if dbURL == "" {
		t.Skip("set MURMUR_TEST_PG_URL to run this Postgres integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	db, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schemaName := fmt.Sprintf("device_test_%d", time.Now().UnixNano())
	identifier := pgx.Identifier{schemaName}.Sanitize()
	if _, err := db.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.Exec(context.Background(), "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	}()
	config := db.Config()
	config.ConnConfig.RuntimeParams["search_path"] = schemaName
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := schema.Apply(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := schema.Apply(ctx, pool); err != nil {
		t.Fatal(err)
	}

	admin, err := randomToken()
	if err != nil {
		t.Fatal(err)
	}
	admin = "device-test-admin-" + admin
	type handlers struct{ required, off http.Handler }
	build := func(adminKey string, codeLimiter, signInLimiter *claimLimiter) handlers {
		mux := http.NewServeMux()
		mux.Handle("/keys", Keys(pool, adminKey))
		mux.HandleFunc("/agents/", Agents(pool))
		mux.HandleFunc("/agents", Agents(pool))
		mux.HandleFunc("GET /identity", Identity("required"))
		installMachineCredentialRoutes(mux, pool, adminKey, &claimLimiter{limit: 1000, window: time.Minute, now: time.Now})
		installOperatorSessionRoutes(mux, pool, adminKey, signInLimiter)
		installDeviceRoutes(mux, pool, adminKey, codeLimiter)
		return handlers{
			required: OperatorSessions(pool, adminKey, AuthMiddleware(pool, "required", adminKey, mux)),
			off:      OperatorSessions(pool, adminKey, AuthMiddleware(pool, "off", adminKey, mux)),
		}
	}
	unlimited := func() *claimLimiter { return &claimLimiter{limit: 1000, window: time.Minute, now: time.Now} }
	h := build(admin, unlimited(), unlimited())

	type session struct{ id, csrf string }
	type call struct {
		method, path, key, body, contentType, csrf, remote string
		session                                            *session
	}
	// Every response is checked: the admin key must never appear in a body,
	// a header, or a cookie, and the only cookie ever set is the HttpOnly
	// session cookie.
	send := func(handler http.Handler, c call) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)).WithContext(ctx)
		if c.key != "" {
			req.Header.Set("X-Murmur-Key", c.key)
		}
		if c.body != "" {
			ct := c.contentType
			if ct == "" {
				ct = "application/json"
			}
			req.Header.Set("Content-Type", ct)
		}
		if c.session != nil {
			req.AddCookie(&http.Cookie{Name: operatorSessionCookie, Value: c.session.id})
		}
		if c.csrf != "" {
			req.Header.Set(operatorCSRFHeader, c.csrf)
		}
		if c.remote != "" {
			req.RemoteAddr = c.remote
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), admin) {
			t.Fatalf("%s %s: response body contains the admin key", c.method, c.path)
		}
		for name, values := range rec.Header() {
			for _, v := range values {
				if strings.Contains(v, admin) {
					t.Fatalf("%s %s: header %s contains the admin key", c.method, c.path, name)
				}
			}
		}
		for _, cookie := range rec.Result().Cookies() {
			if cookie.Name != operatorSessionCookie || !cookie.HttpOnly {
				t.Fatalf("%s %s: set cookie %+v", c.method, c.path, cookie)
			}
		}
		return rec
	}
	expect := func(handler http.Handler, c call, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := send(handler, c)
		if rec.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", c.method, c.path, rec.Code, want, rec.Body)
		}
		return rec
	}

	type codeResponse struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	requestCode := func(description, prefix string) codeResponse {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"description": description, "prefix": prefix})
		rec := expect(h.required, call{method: http.MethodPost, path: "/device/code", body: string(body)}, http.StatusOK)
		var out codeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	token := func(deviceCode string) (int, map[string]string) {
		t.Helper()
		rec := send(h.required, call{method: http.MethodPost, path: "/device/token", body: fmt.Sprintf(`{"device_code":%q}`, deviceCode)})
		var out map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("token response %q: %v", rec.Body, err)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("token response is cacheable")
		}
		return rec.Code, out
	}
	expectTokenError := func(deviceCode, want string) {
		t.Helper()
		status, out := token(deviceCode)
		if status != http.StatusBadRequest || out["error"] != want || len(out) != 1 {
			t.Fatalf("token returned %d %v, want 400 %q", status, out, want)
		}
	}
	// Polls in tests come faster than the interval. Move the last poll back
	// so the next one is on time.
	waitInterval := func(deviceCode string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE device_requests SET last_polled_at = now() - interval '6 seconds' WHERE device_code_hash = $1`, hashKey(deviceCode)); err != nil {
			t.Fatal(err)
		}
	}
	signIn := func(handler http.Handler) *session {
		t.Helper()
		rec := expect(handler, call{method: http.MethodPost, path: "/operator/session", body: fmt.Sprintf(`{"admin_key":%q}`, admin)}, http.StatusCreated)
		var out struct {
			CSRFToken string `json:"csrf_token"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		s := &session{csrf: out.CSRFToken}
		cookies := rec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("sign-in set %d cookies, want only the session cookie", len(cookies))
		}
		c := cookies[0]
		if c.Name != operatorSessionCookie || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.MaxAge != 30*60 {
			t.Fatalf("session cookie attributes: %+v", c)
		}
		s.id = c.Value
		if s.id == "" || s.csrf == "" || s.id == s.csrf {
			t.Fatalf("sign-in session %+v", s)
		}
		// The signed-in approval page carries the same token for its script.
		page := expect(handler, call{method: http.MethodGet, path: "/approve", session: s}, http.StatusOK).Body.String()
		if !strings.Contains(page, `data-csrf="`+s.csrf+`"`) {
			t.Fatalf("approval page does not carry the session's CSRF token:\n%s", page)
		}
		// Only hashes are stored.
		var stored int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM operator_sessions WHERE id_hash IN ($1, $2) OR csrf_hash IN ($1, $2)`, s.id, s.csrf).Scan(&stored); err != nil || stored != 0 {
			t.Fatalf("session stored in plain text (%d, %v)", stored, err)
		}
		return s
	}
	// decide approves as the approval page does: session, CSRF token and the
	// admin key in the body. Deny sends no admin key.
	decide := func(handler http.Handler, s *session, action, userCode, prefix string, want int) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"user_code": userCode, "prefix": prefix, "admin_key": admin})
		if action == "deny" {
			body, _ = json.Marshal(map[string]string{"user_code": userCode})
		}
		c := call{method: http.MethodPost, path: "/device/" + action, body: string(body), session: s}
		if s != nil {
			c.csrf = s.csrf
		}
		return expect(handler, c, want)
	}

	operator := signIn(h.required)

	run("full flow", func() {
		code := requestCode("sri MacBook (murmur connect)", "sri-mac-")
		if code.ExpiresIn != 600 || code.Interval != 5 || code.VerificationURI != "http://example.com/approve" || len(code.DeviceCode) < 43 {
			t.Fatalf("code response %+v", code)
		}
		if _, ok := normalizeUserCode(code.UserCode); !ok || code.UserCode[4] != '-' {
			t.Fatalf("user code %q", code.UserCode)
		}
		var stored, source string
		if err := pool.QueryRow(ctx, `SELECT device_code_hash, source FROM device_requests WHERE user_code = $1`, code.UserCode).Scan(&stored, &source); err != nil {
			t.Fatal(err)
		}
		if stored != hashKey(code.DeviceCode) || source != "192.0.2.1" {
			t.Fatalf("stored %q from %q; want the device code's hash", stored, source)
		}

		expectTokenError(code.DeviceCode, "authorization_pending")
		expectTokenError(code.DeviceCode, "slow_down")
		waitInterval(code.DeviceCode)
		expectTokenError(code.DeviceCode, "authorization_pending")

		// The page shows the request to the signed-in operator.
		rec := expect(h.required, call{method: http.MethodGet, path: "/approve?code=" + strings.ToLower(code.UserCode), session: operator}, http.StatusOK)
		page := rec.Body.String()
		for _, want := range []string{code.UserCode, "sri MacBook (murmur connect)", "192.0.2.1", `value="sri-mac-"`, "Approve", "Deny"} {
			if !strings.Contains(page, want) {
				t.Fatalf("approval page lacks %q:\n%s", want, page)
			}
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Fatalf("approval page CSP %q", csp)
		}
		// No native form submission can carry the admin key: its field has
		// no name, the form posts rather than gets, and it has no submit
		// button, so a page without its script cannot put the key in a URL.
		keyInput := regexp.MustCompile(`<input id="approve-key"[^>]*>`).FindString(page)
		decision := regexp.MustCompile(`(?s)<form id="decision"[^>]*>.*?</form>`).FindString(page)
		if keyInput == "" || strings.Contains(keyInput, "name=") || !strings.Contains(keyInput, `type="password"`) || !strings.Contains(keyInput, `autocomplete="off"`) {
			t.Fatalf("admin key input %q", keyInput)
		}
		if decision == "" || !strings.Contains(decision, `method="post"`) || strings.Contains(decision, `type="submit"`) || strings.Contains(decision, `name="admin_key"`) {
			t.Fatalf("decision form can submit natively:\n%s", decision)
		}

		rec = decide(h.required, operator, "approve", code.UserCode, "sri-laptop-", http.StatusOK)
		var approved struct {
			CredentialID int64  `json:"credential_id"`
			Prefix       string `json:"prefix"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &approved); err != nil || approved.Prefix != "sri-laptop-" {
			t.Fatalf("approve response %s: %v", rec.Body, err)
		}
		var linked int64
		var createdBy, prefix, description string
		if err := pool.QueryRow(ctx, `SELECT d.credential_id, c.created_by, c.prefix, c.description
			FROM device_requests d JOIN machine_credentials c ON c.id = d.credential_id WHERE d.user_code = $1`, code.UserCode).
			Scan(&linked, &createdBy, &prefix, &description); err != nil {
			t.Fatal(err)
		}
		if linked != approved.CredentialID || createdBy != "device-approval" || prefix != "sri-laptop-" || description != "sri MacBook (murmur connect)" {
			t.Fatalf("credential %d %q %q %q", linked, createdBy, prefix, description)
		}
		// A second decision is refused.
		decide(h.required, operator, "approve", code.UserCode, "sri-laptop-", http.StatusConflict)
		decide(h.required, operator, "deny", code.UserCode, "", http.StatusConflict)

		waitInterval(code.DeviceCode)
		status, out := token(code.DeviceCode)
		if status != http.StatusOK || out["prefix"] != "sri-laptop-" || !strings.HasPrefix(out["machine_secret"], machineSecretPrefix) || len(out) != 2 {
			t.Fatalf("token returned %d %v", status, out)
		}
		secret := out["machine_secret"]
		var secretHash string
		if err := pool.QueryRow(ctx, `SELECT secret_hash FROM machine_credentials WHERE id = $1`, linked).Scan(&secretHash); err != nil || secretHash != hashKey(secret) {
			t.Fatalf("credential hash %q (%v) does not match the minted secret", secretHash, err)
		}

		// Single use: the code cannot be exchanged twice.
		expectTokenError(code.DeviceCode, "expired_token")
		waitInterval(code.DeviceCode)
		expectTokenError(code.DeviceCode, "expired_token")

		// The secret claims names under the approved prefix only.
		agentKey, _ := generateKey()
		enroll := func(name string, want int) {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, "/enroll", strings.NewReader(fmt.Sprintf(`{"agent":%q,"key_hash":%q}`, name, hashKey(agentKey)))).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+secret)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.required.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Fatalf("enroll %s returned %d, want %d: %s", name, rec.Code, want, rec.Body)
			}
		}
		enroll("sri-mac-reviewer", http.StatusForbidden)
		enroll("sri-laptop-reviewer", http.StatusOK)
		expect(h.required, call{method: http.MethodGet, path: "/identity", key: agentKey}, http.StatusOK)
	})

	run("approval with a session needs the admin key", func() {
		code := requestCode("replayed cookie box", "replay-")
		credentials := func() int {
			t.Helper()
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM machine_credentials WHERE prefix = 'replay-'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		// A replayed cookie can read the CSRF token from the page, so the
		// session and token alone do not approve.
		for _, body := range []string{
			fmt.Sprintf(`{"user_code":%q,"prefix":"replay-"}`, code.UserCode),
			fmt.Sprintf(`{"user_code":%q,"prefix":"replay-","admin_key":""}`, code.UserCode),
			fmt.Sprintf(`{"user_code":%q,"prefix":"replay-","admin_key":"wrong"}`, code.UserCode),
			fmt.Sprintf(`{"user_code":%q,"prefix":"replay-","admin_key":%q}`, code.UserCode, admin+"x"),
		} {
			for _, handler := range []http.Handler{h.required, h.off} {
				expect(handler, call{method: http.MethodPost, path: "/device/approve", body: body, session: operator, csrf: operator.csrf}, http.StatusForbidden)
			}
		}
		if n := credentials(); n != 0 {
			t.Fatalf("refused approvals minted %d credentials", n)
		}
		expectTokenError(code.DeviceCode, "authorization_pending")
		// The admin key in the body, with the session, approves.
		decide(h.required, operator, "approve", code.UserCode, "replay-", http.StatusOK)
		if n := credentials(); n != 1 {
			t.Fatalf("approval minted %d credentials", n)
		}
		// The admin key header still approves without a session, for scripts.
		scripted := requestCode("scripted box", "script-")
		expect(h.required, call{method: http.MethodPost, path: "/device/approve", key: admin,
			body: fmt.Sprintf(`{"user_code":%q,"prefix":"script-"}`, scripted.UserCode)}, http.StatusOK)
		// Deny needs only the session and its token.
		denied := requestCode("denied box", "denied-")
		decide(h.required, operator, "deny", denied.UserCode, "", http.StatusOK)
		expectTokenError(denied.DeviceCode, "access_denied")
	})

	run("deny", func() {
		code := requestCode("unknown box", "box-")
		// The admin key works without a session or CSRF token.
		expect(h.required, call{method: http.MethodPost, path: "/device/deny", key: admin, body: fmt.Sprintf(`{"user_code":%q}`, code.UserCode)}, http.StatusOK)
		expectTokenError(code.DeviceCode, "access_denied")
		waitInterval(code.DeviceCode)
		expectTokenError(code.DeviceCode, "access_denied")
		decide(h.required, operator, "approve", code.UserCode, "box-", http.StatusConflict)
		page := expect(h.required, call{method: http.MethodGet, path: "/approve?code=" + code.UserCode, session: operator}, http.StatusOK).Body.String()
		if strings.Contains(page, "unknown box") || !strings.Contains(page, "No pending request") {
			t.Fatalf("denied request still shown:\n%s", page)
		}
	})

	run("expiry", func() {
		code := requestCode("slow machine", "slow-")
		if _, err := pool.Exec(ctx, `UPDATE device_requests SET expires_at = now() - interval '1 second' WHERE user_code = $1`, code.UserCode); err != nil {
			t.Fatal(err)
		}
		expectTokenError(code.DeviceCode, "expired_token")
		decide(h.required, operator, "approve", code.UserCode, "slow-", http.StatusConflict)
		decide(h.required, operator, "deny", code.UserCode, "", http.StatusConflict)
		page := expect(h.required, call{method: http.MethodGet, path: "/approve?code=" + code.UserCode, session: operator}, http.StatusOK).Body.String()
		if strings.Contains(page, "slow machine") {
			t.Fatalf("expired request still shown")
		}

		// Approved but exchanged only after expiry: refused.
		late := requestCode("late machine", "late-")
		decide(h.required, operator, "approve", late.UserCode, "late-", http.StatusOK)
		if _, err := pool.Exec(ctx, `UPDATE device_requests SET expires_at = now() - interval '1 second' WHERE user_code = $1`, late.UserCode); err != nil {
			t.Fatal(err)
		}
		expectTokenError(late.DeviceCode, "expired_token")

		expectTokenError("not-a-real-device-code", "expired_token")
	})

	run("revoked before exchange", func() {
		code := requestCode("revoked machine", "rev-")
		rec := decide(h.required, operator, "approve", code.UserCode, "rev-", http.StatusOK)
		var approved struct {
			CredentialID int64 `json:"credential_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &approved)
		expect(h.required, call{method: http.MethodDelete, path: fmt.Sprintf("/machine-credentials/%d", approved.CredentialID), key: admin}, http.StatusOK)
		expectTokenError(code.DeviceCode, "access_denied")
	})

	run("approval requires an operator", func() {
		code := requestCode("victim <b>bold</b> & \"quoted\" 'x'", "vic-")
		body := fmt.Sprintf(`{"user_code":%q,"prefix":"vic-"}`, code.UserCode)
		for _, handler := range []http.Handler{h.required, h.off} {
			// No credential at all.
			expect(handler, call{method: http.MethodPost, path: "/device/approve", body: body}, http.StatusUnauthorized)
			// The cookie without the CSRF header, or with a wrong one.
			expect(handler, call{method: http.MethodPost, path: "/device/approve", body: body, session: operator}, http.StatusForbidden)
			expect(handler, call{method: http.MethodPost, path: "/device/approve", body: body, session: operator, csrf: "wrong"}, http.StatusForbidden)
			// Another session's token does not match.
			other := signIn(handler)
			expect(handler, call{method: http.MethodPost, path: "/device/approve", body: body, session: operator, csrf: other.csrf}, http.StatusForbidden)
			// A forged session ID is no session.
			expect(handler, call{method: http.MethodPost, path: "/device/approve", body: body, session: &session{id: "forged", csrf: operator.csrf}, csrf: operator.csrf}, http.StatusUnauthorized)
		}
		// An agent key is not the operator.
		rec := expect(h.required, call{method: http.MethodPost, path: "/keys", key: admin, body: `{"agent":"plain-agent","enroll":true}`}, http.StatusCreated)
		var plain createKeyResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &plain); err != nil {
			t.Fatal(err)
		}
		expect(h.required, call{method: http.MethodPost, path: "/device/approve", key: plain.Key, body: body}, http.StatusForbidden)
		expect(h.off, call{method: http.MethodPost, path: "/device/approve", key: plain.Key, body: body}, http.StatusForbidden)
		expectTokenError(code.DeviceCode, "authorization_pending")

		// Without a session the page shows only the sign-in form.
		page := expect(h.required, call{method: http.MethodGet, path: "/approve?code=" + code.UserCode}, http.StatusOK).Body.String()
		if !strings.Contains(page, `name="admin_key"`) || strings.Contains(page, "victim") || !strings.Contains(page, `value="`+code.UserCode+`"`) {
			t.Fatalf("signed-out page:\n%s", page)
		}
		// With one, attacker-controlled text is escaped.
		page = expect(h.required, call{method: http.MethodGet, path: "/approve?code=" + code.UserCode, session: operator}, http.StatusOK).Body.String()
		if strings.Contains(page, "<b>bold</b>") || !strings.Contains(page, "victim &lt;b&gt;bold&lt;/b&gt; &amp; &#34;quoted&#34; &#39;x&#39;") {
			t.Fatalf("description not escaped:\n%s", page)
		}
		// A code that is not well formed is not echoed back.
		page = expect(h.required, call{method: http.MethodGet, path: "/approve?code=" + url.QueryEscape(`"><script>x</script>`), session: operator}, http.StatusOK).Body.String()
		if strings.Contains(page, "<script>x") || !strings.Contains(page, "not a valid code") {
			t.Fatalf("bad code page:\n%s", page)
		}

		// Invalid prefixes are refused even for the operator.
		for _, prefix := range []string{"", "nodash", "system-", "bad prefix-"} {
			decide(h.required, operator, "approve", code.UserCode, prefix, http.StatusBadRequest)
		}
		decide(h.required, operator, "approve", "BCDF-GHJK", "vic-", http.StatusNotFound)
	})

	run("operator session only covers device approval", func() {
		// Seed what the refused requests would change.
		expect(h.required, call{method: http.MethodPost, path: "/keys", key: admin, body: `{"agent":"cookie-agent","enroll":true}`}, http.StatusCreated)
		rec := expect(h.required, call{method: http.MethodPost, path: "/machine-credentials", key: admin, body: `{"prefix":"cookie-","description":"seed"}`}, http.StatusCreated)
		var seeded struct {
			ID     int64  `json:"id"`
			Secret string `json:"secret"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &seeded); err != nil {
			t.Fatal(err)
		}

		// A valid cookie and its correct CSRF token reach no admin route.
		for _, c := range []call{
			{method: http.MethodPost, path: "/keys", body: `{"agent":"cookie-other","enroll":true}`},
			{method: http.MethodDelete, path: "/agents/cookie-agent"},
			{method: http.MethodPost, path: "/machine-credentials", body: `{"prefix":"cookie2-","description":"via session"}`},
			{method: http.MethodGet, path: "/machine-credentials"},
			{method: http.MethodDelete, path: fmt.Sprintf("/machine-credentials/%d", seeded.ID)},
			{method: http.MethodGet, path: "/identity"},
		} {
			c.session, c.csrf = operator, operator.csrf
			if rec := send(h.required, c); rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s with the operator session returned %d, want 401: %s", c.method, c.path, rec.Code, rec.Body)
			}
		}
		for _, c := range []call{
			{method: http.MethodPost, path: "/keys", body: `{"agent":"cookie-other","enroll":true}`},
			{method: http.MethodPost, path: "/machine-credentials", body: `{"prefix":"cookie2-","description":"via session"}`},
			{method: http.MethodDelete, path: fmt.Sprintf("/machine-credentials/%d", seeded.ID)},
		} {
			c.session, c.csrf = operator, operator.csrf
			if rec := send(h.off, c); rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s with the operator session and chat auth off returned %d, want 401", c.method, c.path, rec.Code)
			}
		}
		// With chat auth off the roster is open, but the cookie adds no admin
		// fields to it, and /identity does not call it the admin.
		roster := send(h.off, call{method: http.MethodGet, path: "/agents", session: operator, csrf: operator.csrf}).Body.String()
		if !strings.Contains(roster, "cookie-agent") || strings.Contains(roster, "key_enrolled") {
			t.Fatalf("roster with the operator session: %s", roster)
		}
		if strings.Contains(send(h.off, call{method: http.MethodGet, path: "/identity", session: operator}).Body.String(), `"admin":true`) {
			t.Fatalf("identity treats the operator session as the admin")
		}
		// Nothing changed.
		var keyed, other, creds int
		var revoked bool
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM api_keys WHERE agent = 'cookie-agent'),
				(SELECT count(*) FROM agents WHERE name = 'cookie-other'),
				(SELECT count(*) FROM machine_credentials WHERE prefix = 'cookie2-'),
				(SELECT revoked_at IS NOT NULL FROM machine_credentials WHERE id = $1)`, seeded.ID).Scan(&keyed, &other, &creds, &revoked); err != nil {
			t.Fatal(err)
		}
		if keyed != 1 || other != 0 || creds != 0 || revoked {
			t.Fatalf("operator session changed state: keys %d, other agent %d, credentials %d, revoked %v", keyed, other, creds, revoked)
		}
		// The admin key still works on those routes.
		expect(h.required, call{method: http.MethodGet, path: "/machine-credentials", key: admin}, http.StatusOK)
		roster = expect(h.required, call{method: http.MethodGet, path: "/agents", key: admin}, http.StatusOK).Body.String()
		if !strings.Contains(roster, "key_enrolled") {
			t.Fatalf("admin roster lacks admin fields: %s", roster)
		}

		// A machine secret or a watch token is never upgraded by the cookie.
		watch, err := generateWatchToken()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO watch_tokens (token_hash, agent, expires_at) VALUES ($1, 'cookie-agent', now() + interval '1 hour')`, hashKey(watch)); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{seeded.Secret, watch} {
			for _, handler := range []http.Handler{h.required, h.off} {
				for _, c := range []call{
					{method: http.MethodGet, path: "/approve", key: key, session: operator},
					{method: http.MethodPost, path: "/device/approve", key: key, session: operator, csrf: operator.csrf, body: `{"user_code":"BCDF-GHJK","prefix":"x-"}`},
				} {
					rec := send(handler, c)
					if c.method == http.MethodGet {
						if !strings.Contains(rec.Body.String(), `name="admin_key"`) && rec.Code != http.StatusUnauthorized {
							t.Fatalf("%s %s with %.4s key and cookie was signed in", c.method, c.path, key)
						}
						continue
					}
					if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
						t.Fatalf("%s %s with %.4s key and cookie returned %d", c.method, c.path, key, rec.Code)
					}
				}
			}
		}
	})

	run("sign-in", func() {
		expect(h.required, call{method: http.MethodPost, path: "/operator/session", body: `{"admin_key":"wrong"}`}, http.StatusUnauthorized)
		expect(h.required, call{method: http.MethodPost, path: "/operator/session", body: `{"admin_key":"x","extra":1}`}, http.StatusBadRequest)
		expect(h.required, call{method: http.MethodPost, path: "/operator/session", body: "admin_key=x", contentType: "text/plain"}, http.StatusUnsupportedMediaType)

		// The approval page signs in with a form and returns to the code.
		form := url.Values{"admin_key": {admin}, "code": {"bcdf-ghjk"}}.Encode()
		rec := expect(h.required, call{method: http.MethodPost, path: "/operator/session", body: form, contentType: "application/x-www-form-urlencoded"}, http.StatusSeeOther)
		if loc := rec.Header().Get("Location"); loc != "/approve?code=BCDF-GHJK" {
			t.Fatalf("redirect to %q", loc)
		}
		if len(rec.Result().Cookies()) != 1 {
			t.Fatalf("form sign-in set %d cookies", len(rec.Result().Cookies()))
		}
		form = url.Values{"admin_key": {"wrong"}, "code": {"https://evil.example/"}}.Encode()
		rec = expect(h.required, call{method: http.MethodPost, path: "/operator/session", body: form, contentType: "application/x-www-form-urlencoded"}, http.StatusSeeOther)
		if loc := rec.Header().Get("Location"); loc != "/approve?signin=failed" || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("failed sign-in redirected to %q with cookies %v", loc, rec.Result().Cookies())
		}
		page := expect(h.required, call{method: http.MethodGet, path: "/approve?signin=failed"}, http.StatusOK).Body.String()
		if !strings.Contains(page, "rejected") {
			t.Fatalf("failed sign-in page:\n%s", page)
		}

		limited := build(admin, unlimited(), &claimLimiter{limit: 2, window: time.Minute, now: time.Now})
		for i := 0; i < 2; i++ {
			expect(limited.required, call{method: http.MethodPost, path: "/operator/session", body: `{"admin_key":"guess"}`, remote: "198.51.100.9:1"}, http.StatusUnauthorized)
		}
		expect(limited.required, call{method: http.MethodPost, path: "/operator/session", body: fmt.Sprintf(`{"admin_key":%q}`, admin), remote: "198.51.100.9:1"}, http.StatusTooManyRequests)
	})

	run("session expiry and sign-out", func() {
		s := signIn(h.required)
		if _, err := pool.Exec(ctx, `UPDATE operator_sessions SET expires_at = now() - interval '1 second' WHERE id_hash = $1`, sessionIDHash(admin, s.id)); err != nil {
			t.Fatal(err)
		}
		body := `{"user_code":"BCDF-GHJK"}`
		expect(h.required, call{method: http.MethodPost, path: "/device/deny", body: body, session: s, csrf: s.csrf}, http.StatusUnauthorized)
		page := expect(h.required, call{method: http.MethodGet, path: "/approve", session: s}, http.StatusOK).Body.String()
		if !strings.Contains(page, `name="admin_key"`) {
			t.Fatalf("expired session still signed in")
		}
		var expiresIn float64
		if err := pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM expires_at - created_at) FROM operator_sessions WHERE id_hash = $1`, sessionIDHash(admin, operator.id)).Scan(&expiresIn); err != nil || expiresIn != 30*60 {
			t.Fatalf("session lifetime %v s (%v), want 30 minutes", expiresIn, err)
		}

		s = signIn(h.required)
		expect(h.required, call{method: http.MethodDelete, path: "/operator/session", session: s}, http.StatusForbidden)
		rec := expect(h.required, call{method: http.MethodDelete, path: "/operator/session", session: s, csrf: s.csrf}, http.StatusNoContent)
		for _, c := range rec.Result().Cookies() {
			if c.Value != "" || c.MaxAge >= 0 {
				t.Fatalf("sign-out cookie %+v not cleared", c)
			}
		}
		page = expect(h.required, call{method: http.MethodGet, path: "/approve", session: s}, http.StatusOK).Body.String()
		if !strings.Contains(page, `name="admin_key"`) {
			t.Fatalf("signed-out session still signed in")
		}
		// Signing out with no session just clears the cookies.
		expect(h.required, call{method: http.MethodDelete, path: "/operator/session"}, http.StatusNoContent)
	})

	run("rotating the admin key ends sessions", func() {
		rotated := build(admin+"-rotated", unlimited(), unlimited())
		body := `{"user_code":"BCDF-GHJK"}`
		expect(rotated.required, call{method: http.MethodPost, path: "/device/deny", body: body, session: operator, csrf: operator.csrf}, http.StatusUnauthorized)
		expect(h.required, call{method: http.MethodPost, path: "/device/deny", body: body, session: operator, csrf: operator.csrf}, http.StatusNotFound)
	})

	run("code rate limit and validation", func() {
		limited := build(admin, &claimLimiter{limit: 10, window: 10 * time.Minute, now: time.Now}, unlimited())
		body := `{"description":"fleet box","prefix":"fleet-"}`
		for i := 0; i < 10; i++ {
			expect(limited.required, call{method: http.MethodPost, path: "/device/code", body: body, remote: "203.0.113.5:4000"}, http.StatusOK)
		}
		rec := expect(limited.required, call{method: http.MethodPost, path: "/device/code", body: body, remote: "203.0.113.5:4001"}, http.StatusTooManyRequests)
		if !strings.Contains(rec.Body.String(), `"error"`) {
			t.Fatalf("rate limit body %s", rec.Body)
		}
		expect(limited.required, call{method: http.MethodPost, path: "/device/code", body: body, remote: "203.0.113.6:4000"}, http.StatusOK)

		for _, bad := range []string{
			`{"description":"d","prefix":"nodash"}`,
			`{"description":"d","prefix":"system-"}`,
			`{"description":"","prefix":"ok-"}`,
			`{"description":"bidi \u202e","prefix":"ok-"}`,
			fmt.Sprintf(`{"description":%q,"prefix":"ok-"}`, strings.Repeat("d", 257)),
			`not json`,
		} {
			rec := expect(h.required, call{method: http.MethodPost, path: "/device/code", body: bad}, http.StatusBadRequest)
			if !strings.Contains(rec.Body.String(), "invalid_request") {
				t.Fatalf("bad request body %s", rec.Body)
			}
		}
		expect(h.required, call{method: http.MethodPost, path: "/device/token", body: `{}`}, http.StatusBadRequest)

		disabled := build("", unlimited(), unlimited())
		expect(disabled.required, call{method: http.MethodPost, path: "/device/code", body: body}, http.StatusNotFound)
		expect(disabled.required, call{method: http.MethodPost, path: "/operator/session", body: `{"admin_key":""}`}, http.StatusNotFound)
		page := expect(disabled.required, call{method: http.MethodGet, path: "/approve"}, http.StatusNotFound).Body.String()
		if !strings.Contains(page, "disabled") || strings.Contains(page, `name="admin_key"`) {
			t.Fatalf("disabled approval page:\n%s", page)
		}
	})
}

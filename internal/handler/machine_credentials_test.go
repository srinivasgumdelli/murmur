package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/schema"
)

func TestMachineNameRules(t *testing.T) {
	for prefix, want := range map[string]bool{
		"sri-mac-":                    true,
		"a-":                          true,
		"Team.Box_1-":                 true,
		"":                            false,
		"-":                           false,
		"sri-mac":                     false,
		"system-":                     false,
		"SyStEm-":                     false,
		"systemd-":                    true,
		"sri mac-":                    false,
		strings.Repeat("a", 63) + "-": true,
		strings.Repeat("a", 64) + "-": false,
	} {
		if got := validMachinePrefix(prefix); got != want {
			t.Errorf("validMachinePrefix(%q) = %v, want %v", prefix, got, want)
		}
	}
	for name, want := range map[string]bool{
		"sri-mac-reviewer": true,
		"SRI-MAC-x":        true,
		"sri-mac-":         false,
		"sri-ma":           false,
		"other-reviewer":   false,
		"xsri-mac-a":       false,
	} {
		if got := nameUnderPrefix(name, "sri-mac-"); got != want {
			t.Errorf("nameUnderPrefix(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestMachineCredentials(t *testing.T) {
	dbURL := os.Getenv("MURMUR_TEST_PG_URL")
	if dbURL == "" {
		t.Skip("set MURMUR_TEST_PG_URL to run this Postgres integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schemaName := fmt.Sprintf("machine_test_%d", time.Now().UnixNano())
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
	// Applying the schema again must keep existing data.
	if err := schema.Apply(ctx, pool); err != nil {
		t.Fatal(err)
	}

	const admin = "machine-test-admin"
	newMux := func(limiter *claimLimiter) *http.ServeMux {
		mux := http.NewServeMux()
		mux.Handle("/keys", Keys(pool, admin))
		mux.HandleFunc("GET /identity", Identity("required"))
		mux.Handle("/agents", Agents(pool))
		mux.Handle("/agents/", Agents(pool))
		mux.Handle("/messages", Messages(pool))
		mux.Handle("/messages/", Messages(pool))
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {})
		installMachineCredentialRoutes(mux, pool, admin, limiter)
		return mux
	}
	mux := newMux(&claimLimiter{limit: 1000, window: time.Minute, now: time.Now})
	required := AuthMiddleware(pool, "required", admin, mux)
	optional := AuthMiddleware(pool, "optional", admin, mux)
	off := AuthMiddleware(pool, "off", admin, mux)

	do := func(h http.Handler, method, path, key, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, rec.Code, want, rec.Body)
		}
		return rec
	}
	create := func(h http.Handler, prefix string) (int64, string) {
		t.Helper()
		rec := do(h, http.MethodPost, "/machine-credentials", admin,
			fmt.Sprintf(`{"prefix":%q,"description":"test machine"}`, prefix), http.StatusCreated)
		var out struct {
			ID     int64  `json:"id"`
			Secret string `json:"secret"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID < 1 || !strings.HasPrefix(out.Secret, machineSecretPrefix) {
			t.Fatalf("invalid create response %s: %v", rec.Body, err)
		}
		return out.ID, out.Secret
	}
	claim := func(h http.Handler, secret, name, agentKey string, want int) {
		t.Helper()
		do(h, http.MethodPost, "/enroll", secret,
			fmt.Sprintf(`{"agent":%q,"key_hash":%q}`, name, hashKey(agentKey)), want)
	}
	list := func() []machineCredential {
		t.Helper()
		rec := do(required, http.MethodGet, "/machine-credentials", admin, "", http.StatusOK)
		var out []machineCredential
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	find := func(id int64) machineCredential {
		t.Helper()
		for _, c := range list() {
			if c.ID == id {
				return c
			}
		}
		t.Fatalf("credential %d not listed", id)
		return machineCredential{}
	}

	// An ordinary agent key for the non-admin checks.
	rec := do(required, http.MethodPost, "/keys", admin, `{"agent":"plain-agent","enroll":true}`, http.StatusCreated)
	var plain createKeyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &plain); err != nil {
		t.Fatal(err)
	}

	t.Run("admin only", func(t *testing.T) {
		for _, h := range []http.Handler{required, optional, off} {
			do(h, http.MethodPost, "/machine-credentials", plain.Key, `{"prefix":"x-","description":"d"}`, http.StatusForbidden)
			do(h, http.MethodGet, "/machine-credentials", plain.Key, "", http.StatusForbidden)
			do(h, http.MethodDelete, "/machine-credentials/1", plain.Key, "", http.StatusForbidden)
		}
		do(optional, http.MethodGet, "/machine-credentials", "", "", http.StatusUnauthorized)
		do(off, http.MethodGet, "/machine-credentials", "", "", http.StatusUnauthorized)
		do(required, http.MethodGet, "/machine-credentials", "", "", http.StatusUnauthorized)
		disabled := http.NewServeMux()
		installMachineCredentialRoutes(disabled, pool, "", &claimLimiter{limit: 1, window: time.Minute, now: time.Now})
		do(disabled, http.MethodGet, "/machine-credentials", plain.Key, "", http.StatusNotFound)
	})

	t.Run("create validates input", func(t *testing.T) {
		for _, body := range []string{
			`{"prefix":"","description":"d"}`,
			`{"prefix":"nodash","description":"d"}`,
			`{"prefix":"system-","description":"d"}`,
			`{"prefix":"System-","description":"d"}`,
			`{"prefix":"-x-","description":"d"}`,
			fmt.Sprintf(`{"prefix":"%s-","description":"d"}`, strings.Repeat("a", 64)),
			`{"prefix":"ok-","description":""}`,
			`{"prefix":"ok-","description":"   "}`,
			fmt.Sprintf(`{"prefix":"ok-","description":%q}`, strings.Repeat("d", 257)),
			`{"prefix":"ok-","description":"d","extra":1}`,
			`{"prefix":"ok-","description":"d"} {}`,
			`not json`,
		} {
			do(required, http.MethodPost, "/machine-credentials", admin, body, http.StatusBadRequest)
		}
		req := httptest.NewRequest(http.MethodPost, "/machine-credentials", strings.NewReader(`{"prefix":"ok-","description":"d"}`))
		req.Header.Set("Authorization", "Bearer "+admin)
		rec := httptest.NewRecorder()
		required.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("missing content type returned %d", rec.Code)
		}
	})

	id, secret := create(required, "sri-mac-")
	otherID, otherSecret := create(required, "sri-mac-")

	t.Run("secret stored only as hash", func(t *testing.T) {
		var stored, createdBy string
		if err := pool.QueryRow(ctx, `SELECT secret_hash, created_by FROM machine_credentials WHERE id = $1`, id).Scan(&stored, &createdBy); err != nil {
			t.Fatal(err)
		}
		if stored != hashKey(secret) || strings.Contains(stored, secret) || createdBy != "installer" {
			t.Fatalf("unexpected stored credential %q, %q", stored, createdBy)
		}
		rec := do(required, http.MethodGet, "/machine-credentials", admin, "", http.StatusOK)
		if strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Body.String(), stored) {
			t.Fatal("list exposes the secret or its hash")
		}
		c := find(id)
		if c.Prefix != "sri-mac-" || c.Description != "test machine" || c.LastUsedAt != nil || c.RevokedAt != nil || len(c.Agents) != 0 {
			t.Fatalf("unexpected listed credential %+v", c)
		}
	})

	t.Run("claim inside prefix", func(t *testing.T) {
		claim(required, secret, "sri-mac-reviewer", "reviewer-key", http.StatusOK)
		// A retry with the same key confirms the claim.
		claim(required, secret, "sri-mac-reviewer", "reviewer-key", http.StatusOK)
		// The prefix ignores letter case.
		claim(required, secret, "SRI-MAC-Upper", "upper-key", http.StatusOK)
		rec := do(required, http.MethodGet, "/identity", "reviewer-key", "", http.StatusOK)
		if !strings.Contains(rec.Body.String(), `"agent":"sri-mac-reviewer"`) {
			t.Fatalf("unexpected identity %s", rec.Body)
		}
		var selfEnrolled bool
		var enrolledBy *int64
		if err := pool.QueryRow(ctx, `SELECT self_enrolled, enrolled_by FROM agents WHERE name = 'sri-mac-reviewer'`).Scan(&selfEnrolled, &enrolledBy); err != nil {
			t.Fatal(err)
		}
		if !selfEnrolled || enrolledBy == nil || *enrolledBy != id {
			t.Fatalf("claim recorded self_enrolled=%v enrolled_by=%v", selfEnrolled, enrolledBy)
		}
		c := find(id)
		agents := map[machineCredentialAgent]bool{}
		for _, a := range c.Agents {
			agents[a] = true
		}
		if c.LastUsedAt == nil || len(c.Agents) != 2 || !agents[machineCredentialAgent{Name: "SRI-MAC-Upper", KeyEnrolled: true}] || !agents[machineCredentialAgent{Name: "sri-mac-reviewer", KeyEnrolled: true}] {
			t.Fatalf("unexpected listed credential %+v", c)
		}
	})

	t.Run("claim outside prefix", func(t *testing.T) {
		claim(required, secret, "other-reviewer", "outside-key", http.StatusForbidden)
		claim(required, secret, "sri-mac-", "outside-key", http.StatusForbidden)
		claim(required, secret, "sri-ma", "outside-key", http.StatusForbidden)
		claim(required, secret, "system", "outside-key", http.StatusBadRequest)
		claim(required, secret, "sri mac-x", "outside-key", http.StatusBadRequest)
		do(required, http.MethodPost, "/enroll", secret, `{"agent":"sri-mac-x","key_hash":"ABC"}`, http.StatusBadRequest)
		do(required, http.MethodPost, "/enroll", secret, `{"agent":"sri-mac-x","key_hash":"`+hashKey("k")+`","extra":true}`, http.StatusBadRequest)
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agents WHERE name IN ('other-reviewer', 'sri-mac-x'))`).Scan(&exists); err != nil || exists {
			t.Fatalf("refused claim created an agent: %v", err)
		}
	})

	t.Run("taken reserved and case-variant names", func(t *testing.T) {
		do(required, http.MethodPost, "/keys", admin, `{"agent":"sri-mac-taken","enroll":true}`, http.StatusCreated)
		claim(required, secret, "sri-mac-taken", "taken-key", http.StatusConflict)
		if _, err := pool.Exec(ctx, `INSERT INTO reserved_agent_names (name) VALUES ('sri-mac-reserved')`); err != nil {
			t.Fatal(err)
		}
		claim(required, secret, "sri-mac-reserved", "reserved-key", http.StatusConflict)
		claim(required, secret, "SRI-MAC-RESERVED", "reserved-key", http.StatusConflict)
		claim(required, secret, "SRI-MAC-REVIEWER", "variant-key", http.StatusConflict)
		claim(required, otherSecret, "sri-mac-reviewer", "thief-key", http.StatusConflict)
		// An existing claim's key cannot be reused for a second name.
		claim(required, secret, "sri-mac-second", "reviewer-key", http.StatusConflict)
	})

	t.Run("machine secret refused elsewhere", func(t *testing.T) {
		for _, h := range []http.Handler{required, optional, off} {
			for _, route := range []struct{ method, path, body string }{
				{http.MethodGet, "/identity", ""},
				{http.MethodGet, "/agents", ""},
				{http.MethodPost, "/agents", `{"name":"sri-mac-reviewer","role":"worker"}`},
				{http.MethodGet, "/messages", ""},
				{http.MethodPost, "/messages", `{"sender":"sri-mac-reviewer","message":"hi"}`},
				{http.MethodPost, "/keys", `{"agent":"sri-mac-new"}`},
				{http.MethodGet, "/machine-credentials", ""},
				{http.MethodDelete, "/agents/sri-mac-reviewer", ""},
				{http.MethodGet, "/health", ""},
			} {
				do(h, route.method, route.path, secret, route.body, http.StatusUnauthorized)
			}
		}
		// X-Murmur-Key is refused as well.
		req := httptest.NewRequest(http.MethodGet, "/agents", nil)
		req.Header.Set("X-Murmur-Key", secret)
		rec := httptest.NewRecorder()
		off.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("X-Murmur-Key machine secret returned %d", rec.Code)
		}
		// The admin key and agent keys cannot claim through POST /enroll.
		claim(required, admin, "sri-mac-admin", "admin-claim-key", http.StatusUnauthorized)
		claim(required, plain.Key, "sri-mac-plain", "plain-claim-key", http.StatusUnauthorized)
		claim(required, machineSecretPrefix+strings.Repeat("0", 64), "sri-mac-guess", "guess-key", http.StatusUnauthorized)
		claim(required, "", "sri-mac-none", "none-key", http.StatusUnauthorized)
		// An unknown key with the machine prefix is still an ordinary key.
		do(optional, http.MethodGet, "/agents", machineSecretPrefix+"unknown", "", http.StatusOK)
	})

	t.Run("rate limit per credential", func(t *testing.T) {
		limited := AuthMiddleware(pool, "required", admin, newMux(&claimLimiter{limit: 2, window: time.Minute, now: time.Now}))
		claim(limited, secret, "sri-mac-limit-1", "limit-1-key", http.StatusOK)
		claim(limited, secret, "sri-mac-limit-2", "limit-2-key", http.StatusOK)
		claim(limited, secret, "sri-mac-limit-3", "limit-3-key", http.StatusTooManyRequests)
		// Another credential has its own budget.
		claim(limited, otherSecret, "sri-mac-limit-4", "limit-4-key", http.StatusOK)
		// Refused prefixes do not use the budget.
		claim(limited, otherSecret, "outside-limit", "limit-5-key", http.StatusForbidden)
		claim(limited, otherSecret, "sri-mac-limit-5", "limit-5-key", http.StatusOK)
		claim(limited, otherSecret, "sri-mac-limit-6", "limit-6-key", http.StatusTooManyRequests)
	})

	var reclaimedKey string
	t.Run("admin reclaim detaches the agent from its machine", func(t *testing.T) {
		claim(required, otherSecret, "sri-mac-reclaimed", "reclaimed-key", http.StatusOK)
		rec := do(required, http.MethodPost, "/keys", admin, `{"agent":"sri-mac-reclaimed","reclaim":true}`, http.StatusCreated)
		var out createKeyResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		reclaimedKey = out.Key
		var enrolledBy *int64
		if err := pool.QueryRow(ctx, `SELECT enrolled_by FROM agents WHERE name = 'sri-mac-reclaimed'`).Scan(&enrolledBy); err != nil || enrolledBy != nil {
			t.Fatalf("reclaimed agent still enrolled_by %v: %v", enrolledBy, err)
		}
	})

	t.Run("revoke", func(t *testing.T) {
		do(required, http.MethodDelete, "/machine-credentials/abc", admin, "", http.StatusBadRequest)
		do(required, http.MethodDelete, "/machine-credentials/0", admin, "", http.StatusBadRequest)
		do(required, http.MethodDelete, fmt.Sprintf("/machine-credentials/%d?agents=yes", id), admin, "", http.StatusBadRequest)
		do(required, http.MethodDelete, "/machine-credentials/999999", admin, "", http.StatusNotFound)

		// Revoking the credential stops claims and keeps issued keys working.
		rec := do(required, http.MethodDelete, fmt.Sprintf("/machine-credentials/%d", id), admin, "", http.StatusOK)
		if !strings.Contains(rec.Body.String(), `"revoked_agents":[]`) {
			t.Fatalf("unexpected revoke response %s", rec.Body)
		}
		claim(required, secret, "sri-mac-after", "after-key", http.StatusUnauthorized)
		do(required, http.MethodGet, "/identity", "reviewer-key", "", http.StatusOK)
		// A revoked secret still never authenticates other routes.
		do(optional, http.MethodGet, "/agents", secret, "", http.StatusUnauthorized)
		if c := find(id); c.RevokedAt == nil {
			t.Fatalf("credential not marked revoked: %+v", c)
		}

		// agents=true also revokes the keys of every agent it enrolled and
		// reserves their names. Repeating the revoke is allowed.
		rec = do(required, http.MethodDelete, fmt.Sprintf("/machine-credentials/%d?agents=true", id), admin, "", http.StatusOK)
		var out struct {
			ID            int64    `json:"id"`
			RevokedAgents []string `json:"revoked_agents"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.ID != id || len(out.RevokedAgents) != 4 {
			t.Fatalf("unexpected revoke response %s", rec.Body)
		}
		for _, key := range []string{"reviewer-key", "upper-key", "limit-1-key", "limit-2-key"} {
			do(required, http.MethodGet, "/identity", key, "", http.StatusUnauthorized)
		}
		for _, c := range find(id).Agents {
			if c.KeyEnrolled {
				t.Fatalf("agent %s still has a key", c.Name)
			}
		}
		// Another credential cannot claim the revoked names again.
		claim(required, otherSecret, "sri-mac-reviewer", "new-reviewer-key", http.StatusConflict)
		var reserved int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM reserved_agent_names WHERE name IN ('sri-mac-reviewer', 'SRI-MAC-Upper', 'sri-mac-limit-1', 'sri-mac-limit-2')`).Scan(&reserved); err != nil || reserved != 4 {
			t.Fatalf("reserved %d names: %v", reserved, err)
		}
		// The other credential and its agents are untouched.
		do(required, http.MethodGet, "/identity", "limit-4-key", "", http.StatusOK)
		claim(required, otherSecret, "sri-mac-still-works", "still-works-key", http.StatusOK)
		if c := find(otherID); c.RevokedAt != nil {
			t.Fatalf("other credential revoked: %+v", c)
		}
	})

	t.Run("revoke races with claims", func(t *testing.T) {
		raceID, raceSecret := create(required, "race-")
		var wg sync.WaitGroup
		codes := make(chan int, 40)
		for i := range 40 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				body := fmt.Sprintf(`{"agent":"race-%d","key_hash":%q}`, i, hashKey(fmt.Sprintf("race-key-%d", i)))
				req := httptest.NewRequest(http.MethodPost, "/enroll", strings.NewReader(body)).WithContext(ctx)
				req.Header.Set("Authorization", "Bearer "+raceSecret)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				required.ServeHTTP(rec, req)
				codes <- rec.Code
			}()
		}
		do(required, http.MethodDelete, fmt.Sprintf("/machine-credentials/%d?agents=true", raceID), admin, "", http.StatusOK)
		wg.Wait()
		close(codes)
		for code := range codes {
			if code != http.StatusOK && code != http.StatusUnauthorized {
				t.Fatalf("racing claim returned %d", code)
			}
		}
		var keyed int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM api_keys k JOIN agents a ON a.name = k.agent WHERE a.enrolled_by = $1`, raceID).Scan(&keyed); err != nil || keyed != 0 {
			t.Fatalf("%d agents kept keys after revocation: %v", keyed, err)
		}
	})

	t.Run("delete agent uses the shared revocation", func(t *testing.T) {
		do(required, http.MethodDelete, "/agents/sri-mac-still-works", "still-works-key", "", http.StatusOK)
		do(required, http.MethodGet, "/identity", "still-works-key", "", http.StatusUnauthorized)
		claim(required, otherSecret, "sri-mac-still-works", "still-works-key-2", http.StatusConflict)
	})

	t.Run("revoking agents spares a name reclaimed while it waits", func(t *testing.T) {
		raceID, raceSecret := create(required, "late-")
		claim(required, raceSecret, "late-taken", "late-taken-key", http.StatusOK)
		claim(required, raceSecret, "late-kept", "late-kept-key", http.StatusOK)

		// Hold the name lock that a reclaim takes, so the revoke selects the
		// name and then waits for it.
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err := lockAgentName(ctx, tx, "late-kept"); err != nil {
			t.Fatal(err)
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/machine-credentials/%d?agents=true", raceID), nil).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+admin)
			rec := httptest.NewRecorder()
			required.ServeHTTP(rec, req)
			done <- rec
		}()
		deadline := time.Now().Add(10 * time.Second)
		for waiting := false; !waiting; {
			if time.Now().After(deadline) {
				t.Fatal("the revoke never waited for the name lock")
			}
			select {
			case rec := <-done:
				t.Fatalf("the revoke finished without waiting for the name lock: %d %s", rec.Code, rec.Body)
			default:
			}
			if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
				AND objid::text::bigint = (hashtext('murmur-agent:late-kept')::bigint & 4294967295))`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if !waiting {
				time.Sleep(10 * time.Millisecond)
			}
		}
		// Reclaim the name as issueKey does, then release the lock.
		for _, stmt := range []string{
			`DELETE FROM api_keys WHERE agent = 'late-kept'`,
			`UPDATE agents SET self_enrolled = false, enrolled_by = NULL WHERE name = 'late-kept'`,
			fmt.Sprintf(`INSERT INTO api_keys (key_hash, agent) VALUES ('%s', 'late-kept')`, hashKey("late-operator-key")),
		} {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		rec := <-done
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revoked_agents":["late-taken"]`) {
			t.Fatalf("revoke returned %d %s", rec.Code, rec.Body)
		}
		do(required, http.MethodGet, "/identity", "late-taken-key", "", http.StatusUnauthorized)
		do(required, http.MethodGet, "/identity", "late-operator-key", "", http.StatusOK)
	})

	t.Run("revoking agents spares reclaimed names", func(t *testing.T) {
		do(required, http.MethodDelete, fmt.Sprintf("/machine-credentials/%d?agents=true", otherID), admin, "", http.StatusOK)
		do(required, http.MethodGet, "/identity", "limit-4-key", "", http.StatusUnauthorized)
		do(required, http.MethodGet, "/identity", reclaimedKey, "", http.StatusOK)
	})
}

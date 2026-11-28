package connect

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/handler"
	"github.com/srinivasgumdelli/murmur/internal/schema"
)

// TestDeviceFlowAgainstRealBus runs the CLI's device flow against the real
// handlers: device code, approval through an operator session, token
// exchange, and the claim with the new machine credential.
func TestDeviceFlowAgainstRealBus(t *testing.T) {
	dbURL := os.Getenv("MURMUR_TEST_PG_URL")
	if dbURL == "" {
		t.Skip("set MURMUR_TEST_PG_URL to run this Postgres integration test")
	}
	isolate(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	db, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schemaName := fmt.Sprintf("connect_device_test_%d", time.Now().UnixNano())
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

	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	admin := "e2e-admin-" + hex.EncodeToString(raw)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /identity", handler.Identity("required"))
	handler.InstallMachineCredentialRoutes(mux, pool, admin)
	handler.InstallOperatorSessionRoutes(mux, pool, admin)
	handler.InstallDeviceRoutes(mux, pool, admin)
	server := httptest.NewServer(handler.OperatorSessions(pool, admin, handler.AuthMiddleware(pool, "required", admin, mux)))
	defer server.Close()

	// The operator's browser: a cookie jar, signed in once with the admin key.
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	post := func(path, body string, csrf string) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			req.Header.Set("X-Murmur-CSRF", csrf)
		}
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp := post("/operator/session", fmt.Sprintf(`{"admin_key":%q}`, admin), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("sign-in returned %d", resp.StatusCode)
	}
	// The approval page carries the CSRF token; no cookie does.
	base, _ := url.Parse(server.URL)
	for _, c := range jar.Cookies(base) {
		if c.Name != "murmur_session" {
			t.Fatalf("sign-in set cookie %q", c.Name)
		}
	}
	page, err := browser.Get(server.URL + "/approve")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, _ := io.ReadAll(page.Body)
	page.Body.Close()
	match := regexp.MustCompile(`data-csrf="([0-9a-f]+)"`).FindSubmatch(pageBody)
	if match == nil {
		t.Fatalf("approval page has no CSRF token:\n%s", pageBody)
	}
	csrf := string(match[1])

	// The operator approves on the first wait, with a narrower prefix than
	// requested. Later waits happen while the server still answers
	// slow_down or pending, which the client must ride through.
	oldSleep, oldOpen := deviceSleep, openBrowser
	t.Cleanup(func() { deviceSleep, openBrowser = oldSleep, oldOpen })
	openBrowser = func(string) {}
	approved := false
	var approveErr error
	deviceSleep = func(context.Context, time.Duration) error {
		if approved {
			// Let the server's poll interval pass without waiting 5 seconds.
			_, err := pool.Exec(ctx, `UPDATE device_requests SET last_polled_at = now() - interval '6 seconds'`)
			return err
		}
		approved = true
		var userCode string
		if err := pool.QueryRow(ctx, `SELECT user_code FROM device_requests WHERE approved_at IS NULL`).Scan(&userCode); err != nil {
			approveErr = err
			return nil
		}
		resp := post("/device/approve", fmt.Sprintf(`{"user_code":%q,"prefix":"e2e-box-","admin_key":%q}`, userCode, admin), csrf)
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			approveErr = fmt.Errorf("approve returned %d: %s", resp.StatusCode, buf.String())
		}
		return nil
	}

	c, err := newClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "profiles")
	o := options{agent: "e2e-box-reviewer", dir: dir, description: "e2e test machine", prefix: "e2e-"}
	key, err := loadCredential(ctx, c, o, true)
	if approveErr != nil {
		t.Fatal(approveErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	credPath, _ := machinePath(dir, c.base)
	m, err := readMachine(credPath)
	if err != nil || m.prefix != "e2e-box-" || !strings.HasPrefix(m.secret, "mmc_") {
		t.Fatalf("saved machine credential %q %v", m.prefix, err)
	}

	// The agent key works, and the credential is the approved one.
	var identity struct {
		Agent string `json:"agent"`
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/identity", nil)
	req.Header.Set("X-Murmur-Key", key)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&identity)
	resp.Body.Close()
	if identity.Agent != o.agent {
		t.Fatalf("identity %q, want %q", identity.Agent, o.agent)
	}
	var createdBy string
	var linked bool
	if err := pool.QueryRow(ctx, `SELECT c.created_by, d.credential_id = a.enrolled_by
		FROM agents a JOIN machine_credentials c ON c.id = a.enrolled_by
		JOIN device_requests d ON d.credential_id = c.id WHERE a.name = $1`, o.agent).Scan(&createdBy, &linked); err != nil {
		t.Fatal(err)
	}
	if createdBy != "device-approval" || !linked {
		t.Fatalf("agent enrolled by %q, linked %v", createdBy, linked)
	}

	// A name outside the approved prefix is refused by the CLI.
	o.agent = "e2e-other"
	if _, err := loadCredential(ctx, c, o, true); err == nil || !strings.Contains(err.Error(), "e2e-box-") {
		t.Fatalf("outside prefix: %v", err)
	}
}

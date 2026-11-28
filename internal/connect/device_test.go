package connect

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testSecret = "mmc_secret"

// machineBus stands in for a bus that supports machine credentials.
type machineBus struct {
	t        *testing.T
	prefix   string
	hashes   map[string]string
	enrolls  atomic.Int32
	status   int // forced /enroll status when nonzero
	server   *httptest.Server
	approved atomic.Bool
}

func newMachineBus(t *testing.T, prefix string) *machineBus {
	b := &machineBus{t: t, prefix: prefix, hashes: map[string]string{}}
	b.server = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.server.Close)
	return b
}

func (b *machineBus) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/enroll":
		b.enrolls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+testSecret || r.Header.Get("X-Murmur-Key") != "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var claim map[string]string
		if err := json.NewDecoder(r.Body).Decode(&claim); err != nil || len(claim["key_hash"]) != 64 {
			b.t.Errorf("invalid claim: %v", err)
		}
		if b.status != 0 {
			http.Error(w, "refused", b.status)
			return
		}
		if !strings.HasPrefix(claim["agent"], b.prefix) {
			http.Error(w, "outside prefix", http.StatusForbidden)
			return
		}
		b.hashes[claim["agent"]] = claim["key_hash"]
		fmt.Fprintf(w, `{"agent":%q}`, claim["agent"])
	case "/identity":
		key := r.Header.Get("X-Murmur-Key")
		sum := sha256.Sum256([]byte(key))
		for agent, hash := range b.hashes {
			if hash == fmt.Sprintf("%x", sum) {
				fmt.Fprintf(w, `{"agent":%q}`, agent)
				return
			}
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	default:
		http.NotFound(w, r)
	}
}

func isolate(t *testing.T) {
	t.Setenv("MURMUR_KEY", "")
	t.Setenv("MURMUR_ADMIN_KEY", "")
}

func TestMachineCredentialClaimsNameAndSavesPrivateFiles(t *testing.T) {
	isolate(t)
	bus := newMachineBus(t, "sri-mac-")
	c, _ := newClient(bus.server.URL)
	dir := filepath.Join(t.TempDir(), "profiles")
	o := options{agent: "sri-mac-a", dir: dir}
	if _, err := prepareProfile(filepath.Join(dir, "x")); err != nil {
		t.Fatal(err)
	}
	credPath, _ := machinePath(dir, c.base)
	if err := saveMachine(credPath, machineCredential{secret: testSecret, prefix: "sri-mac-"}); err != nil {
		t.Fatal(err)
	}

	key, err := loadCredential(t.Context(), c, o, true)
	if err != nil || key == "" {
		t.Fatalf("claim failed: %v", err)
	}
	agentPath, _ := profilePath(dir, c.base, o.agent)
	if _, err := os.Stat(agentPath + ".pending"); !os.IsNotExist(err) {
		t.Fatal("pending claim was left behind")
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{agentPath, credPath} {
			if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("%s is not private: %v", p, err)
			}
		}
	}
	// The saved agent key wins over the machine credential on the next run.
	again, err := loadCredential(t.Context(), c, o, true)
	if err != nil || again != key || bus.enrolls.Load() != 1 {
		t.Fatalf("saved key not reused (enrolls %d): %v", bus.enrolls.Load(), err)
	}
}

func TestMachinePrefixMismatchNamesPrefix(t *testing.T) {
	isolate(t)
	bus := newMachineBus(t, "sri-mac-")
	c, _ := newClient(bus.server.URL)
	dir := filepath.Join(t.TempDir(), "profiles")
	credPath, _ := machinePath(dir, c.base)
	if _, err := prepareProfile(credPath); err != nil {
		t.Fatal(err)
	}
	if err := saveMachine(credPath, machineCredential{secret: testSecret, prefix: "sri-mac-"}); err != nil {
		t.Fatal(err)
	}
	_, err := loadCredential(t.Context(), c, options{agent: "other", dir: dir}, true)
	if err == nil || !strings.Contains(err.Error(), `"sri-mac-"`) {
		t.Fatalf("expected a prefix error, got %v", err)
	}
	if bus.enrolls.Load() != 0 {
		t.Fatal("the client sent a claim it knew was outside the prefix")
	}
	// A server-side 403 reads the same way.
	bus.prefix = "zzz-"
	_, err = loadCredential(t.Context(), c, options{agent: "sri-mac-b", dir: dir}, true)
	if err == nil || !strings.Contains(err.Error(), `"sri-mac-"`) {
		t.Fatalf("expected a prefix error from 403, got %v", err)
	}
	bus.status = http.StatusConflict
	_, err = loadCredential(t.Context(), c, options{agent: "sri-mac-c", dir: dir}, true)
	if err == nil || !strings.Contains(err.Error(), "already taken") {
		t.Fatalf("expected a conflict error, got %v", err)
	}
}

func TestAdminKeyKeepsPrecedenceOverMachineCredential(t *testing.T) {
	isolate(t)
	t.Setenv("MURMUR_ADMIN_KEY", "admin-test")
	var machineUsed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/identity":
			if r.Header.Get("X-Murmur-Key") == "admin-test" {
				fmt.Fprint(w, `{"admin":true}`)
			} else {
				fmt.Fprint(w, `{"agent":"pilot"}`)
			}
		case "/keys":
			fmt.Fprint(w, `{"agent":"pilot","key":"agent-test"}`)
		default:
			machineUsed.Store(true)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c, _ := newClient(server.URL)
	dir := filepath.Join(t.TempDir(), "profiles")
	credPath, _ := machinePath(dir, c.base)
	if _, err := prepareProfile(credPath); err != nil {
		t.Fatal(err)
	}
	_ = saveMachine(credPath, machineCredential{secret: testSecret, prefix: "pilot"})
	key, err := loadCredential(t.Context(), c, options{agent: "pilot", dir: dir}, true)
	if err != nil || key != "agent-test" || machineUsed.Load() {
		t.Fatalf("admin path did not run alone: %v", err)
	}
}

func TestNoCredentialWithoutEnrollPermission(t *testing.T) {
	isolate(t)
	c, _ := newClient("http://127.0.0.1:1")
	if _, err := loadCredential(t.Context(), c, options{agent: "a", dir: filepath.Join(t.TempDir(), "p")}, false); err == nil {
		t.Fatal("watch must not start a device flow")
	}
}

func fastDevice(t *testing.T) *[]time.Duration {
	var slept []time.Duration
	oldSleep, oldOpen := deviceSleep, openBrowser
	deviceSleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	openBrowser = func(string) {}
	t.Cleanup(func() { deviceSleep, openBrowser = oldSleep, oldOpen })
	return &slept
}

func deviceServer(t *testing.T, answers []string, expiresIn int) (*client, *atomic.Int32) {
	var polls atomic.Int32
	var request map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/device/code":
			if r.Header.Get("Authorization") != "" || r.Header.Get("X-Murmur-Key") != "" {
				t.Error("device request must be unauthenticated")
			}
			_ = json.NewDecoder(r.Body).Decode(&request)
			if request["description"] != "me@box" || request["prefix"] != "me-box-" {
				t.Errorf("unexpected device request %v", request)
			}
			fmt.Fprintf(w, `{"device_code":"dev","user_code":"ABCD-1234","verification_uri":"http://bus/approve","expires_in":%d,"interval":2}`, expiresIn)
		case "/device/token":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["device_code"] != "dev" {
				t.Errorf("wrong device code %v", body)
			}
			n := int(polls.Add(1)) - 1
			if n >= len(answers) {
				t.Error("polled past the end")
				return
			}
			if answers[n] == "ok" {
				fmt.Fprint(w, `{"machine_secret":"mmc_x","prefix":"me-box-"}`)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":%q}`+"\n", answers[n])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	c, _ := newClient(server.URL)
	return c, &polls
}

func TestDeviceFlowPollsThroughPendingAndSlowDown(t *testing.T) {
	slept := fastDevice(t)
	c, polls := deviceServer(t, []string{"authorization_pending", "slow_down", "authorization_pending", "ok"}, 600)
	m, err := deviceFlow(t.Context(), c, options{description: "me@box", prefix: "me-box-"})
	if err != nil || m.secret != "mmc_x" || m.prefix != "me-box-" {
		t.Fatalf("flow failed: %+v %v", m, err)
	}
	want := []time.Duration{2 * time.Second, 2 * time.Second, 7 * time.Second, 7 * time.Second}
	if polls.Load() != 4 || fmt.Sprint(*slept) != fmt.Sprint(want) {
		t.Fatalf("polls %d, waits %v, want %v", polls.Load(), *slept, want)
	}
}

func TestDeviceFlowFailures(t *testing.T) {
	for _, tc := range []struct{ answer, want string }{
		{"expired_token", "expired"},
		{"access_denied", "denied"},
	} {
		fastDevice(t)
		c, _ := deviceServer(t, []string{"authorization_pending", tc.answer}, 600)
		_, err := deviceFlow(t.Context(), c, options{description: "me@box", prefix: "me-box-"})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v", tc.answer, err)
		}
	}
}

func TestDeviceFlowRateLimited(t *testing.T) {
	fastDevice(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":"slow_down"}`)
	}))
	t.Cleanup(server.Close)
	c, _ := newClient(server.URL)
	_, err := deviceFlow(t.Context(), c, options{description: "me@box", prefix: "me-box-"})
	if err == nil || !strings.Contains(err.Error(), "wait a few minutes") {
		t.Fatalf("rate-limited device request: got %v", err)
	}
}

func TestDeviceFlowStopsAtLocalDeadline(t *testing.T) {
	fastDevice(t)
	c, polls := deviceServer(t, nil, 1)
	deviceSleep = func(context.Context, time.Duration) error { time.Sleep(1100 * time.Millisecond); return nil }
	if _, err := deviceFlow(t.Context(), c, options{description: "me@box", prefix: "me-box-"}); err == nil || polls.Load() != 0 {
		t.Fatalf("expected local expiry before polling, got %v after %d polls", err, polls.Load())
	}
}

func TestConnectRunsDeviceFlowThenClaims(t *testing.T) {
	isolate(t)
	fastDevice(t)
	bus := newMachineBus(t, "me-box-")
	var polls atomic.Int32
	inner := bus.server.Config.Handler
	bus.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/device/code":
			fmt.Fprint(w, `{"device_code":"dev","user_code":"ABCD-1234","verification_uri":"http://bus/approve","expires_in":600,"interval":1}`)
		case "/device/token":
			if polls.Add(1) == 1 {
				http.Error(w, `{"error":"authorization_pending"}`, http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `{"machine_secret":%q,"prefix":"me-box-"}`, testSecret)
		default:
			inner.ServeHTTP(w, r)
		}
	})
	c, _ := newClient(bus.server.URL)
	dir := filepath.Join(t.TempDir(), "profiles")
	o := options{agent: "me-box-a", dir: dir, description: "me@box", prefix: "me-box-"}
	if _, err := loadCredential(t.Context(), c, o, true); err != nil {
		t.Fatal(err)
	}
	credPath, _ := machinePath(dir, c.base)
	m, err := readMachine(credPath)
	if err != nil || m.secret != testSecret || m.prefix != "me-box-" {
		t.Fatalf("machine credential not saved: %+v %v", m, err)
	}
	// A second agent reuses the machine credential without another approval.
	o.agent = "me-box-b"
	if _, err := loadCredential(t.Context(), c, o, true); err != nil || polls.Load() != 2 {
		t.Fatalf("second agent: %v (polls %d)", err, polls.Load())
	}
}

func TestDeviceFlowRefusesNameOutsideRequestedPrefix(t *testing.T) {
	isolate(t)
	fastDevice(t)
	bus := newMachineBus(t, "me-box-")
	var requests atomic.Int32
	inner := bus.server.Config.Handler
	bus.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/device/") {
			requests.Add(1)
			http.Error(w, "unexpected", http.StatusInternalServerError)
			return
		}
		inner.ServeHTTP(w, r)
	})
	c, _ := newClient(bus.server.URL)
	dir := filepath.Join(t.TempDir(), "profiles")
	// The bare prefix is not a name under it either.
	for _, agent := range []string{"reviewer", "me-box-"} {
		_, err := loadCredential(t.Context(), c, options{agent: agent, dir: dir, description: "me@box", prefix: "me-box-"}, true)
		if err == nil || !strings.Contains(err.Error(), `"me-box-"`) || !strings.Contains(err.Error(), "--prefix") {
			t.Fatalf("agent %q: expected a prefix error, got %v", agent, err)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("the client asked for device approval for a name outside its prefix")
	}
}

func TestNameUnderPrefixIgnoresCase(t *testing.T) {
	for name, want := range map[string]bool{"me-box-a": true, "ME-Box-a": true, "me-box-": false, "me-bo": false, "other": false} {
		if got := nameUnderPrefix(name, "me-box-"); got != want {
			t.Errorf("nameUnderPrefix(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestMachineCredentialFileMustBePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	dir := filepath.Join(t.TempDir(), "p")
	path, _ := machinePath(dir, "http://bus")
	if _, err := prepareProfile(path); err != nil {
		t.Fatal(err)
	}
	if err := saveMachine(path, machineCredential{secret: "s", prefix: "p-"}); err != nil {
		t.Fatal(err)
	}
	if m, err := readMachine(path); err != nil || m.secret != "s" || m.prefix != "p-" {
		t.Fatalf("round trip: %+v %v", m, err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readMachine(path); err == nil {
		t.Fatal("accepted a group-readable machine credential")
	}
	_ = os.Chmod(path, 0600)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := readMachine(path); err == nil {
		t.Fatal("accepted a machine credential in a shared directory")
	}
}

func TestDefaultPrefixAndSanitize(t *testing.T) {
	if got := sanitizePrefix("Sri G.Mac_Book!"); got != "sri-g.mac_book-" {
		t.Fatalf("sanitize: %q", got)
	}
	if got := sanitizePrefix("--x"); got != "x" {
		t.Fatalf("leading hyphens: %q", got)
	}
	p := defaultPrefix()
	if !strings.HasSuffix(p, "-") || !validPrefix(p) || p != strings.ToLower(p) || p[0] == '-' {
		t.Fatalf("default prefix %q", p)
	}
}

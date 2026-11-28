package murmurconnect

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type watchStub struct {
	mu       sync.Mutex
	afters   []string
	expired  bool
	messages string // JSON for the "messages" field returned after the cursor
	lastID   int
	token    string        // expected X-Murmur-Key
	hold     bool          // block non-seed polls until the client goes away
	held     chan struct{} // receives once per held poll
	release  chan struct{} // closed to free held polls
	latest   int           // last_id for after=latest; 5 when zero
	fail     int           // when set, every poll gets this status
	polls    int           // requests served
	url      string        // the stub server's URL, set by setupWatch
}

func (s *watchStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.polls++
	if s.fail != 0 {
		w.WriteHeader(s.fail)
		fmt.Fprint(w, `{"error":"refused"}`)
		return
	}
	if r.Header.Get("X-Murmur-Key") != s.token || r.URL.Path != "/messages/poll" || r.URL.Query().Get("agent") != "me" {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if s.expired {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"watch_token_expired"}`)
		return
	}
	after := r.URL.Query().Get("after")
	s.afters = append(s.afters, after)
	if after == "latest" {
		latest := s.latest
		if latest == 0 {
			latest = 5
		}
		fmt.Fprintf(w, `{"messages":[],"last_id":%d}`, latest)
		return
	}
	if s.hold {
		s.mu.Unlock()
		s.held <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-s.release:
		case <-time.After(30 * time.Second):
		}
		s.mu.Lock()
	}
	// Like the bus, return nothing at or past the newest message.
	messages := s.messages
	if n, err := strconv.Atoi(after); err == nil && n >= s.lastID {
		messages = "[]"
	}
	fmt.Fprintf(w, `{"messages":%s,"last_id":%d}`, messages, s.lastID)
}

func newToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "wt-" + hex.EncodeToString(b)
}

// setupWatch serves stub and writes a token file pointing at it. run starts
// the watcher with extra environment entries and waits for it to exit.
func setupWatch(t *testing.T, stub *watchStub) (stateDir string, run func(env ...string) (string, int)) {
	return setupWatchAt(t, stub, "")
}

// setupWatchAt is setupWatch with the poll_url origin replaced by origin.
func setupWatchAt(t *testing.T, stub *watchStub, origin string) (stateDir string, run func(env ...string) (string, int)) {
	t.Helper()
	for _, name := range []string{"bash", "curl", "jq"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("requires %s", name)
		}
	}
	if stub.token == "" {
		stub.token = newToken(t)
	}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	stateDir = t.TempDir()
	if origin == "" {
		origin = srv.URL
	}
	tok, _ := json.Marshal(map[string]string{
		"token": stub.token, "agent": "me", "poll_url": origin + "/messages/poll", "expires_at": "2099-01-01T00:00:00Z",
	})
	if err := os.WriteFile(filepath.Join(stateDir, "murmur-watch-token"), tok, 0600); err != nil {
		t.Fatal(err)
	}
	run = func(env ...string) (string, int) {
		cmd := exec.Command(watchScript(), stateDir)
		cmd.Env = append(append(os.Environ(), "MURMUR_URL=", "MURMUR_WATCH_RETRY_SECONDS=0"), env...)
		var out bytes.Buffer
		cmd.Stdout = &out
		done := make(chan error, 1)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			code := 0
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			return out.String(), code
		case <-time.After(20 * time.Second):
			cmd.Process.Kill()
			t.Fatal("watcher did not exit")
			return "", -1
		}
	}
	stub.url = srv.URL
	return stateDir, run
}

func TestWatchDeliversOneMessage(t *testing.T) {
	stub := &watchStub{lastID: 7, messages: `[{"id":6,"sender":"me","message":"own"},{"id":7,"sender":"other","message":"hi"}]`}
	state, run := setupWatch(t, stub)
	out, code := run()
	if code != 0 {
		t.Fatalf("exit %d, output %q", code, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 {
		t.Fatalf("want one line, got %q", out)
	}
	var m struct {
		ID     int    `json:"id"`
		Sender string `json:"sender"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil || m.ID != 7 || m.Sender != "other" {
		t.Fatalf("wrong message %q (%v)", lines[0], err)
	}
	cursor, _ := os.ReadFile(filepath.Join(state, "murmur-last-id"))
	if strings.TrimSpace(string(cursor)) != "7" {
		t.Fatalf("cursor %q", cursor)
	}
	if stub.afters[0] != "latest" || stub.afters[1] != "5" {
		t.Fatalf("seeding polls: %v", stub.afters)
	}
}

func TestWatchSkipsOwnMessagesAndResumes(t *testing.T) {
	stub := &watchStub{lastID: 9, messages: `[{"id":9,"sender":"me","message":"own"}]`}
	state, run := setupWatch(t, stub)
	if err := os.WriteFile(filepath.Join(state, "murmur-last-id"), []byte("8\n"), 0600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(2500 * time.Millisecond)
		stub.mu.Lock()
		stub.lastID = 10
		stub.messages = `[{"id":10,"sender":"other","message":"later"}]`
		stub.mu.Unlock()
	}()
	out, code := run()
	if code != 0 || !strings.Contains(out, `"later"`) || strings.Contains(out, `"own"`) {
		t.Fatalf("exit %d, output %q", code, out)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.afters[0] != "8" {
		t.Fatalf("did not resume from saved cursor: %v", stub.afters)
	}
	for _, a := range stub.afters {
		if a == "latest" {
			t.Fatalf("reseeded despite saved cursor: %v", stub.afters)
		}
	}
	if stub.afters[1] != "9" {
		t.Fatalf("cursor did not advance past own message: %v", stub.afters)
	}
}

func TestWatchTokenExpired(t *testing.T) {
	for _, withCursor := range []bool{false, true} {
		stub := &watchStub{expired: true}
		state, run := setupWatch(t, stub)
		if withCursor {
			os.WriteFile(filepath.Join(state, "murmur-last-id"), []byte("3\n"), 0600)
		}
		out, code := run()
		if code != 3 || strings.TrimSpace(out) != "TOKEN_EXPIRED" {
			t.Fatalf("cursor=%v: exit %d, output %q", withCursor, code, out)
		}
	}
}

// descendantArgs returns the command lines of root and every process below it.
func descendantArgs(t *testing.T, root int) []string {
	t.Helper()
	out, err := exec.Command("ps", "-axww", "-o", "pid=,ppid=,args=").Output()
	if err != nil {
		t.Fatal(err)
	}
	args := map[int]string{}
	children := map[int][]int{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		args[pid] = strings.Join(f[2:], " ")
		children[ppid] = append(children[ppid], pid)
	}
	var found []string
	queue := []int{root}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if a, ok := args[pid]; ok {
			found = append(found, a)
		}
		queue = append(queue, children[pid]...)
	}
	return found
}

func TestWatchTokenNotInProcessArguments(t *testing.T) {
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("requires ps")
	}
	stub := &watchStub{messages: `[]`, hold: true, held: make(chan struct{}, 100), release: make(chan struct{})}
	state, _ := setupWatch(t, stub)
	cmd := exec.Command(watchScript(), state)
	cmd.Env = append(os.Environ(), "MURMUR_URL=")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(stub.release); cmd.Process.Kill(); cmd.Wait() })
	select {
	case <-stub.held: // curl is now blocked inside a long poll
	case <-time.After(10 * time.Second):
		t.Fatal("watcher never reached a long poll")
	}
	sawCurl := false
	for i := 0; i < 10; i++ {
		for _, a := range descendantArgs(t, cmd.Process.Pid) {
			if strings.Contains(a, "curl") {
				sawCurl = true
			}
			if strings.Contains(a, stub.token) {
				t.Fatalf("watch token appears in process arguments: %s", a)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !sawCurl {
		t.Fatal("never observed the watcher's curl process, so the check proves nothing")
	}
}

func TestSkillHasNoPositionalParameters(t *testing.T) {
	for _, path := range []string{"SKILL.md", "../../docs/codex-skill/murmur-connect/SKILL.md"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, bad := range []string{"$0", "$1", "${0", "${1"} {
				if strings.Contains(line, bad) {
					t.Errorf("%s line %d contains %s: %s", path, i+1, bad, line)
				}
			}
		}
	}
}

// watchScript is the script under test; WATCH_SCRIPT lets a reviewer point the
// test at a modified copy.
func watchScript() string {
	if p := os.Getenv("WATCH_SCRIPT"); p != "" {
		return p
	}
	return "./murmur-watch.sh"
}

func TestWatchSavesSeedCursor(t *testing.T) {
	stub := &watchStub{lastID: 5, messages: `[]`, hold: true, held: make(chan struct{}, 100), release: make(chan struct{})}
	state, run := setupWatch(t, stub)
	t.Cleanup(func() { close(stub.release) })

	// Seed, then stop the watcher during its first long poll, before any
	// message has arrived.
	cmd := exec.Command(watchScript(), state)
	cmd.Env = append(os.Environ(), "MURMUR_URL=")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stub.held:
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		t.Fatal("watcher never reached a long poll")
	}
	cmd.Process.Kill()
	cmd.Wait()
	cursor, _ := os.ReadFile(filepath.Join(state, "murmur-last-id"))
	if strings.TrimSpace(string(cursor)) != "5" {
		t.Fatalf("seed cursor not saved before any traffic: %q", cursor)
	}

	// A message arrives while no watcher runs. The restarted watcher must
	// resume from the saved seed and deliver it, not reseed past it.
	stub.mu.Lock()
	stub.hold = false
	stub.lastID, stub.latest = 6, 6
	stub.messages = `[{"id":6,"sender":"other","message":"while stopped"}]`
	stub.mu.Unlock()
	out, code := run()
	if code != 0 || !strings.Contains(out, `"while stopped"`) {
		t.Fatalf("exit %d, output %q", code, out)
	}
}

func TestWatchAuthFailed(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		for _, withCursor := range []bool{false, true} {
			stub := &watchStub{fail: status}
			state, run := setupWatch(t, stub)
			if withCursor {
				os.WriteFile(filepath.Join(state, "murmur-last-id"), []byte("3\n"), 0600)
			}
			out, code := run()
			want := fmt.Sprintf("WATCH_AUTH_FAILED %d", status)
			if code != 4 || strings.TrimSpace(out) != want {
				t.Fatalf("status %d, cursor=%v: exit %d, output %q", status, withCursor, code, out)
			}
			stub.mu.Lock()
			if stub.polls != 1 {
				t.Fatalf("status %d: watcher polled %d times before giving up, want 1", status, stub.polls)
			}
			stub.mu.Unlock()
		}
	}
}

func TestWatchUnreachable(t *testing.T) {
	// The bus answers with errors.
	stub := &watchStub{fail: http.StatusServiceUnavailable}
	_, run := setupWatch(t, stub)
	out, code := run()
	if code != 5 || strings.TrimSpace(out) != "WATCH_UNREACHABLE 503" {
		t.Fatalf("exit %d, output %q", code, out)
	}
	stub.mu.Lock()
	if stub.polls != 12 {
		t.Fatalf("watcher gave up after %d polls, want 12", stub.polls)
	}
	stub.mu.Unlock()

	// Nothing listens at all: curl fails, so the status is 000.
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	_, run = setupWatchAt(t, &watchStub{}, closedURL)
	out, code = run()
	if code != 5 || strings.TrimSpace(out) != "WATCH_UNREACHABLE 000" {
		t.Fatalf("closed port: exit %d, output %q", code, out)
	}
}

func TestWatchMurmurURLOverridesPollOrigin(t *testing.T) {
	// The bus reported an address this agent cannot reach.
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	stub := &watchStub{lastID: 7, messages: `[{"id":7,"sender":"other","message":"via override"}]`}
	_, run := setupWatchAt(t, stub, closedURL)
	out, code := run("MURMUR_URL=" + stub.url + "/")
	if code != 0 || !strings.Contains(out, `"via override"`) {
		t.Fatalf("exit %d, output %q", code, out)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.afters) == 0 || stub.afters[0] != "latest" {
		t.Fatalf("override polls: %v", stub.afters)
	}
}

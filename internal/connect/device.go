package connect

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strings"
	"time"
)

// machineCredential is the secret a machine holds after an operator approves
// it, with the prefix its agent names must start with.
type machineCredential struct {
	secret string
	prefix string
}

func readMachine(path string) (machineCredential, error) {
	stored, err := readKey(path)
	if err != nil {
		return machineCredential{}, err
	}
	secret, prefix, _ := strings.Cut(stored, " ")
	if secret == "" || !validPrefix(prefix) {
		return machineCredential{}, errors.New("invalid saved Murmur machine credential")
	}
	return machineCredential{secret: secret, prefix: prefix}, nil
}

func saveMachine(path string, m machineCredential) error {
	return saveKey(path, m.secret+" "+m.prefix)
}

// nameUnderPrefix matches the bus's rule: name starts with prefix, ignoring
// letter case, and has at least one character after it.
func nameUnderPrefix(name, prefix string) bool {
	return len(name) > len(prefix) && strings.EqualFold(name[:len(prefix)], prefix)
}

func validPrefix(prefix string) bool {
	for _, r := range prefix {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return len(prefix) < 128
}

// sanitizePrefix lowercases text, turns anything outside valid name
// characters into a hyphen, and drops leading characters that can't start a name.
func sanitizePrefix(text string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(text) {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			r = '-'
		}
		if r == '-' && strings.HasSuffix(out.String(), "-") {
			continue
		}
		out.WriteRune(r)
	}
	return strings.TrimLeft(out.String(), "-._")
}

func currentUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		name := u.Username
		if i := strings.LastIndexAny(name, `\`); i >= 0 {
			name = name[i+1:]
		}
		return name
	}
	return os.Getenv("USER")
}

func shortHostname() string {
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	return host
}

func defaultDescription() string {
	host, _ := os.Hostname()
	return currentUser() + "@" + host
}

// defaultPrefix is <user>-<short hostname>-, for example "sri-mbp-".
func defaultPrefix() string {
	name := sanitizePrefix(currentUser())
	if name == "" {
		name = "user"
	}
	prefix := name
	if host := sanitizePrefix(shortHostname()); host != "" {
		prefix += "-" + host
	}
	return strings.TrimRight(prefix, "-") + "-"
}

type deviceGrant struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// Replaced in tests.
var (
	deviceSleep = func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	openBrowser = func(target string) {
		var name string
		switch runtime.GOOS {
		case "darwin":
			name = "open"
		case "linux":
			if inContainer() || (os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "") {
				return
			}
			name = "xdg-open"
		default:
			return
		}
		if path, err := exec.LookPath(name); err == nil {
			_ = exec.Command(path, target).Start()
		}
	}
)

// deviceFlow asks the operator to approve this machine and waits for the
// answer. It follows RFC 8628: the client polls at the server's interval and
// backs off by five seconds on slow_down.
func deviceFlow(ctx context.Context, c *client, o options) (machineCredential, error) {
	var grant deviceGrant
	if err := c.bearer(ctx, http.MethodPost, "/device/code", "", map[string]string{
		"description": o.description, "prefix": o.prefix,
	}, &grant); err != nil {
		var status *statusError
		if errors.As(err, &status) && status.code == http.StatusTooManyRequests {
			return machineCredential{}, errors.New("the bus refused more approval requests from this address for now; wait a few minutes and run the command again")
		}
		return machineCredential{}, fmt.Errorf("request machine approval: %w", err)
	}
	if grant.DeviceCode == "" || grant.UserCode == "" || grant.VerificationURI == "" {
		return machineCredential{}, errors.New("the bus returned an incomplete device approval request")
	}
	target, err := url.Parse(grant.VerificationURI)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return machineCredential{}, errors.New("the bus returned an invalid approval URL")
	}
	fmt.Fprintf(os.Stderr, "Approve this machine at %s: code %s\n", grant.VerificationURI, grant.UserCode)
	openBrowser(grant.VerificationURI)

	interval := time.Duration(grant.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(grant.ExpiresIn) * time.Second)
	if grant.ExpiresIn <= 0 {
		deadline = time.Now().Add(10 * time.Minute)
	}
	for {
		if err := deviceSleep(ctx, interval); err != nil {
			return machineCredential{}, err
		}
		if time.Now().After(deadline) {
			return machineCredential{}, errors.New("the approval code expired; run the command again")
		}
		var granted struct {
			MachineSecret string `json:"machine_secret"`
			Prefix        string `json:"prefix"`
		}
		err := c.bearer(ctx, http.MethodPost, "/device/token", "", map[string]string{"device_code": grant.DeviceCode}, &granted)
		if err == nil {
			if granted.MachineSecret == "" || strings.ContainsAny(granted.MachineSecret, " \r\n") || !validPrefix(granted.Prefix) {
				return machineCredential{}, errors.New("the bus returned an invalid machine credential")
			}
			return machineCredential{secret: granted.MachineSecret, prefix: granted.Prefix}, nil
		}
		var status *statusError
		if !errors.As(err, &status) || status.code != http.StatusBadRequest {
			return machineCredential{}, fmt.Errorf("wait for machine approval: %w", err)
		}
		var answer struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal([]byte(status.message), &answer)
		switch answer.Error {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "expired_token":
			return machineCredential{}, errors.New("the approval code expired; run the command again")
		case "access_denied":
			return machineCredential{}, errors.New("the operator denied this machine")
		default:
			return machineCredential{}, fmt.Errorf("wait for machine approval: %w", err)
		}
	}
}

// claimWithMachine claims o.agent with this machine's credential and saves
// the new agent key at path. The caller holds the agent profile lock.
func claimWithMachine(ctx context.Context, c *client, o options, path string) (string, error) {
	credPath, err := machinePath(o.dir, c.base)
	if err != nil {
		return "", err
	}
	machine, err := readMachine(credPath)
	if errors.Is(err, os.ErrNotExist) {
		// Agents starting together on one machine share a single approval.
		unlock, lockErr := lockProfile(credPath + ".lock")
		if lockErr != nil {
			return "", lockErr
		}
		defer unlock()
		if machine, err = readMachine(credPath); errors.Is(err, os.ErrNotExist) {
			// Refuse before asking the operator, since an approval for this
			// prefix could never claim the name.
			if !nameUnderPrefix(o.agent, o.prefix) {
				return "", fmt.Errorf("agent name %q does not start with %q, the prefix this machine asks the operator to approve; choose a name starting with %s, or pass --prefix", o.agent, o.prefix, o.prefix)
			}
			if machine, err = deviceFlow(ctx, c, o); err != nil {
				return "", err
			}
			err = saveMachine(credPath, machine)
		}
	}
	if err != nil {
		return "", err
	}
	if !nameUnderPrefix(o.agent, machine.prefix) {
		return "", fmt.Errorf("agent name %q is outside this machine's prefix %q; choose a name starting with %s", o.agent, machine.prefix, machine.prefix)
	}

	// Keep the candidate across failures so a lost response is retried with
	// the same claim.
	pending := path + ".pending"
	key, err := readKey(pending)
	if errors.Is(err, os.ErrNotExist) {
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return "", err
		}
		key = "mmr_" + hex.EncodeToString(secret[:])
		err = saveKey(pending, key)
	}
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(key))
	var answer struct {
		Agent string `json:"agent"`
	}
	err = c.bearer(ctx, http.MethodPost, "/enroll", machine.secret, map[string]string{
		"agent": o.agent, "key_hash": hex.EncodeToString(digest[:]),
	}, &answer)
	var status *statusError
	if errors.As(err, &status) {
		switch status.code {
		case http.StatusForbidden:
			_ = os.Remove(pending)
			return "", fmt.Errorf("agent name %q is outside this machine's prefix %q; choose a name starting with %s", o.agent, machine.prefix, machine.prefix)
		case http.StatusConflict:
			_ = os.Remove(pending)
			return "", fmt.Errorf("agent name %q is already taken or reserved; choose another name or ask an administrator to enroll it", o.agent)
		case http.StatusUnauthorized:
			return "", fmt.Errorf("the bus rejected this machine's credential, which may have been revoked; delete %s to approve the machine again", credPath)
		}
	}
	if err != nil {
		return "", fmt.Errorf("claim agent name: %w", err)
	}
	if answer.Agent != o.agent {
		return "", errors.New("the bus enrolled a different agent")
	}
	if err := c.verify(ctx, o.agent, key); err != nil {
		return "", err
	}
	if err := saveKey(path, key); err != nil {
		return "", err
	}
	_ = os.Remove(pending)
	return key, nil
}

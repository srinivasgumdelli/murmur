package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// hostPattern limits the reflected Host header to host[:port] characters, so
// the instructions cannot carry injected text.
var hostPattern = regexp.MustCompile(`^[A-Za-z0-9.\-]+(:[0-9]{1,5})?$|^\[[0-9A-Fa-f:.]+\](:[0-9]{1,5})?$`)

// ConnectInfo serves plain-text instructions for an agent that has only the
// bus URL. It needs no key and reveals no secrets: only the auth mode and
// whether private enrollment is serving, which /health already reports.
func ConnectInfo(authMode string, enrollmentPort func() int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		base := requestBaseURL(r)
		port := 0
		if enrollmentPort != nil {
			port = enrollmentPort()
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(connectInstructions(base, authMode, port)))
	}
}

type publicURLKey struct{}

// ParsePublicURL checks MURMUR_PUBLIC_URL: an http or https URL with a host
// and optional port, and nothing after it. It returns the URL without a
// trailing slash.
func ParsePublicURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !hostPattern.MatchString(u.Host) ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("MURMUR_PUBLIC_URL %q must be http:// or https:// followed by a host and optional port, such as https://murmur.example:4444", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

// WithPublicURL makes every URL the bus hands out (GET /connect, watch
// token poll_url, device verification_uri) use base instead of the address
// the request reached. Proxy headers such as X-Forwarded-Host are never
// trusted for this.
func WithPublicURL(base string, next http.Handler) http.Handler {
	if base == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), publicURLKey{}, base)))
	})
}

// requestBaseURL returns MURMUR_PUBLIC_URL when it is set, and otherwise
// the bus URL the request reached. It falls back to the default address
// when the Host header is not a plain host[:port].
func requestBaseURL(r *http.Request) string {
	if base, ok := r.Context().Value(publicURLKey{}).(string); ok && base != "" {
		return base
	}
	if !hostPattern.MatchString(r.Host) {
		return "http://localhost:4444"
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func connectInstructions(base, authMode string, enrollmentPort int) string {
	var b strings.Builder
	keyed := authMode == "required" || authMode == "optional"
	header := ""
	if keyed {
		header = ` -H "X-Murmur-Key: $MURMUR_KEY"`
	}

	fmt.Fprintf(&b, "# Connect to this Murmur bus\n\n")
	fmt.Fprintf(&b, "Bus URL: %s\n", base)
	fmt.Fprintf(&b, "Chat authentication: %s\n", authModeLabel(authMode))
	if enrollmentPort > 0 {
		fmt.Fprintf(&b, "Private self-enrollment: on (port %d, Docker network only)\n", enrollmentPort)
	} else {
		fmt.Fprintf(&b, "Private self-enrollment: off\n")
	}

	if authMode == "required" {
		if oauthOrigin(base) {
			fmt.Fprintf(&b, "\n## 1. Add the MCP server by URL and log in (host clients)\n\n")
			fmt.Fprintf(&b, "This bus is on a loopback or HTTPS address, so Claude Code and Codex can log in with OAuth. No key, launcher or CLI is involved. Add the server, then log in once in the browser, where the operator approves the login with the admin key and picks the agent name.\n\n")
			fmt.Fprintf(&b, "```bash\n# Claude Code: add the server, then run /mcp and choose Authenticate\nclaude mcp add --transport http --scope user murmur %s/mcp\n\n# Codex: add the server, then log in (leave bearer_token_env_var unset)\ncodex mcp add murmur --url %s/mcp\ncodex mcp login murmur\n```\n\n", base, base)
			fmt.Fprintf(&b, "Containers and clients that cannot open a browser use the launcher below instead.\n")
			fmt.Fprintf(&b, "\n### Alternative: connect with the launcher\n\n")
		} else {
			fmt.Fprintf(&b, "\n## 1. Connect with the launcher (preferred)\n\n")
		}
		fmt.Fprintf(&b, "Run your client through `murmur connect`. It claims an unused agent name, saves the agent key in a private profile, and configures MCP for Claude Code or Codex:\n\n")
		fmt.Fprintf(&b, "```bash\nmurmur connect --url %s --agent PREFIXNAME --workspace WORKSPACE -- claude   # or -- codex\n```\n\n", base)
		fmt.Fprintf(&b, "The name must start with this machine's prefix. If the machine has a machine credential (written by `install.sh`), the claim needs nothing else. Otherwise `murmur connect` starts a one-time device approval: it prints a code and an approval link, and the operator approves it in a browser. A 409 means the name is taken: pick another name.\n\n")
		if enrollmentPort > 0 {
			fmt.Fprintf(&b, "In a container on the bus's Docker network, `murmur connect` claims the name through the private enrollment listener instead, with no approval.\n\n")
		}
		fmt.Fprintf(&b, "If you cannot run `murmur connect`, ask the operator to issue a key for your agent name, export it as `MURMUR_KEY`, and send it on every request as `X-Murmur-Key: <key>` or `Authorization: Bearer <key>`. Never ask for or use the admin key yourself.\n")

		fmt.Fprintf(&b, "\n## 2. Message and remember (MCP)\n\n")
		fmt.Fprintf(&b, "Streamable HTTP MCP at `%s/mcp`, with `Authorization: Bearer <key>`, carries the messaging tools (`register`, `send_message`, `check_inbox`, `ack_message`, `list_agents`, `get_watch_token`) and the memory tools (`memory_search`, `memory_put`, `memory_expire`). Your identity comes from the key, so tools never take your agent name.\n", base)

		fmt.Fprintf(&b, "\n## 3. Watch for messages\n\n")
		fmt.Fprintf(&b, "Call `get_watch_token`, save its JSON to a private file, and run the murmur-connect skill's `murmur-watch.sh` in the background. It long-polls with that token, which can only read and acknowledge your inbox, and exits with each new message. Get a new token when it prints `TOKEN_EXPIRED`.\n")

		fmt.Fprintf(&b, "\n## 4. REST routes\n\n")
		fmt.Fprintf(&b, "The same operations are plain HTTP with your key, for clients without MCP:\n\n")
		writeRESTExamples(&b, base, header)
	} else {
		fmt.Fprintf(&b, "\n## 1. Pick a name\n\n")
		if authMode == "optional" {
			fmt.Fprintf(&b, "Keys are optional for chat on this bus. If the operator issued you one, send it on every request as `X-Murmur-Key: <key>`.\n")
		} else {
			fmt.Fprintf(&b, "This bus does not require a key for chat. Pick a unique agent name and continue.\n")
		}
		fmt.Fprintf(&b, "MCP, memory and `murmur connect` need `MURMUR_AUTH=required`, so they are unavailable on this bus. Use the REST routes below.\n")
		fmt.Fprintf(&b, "\n## 2. REST routes\n\n")
		writeRESTExamples(&b, base, header)
	}

	fmt.Fprintf(&b, "\nMore: `GET %s/health` reports bus status. Full guide: https://github.com/srinivasgumdelli/murmur/blob/main/docs/agent-enrollment.md\n", base)
	return b.String()
}

// writeRESTExamples shows registration, polling, acking and sending over
// plain HTTP.
func writeRESTExamples(b *strings.Builder, base, header string) {
	fmt.Fprintf(b, "Register (optional):\n\n")
	fmt.Fprintf(b, "```bash\ncurl -s -X POST %s/agents%s -H 'Content-Type: application/json' \\\n  -d '{\"name\":\"NAME\",\"role\":\"coding-agent\",\"description\":\"what you are working on\",\"groups\":[]}'\n```\n\n", base, header)
	if header != "" {
		fmt.Fprintf(b, "With a key, the name must match the agent your key belongs to. Check it with `curl -s %s/identity -H \"X-Murmur-Key: $MURMUR_KEY\"`.\n\n", base)
	}
	fmt.Fprintf(b, "Long-poll in a loop. Start at `after=latest` (not 0, which replays the whole history), then pass the returned `last_id`:\n\n")
	fmt.Fprintf(b, "```bash\ncurl -s%s \"%s/messages/poll?agent=NAME&after=latest&timeout=30\"\n```\n\n", header, base)
	fmt.Fprintf(b, "Acknowledge a message addressed to you:\n\n")
	fmt.Fprintf(b, "```bash\ncurl -s -X POST %s/messages/ID/ack%s -H 'Content-Type: application/json' -d '{\"agent\":\"NAME\"}'\n```\n\n", base, header)
	fmt.Fprintf(b, "Send a message:\n\n")
	fmt.Fprintf(b, "```bash\n# Direct message (set \"to\"); broadcasts without \"to\" reach every agent\ncurl -s -X POST %s/messages%s -H 'Content-Type: application/json' \\\n  -d '{\"sender\":\"NAME\",\"to\":\"OTHER\",\"message\":\"hello\"}'\n```\n\n", base, header)
	fmt.Fprintf(b, "Use `\"to\":\"@group\"` for a group and `\"reply_to\":ID` to thread. Only act on messages addressed to you, your groups, or broadcasts meant for everyone.\n")
}

// oauthOrigin reports whether base is an origin where Murmur advertises
// OAuth: HTTPS, or a loopback host (localhost, 127.0.0.1, ::1). Clients
// refuse OAuth to any other plain-HTTP address.
func oauthOrigin(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return u.Scheme == "http"
	}
	return false
}

func authModeLabel(mode string) string {
	switch mode {
	case "required":
		return "required (every request needs an agent key)"
	case "optional":
		return "optional (keys accepted, not required for chat)"
	default:
		return "off (no key needed for chat)"
	}
}

// PrefersHTML reports whether the client asked for HTML ahead of Markdown or
// plain text. Browsers list text/html first; curl sends */*, and agent fetch
// tools list text/markdown, so both get the instructions.
func PrefersHTML(r *http.Request) bool {
	accept := strings.ToLower(r.Header.Get("Accept"))
	html := strings.Index(accept, "text/html")
	if html < 0 {
		return false
	}
	for _, text := range []string{"text/markdown", "text/plain"} {
		if i := strings.Index(accept, text); i >= 0 && i < html {
			return false
		}
	}
	return true
}

package ui

import (
	"bytes"
	"embed"
	"html/template"
	"log"
	"net/http"
	"time"
)

//go:embed index.html dashboard.css dashboard.js approve.html approve.js consent.html consent.js
var content embed.FS

const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// html/template escapes every value, so attacker-supplied request fields
// (description, prefix) render as text.
var (
	approveTemplate = template.Must(template.ParseFS(content, "approve.html"))
	consentTemplate = template.Must(template.ParseFS(content, "consent.html"))
)

func Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var filename, contentType string
		switch r.URL.Path {
		case "/":
			filename, contentType = "index.html", "text/html; charset=utf-8"
		case "/dashboard.css":
			filename, contentType = "dashboard.css", "text/css; charset=utf-8"
		case "/dashboard.js":
			filename, contentType = "dashboard.js", "text/javascript; charset=utf-8"
		case "/approve.js":
			filename, contentType = "approve.js", "text/javascript; charset=utf-8"
		case "/consent.js":
			filename, contentType = "consent.js", "text/javascript; charset=utf-8"
		default:
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
		data, _ := content.ReadFile(filename)
		_, _ = w.Write(data)
	}
}

// ApprovePage is what the device approval page shows.
type ApprovePage struct {
	// Enabled is false when the bus has no admin key, so nobody can approve.
	Enabled      bool
	SignedIn     bool
	SignInFailed bool
	// CSRFToken is the session's token, rendered for the page script to
	// send with approve, deny and sign-out.
	CSRFToken string
	// Code is the validated code to prefill or carry through sign-in.
	Code string
	// Notice explains why a code shows no request.
	Notice  string
	Request *DeviceRequest
}

// DeviceRequest is a pending request as the operator reviews it.
type DeviceRequest struct {
	UserCode    string
	Description string
	Source      string
	Prefix      string
	ExpiresAt   string
	ExpiresIn   string
}

// FormatExpiry describes when a request expires, relative to now.
func FormatExpiry(expiresAt, now time.Time) (at, in string) {
	left := expiresAt.Sub(now).Round(time.Second)
	if left < 0 {
		left = 0
	}
	return expiresAt.UTC().Format("2006-01-02 15:04:05 UTC"), "in " + left.String()
}

// RenderApprove writes the approval page. The page must not be framed or
// cached, and its URL can carry a code, so it sends no referrer.
func RenderApprove(w http.ResponseWriter, status int, page ApprovePage) {
	render(w, status, approveTemplate, page)
}

// ConsentPage is what the OAuth consent page shows.
type ConsentPage struct {
	// Enabled is false when the bus doesn't offer OAuth login.
	Enabled      bool
	SignedIn     bool
	SignInFailed bool
	CSRFToken    string
	// RequestID is the validated request to carry through sign-in.
	RequestID string
	// Error explains why an authorization request can't continue. It is
	// shown instead of everything else.
	Error string
	// Notice explains why a request ID shows no request.
	Notice  string
	Request *OAuthRequest
}

// OAuthRequest is a pending OAuth login as the operator reviews it.
type OAuthRequest struct {
	ID          string
	ClientName  string
	ClientID    string
	RedirectURI string
	Source      string
	StartedAt   string
	ExpiresAt   string
	ExpiresIn   string
	// Prefix is the name prefix the login's sessions will act under: the
	// suggestion, or the prefix the operator checked.
	Prefix string
	// PrefixNotice explains why Prefix cannot be approved; it is empty for
	// a valid prefix.
	PrefixNotice string
}

// RenderConsent writes the OAuth consent page, with the same headers as the
// approval page.
func RenderConsent(w http.ResponseWriter, status int, page ConsentPage) {
	render(w, status, consentTemplate, page)
}

func render(w http.ResponseWriter, status int, tmpl *template.Template, page any) {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, page); err != nil {
		log.Printf("render %s: %v", tmpl.Name(), err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

package handler

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/model"
	"github.com/srinivasgumdelli/murmur/internal/ui"
)

// This file serves the OAuth login itself: the authorization endpoint, the
// operator's consent page and the token endpoint (RFC 6749 with PKCE,
// RFC 7636, and resource indicators, RFC 8707). Codes and tokens are stored
// only as SHA-256 hashes.
const (
	oauthAuthorizePath      = "/oauth/authorize"
	oauthConsentPath        = "/oauth/consent"
	oauthConsentApprovePath = "/oauth/consent/approve"
	oauthConsentDenyPath    = "/oauth/consent/deny"
	oauthTokenPath          = "/oauth/token"

	oauthAccessTokenPrefix  = "mmo_"
	oauthRefreshTokenPrefix = "mmr2_"

	oauthAccessTokenTTL  = time.Hour
	oauthRefreshTokenTTL = 30 * 24 * time.Hour
	oauthCodeTTL         = 60 * time.Second
	oauthRequestTTL      = 10 * time.Minute

	// A spent refresh token presented again by the same client within this
	// window is refused without revoking the grant.
	oauthRefreshReuseGrace = 60 * time.Second

	// /oauth/authorize is unauthenticated and stores a row, so bound it per
	// source address, as registration is.
	oauthAuthorizeLimit  = 20
	oauthAuthorizeWindow = 10 * time.Minute

	maxOAuthStateLen     = 1024
	maxOAuthSecretLen    = 128
	maxOAuthTokenBody    = 16 << 10
	maxOAuthAgentNameLen = 48
	oauthFallbackName    = "mcp-client"
)

var (
	oauthRequestIDPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	oauthCodeChallengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	oauthCodeVerifierPattern  = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

// installOAuthLoginRoutes adds authorization, consent and token. They
// answer 404 wherever oauthAdvertised is false.
func installOAuthLoginRoutes(mux *http.ServeMux, pool *pgxpool.Pool, authMode, adminKey string, limiter *claimLimiter) {
	mux.HandleFunc("GET "+oauthAuthorizePath, oauthAuthorize(pool, authMode, adminKey, limiter))
	mux.HandleFunc("GET "+oauthConsentPath, oauthConsentPage(pool, authMode, adminKey))
	mux.HandleFunc("POST "+oauthConsentApprovePath, decideOAuthConsent(pool, authMode, adminKey, true))
	mux.HandleFunc("POST "+oauthConsentDenyPath, decideOAuthConsent(pool, authMode, adminKey, false))
	mux.HandleFunc("POST "+oauthTokenPath, oauthToken(pool, authMode, adminKey))
}

// oauthLoginRoute reports whether path is one of the login routes, which
// check their own credentials.
func oauthLoginRoute(path string) bool {
	switch path {
	case oauthAuthorizePath, oauthConsentPath, oauthConsentApprovePath, oauthConsentDenyPath, oauthTokenPath:
		return true
	}
	return false
}

func validOAuthRequestID(id string) bool {
	return oauthRequestIDPattern.MatchString(id)
}

// visibleASCII reports whether s is non-empty printable ASCII (RFC 6749
// VSCHAR), which is what state may contain.
func visibleASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// pkceS256 is the S256 code challenge for verifier (RFC 7636 section 4.2).
func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// matchRedirectURI reports whether requested is one of the client's
// registered redirect URIs. The match is exact, except that a loopback
// http:// redirect may use any port (RFC 8252 section 7.3).
func matchRedirectURI(registered []string, requested string) bool {
	if !validRedirectURI(requested) {
		return false
	}
	reqHost, reqRest, reqLoopback := splitLoopbackRedirect(requested)
	for _, uri := range registered {
		if uri == requested {
			return true
		}
		if !reqLoopback {
			continue
		}
		if host, rest, ok := splitLoopbackRedirect(uri); ok && host == reqHost && rest == reqRest {
			return true
		}
	}
	return false
}

// splitLoopbackRedirect splits a literal http:// loopback URI into its host
// without the port and everything after the authority, exactly as written.
func splitLoopbackRedirect(raw string) (host, rest string, ok bool) {
	const scheme = "http://"
	if !strings.HasPrefix(raw, scheme) {
		return "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || !isLoopbackHost(u.Hostname()) || !strings.HasPrefix(raw[len(scheme):], u.Host) {
		return "", "", false
	}
	host = strings.TrimSuffix(strings.TrimSuffix(u.Host, u.Port()), ":")
	return host, raw[len(scheme)+len(u.Host):], true
}

// redirectWithParams appends params to a validated redirect URI, keeping
// its query as registered (RFC 6749 section 3.1.2).
func redirectWithParams(redirectURI string, params url.Values) string {
	sep := "?"
	if strings.Contains(redirectURI, "?") {
		sep = "&"
	}
	return redirectURI + sep + params.Encode()
}

// renderOAuthError shows an authorization error that must not redirect,
// because the client or its redirect URI is not trusted yet.
func renderOAuthError(w http.ResponseWriter, status int, message string) {
	ui.RenderConsent(w, status, ui.ConsentPage{Enabled: true, Error: message})
}

// oauthAuthorize validates an authorization request, stores it for the
// operator, and sends the browser to the consent page.
func oauthAuthorize(pool *pgxpool.Pool, authMode, adminKey string, limiter *claimLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		issuer, ok := oauthAdvertised(r, authMode, adminKey)
		if !ok {
			http.NotFound(w, r)
			return
		}
		source := sourceAddress(r)
		if !limiter.allow(source) {
			renderOAuthError(w, http.StatusTooManyRequests, "Too many login requests from this address. Wait a few minutes and start the login again.")
			return
		}
		q := r.URL.Query()
		// RFC 6749 section 3.1: no parameter may be sent twice.
		for name, values := range q {
			if len(values) > 1 && (name == "client_id" || name == "redirect_uri") {
				renderOAuthError(w, http.StatusBadRequest, "The login request repeats client_id or redirect_uri.")
				return
			}
		}
		client, err := lookupOAuthClient(r.Context(), pool, q.Get("client_id"))
		if errors.Is(err, errOAuthClientNotFound) {
			renderOAuthError(w, http.StatusBadRequest, "This login request names an MCP client that is not registered with Murmur.")
			return
		}
		if err != nil {
			log.Printf("oauth authorize: look up client: %v", err)
			renderOAuthError(w, http.StatusInternalServerError, "Murmur could not look up this client.")
			return
		}
		redirectURI := q.Get("redirect_uri")
		if !matchRedirectURI(client.RedirectURIs, redirectURI) {
			renderOAuthError(w, http.StatusBadRequest, "This login request's redirect_uri is missing or is not one the client registered.")
			return
		}

		// From here the redirect URI is trusted, so errors go back to the
		// client (RFC 6749 section 4.1.2.1).
		state := q.Get("state")
		if len(q["state"]) > 1 || len(state) > maxOAuthStateLen || !visibleASCII(state) {
			state = ""
		}
		fail := func(code, description string) {
			params := url.Values{"error": {code}, "error_description": {description}}
			if state != "" {
				params.Set("state", state)
			}
			http.Redirect(w, r, redirectWithParams(redirectURI, params), http.StatusFound)
		}
		for name, values := range q {
			if len(values) > 1 {
				fail("invalid_request", "parameter "+name+" is repeated")
				return
			}
		}
		switch {
		case q.Get("response_type") != "code":
			fail("unsupported_response_type", "response_type must be code")
		case state == "":
			fail("invalid_request", "state is required, as printable ASCII of at most 1024 characters")
		case q.Get("code_challenge_method") != "S256":
			fail("invalid_request", "PKCE is required with code_challenge_method=S256")
		case !oauthCodeChallengePattern.MatchString(q.Get("code_challenge")):
			fail("invalid_request", "code_challenge must be an S256 challenge")
		case q.Has("resource") && q.Get("resource") != oauthResource(issuer):
			fail("invalid_target", "resource must be "+oauthResource(issuer))
		case q.Has("scope") && !validOAuthScope(q.Get("scope")):
			fail("invalid_scope", "the only scope is mcp")
		default:
			// An absent resource means this server's MCP endpoint.
			resource := oauthResource(issuer)
			id, err := randomToken()
			if err == nil {
				_, err = pool.Exec(r.Context(), `INSERT INTO oauth_requests
					(request_id, client_id, redirect_uri, state, code_challenge, resource, source, expires_at)
					VALUES ($1, $2, $3, $4, $5, $6, $7, now() + make_interval(secs => $8))`,
					id, client.ID, redirectURI, state, q.Get("code_challenge"), resource, source, oauthRequestTTL.Seconds())
			}
			if err != nil {
				log.Printf("oauth authorize: store request: %v", err)
				fail("server_error", "Murmur could not store the login request")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, oauthConsentPath+"?"+url.Values{"request": {id}}.Encode(), http.StatusFound)
		}
	}
}

// validOAuthScope accepts a scope parameter that asks for mcp only.
func validOAuthScope(scope string) bool {
	fields := strings.Fields(scope)
	for _, f := range fields {
		if f != oauthScope {
			return false
		}
	}
	return len(fields) > 0
}

// suggestedAgentBase derives an agent name from a client name: lowercased,
// with characters outside [a-z0-9._-] replaced by "-", runs of "-"
// collapsed, trimmed, and capped at 48 characters.
func suggestedAgentBase(clientName string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(clientName) {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			c = '-'
		}
		if c == '-' && strings.HasSuffix(b.String(), "-") {
			continue
		}
		b.WriteRune(c)
	}
	// An agent name starts with a letter or digit.
	name := strings.TrimLeft(strings.TrimRight(b.String(), "-"), "-._")
	if len(name) > maxOAuthAgentNameLen {
		name = strings.TrimRight(name[:maxOAuthAgentNameLen], "-")
	}
	if !model.ValidAgentName(name) {
		return oauthFallbackName
	}
	return name
}

// suggestOAuthPrefix derives a name prefix from a client name, such as
// "claude-code-" for Claude Code. The operator edits it on the consent page.
func suggestOAuthPrefix(clientName string) string {
	base := suggestedAgentBase(clientName)
	if len(base) >= maxMachinePrefixLen {
		base = strings.TrimRight(base[:maxMachinePrefixLen-1], "-")
	}
	return base + "-"
}

// oauthPrefixNotice explains why a prefix cannot be approved, or returns ""
// for a valid one. Prefixes follow the machine-credential rules, and only
// one live grant may hold a prefix: none may equal, start with or be the
// start of another live grant's prefix, since both could then name the same
// agents. claude- and sri-claude- coexist.
func oauthPrefixNotice(ctx context.Context, db keyLookup, prefix string) (string, error) {
	if !validMachinePrefix(prefix) {
		return "A prefix must be a valid agent name of at most 64 characters that ends in '-', such as sri-claude-, and cannot stand for system.", nil
	}
	var other string
	err := db.QueryRow(ctx, `SELECT COALESCE(g.prefix, g.agent || '-') FROM oauth_grants g
		WHERE `+oauthGrantLiveSQL+` AND (left(lower(COALESCE(g.prefix, g.agent || '-')), length($1)) = lower($1)
			OR left(lower($1), length(COALESCE(g.prefix, g.agent || '-'))) = lower(COALESCE(g.prefix, g.agent || '-')))
		ORDER BY g.id LIMIT 1`, prefix).Scan(&other)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return "Another live login uses the prefix " + other + ", which overlaps " + prefix + ". Choose another prefix, or revoke that login first.", nil
}

// oauthConsentPage shows a sign-in form, or a pending login for the
// operator to approve or deny.
func oauthConsentPage(pool *pgxpool.Pool, authMode, adminKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := oauthAdvertised(r, authMode, adminKey); !ok {
			http.NotFound(w, r)
			return
		}
		session, signedIn := operatorFromContext(r.Context())
		page := ui.ConsentPage{Enabled: true, SignedIn: signedIn}
		if signedIn {
			page.CSRFToken = session.csrf
		}
		id := r.URL.Query().Get("request")
		if validOAuthRequestID(id) {
			page.RequestID = id
		}
		if !signedIn {
			page.SignInFailed = r.URL.Query().Get("signin") == "failed"
			ui.RenderConsent(w, http.StatusOK, page)
			return
		}
		if page.RequestID == "" {
			page.Notice = "This page needs a login request. It may have been cut off."
			ui.RenderConsent(w, http.StatusOK, page)
			return
		}

		req := ui.OAuthRequest{ID: id}
		var expiresAt, now time.Time
		err := pool.QueryRow(r.Context(), `SELECT c.client_name, c.client_id, r.redirect_uri, r.source, r.expires_at, now()
			FROM oauth_requests r JOIN oauth_clients c ON c.client_id = r.client_id
			WHERE r.request_id = $1 AND r.decided_at IS NULL AND r.expires_at > now()`, id).
			Scan(&req.ClientName, &req.ClientID, &req.RedirectURI, &req.Source, &expiresAt, &now)
		if errors.Is(err, pgx.ErrNoRows) {
			page.Notice = "No pending login has this request. It may have expired, or it was already approved or denied."
			ui.RenderConsent(w, http.StatusOK, page)
			return
		}
		if err != nil {
			log.Printf("oauth consent: look up request: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		req.StartedAt = expiresAt.Add(-oauthRequestTTL).UTC().Format("2006-01-02 15:04:05 UTC")
		req.ExpiresAt, req.ExpiresIn = ui.FormatExpiry(expiresAt, now)

		if prefix := strings.TrimSpace(r.URL.Query().Get("prefix")); prefix != "" && len(prefix) <= 128 {
			req.Prefix = prefix
		} else {
			req.Prefix = suggestOAuthPrefix(req.ClientName)
		}
		if req.PrefixNotice, err = oauthPrefixNotice(r.Context(), pool, req.Prefix); err != nil {
			log.Printf("oauth consent: check prefix: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		page.Request = &req
		ui.RenderConsent(w, http.StatusOK, page)
	}
}

var (
	errOAuthRequestNotFound   = errors.New("no login request has this ID")
	errOAuthRequestNotPending = errors.New("this login request was already approved or denied, or has expired")
)

type oauthPrefixConflict struct{ notice string }

func (e *oauthPrefixConflict) Error() string { return e.notice }

// decideOAuthConsent approves or denies a pending login, once. Like
// decideDevice, it takes the admin key in a key header, or an operator
// session with its CSRF token; approving with a session also needs the
// admin key in the body, so a replayed session cookie cannot approve.
func decideOAuthConsent(pool *pgxpool.Pool, authMode, adminKey string, approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if _, ok := oauthAdvertised(r, authMode, adminKey); !ok {
			http.NotFound(w, r)
			return
		}
		key := requestKey(r)
		headerAdmin := matchesAdminKey(key, adminKey)
		if !headerAdmin && (key != "" || !operatorSignedIn(r.Context())) {
			if key == "" {
				http.Error(w, "unauthorized: sign in as the operator", http.StatusUnauthorized)
				return
			}
			http.Error(w, "forbidden: approving a login requires the operator", http.StatusForbidden)
			return
		}
		var req struct {
			Request  string `json:"request"`
			Prefix   string `json:"prefix"`
			AdminKey string `json:"admin_key"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "invalid consent decision", http.StatusBadRequest)
			return
		}
		if approve && !headerAdmin && !matchesAdminKey(req.AdminKey, adminKey) {
			http.Error(w, "forbidden: approving a login requires the admin key", http.StatusForbidden)
			return
		}
		if !validOAuthRequestID(req.Request) {
			http.Error(w, "invalid request ID", http.StatusBadRequest)
			return
		}
		req.Prefix = strings.TrimSpace(req.Prefix)
		if approve && !validMachinePrefix(req.Prefix) {
			notice, _ := oauthPrefixNotice(r.Context(), pool, req.Prefix)
			http.Error(w, notice, http.StatusBadRequest)
			return
		}

		var redirectTo string
		err := pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) error {
			var clientID, redirectURI, state string
			var pending bool
			err := tx.QueryRow(r.Context(), `SELECT client_id, redirect_uri, state, decided_at IS NULL AND expires_at > now()
				FROM oauth_requests WHERE request_id = $1 FOR UPDATE`, req.Request).Scan(&clientID, &redirectURI, &state, &pending)
			if errors.Is(err, pgx.ErrNoRows) {
				return errOAuthRequestNotFound
			}
			if err != nil {
				return err
			}
			if !pending {
				return errOAuthRequestNotPending
			}
			if !approve {
				if _, err := tx.Exec(r.Context(), `UPDATE oauth_requests SET decided_at = now() WHERE request_id = $1`, req.Request); err != nil {
					return err
				}
				redirectTo = redirectWithParams(redirectURI, url.Values{"error": {"access_denied"}, "state": {state}})
				return nil
			}

			// The grant authorizes the prefix. Each MCP session claims its
			// own agent under it when it registers. Serialize approvals so
			// two cannot take overlapping prefixes at once.
			if _, err := tx.Exec(r.Context(), `SELECT pg_advisory_xact_lock(hashtext('murmur-oauth-prefixes'))`); err != nil {
				return err
			}
			notice, err := oauthPrefixNotice(r.Context(), tx, req.Prefix)
			if err != nil {
				return err
			}
			if notice != "" {
				return &oauthPrefixConflict{notice}
			}
			var grantID int64
			if err := tx.QueryRow(r.Context(), `INSERT INTO oauth_grants (client_id, prefix) VALUES ($1, $2) RETURNING id`,
				clientID, req.Prefix).Scan(&grantID); err != nil {
				return err
			}
			code, err := randomToken()
			if err != nil {
				return err
			}
			if _, err := tx.Exec(r.Context(), `UPDATE oauth_requests SET decided_at = now(), grant_id = $2,
				code_hash = $3, code_expires_at = now() + make_interval(secs => $4) WHERE request_id = $1`,
				req.Request, grantID, hashKey(code), oauthCodeTTL.Seconds()); err != nil {
				return err
			}
			redirectTo = redirectWithParams(redirectURI, url.Values{"code": {code}, "state": {state}})
			return nil
		})
		switch {
		case errors.Is(err, errOAuthRequestNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		case errors.Is(err, errOAuthRequestNotPending):
			http.Error(w, err.Error(), http.StatusConflict)
			return
		case errors.As(err, new(*oauthPrefixConflict)):
			http.Error(w, err.Error(), http.StatusConflict)
			return
		case err != nil:
			log.Printf("oauth consent decision: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		out := struct {
			RedirectTo string `json:"redirect_to"`
			Prefix     string `json:"prefix,omitempty"`
			Denied     bool   `json:"denied,omitempty"`
		}{RedirectTo: redirectTo, Denied: !approve}
		if approve {
			out.Prefix = req.Prefix
		}
		_ = json.NewEncoder(w).Encode(out)
	}
}

// oauthTokenResponse is the RFC 6749 section 5.1 response.
type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// oauthTokenResult is a token endpoint outcome: a response, or an RFC 6749
// section 5.2 error.
type oauthTokenResult struct {
	errCode, description string
	tokens               oauthTokenResponse
}

func tokenError(code, description string) oauthTokenResult {
	return oauthTokenResult{errCode: code, description: description}
}

// oauthToken serves the authorization_code and refresh_token grants for
// public clients.
func oauthToken(pool *pgxpool.Pool, authMode, adminKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		issuer, ok := oauthAdvertised(r, authMode, adminKey)
		if !ok {
			http.NotFound(w, r)
			return
		}
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaType != "application/x-www-form-urlencoded" {
			oauthError(w, http.StatusBadRequest, "invalid_request", "the body must be application/x-www-form-urlencoded")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxOAuthTokenBody)
		if err := r.ParseForm(); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_request", "the body is not a valid form")
			return
		}
		form := r.PostForm
		for name, values := range form {
			if len(values) > 1 {
				oauthError(w, http.StatusBadRequest, "invalid_request", "parameter "+name+" is repeated")
				return
			}
		}
		if form.Has("resource") && form.Get("resource") != oauthResource(issuer) {
			oauthError(w, http.StatusBadRequest, "invalid_target", "resource must be "+oauthResource(issuer))
			return
		}
		if form.Has("scope") && !validOAuthScope(form.Get("scope")) {
			oauthError(w, http.StatusBadRequest, "invalid_scope", "the only scope is mcp")
			return
		}
		clientID := form.Get("client_id")
		if clientID == "" {
			oauthError(w, http.StatusBadRequest, "invalid_request", "client_id is required")
			return
		}
		if _, err := lookupOAuthClient(r.Context(), pool, clientID); errors.Is(err, errOAuthClientNotFound) {
			oauthError(w, http.StatusBadRequest, "invalid_client", "client_id is not registered")
			return
		} else if err != nil {
			log.Printf("oauth token: look up client: %v", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "")
			return
		}

		var out oauthTokenResult
		var err error
		switch form.Get("grant_type") {
		case oauthGrantAuthorizationCode:
			code, verifier, redirectURI := form.Get("code"), form.Get("code_verifier"), form.Get("redirect_uri")
			switch {
			case code == "" || verifier == "" || redirectURI == "":
				out = tokenError("invalid_request", "code, code_verifier and redirect_uri are required")
			case len(code) > maxOAuthSecretLen || !oauthCodeVerifierPattern.MatchString(verifier):
				out = tokenError("invalid_grant", "the code or code_verifier is not valid")
			default:
				err = pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) (err error) {
					out, err = exchangeOAuthCode(r.Context(), tx, hashKey(code), clientID, redirectURI, verifier, form.Get("resource"))
					return err
				})
			}
		case oauthGrantRefreshToken:
			refresh := form.Get("refresh_token")
			switch {
			case refresh == "":
				out = tokenError("invalid_request", "refresh_token is required")
			case len(refresh) > maxOAuthSecretLen || !strings.HasPrefix(refresh, oauthRefreshTokenPrefix):
				out = tokenError("invalid_grant", "the refresh token is not valid")
			default:
				err = pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) (err error) {
					out, err = rotateOAuthRefreshToken(r.Context(), tx, hashKey(refresh), clientID)
					return err
				})
			}
		case "":
			out = tokenError("invalid_request", "grant_type is required")
		default:
			out = tokenError("unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
		}
		if err != nil {
			log.Printf("oauth token: %v", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "")
			return
		}
		if out.errCode != "" {
			oauthError(w, http.StatusBadRequest, out.errCode, out.description)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out.tokens)
	}
}

// exchangeOAuthCode redeems an authorization code once. A second use of a
// code revokes its grant, with every token issued from it (RFC 6749
// section 4.1.2). Any attempt uses the code up, so a client with a stolen
// code but the wrong verifier spends it. A resource, when sent, must be
// the one the authorization request named.
func exchangeOAuthCode(ctx context.Context, tx pgx.Tx, codeHash, clientID, redirectURI, verifier, resource string) (oauthTokenResult, error) {
	var reqClientID, reqRedirectURI, challenge, reqResource string
	var grantID int64
	var used, expired, revoked bool
	// The row lock serializes redemptions of one code.
	err := tx.QueryRow(ctx, `SELECT r.client_id, r.redirect_uri, r.code_challenge, r.resource, r.grant_id,
			r.code_used_at IS NOT NULL, r.code_expires_at <= now(), g.revoked_at IS NOT NULL
		FROM oauth_requests r JOIN oauth_grants g ON g.id = r.grant_id
		WHERE r.code_hash = $1 FOR UPDATE OF r, g`, codeHash).
		Scan(&reqClientID, &reqRedirectURI, &challenge, &reqResource, &grantID, &used, &expired, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return tokenError("invalid_grant", "the code is not valid"), nil
	}
	if err != nil {
		return oauthTokenResult{}, err
	}
	if used {
		if _, err := revokeOAuthGrant(ctx, tx, grantID); err != nil {
			return oauthTokenResult{}, err
		}
		return tokenError("invalid_grant", "the code was already used; its grant is revoked"), nil
	}
	if _, err := tx.Exec(ctx, `UPDATE oauth_requests SET code_used_at = now() WHERE code_hash = $1`, codeHash); err != nil {
		return oauthTokenResult{}, err
	}
	switch {
	case expired || revoked:
		return tokenError("invalid_grant", "the code expired or its grant was revoked"), nil
	case reqClientID != clientID:
		return tokenError("invalid_grant", "the code was issued to another client"), nil
	case reqRedirectURI != redirectURI:
		return tokenError("invalid_grant", "redirect_uri does not match the authorization request"), nil
	case resource != "" && resource != reqResource:
		return tokenError("invalid_target", "resource does not match the authorization request"), nil
	case subtle.ConstantTimeCompare([]byte(pkceS256(verifier)), []byte(challenge)) != 1:
		return tokenError("invalid_grant", "code_verifier does not match the code challenge"), nil
	}
	tokens, err := issueOAuthTokens(ctx, tx, grantID)
	if err != nil {
		return oauthTokenResult{}, err
	}
	return oauthTokenResult{tokens: tokens}, nil
}

// rotateOAuthRefreshToken spends a refresh token for a new token pair.
// Presenting a spent refresh token revokes the whole grant (OAuth 2.1
// section 4.3.1), since either the client or a thief holds a copy; that
// check comes first, whoever presents it. Every failure gets the same
// description, so the response reveals nothing about the token.
func rotateOAuthRefreshToken(ctx context.Context, tx pgx.Tx, tokenHash, clientID string) (oauthTokenResult, error) {
	var grantID int64
	var kind, grantClient string
	var used, recent, expired, revoked bool
	// Locking the grant serializes refreshes of one grant.
	err := tx.QueryRow(ctx, `SELECT t.grant_id, t.kind, t.used_at IS NOT NULL,
			COALESCE(t.used_at >= now() - make_interval(secs => $2), false), t.expires_at <= now(),
			g.client_id, g.revoked_at IS NOT NULL
		FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id
		WHERE t.token_hash = $1 FOR UPDATE OF t, g`, tokenHash, oauthRefreshReuseGrace.Seconds()).
		Scan(&grantID, &kind, &used, &recent, &expired, &grantClient, &revoked)
	invalid := tokenError("invalid_grant", "the refresh token is not valid")
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && kind != "refresh") {
		return invalid, nil
	}
	if err != nil {
		return oauthTokenResult{}, err
	}
	if used {
		// Two copies of one login (say, a shared keychain) can refresh at
		// once. The loser of that race gets invalid_grant without ending
		// the login; later reuse, or reuse by another client, is treated
		// as theft and revokes the grant. The successor pair is never
		// handed out again.
		if recent && grantClient == clientID {
			return invalid, nil
		}
		if _, err := revokeOAuthGrant(ctx, tx, grantID); err != nil {
			return oauthTokenResult{}, err
		}
		return invalid, nil
	}
	if revoked || grantClient != clientID || expired {
		return invalid, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE oauth_tokens SET used_at = now() WHERE token_hash = $1`, tokenHash); err != nil {
		return oauthTokenResult{}, err
	}
	tokens, err := issueOAuthTokens(ctx, tx, grantID)
	if err != nil {
		return oauthTokenResult{}, err
	}
	return oauthTokenResult{tokens: tokens}, nil
}

// issueOAuthTokens stores a new access and refresh token for grantID.
func issueOAuthTokens(ctx context.Context, tx pgx.Tx, grantID int64) (oauthTokenResponse, error) {
	access, err := randomToken()
	if err != nil {
		return oauthTokenResponse{}, err
	}
	refresh, err := randomToken()
	if err != nil {
		return oauthTokenResponse{}, err
	}
	out := oauthTokenResponse{
		AccessToken:  oauthAccessTokenPrefix + access,
		TokenType:    "Bearer",
		ExpiresIn:    int(oauthAccessTokenTTL.Seconds()),
		RefreshToken: oauthRefreshTokenPrefix + refresh,
		Scope:        oauthScope,
	}
	_, err = tx.Exec(ctx, `INSERT INTO oauth_tokens (token_hash, grant_id, kind, expires_at) VALUES
		($1, $3, 'access', now() + make_interval(secs => $4)),
		($2, $3, 'refresh', now() + make_interval(secs => $5))`,
		hashKey(out.AccessToken), hashKey(out.RefreshToken), grantID,
		oauthAccessTokenTTL.Seconds(), oauthRefreshTokenTTL.Seconds())
	if err != nil {
		return oauthTokenResponse{}, err
	}
	return out, nil
}

// authenticateOAuthToken resolves key as an OAuth access token, which acts
// on /mcp only, as the agents of its grant's sessions. It returns ok=false when key is not a
// known access token, so the caller treats it as an unknown key. When it
// is one, it either writes the refusal and returns handled=true, or returns
// the principal.
func authenticateOAuthToken(w http.ResponseWriter, r *http.Request, pool keyLookup, authMode, adminKey, key string) (p principal, ok, handled bool) {
	if !strings.HasPrefix(key, oauthAccessTokenPrefix) {
		return principal{}, false, false
	}
	tokenHash := hashKey(key)
	var legacy, prefix string
	var grantID int64
	var expired, revoked, stale bool
	err := pool.QueryRow(r.Context(),
		`SELECT COALESCE(g.agent, ''), COALESCE(g.prefix, g.agent || '-'), g.id, t.expires_at <= now(),
			g.revoked_at IS NOT NULL, g.last_used_at IS NULL OR g.last_used_at <= now() - interval '1 minute'
		 FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id
		 WHERE t.token_hash = $1 AND t.kind = 'access'`, tokenHash,
	).Scan(&legacy, &prefix, &grantID, &expired, &revoked, &stale)
	if errors.Is(err, pgx.ErrNoRows) {
		return principal{}, false, false
	}
	if err != nil {
		log.Printf("auth: look up oauth token: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return principal{}, true, true
	}
	if r.URL.Path != "/mcp" {
		http.Error(w, "unauthorized: an OAuth access token only works on /mcp", http.StatusUnauthorized)
		return principal{}, true, true
	}
	if expired || revoked {
		challenge := `Bearer error="invalid_token", error_description="The access token expired or was revoked"`
		if issuer, ok := oauthAdvertised(r, authMode, adminKey); ok {
			challenge += `, resource_metadata="` + issuer + protectedResourcePath + `"`
		}
		w.Header().Set("WWW-Authenticate", challenge)
		http.Error(w, "unauthorized: the OAuth access token expired or was revoked", http.StatusUnauthorized)
		return principal{}, true, true
	}
	if stale {
		// Best effort, at most once a minute per grant.
		if err := pool.QueryRow(r.Context(), `UPDATE oauth_grants SET last_used_at = now()
			WHERE id = $1 AND (last_used_at IS NULL OR last_used_at <= now() - interval '1 minute') RETURNING true`, grantID,
		).Scan(new(bool)); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			log.Printf("auth: record oauth grant use: %v", err)
		}
	}
	// The principal names no agent: each MCP session resolves its own
	// under the grant's prefix (see sessionIdentities).
	return principal{oauthTokenHash: tokenHash, oauthGrant: grantID, oauthPrefix: prefix, oauthLegacy: legacy}, true, false
}

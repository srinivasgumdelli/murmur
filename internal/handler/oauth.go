package handler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// Murmur is its own OAuth 2.1 authorization server for /mcp, following the
// MCP authorization specification. This file serves discovery (RFC 9728 and
// RFC 8414) and dynamic client registration (RFC 7591).
const (
	oauthScope                  = "mcp"
	oauthClientIDPrefix         = "mmcl_"
	protectedResourcePath       = "/.well-known/oauth-protected-resource"
	authorizationServerPath     = "/.well-known/oauth-authorization-server"
	openIDConfigurationPath     = "/.well-known/openid-configuration"
	oauthRegisterPath           = "/oauth/register"
	maxOAuthClientNameLen       = 100
	maxOAuthRedirectURILen      = 2048
	maxOAuthRegistrationBody    = 16 << 10
	oauthRegistrationLimit      = 20
	oauthRegistrationWindow     = 10 * time.Minute
	oauthGrantAuthorizationCode = "authorization_code"
	oauthGrantRefreshToken      = "refresh_token"
)

// oauthMetadataRoute reports whether path is one of the public discovery
// documents. AuthMiddleware lets them through in every auth mode.
func oauthMetadataRoute(path string) bool {
	switch path {
	case protectedResourcePath, protectedResourcePath + "/mcp", authorizationServerPath, openIDConfigurationPath:
		return true
	}
	return false
}

// isLoopbackHost reports whether host, without brackets or port, names the
// local machine. Only the three names the MCP clients accept count.
func isLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// httpsOrLoopback reports whether rawURL is https://, or http:// on a
// loopback host. It is the one rule for both the bus origin and redirect
// URIs, since MCP clients send credentials only to such addresses.
func httpsOrLoopback(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return isLoopbackHost(u.Hostname())
	}
	return false
}

// oauthAdvertised returns the bus's public origin, which is the OAuth
// issuer, and whether OAuth is offered for this request. It is the one
// gate for every OAuth route and the /mcp challenge. OAuth needs
// MURMUR_AUTH=required, since /mcp is unavailable otherwise, and an admin
// key, since approving a login takes it. It also needs an HTTPS or loopback
// origin: on a plain-HTTP non-loopback origin the clients refuse OAuth.
func oauthAdvertised(r *http.Request, authMode, adminKey string) (string, bool) {
	base := requestBaseURL(r)
	return base, authMode == "required" && adminKey != "" && httpsOrLoopback(base)
}

// oauthResource is the protected resource the tokens are bound to (RFC 8707).
func oauthResource(issuer string) string {
	return issuer + "/mcp"
}

// oauthError writes an OAuth error response: {"error"} and an optional
// "error_description".
func oauthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error       string `json:"error"`
		Description string `json:"error_description,omitempty"`
	}{Error: code, Description: description})
}

// InstallOAuthRoutes adds the discovery documents, client registration,
// authorization, consent, token, revocation and the admin grant routes.
// They answer 404 wherever oauthAdvertised is false.
func InstallOAuthRoutes(mux *http.ServeMux, pool *pgxpool.Pool, authMode, adminKey string) {
	installOAuthRoutes(mux, pool, authMode, adminKey, &claimLimiter{limit: oauthRegistrationLimit, window: oauthRegistrationWindow, now: time.Now})
	installOAuthLoginRoutes(mux, pool, authMode, adminKey,
		&claimLimiter{limit: oauthAuthorizeLimit, window: oauthAuthorizeWindow, now: time.Now})
	InstallOAuthRevocationRoutes(mux, pool, authMode, adminKey)
}

func installOAuthRoutes(mux *http.ServeMux, pool *pgxpool.Pool, authMode, adminKey string, limiter *claimLimiter) {
	resource := protectedResourceMetadata(authMode, adminKey)
	server := authorizationServerMetadata(authMode, adminKey)
	mux.HandleFunc(protectedResourcePath, resource)
	mux.HandleFunc(protectedResourcePath+"/mcp", resource)
	mux.HandleFunc(authorizationServerPath, server)
	mux.HandleFunc(openIDConfigurationPath, server)
	mux.HandleFunc("POST "+oauthRegisterPath, registerOAuthClient(pool, authMode, adminKey, limiter))
}

// protectedResourceMetadata serves RFC 9728 metadata for /mcp.
func protectedResourceMetadata(authMode, adminKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		issuer, ok := oauthAdvertised(r, authMode, adminKey)
		if !ok {
			http.NotFound(w, r)
			return
		}
		auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
			Resource:               oauthResource(issuer),
			AuthorizationServers:   []string{issuer},
			BearerMethodsSupported: []string{"header"},
			ScopesSupported:        []string{oauthScope},
		}).ServeHTTP(w, r)
	}
}

// authServerMetadata is the SDK's RFC 8414 document with jwks_uri left out
// when empty. The SDK type always writes it, and Murmur's opaque tokens have
// no signing keys to publish. The outer field hides the embedded one.
type authServerMetadata struct {
	oauthex.AuthServerMeta
	JWKSURI string `json:"jwks_uri,omitempty"`
}

// authorizationServerMetadata serves RFC 8414 metadata, which is also the
// /.well-known/openid-configuration alias.
func authorizationServerMetadata(authMode, adminKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		issuer, ok := oauthAdvertised(r, authMode, adminKey)
		if !ok {
			http.NotFound(w, r)
			return
		}
		// Discovery documents are public, so allow any origin, as the SDK's
		// protected resource handler does.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET, OPTIONS")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(authServerMetadata{AuthServerMeta: oauthex.AuthServerMeta{
			Issuer:                            issuer,
			AuthorizationEndpoint:             issuer + "/oauth/authorize",
			TokenEndpoint:                     issuer + "/oauth/token",
			RegistrationEndpoint:              issuer + oauthRegisterPath,
			RevocationEndpoint:                issuer + "/oauth/revoke",
			ResponseTypesSupported:            []string{"code"},
			GrantTypesSupported:               []string{oauthGrantAuthorizationCode, oauthGrantRefreshToken},
			CodeChallengeMethodsSupported:     []string{"S256"},
			TokenEndpointAuthMethodsSupported: []string{"none"},
			ScopesSupported:                   []string{oauthScope},
		}})
	}
}

// bearerChallengeWriter adds the RFC 9728 resource_metadata pointer to a
// 401 from /mcp, so an MCP client without a token can discover how to log
// in. The status and body stay as written.
type bearerChallengeWriter struct {
	http.ResponseWriter
	challenge   string
	wroteHeader bool
}

func (w *bearerChallengeWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		// A handler that wrote its own challenge, such as invalid_token
		// for an expired OAuth token, keeps it.
		if status == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
			w.Header().Set("WWW-Authenticate", w.challenge)
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *bearerChallengeWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(b)
}

func (w *bearerChallengeWriter) Flush() {
	w.wroteHeader = true
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *bearerChallengeWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// withBearerChallenge wraps w for requests to /mcp when OAuth is
// advertised. Elsewhere it returns w unchanged.
func withBearerChallenge(w http.ResponseWriter, r *http.Request, authMode, adminKey string) http.ResponseWriter {
	if r.URL.Path != "/mcp" {
		return w
	}
	issuer, ok := oauthAdvertised(r, authMode, adminKey)
	if !ok {
		return w
	}
	return &bearerChallengeWriter{
		ResponseWriter: w,
		challenge:      `Bearer resource_metadata="` + issuer + protectedResourcePath + `", scope="` + oauthScope + `"`,
	}
}

// oauthClient is a registered OAuth client.
type oauthClient struct {
	ID           string
	Name         string
	RedirectURIs []string
	// Metadata is the registered metadata after validation, as returned
	// to the client at registration.
	Metadata  oauthex.ClientRegistrationMetadata
	Source    string
	CreatedAt time.Time
}

var errOAuthClientNotFound = errors.New("oauth client not registered")

// lookupOAuthClient returns the registered client with this client_id, or
// errOAuthClientNotFound.
func lookupOAuthClient(ctx context.Context, db keyLookup, clientID string) (oauthClient, error) {
	if !strings.HasPrefix(clientID, oauthClientIDPrefix) || len(clientID) != len(oauthClientIDPrefix)+32 {
		return oauthClient{}, errOAuthClientNotFound
	}
	var c oauthClient
	var metadata []byte
	err := db.QueryRow(ctx, `SELECT client_id, client_name, redirect_uris, metadata, source, created_at
		FROM oauth_clients WHERE client_id = $1`, clientID,
	).Scan(&c.ID, &c.Name, &c.RedirectURIs, &metadata, &c.Source, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return oauthClient{}, errOAuthClientNotFound
	}
	if err != nil {
		return oauthClient{}, err
	}
	if err := json.Unmarshal(metadata, &c.Metadata); err != nil {
		return oauthClient{}, err
	}
	return c, nil
}

func generateOAuthClientID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return oauthClientIDPrefix + hex.EncodeToString(b), nil
}

// validRedirectURI applies the redirect URI rules: https://, or http:// on
// a loopback host with any port (RFC 8252), with no fragment, no userinfo
// and no custom scheme.
func validRedirectURI(raw string) bool {
	if raw == "" || len(raw) > maxOAuthRedirectURILen || strings.Contains(raw, "#") {
		return false
	}
	// Printable ASCII only, so the consent page shows exactly what the
	// browser will be sent to.
	for i := 0; i < len(raw); i++ {
		if raw[i] <= ' ' || raw[i] >= 0x7f {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	// An empty port ("localhost:") or one out of range is not a real
	// listener address.
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	return httpsOrLoopback(raw)
}

// validOAuthClientName applies the device description rule to a client
// name: no control, formatting or bidi characters, at most 100 characters.
func validOAuthClientName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= maxOAuthClientNameLen && validDisplayText(name)
}

// subsetOf reports whether every value is in allowed.
func subsetOf(values []string, allowed ...string) bool {
	for _, v := range values {
		found := false
		for _, a := range allowed {
			if v == a {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// validateClientMetadata checks a registration request and fills in the
// RFC 7591 defaults. It returns the OAuth error code and a description on
// failure.
func validateClientMetadata(m *oauthex.ClientRegistrationMetadata) (string, string) {
	switch m.TokenEndpointAuthMethod {
	case "", "none":
		m.TokenEndpointAuthMethod = "none"
	default:
		return "invalid_client_metadata", "only public clients are supported: token_endpoint_auth_method must be none"
	}
	if len(m.GrantTypes) == 0 {
		m.GrantTypes = []string{oauthGrantAuthorizationCode}
	}
	if !subsetOf(m.GrantTypes, oauthGrantAuthorizationCode, oauthGrantRefreshToken) {
		return "invalid_client_metadata", "grant_types may only contain authorization_code and refresh_token"
	}
	if len(m.ResponseTypes) == 0 {
		m.ResponseTypes = []string{"code"}
	}
	if !subsetOf(m.ResponseTypes, "code") {
		return "invalid_client_metadata", "response_types may only contain code"
	}
	if len(m.RedirectURIs) == 0 {
		return "invalid_redirect_uri", "at least one redirect_uri is required"
	}
	for _, uri := range m.RedirectURIs {
		if !validRedirectURI(uri) {
			return "invalid_redirect_uri", "redirect URIs must be https:// or http:// on localhost, 127.0.0.1 or [::1], with no fragment or userinfo"
		}
	}
	m.ClientName = strings.TrimSpace(m.ClientName)
	if !validOAuthClientName(m.ClientName) {
		return "invalid_client_metadata", "client_name is required, at most 100 characters, with no control or formatting characters"
	}
	return "", ""
}

// registerOAuthClient serves RFC 7591 dynamic client registration for
// public clients. It is unauthenticated, so it is rate limited per source.
func registerOAuthClient(pool *pgxpool.Pool, authMode, adminKey string, limiter *claimLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if _, ok := oauthAdvertised(r, authMode, adminKey); !ok {
			http.NotFound(w, r)
			return
		}
		if !limiter.allow(sourceAddress(r)) {
			deviceError(w, http.StatusTooManyRequests, "slow_down")
			return
		}
		var m oauthex.ClientRegistrationMetadata
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOAuthRegistrationBody))
		if err := dec.Decode(&m); err != nil || dec.Decode(new(any)) != io.EOF {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				oauthError(w, http.StatusRequestEntityTooLarge, "invalid_client_metadata", "registration body is larger than 16 KiB")
				return
			}
			oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "body must be one JSON object of client metadata")
			return
		}
		if code, description := validateClientMetadata(&m); code != "" {
			oauthError(w, http.StatusBadRequest, code, description)
			return
		}

		clientID, err := generateOAuthClientID()
		if err != nil {
			log.Printf("oauth register: generate client id: %v", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "")
			return
		}
		metadata, err := json.Marshal(m)
		if err != nil {
			log.Printf("oauth register: encode metadata: %v", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "")
			return
		}
		var issuedAt time.Time
		err = pool.QueryRow(r.Context(), `INSERT INTO oauth_clients (client_id, client_name, redirect_uris, metadata, source)
			VALUES ($1, $2, $3, $4, 'dcr') RETURNING created_at`,
			clientID, m.ClientName, m.RedirectURIs, string(metadata),
		).Scan(&issuedAt)
		if err != nil {
			log.Printf("oauth register: insert client: %v", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "")
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&oauthex.ClientRegistrationResponse{
			ClientRegistrationMetadata: m,
			ClientID:                   clientID,
			ClientIDIssuedAt:           issuedAt,
		})
	}
}

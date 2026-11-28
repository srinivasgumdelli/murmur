package handler

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The approval page signs an operator in once with the admin key and then
// uses a session cookie. The browser never keeps the admin key.
//
// Browsers do not separate cookies by port, so any other server the operator
// opens on the same host receives this cookie. The session is therefore
// scoped to device approval and OAuth consent: it authenticates only the
// routes in operatorSessionRoute, and every admin route takes only the
// admin key.
const (
	operatorSessionCookie = "murmur_session"
	// The CSRF token is rendered into the signed-in approval page, never set
	// as a cookie. Page scripts send it in this header.
	operatorCSRFHeader = "X-Murmur-CSRF"
	operatorSessionTTL = 30 * time.Minute

	// Sign-in attempts per source address, to slow guessing the admin key.
	signInLimit  = 10
	signInWindow = 10 * time.Minute

	maxSessionTokenLen = 128
)

type operatorKey struct{}

// operatorSession is a valid session as the handlers see it.
type operatorSession struct {
	csrf string
}

// operatorSessionRoute reports whether the session cookie may authenticate
// r. Every other route ignores the cookie.
func operatorSessionRoute(r *http.Request) bool {
	switch r.URL.Path {
	case "/approve", oauthConsentPath:
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	case "/device/approve", "/device/deny", oauthConsentApprovePath, oauthConsentDenyPath:
		return r.Method == http.MethodPost
	case "/operator/session":
		return r.Method == http.MethodDelete
	}
	return false
}

// operatorFromContext returns the request's operator session, if
// OperatorSessions accepted one.
func operatorFromContext(ctx context.Context) (operatorSession, bool) {
	s, ok := ctx.Value(operatorKey{}).(operatorSession)
	return s, ok
}

func operatorSignedIn(ctx context.Context) bool {
	_, ok := operatorFromContext(ctx)
	return ok
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// sessionIDHash keys the stored hash with the admin key, so a rotated admin
// key invalidates every session without a separate cleanup step.
func sessionIDHash(adminKey, id string) string {
	mac := hmac.New(sha256.New, []byte(adminKey))
	mac.Write([]byte("murmur operator session\x00"))
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil))
}

// sessionCSRFToken derives the session's CSRF token from its ID, so the
// approval page can render it on every load while only its hash is stored.
// Without the admin key, the session ID alone does not give the token.
func sessionCSRFToken(adminKey, id string) string {
	mac := hmac.New(sha256.New, []byte(adminKey))
	mac.Write([]byte("murmur operator csrf\x00"))
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil))
}

func safeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

func validCSRF(token, csrfHash string) bool {
	return token != "" && len(token) <= maxSessionTokenLen &&
		subtle.ConstantTimeCompare([]byte(hashKey(token)), []byte(csrfHash)) == 1
}

// OperatorSessions recognizes the session cookie on the device approval
// routes and marks the request as the operator's. A request that sends a
// key header is left to that key. A state-changing request that relies on
// the cookie must carry the session's CSRF token, or it is refused with 403.
func OperatorSessions(pool keyLookup, adminKey string, next http.Handler) http.Handler {
	if adminKey == "" || pool == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requestKey(r) != "" || !operatorSessionRoute(r) {
			next.ServeHTTP(w, r)
			return
		}
		cookie, err := r.Cookie(operatorSessionCookie)
		if err != nil || cookie.Value == "" || len(cookie.Value) > maxSessionTokenLen {
			next.ServeHTTP(w, r)
			return
		}
		var csrfHash string
		err = pool.QueryRow(r.Context(), `SELECT csrf_hash FROM operator_sessions WHERE id_hash = $1 AND expires_at > now()`,
			sessionIDHash(adminKey, cookie.Value)).Scan(&csrfHash)
		if errors.Is(err, pgx.ErrNoRows) {
			next.ServeHTTP(w, r)
			return
		}
		if err != nil {
			log.Printf("auth: look up operator session: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !safeMethod(r.Method) && !validCSRF(r.Header.Get(operatorCSRFHeader), csrfHash) {
			http.Error(w, "forbidden: missing or invalid "+operatorCSRFHeader+" header", http.StatusForbidden)
			return
		}
		session := operatorSession{csrf: sessionCSRFToken(adminKey, cookie.Value)}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), operatorKey{}, session)))
	})
}

// InstallOperatorSessionRoutes adds dashboard sign-in and sign-out.
func InstallOperatorSessionRoutes(mux *http.ServeMux, pool *pgxpool.Pool, adminKey string) {
	installOperatorSessionRoutes(mux, pool, adminKey, &claimLimiter{limit: signInLimit, window: signInWindow, now: time.Now})
}

func installOperatorSessionRoutes(mux *http.ServeMux, pool *pgxpool.Pool, adminKey string, limiter *claimLimiter) {
	mux.HandleFunc("POST /operator/session", createOperatorSession(pool, adminKey, limiter))
	mux.HandleFunc("DELETE /operator/session", deleteOperatorSession(pool, adminKey))
}

func sourceAddress(r *http.Request) string {
	source, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return source
}

// createOperatorSession takes the admin key once, as JSON {"admin_key"} or
// as the admin_key form field. A form sign-in, from the approval page,
// redirects back to that page.
func createOperatorSession(pool *pgxpool.Pool, adminKey string, limiter *claimLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if adminKey == "" {
			http.Error(w, "operator sign-in disabled (MURMUR_ADMIN_KEY not set)", http.StatusNotFound)
			return
		}
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		var provided, code, request string
		form := false
		switch mediaType {
		case "application/json":
			var req struct {
				AdminKey string `json:"admin_key"`
			}
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
				http.Error(w, "invalid sign-in request", http.StatusBadRequest)
				return
			}
			provided = req.AdminKey
		case "application/x-www-form-urlencoded":
			if err := r.ParseForm(); err != nil {
				http.Error(w, "invalid sign-in request", http.StatusBadRequest)
				return
			}
			form = true
			provided = r.PostForm.Get("admin_key")
			code, _ = normalizeUserCode(r.PostForm.Get("code"))
			if id := r.PostForm.Get("request"); validOAuthRequestID(id) {
				request = id
			}
		default:
			http.Error(w, "expected application/json or a form", http.StatusUnsupportedMediaType)
			return
		}
		// The sign-in forms are on the approval and consent pages, so the
		// redirect target is one of those, carrying only a validated code
		// or request ID.
		back := func(failed bool) {
			q := url.Values{}
			target := "/approve"
			if request != "" {
				target = oauthConsentPath
				q.Set("request", request)
			} else if code != "" {
				q.Set("code", code)
			}
			if failed {
				q.Set("signin", "failed")
			}
			if len(q) > 0 {
				target += "?" + q.Encode()
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
		}

		if !limiter.allow(sourceAddress(r)) {
			http.Error(w, "too many sign-in attempts; retry later", http.StatusTooManyRequests)
			return
		}
		if !matchesAdminKey(provided, adminKey) {
			if form {
				back(true)
				return
			}
			http.Error(w, "unauthorized: the admin key was not accepted", http.StatusUnauthorized)
			return
		}

		id, err := randomToken()
		if err != nil {
			log.Printf("operator session: generate id: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		csrf := sessionCSRFToken(adminKey, id)
		if _, err := pool.Exec(r.Context(), `DELETE FROM operator_sessions WHERE expires_at <= now()`); err != nil {
			log.Printf("operator session: delete expired: %v", err)
		}
		var expiresAt time.Time
		err = pool.QueryRow(r.Context(), `INSERT INTO operator_sessions (id_hash, csrf_hash, expires_at)
			VALUES ($1, $2, now() + make_interval(secs => $3)) RETURNING expires_at`,
			sessionIDHash(adminKey, id), hashKey(csrf), operatorSessionTTL.Seconds()).Scan(&expiresAt)
		if err != nil {
			log.Printf("operator session: insert: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		setOperatorCookie(w, r, id, int(operatorSessionTTL.Seconds()))
		if form {
			back(false)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(struct {
			CSRFToken string    `json:"csrf_token"`
			ExpiresAt time.Time `json:"expires_at"`
		}{CSRFToken: csrf, ExpiresAt: expiresAt})
	}
}

// deleteOperatorSession signs out. OperatorSessions has already required
// the CSRF token for a valid session, so only a signed-in request deletes.
func deleteOperatorSession(pool *pgxpool.Pool, adminKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if cookie, err := r.Cookie(operatorSessionCookie); err == nil && operatorSignedIn(r.Context()) && adminKey != "" {
			if _, err := pool.Exec(r.Context(), `DELETE FROM operator_sessions WHERE id_hash = $1`, sessionIDHash(adminKey, cookie.Value)); err != nil {
				log.Printf("operator session: delete: %v", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
		}
		setOperatorCookie(w, r, "", -1)
		w.WriteHeader(http.StatusNoContent)
	}
}

func setOperatorCookie(w http.ResponseWriter, r *http.Request, id string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: operatorSessionCookie, Value: id, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
}

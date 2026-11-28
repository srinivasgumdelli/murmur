package handler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/big"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/ui"
)

// The device flow follows RFC 8628: a new machine asks for a code, an
// operator approves it on /approve, and the machine exchanges its device
// code for a machine credential.
const (
	deviceCodeTTL      = 10 * time.Minute
	devicePollInterval = 5 * time.Second
	// /device/code is unauthenticated, so bound requests per source address.
	deviceCodeLimit  = 10
	deviceCodeWindow = 10 * time.Minute

	// RFC 8628 section 6.1: consonants only, so codes are hard to misread
	// and cannot spell words.
	userCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"
	userCodeLen      = 8
	maxDeviceCodeLen = 128
)

// InstallDeviceRoutes adds the device flow and the approval page.
func InstallDeviceRoutes(mux *http.ServeMux, pool *pgxpool.Pool, adminKey string) {
	installDeviceRoutes(mux, pool, adminKey, &claimLimiter{limit: deviceCodeLimit, window: deviceCodeWindow, now: time.Now})
}

func installDeviceRoutes(mux *http.ServeMux, pool *pgxpool.Pool, adminKey string, limiter *claimLimiter) {
	mux.HandleFunc("POST /device/code", deviceCode(pool, adminKey, limiter))
	mux.HandleFunc("POST /device/token", deviceToken(pool))
	mux.HandleFunc("POST /device/approve", decideDevice(pool, adminKey, true))
	mux.HandleFunc("POST /device/deny", decideDevice(pool, adminKey, false))
	mux.HandleFunc("GET /approve", approvePage(pool, adminKey))
}

// deviceError writes an RFC 8628 section 3.5 error: 400 with {"error"}.
func deviceError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: code})
}

func generateUserCode() (string, error) {
	var b strings.Builder
	limit := big.NewInt(int64(len(userCodeAlphabet)))
	for i := 0; i < userCodeLen; i++ {
		if i == userCodeLen/2 {
			b.WriteByte('-')
		}
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		b.WriteByte(userCodeAlphabet[n.Int64()])
	}
	return b.String(), nil
}

// normalizeUserCode accepts a code in any letter case, with or without the
// dash or spaces, and returns it as stored (XXXX-XXXX).
func normalizeUserCode(code string) (string, bool) {
	if len(code) > 32 {
		return "", false
	}
	var b strings.Builder
	for _, c := range strings.ToUpper(code) {
		switch {
		case c == '-' || c == ' ':
		case strings.ContainsRune(userCodeAlphabet, c):
			b.WriteRune(c)
		default:
			return "", false
		}
	}
	raw := b.String()
	if len(raw) != userCodeLen {
		return "", false
	}
	return raw[:userCodeLen/2] + "-" + raw[userCodeLen/2:], true
}

// validDeviceDescription refuses control and formatting characters, such
// as bidirectional overrides, that could disguise the text on the approval
// page.
func validDeviceDescription(description string) bool {
	return description != "" && len(description) <= maxMachineDescriptionLen && validDisplayText(description)
}

// validDisplayText refuses invalid UTF-8 and control and formatting
// characters, which could disguise text an operator reads before approving.
func validDisplayText(text string) bool {
	for _, c := range text {
		if c == unicode.ReplacementChar || unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			return false
		}
	}
	return true
}

func deviceCode(pool *pgxpool.Pool, adminKey string, limiter *claimLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if adminKey == "" {
			http.Error(w, "device approval disabled (MURMUR_ADMIN_KEY not set)", http.StatusNotFound)
			return
		}
		source := sourceAddress(r)
		if !limiter.allow(source) {
			deviceError(w, http.StatusTooManyRequests, "slow_down")
			return
		}
		var req struct {
			Description string `json:"description"`
			Prefix      string `json:"prefix"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
			deviceError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		req.Description = strings.TrimSpace(req.Description)
		if !validMachinePrefix(req.Prefix) || !validDeviceDescription(req.Description) {
			deviceError(w, http.StatusBadRequest, "invalid_request")
			return
		}

		// Unapproved requests are useless once expired. Approved ones stay as
		// the record of which approval created a credential.
		if _, err := pool.Exec(r.Context(), `DELETE FROM device_requests
			WHERE credential_id IS NULL AND expires_at < now() - interval '1 day'`); err != nil {
			log.Printf("device code: delete expired requests: %v", err)
		}

		deviceCode, err := randomToken()
		if err != nil {
			log.Printf("device code: generate: %v", err)
			deviceError(w, http.StatusInternalServerError, "server_error")
			return
		}
		var userCode string
		for attempt := 0; ; attempt++ {
			if userCode, err = generateUserCode(); err != nil {
				break
			}
			_, err = pool.Exec(r.Context(), `INSERT INTO device_requests
				(device_code_hash, user_code, description, requested_prefix, source, expires_at)
				VALUES ($1, $2, $3, $4, $5, now() + make_interval(secs => $6))`,
				hashKey(deviceCode), userCode, req.Description, req.Prefix, source, deviceCodeTTL.Seconds())
			var pgErr *pgconn.PgError
			if attempt < 4 && errors.As(err, &pgErr) && pgErr.Code == "23505" {
				continue
			}
			break
		}
		if err != nil {
			log.Printf("device code: insert: %v", err)
			deviceError(w, http.StatusInternalServerError, "server_error")
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			DeviceCode      string `json:"device_code"`
			UserCode        string `json:"user_code"`
			VerificationURI string `json:"verification_uri"`
			ExpiresIn       int    `json:"expires_in"`
			Interval        int    `json:"interval"`
		}{
			DeviceCode:      deviceCode,
			UserCode:        userCode,
			VerificationURI: requestBaseURL(r) + "/approve",
			ExpiresIn:       int(deviceCodeTTL.Seconds()),
			Interval:        int(devicePollInterval.Seconds()),
		})
	}
}

type tokenResult struct {
	errCode string
	secret  string
	prefix  string
}

// deviceToken exchanges an approved device code for a new machine secret,
// once. The secret is minted here, so it is never stored in plain text.
func deviceToken(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		var req struct {
			DeviceCode string `json:"device_code"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF ||
			req.DeviceCode == "" || len(req.DeviceCode) > maxDeviceCodeLen {
			deviceError(w, http.StatusBadRequest, "invalid_request")
			return
		}

		var out tokenResult
		err := pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) (err error) {
			out, err = exchangeDeviceCode(r.Context(), tx, hashKey(req.DeviceCode))
			return err
		})
		if err != nil {
			log.Printf("device token: %v", err)
			deviceError(w, http.StatusInternalServerError, "server_error")
			return
		}
		if out.errCode != "" {
			deviceError(w, http.StatusBadRequest, out.errCode)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			MachineSecret string `json:"machine_secret"`
			Prefix        string `json:"prefix"`
		}{MachineSecret: out.secret, Prefix: out.prefix})
	}
}

func exchangeDeviceCode(ctx context.Context, tx pgx.Tx, codeHash string) (tokenResult, error) {
	var approved, denied, exchanged, expired, tooFast, revoked bool
	var credentialID *int64
	var prefix *string
	// The row lock serializes polls of one code, so two exchanges cannot
	// both mint a secret.
	err := tx.QueryRow(ctx, `SELECT d.approved_at IS NOT NULL, d.denied_at IS NOT NULL, d.exchanged_at IS NOT NULL,
			d.expires_at <= now(), COALESCE(d.last_polled_at > now() - make_interval(secs => $2), false),
			d.credential_id, c.prefix, COALESCE(c.revoked_at IS NOT NULL, false)
		FROM device_requests d LEFT JOIN machine_credentials c ON c.id = d.credential_id
		WHERE d.device_code_hash = $1 FOR UPDATE OF d`, codeHash, devicePollInterval.Seconds()).
		Scan(&approved, &denied, &exchanged, &expired, &tooFast, &credentialID, &prefix, &revoked)
	switch {
	// An unknown code gets the same answer as a used one, so polling
	// reveals nothing about other requests.
	case errors.Is(err, pgx.ErrNoRows):
		return tokenResult{errCode: "expired_token"}, nil
	case err != nil:
		return tokenResult{}, err
	case exchanged:
		return tokenResult{errCode: "expired_token"}, nil
	case denied:
		return tokenResult{errCode: "access_denied"}, nil
	case expired:
		return tokenResult{errCode: "expired_token"}, nil
	case approved && credentialID != nil && prefix != nil:
		if revoked {
			return tokenResult{errCode: "access_denied"}, nil
		}
		secret, err := generateMachineSecret()
		if err != nil {
			return tokenResult{}, err
		}
		// Revocation updates the credential row too, so this either waits
		// for it and then refuses, or runs first and the revoke applies to
		// the minted secret.
		tag, err := tx.Exec(ctx, `UPDATE machine_credentials SET secret_hash = $1 WHERE id = $2 AND revoked_at IS NULL`,
			hashKey(secret), *credentialID)
		if err != nil {
			return tokenResult{}, err
		}
		if tag.RowsAffected() != 1 {
			return tokenResult{errCode: "access_denied"}, nil
		}
		if _, err := tx.Exec(ctx, `UPDATE device_requests SET exchanged_at = now() WHERE device_code_hash = $1`, codeHash); err != nil {
			return tokenResult{}, err
		}
		return tokenResult{secret: secret, prefix: *prefix}, nil
	}

	if _, err := tx.Exec(ctx, `UPDATE device_requests SET last_polled_at = now() WHERE device_code_hash = $1`, codeHash); err != nil {
		return tokenResult{}, err
	}
	if tooFast {
		return tokenResult{errCode: "slow_down"}, nil
	}
	return tokenResult{errCode: "authorization_pending"}, nil
}

var (
	errDeviceRequestNotFound   = errors.New("no device request has this code")
	errDeviceRequestNotPending = errors.New("this device request was already approved, denied, or has expired")
)

// decideDevice approves or denies a pending request. It takes the admin key
// in a key header, or an operator session with its CSRF token. Approving
// with a session also needs the admin key in the admin_key body field: a
// replayed session cookie can read the page's CSRF token, so the session
// alone must not mint a machine credential. AuthMiddleware passes these
// routes through, so this checks the credentials itself.
func decideDevice(pool *pgxpool.Pool, adminKey string, approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if adminKey == "" {
			http.Error(w, "device approval disabled (MURMUR_ADMIN_KEY not set)", http.StatusNotFound)
			return
		}
		key := requestKey(r)
		headerAdmin := matchesAdminKey(key, adminKey)
		if !headerAdmin && (key != "" || !operatorSignedIn(r.Context())) {
			if key == "" {
				http.Error(w, "unauthorized: sign in as the operator", http.StatusUnauthorized)
				return
			}
			http.Error(w, "forbidden: device approval requires the operator", http.StatusForbidden)
			return
		}
		var req struct {
			UserCode string `json:"user_code"`
			Prefix   string `json:"prefix"`
			AdminKey string `json:"admin_key"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "invalid device decision", http.StatusBadRequest)
			return
		}
		if approve && !headerAdmin && !matchesAdminKey(req.AdminKey, adminKey) {
			http.Error(w, "forbidden: approving a machine requires the admin key", http.StatusForbidden)
			return
		}
		userCode, ok := normalizeUserCode(req.UserCode)
		if !ok {
			http.Error(w, "invalid code", http.StatusBadRequest)
			return
		}
		if approve && !validMachinePrefix(req.Prefix) {
			http.Error(w, `prefix must be a valid agent name of at most 64 characters ending in "-", and not "system-"`, http.StatusBadRequest)
			return
		}

		var credentialID int64
		err := pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) error {
			var description string
			var pending bool
			err := tx.QueryRow(r.Context(), `SELECT description,
					approved_at IS NULL AND denied_at IS NULL AND expires_at > now()
				FROM device_requests WHERE user_code = $1 FOR UPDATE`, userCode).Scan(&description, &pending)
			if errors.Is(err, pgx.ErrNoRows) {
				return errDeviceRequestNotFound
			}
			if err != nil {
				return err
			}
			if !pending {
				return errDeviceRequestNotPending
			}
			if !approve {
				_, err := tx.Exec(r.Context(), `UPDATE device_requests SET denied_at = now() WHERE user_code = $1`, userCode)
				return err
			}
			// Nobody knows the preimage of this placeholder, so the credential
			// claims nothing until the device exchanges its code for the
			// real secret.
			placeholder, err := randomToken()
			if err != nil {
				return err
			}
			credentialID, err = insertMachineCredential(r.Context(), tx, hashKey("unissued:"+placeholder), req.Prefix, description, "device-approval")
			if err != nil {
				return err
			}
			_, err = tx.Exec(r.Context(), `UPDATE device_requests SET approved_at = now(), credential_id = $2 WHERE user_code = $1`,
				userCode, credentialID)
			return err
		})
		switch {
		case errors.Is(err, errDeviceRequestNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		case errors.Is(err, errDeviceRequestNotPending):
			http.Error(w, err.Error(), http.StatusConflict)
			return
		case err != nil:
			log.Printf("device decision: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if !approve {
			_ = json.NewEncoder(w).Encode(struct {
				UserCode string `json:"user_code"`
				Denied   bool   `json:"denied"`
			}{UserCode: userCode, Denied: true})
			return
		}
		_ = json.NewEncoder(w).Encode(struct {
			UserCode     string `json:"user_code"`
			CredentialID int64  `json:"credential_id"`
			Prefix       string `json:"prefix"`
		}{UserCode: userCode, CredentialID: credentialID, Prefix: req.Prefix})
	}
}

// approvePage shows a sign-in form, a code form, or a pending request.
func approvePage(pool *pgxpool.Pool, adminKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, signedIn := operatorFromContext(r.Context())
		page := ui.ApprovePage{Enabled: adminKey != "", SignedIn: adminKey != "" && signedIn}
		if page.SignedIn {
			page.CSRFToken = session.csrf
		}
		rawCode := r.URL.Query().Get("code")
		code, codeOK := normalizeUserCode(rawCode)
		if codeOK {
			page.Code = code
		}
		if !page.Enabled {
			ui.RenderApprove(w, http.StatusNotFound, page)
			return
		}
		if !page.SignedIn {
			page.SignInFailed = r.URL.Query().Get("signin") == "failed"
			ui.RenderApprove(w, http.StatusOK, page)
			return
		}
		if rawCode == "" {
			ui.RenderApprove(w, http.StatusOK, page)
			return
		}
		if !codeOK {
			page.Notice = "That is not a valid code. Codes look like BCDF-GHJK."
			ui.RenderApprove(w, http.StatusOK, page)
			return
		}

		var req ui.DeviceRequest
		var expiresAt, now time.Time
		err := pool.QueryRow(r.Context(), `SELECT user_code, description, source, requested_prefix, expires_at, now()
			FROM device_requests
			WHERE user_code = $1 AND approved_at IS NULL AND denied_at IS NULL AND expires_at > now()`, code).
			Scan(&req.UserCode, &req.Description, &req.Source, &req.Prefix, &expiresAt, &now)
		if errors.Is(err, pgx.ErrNoRows) {
			page.Notice = "No pending request has this code. It may have expired, or it was already approved or denied."
			ui.RenderApprove(w, http.StatusOK, page)
			return
		}
		if err != nil {
			log.Printf("approval page: look up request: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		req.ExpiresAt, req.ExpiresIn = ui.FormatExpiry(expiresAt, now)
		page.Request = &req
		ui.RenderApprove(w, http.StatusOK, page)
	}
}

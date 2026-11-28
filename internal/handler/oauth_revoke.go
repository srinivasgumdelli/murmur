package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	oauthRevokePath     = "/oauth/revoke"
	maxOAuthRevokeBody  = 8 << 10
	oauthRevokeLimit    = 60
	oauthRevokeWindow   = 10 * time.Minute
	oauthGrantsPath     = "/oauth/grants"
	oauthGrantsPathByID = "/oauth/grants/{id}"
)

// revokeOAuthGrantsForAgent revokes every grant whose legacy agent is agent,
// as revokeOAuthGrant does. Call it under lockAgentName, with the agent's
// other credentials.
func revokeOAuthGrantsForAgent(ctx context.Context, tx pgx.Tx, agent string) error {
	rows, err := tx.Query(ctx, `SELECT id FROM oauth_grants WHERE agent = $1 ORDER BY id`, agent)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := revokeOAuthGrant(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// revokeOAuthGrant revokes one grant, deletes its tokens, and revokes the
// agents its sessions created, with their watch tokens, through
// revokeAgent. A legacy agent the grant was bound to keeps its other
// credentials. It reports whether the grant exists. Revoking twice keeps
// the first revoked_at.
func revokeOAuthGrant(ctx context.Context, tx pgx.Tx, id int64) (bool, error) {
	// Update the grant before reading its agents. In-flight claims hold it
	// shared, so this waits for them and then sees their agents.
	var found int64
	err := tx.QueryRow(ctx, `UPDATE oauth_grants SET revoked_at = COALESCE(revoked_at, now()) WHERE id = $1 RETURNING id`, id).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM oauth_tokens WHERE grant_id = $1`, id); err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, `SELECT name FROM agents WHERE oauth_grant = $1 ORDER BY name`, id)
	if err != nil {
		return false, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	for _, name := range names {
		if err := lockAgentName(ctx, tx, name); err != nil {
			return false, err
		}
		if err := revokeAgent(ctx, tx, name); err != nil {
			return false, err
		}
	}
	return true, nil
}

// InstallOAuthRevocationRoutes adds RFC 7009 revocation for clients and the
// admin routes that list and revoke grants.
func InstallOAuthRevocationRoutes(mux *http.ServeMux, pool *pgxpool.Pool, authMode, adminKey string) {
	installOAuthRevocationRoutes(mux, pool, authMode, adminKey, &claimLimiter{limit: oauthRevokeLimit, window: oauthRevokeWindow, now: time.Now})
}

func installOAuthRevocationRoutes(mux *http.ServeMux, pool *pgxpool.Pool, authMode, adminKey string, limiter *claimLimiter) {
	admin := func(handle func(*pgxpool.Pool, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if adminKey == "" {
				http.Error(w, "OAuth grants disabled (MURMUR_ADMIN_KEY not set)", http.StatusNotFound)
				return
			}
			key := requestKey(r)
			if key == "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if !matchesAdminKey(key, adminKey) {
				http.Error(w, "forbidden: OAuth grants require the admin key", http.StatusForbidden)
				return
			}
			handle(pool, w, r)
		}
	}
	mux.HandleFunc("POST "+oauthRevokePath, revokeOAuthToken(pool, authMode, adminKey, limiter))
	mux.HandleFunc("GET "+oauthGrantsPath, admin(listOAuthGrants))
	mux.HandleFunc("DELETE "+oauthGrantsPathByID, admin(deleteOAuthGrant))
}

// revokeOAuthToken serves RFC 7009. A valid access or refresh token of the
// calling client revokes its whole grant. Every other request, including an
// unknown token or another client's token, gets the same empty 200, so the
// endpoint is no oracle for which tokens exist.
func revokeOAuthToken(pool *pgxpool.Pool, authMode, adminKey string, limiter *claimLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if _, ok := oauthAdvertised(r, authMode, adminKey); !ok {
			http.NotFound(w, r)
			return
		}
		if !limiter.allow(sourceAddress(r)) {
			oauthError(w, http.StatusTooManyRequests, "slow_down", "")
			return
		}
		if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/x-www-form-urlencoded" {
			oauthError(w, http.StatusBadRequest, "invalid_request", "expected a form-encoded body")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxOAuthRevokeBody)
		if err := r.ParseForm(); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
			return
		}
		// Only the body counts, never the query string.
		token, clientID := r.PostForm.Get("token"), r.PostForm.Get("client_id")
		if token == "" || clientID == "" {
			oauthError(w, http.StatusBadRequest, "invalid_request", "token and client_id are required")
			return
		}
		// The hint is optional and only an optimization; both kinds are
		// looked up whatever it says.
		err := pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) error {
			var grantID int64
			err := tx.QueryRow(r.Context(), `SELECT g.id FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id
				WHERE t.token_hash = $1 AND g.client_id = $2`, hashKey(token), clientID).Scan(&grantID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			_, err = revokeOAuthGrant(r.Context(), tx, grantID)
			return err
		})
		if err != nil {
			log.Printf("oauth revoke: %v", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "")
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

type oauthGrantView struct {
	ID           int64    `json:"id"`
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
	Prefix       string   `json:"prefix"`
	// Agent is the agent of a grant made before prefixes, or null.
	Agent *string `json:"agent"`
	// Agents are the agents the grant's sessions created.
	Agents     []string   `json:"agents"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

func listOAuthGrants(pool *pgxpool.Pool, w http.ResponseWriter, r *http.Request) {
	rows, err := pool.Query(r.Context(), `SELECT g.id, g.client_id, c.client_name, c.redirect_uris, COALESCE(g.prefix, g.agent || '-'), g.agent,
			ARRAY(SELECT a.name FROM agents a WHERE a.oauth_grant = g.id ORDER BY a.name), g.created_at, g.last_used_at, g.revoked_at
		FROM oauth_grants g JOIN oauth_clients c ON c.client_id = g.client_id ORDER BY g.id`)
	if err != nil {
		log.Printf("list oauth grants: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	grants := []oauthGrantView{}
	for rows.Next() {
		var g oauthGrantView
		if err := rows.Scan(&g.ID, &g.ClientID, &g.ClientName, &g.RedirectURIs, &g.Prefix, &g.Agent, &g.Agents, &g.CreatedAt, &g.LastUsedAt, &g.RevokedAt); err != nil {
			log.Printf("list oauth grants: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		grants = append(grants, g)
	}
	if err := rows.Err(); err != nil {
		log.Printf("list oauth grants: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(grants)
}

// deleteOAuthGrant revokes a grant, its tokens and the agents its sessions
// created. A legacy agent and its other credentials stay. Repeating it
// succeeds.
func deleteOAuthGrant(pool *pgxpool.Pool, w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.Error(w, "invalid grant id", http.StatusBadRequest)
		return
	}
	var found bool
	err = pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) error {
		var err error
		found, err = revokeOAuthGrant(r.Context(), tx, id)
		return err
	})
	if err != nil {
		log.Printf("revoke oauth grant %d: %v", id, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, "grant not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// reapOAuth removes stale OAuth rows: requests decided or expired more than
// a day ago, expired tokens, and clients that registered over 30 days ago
// and hold no grant or pending request.
func reapOAuth(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `DELETE FROM oauth_requests
		WHERE expires_at < now() - interval '1 day' OR decided_at < now() - interval '1 day'`); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `DELETE FROM oauth_tokens WHERE expires_at < now()`); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, `DELETE FROM oauth_clients c WHERE c.created_at < now() - interval '30 days'
		AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = c.client_id)
		AND NOT EXISTS (SELECT 1 FROM oauth_requests r WHERE r.client_id = c.client_id AND r.decided_at IS NULL AND r.expires_at > now())`)
	return err
}

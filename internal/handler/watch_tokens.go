package handler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A watch token lets a background watcher long-poll and ack one agent's
// inbox, and nothing else. The server stores only its SHA-256 hash.

const watchTokenPrefix = "mmw_"

// watchTokenExpiredBody is the exact body of the 401 for an expired token.
// The watcher matches it to know it should fetch a new token.
const watchTokenExpiredBody = `{"error":"watch_token_expired"}`

var watchTokenAckPath = regexp.MustCompile(`^/messages/[0-9]+/ack$`)

type watchTokenOutput struct {
	Token     string    `json:"token"`
	Agent     string    `json:"agent"`
	PollURL   string    `json:"poll_url"`
	ExpiresAt time.Time `json:"expires_at"`
}

type baseURLKey struct{}

// withBaseURL records the bus URL a request reached, for tools that return
// URLs back to the caller.
func withBaseURL(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), baseURLKey{}, requestBaseURL(r)))
}

func baseURLFromContext(ctx context.Context) string {
	if base, ok := ctx.Value(baseURLKey{}).(string); ok {
		return base
	}
	return "http://localhost:4444"
}

func generateWatchToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return watchTokenPrefix + hex.EncodeToString(b), nil
}

// issueWatchToken stores a new watch token for actor's agent, valid for 12
// hours. It holds the per-name lock that reclaim and deletion take and
// rechecks the actor's key, so a token is never issued on a key that was
// revoked while the request was in flight.
func issueWatchToken(ctx context.Context, pool *pgxpool.Pool, actor principal) (watchTokenOutput, error) {
	token, err := generateWatchToken()
	if err != nil {
		log.Printf("generate watch token: %v", err)
		return watchTokenOutput{}, errInternal
	}
	out := watchTokenOutput{
		Token:   token,
		Agent:   actor.agent,
		PollURL: baseURLFromContext(ctx) + "/messages/poll",
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := lockAgentName(ctx, tx, actor.agent); err != nil {
			return err
		}
		if revoked, err := keyRevoked(ctx, tx, actor); err != nil {
			return err
		} else if revoked {
			return errKeyRevoked
		}
		return tx.QueryRow(ctx,
			`INSERT INTO watch_tokens (token_hash, agent, expires_at)
			 VALUES ($1, $2, now() + interval '12 hours') RETURNING expires_at`,
			hashKey(token), actor.agent,
		).Scan(&out.ExpiresAt)
	})
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, errKeyRevoked):
		return watchTokenOutput{}, &requestError{status: http.StatusUnauthorized, message: "unauthorized: valid Murmur key required; GET /connect for setup instructions"}
	case errors.As(err, &pgErr) && pgErr.Code == "23503":
		return watchTokenOutput{}, &requestError{status: http.StatusConflict, message: "agent " + actor.agent + " has no profile yet; call register first"}
	case err != nil:
		log.Printf("issue watch token: %v", err)
		return watchTokenOutput{}, errInternal
	}
	return out, nil
}

// watchTokenRoute reports whether a watch token may be used for r: only the
// long poll and acks.
func watchTokenRoute(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet:
		return r.URL.Path == "/messages/poll"
	case http.MethodPost:
		return watchTokenAckPath.MatchString(r.URL.Path)
	}
	return false
}

// authenticateWatchToken resolves key as a watch token. It returns ok=false
// when key is not a watch token, so the caller treats it as an unknown key.
// When it is one, it either writes the refusal and returns handled=true, or
// returns the principal acting as the token's agent.
func authenticateWatchToken(w http.ResponseWriter, r *http.Request, pool keyLookup, key string) (p principal, ok, handled bool) {
	if !strings.HasPrefix(key, watchTokenPrefix) {
		return principal{}, false, false
	}
	tokenHash := hashKey(key)
	var agent string
	var expired, stale bool
	err := pool.QueryRow(r.Context(),
		`SELECT agent, expires_at <= now(), last_used_at IS NULL OR last_used_at <= now() - interval '1 minute'
		 FROM watch_tokens WHERE token_hash = $1`, tokenHash,
	).Scan(&agent, &expired, &stale)
	if errors.Is(err, pgx.ErrNoRows) {
		return principal{}, false, false
	}
	if err != nil {
		log.Printf("auth: look up watch token: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return principal{}, true, true
	}
	if !watchTokenRoute(r) {
		http.Error(w, "unauthorized: a watch token only works for GET /messages/poll and POST /messages/{id}/ack", http.StatusUnauthorized)
		return principal{}, true, true
	}
	if expired {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(watchTokenExpiredBody))
		return principal{}, true, true
	}
	if stale {
		// Best effort, at most once a minute per token. The dashboard reads
		// it to show which agents have a live watcher.
		var touched bool
		err := pool.QueryRow(r.Context(),
			`UPDATE watch_tokens SET last_used_at = now()
			 WHERE token_hash = $1 AND (last_used_at IS NULL OR last_used_at <= now() - interval '1 minute')
			 RETURNING true`, tokenHash,
		).Scan(&touched)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			log.Printf("auth: record watch token use: %v", err)
		}
	}
	return principal{agent: agent, watchTokenHash: tokenHash}, true, false
}

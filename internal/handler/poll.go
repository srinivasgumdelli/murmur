package handler

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/srinivasgumdelli/murmur/internal/model"
)

// DB is the subset of pgxpool.Pool the poll handler uses, so tests can
// substitute a mock.
type DB interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type pollResponse struct {
	Messages []model.Message `json:"messages"`
	LastID   int             `json:"last_id"`
}

func Poll(pool DB, notifier *Notifier) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		agent := r.URL.Query().Get("agent")
		if agent == "" {
			http.Error(w, "agent param is required", http.StatusBadRequest)
			return
		}

		if !checkAgent(w, r, agent) {
			return
		}

		after, tail, err := parseAfter(r.URL.Query().Get("after"))
		if err != nil {
			http.Error(w, "after must be a message id or 'latest'", http.StatusBadRequest)
			return
		}
		timeoutSec, _ := strconv.Atoi(r.URL.Query().Get("timeout"))
		if timeoutSec <= 0 || timeoutSec > 60 {
			timeoutSec = 30
		}

		// Update agent heartbeat
		markOnline(r.Context(), pool, agent)

		if tail {
			if err := pool.QueryRow(r.Context(),
				`SELECT COALESCE(MAX(id), 0) FROM messages`).Scan(&after); err != nil {
				log.Printf("poll tip query: %v", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
		}

		// Check for existing messages first
		msgs, lastID, err := fetchPollMessages(r.Context(), pool, agent, after)
		if err != nil {
			log.Printf("poll messages: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if len(msgs) > 0 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pollResponse{Messages: msgs, LastID: lastID})
			return
		}

		// No messages — wait for notification or timeout
		ctx, cancel := context.WithTimeout(r.Context(), time.Duration(timeoutSec)*time.Second)
		defer cancel()

		notifier.Wait(ctx, agent)

		// The key may have been revoked while this request waited. Check
		// before refreshing presence, so a revoked holder cannot mark the
		// agent online.
		revoked, err := keyRevoked(r.Context(), pool, principalFromContext(r.Context()))
		if err != nil {
			log.Printf("poll: recheck key: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if revoked {
			http.Error(w, "unauthorized: valid Murmur key required; GET /connect for setup instructions", http.StatusUnauthorized)
			return
		}

		// Refresh heartbeat after wait
		markOnline(r.Context(), pool, agent)

		// Check again after wakeup
		msgs, lastID, err = fetchPollMessages(r.Context(), pool, agent, after)
		if err != nil {
			log.Printf("poll messages: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if msgs == nil {
			msgs = []model.Message{}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pollResponse{Messages: msgs, LastID: lastID})
	}
}

// markOnline records that the agent is active. It is best effort: a failed
// presence update never fails the request.
func markOnline(ctx context.Context, pool DB, agent string) {
	_, _ = pool.Exec(ctx, `UPDATE agents SET status = 'online', last_seen = now() WHERE name = $1`, agent)
}

// parseAfter resolves the `after` query param. Absent or "latest" means start
// from the current newest message; a number is an explicit cursor (0 replays
// full history).
func parseAfter(v string) (after int, tail bool, err error) {
	if v == "" || v == "latest" {
		return 0, true, nil
	}
	after, err = strconv.Atoi(v)
	return after, false, err
}

func fetchPollMessages(ctx context.Context, pool DB, agent string, after int) ([]model.Message, int, error) {
	rows, err := pool.Query(ctx,
		`SELECT id, sender, session_id, channel, "to", reply_to, message, metadata, status, created_at
		 FROM messages
		 WHERE id > $1
		 AND (
		     sender = $2
		     OR `+messageRecipient+`
		     OR ("to" IS NULL AND reply_to IS NULL)
		     OR ("to" IS NULL AND reply_to IS NOT NULL AND EXISTS (
		         SELECT 1 FROM messages AS parent
		         WHERE parent.id = messages.reply_to AND parent.sender = $2
		     ))
		     OR ("to" IS NULL AND reply_to IS NOT NULL AND EXISTS (
		         SELECT 1 FROM messages AS sibling
		         WHERE sibling.reply_to = messages.reply_to AND sibling.sender = $2
		     ))
		 )
		 ORDER BY id ASC
		 LIMIT 50`,
		after, agent,
	)
	if err != nil {
		return nil, after, err
	}
	defer rows.Close()

	var msgs []model.Message
	lastID := after
	var ids []int
	for rows.Next() {
		var m model.Message
		if err := rows.Scan(&m.ID, &m.Sender, &m.SessionID, &m.Channel, &m.To, &m.ReplyTo, &m.Message, &m.Metadata, &m.Status, &m.CreatedAt); err != nil {
			return nil, after, err
		}
		if m.Status == "sent" && (m.Sender != agent || (m.To != nil && *m.To == agent)) {
			ids = append(ids, m.ID)
			m.Status = "delivered"
		}
		msgs = append(msgs, m)
		lastID = m.ID
	}

	if err := rows.Err(); err != nil {
		return nil, after, err
	}

	if len(ids) > 0 {
		_, _ = pool.Exec(ctx,
			`UPDATE messages SET status = 'delivered' WHERE id = ANY($1::int[]) AND status = 'sent'`, ids)
	}

	return msgs, lastID, nil
}

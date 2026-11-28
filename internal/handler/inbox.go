package handler

import (
	"context"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/model"
)

// maxInboxMessages caps one inbox read.
const maxInboxMessages = 50

type Inbox struct {
	Messages []model.Message `json:"messages"`
	Count    int             `json:"count"`
}

// fetchInbox returns the agent's undelivered messages for a REST response,
// or nil when there is no agent or the query fails.
func fetchInbox(ctx context.Context, pool *pgxpool.Pool, agent string) *Inbox {
	if agent == "" {
		return nil
	}
	inbox, err := queryInbox(ctx, pool, agent, 0, maxInboxMessages)
	if err != nil {
		log.Printf("inbox query: %v", err)
		return nil
	}
	return inbox
}

// queryInbox returns up to limit undelivered messages after the given id that
// were sent to the agent or its groups, and marks them delivered.
func queryInbox(ctx context.Context, pool *pgxpool.Pool, agent string, after, limit int) (*Inbox, error) {
	rows, err := pool.Query(ctx,
		`SELECT id, sender, session_id, channel, "to", reply_to, message, metadata, status, created_at
		 FROM messages
		 WHERE (("to" = $1) OR ("to" IN (
		     SELECT '@' || unnest(groups) FROM agents WHERE name = $1
		 )))
		 AND status = 'sent' AND id > $2
		 ORDER BY id ASC
		 LIMIT $3`,
		agent, after, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []model.Message
	var ids []int
	for rows.Next() {
		var m model.Message
		if err := rows.Scan(&m.ID, &m.Sender, &m.SessionID, &m.Channel, &m.To, &m.ReplyTo, &m.Message, &m.Metadata, &m.Status, &m.CreatedAt); err != nil {
			log.Printf("inbox scan: %v", err)
			continue
		}
		msgs = append(msgs, m)
		ids = append(ids, m.ID)
	}

	if len(ids) > 0 {
		_, err := pool.Exec(ctx,
			`UPDATE messages SET status = 'delivered' WHERE id = ANY($1::int[]) AND status = 'sent'`,
			ids,
		)
		if err != nil {
			log.Printf("inbox mark delivered: %v", err)
		}
		for i := range msgs {
			msgs[i].Status = "delivered"
		}
	}

	if msgs == nil {
		msgs = []model.Message{}
	}

	return &Inbox{Messages: msgs, Count: len(msgs)}, nil
}

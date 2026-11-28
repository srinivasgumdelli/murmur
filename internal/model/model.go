package model

import (
	"encoding/json"
	"time"
)

type Message struct {
	ID        int             `json:"id"`
	Sender    string          `json:"sender"`
	SessionID *string         `json:"session_id,omitempty"`
	Channel   string          `json:"channel"`
	To        *string         `json:"to"`
	ReplyTo   *int            `json:"reply_to,omitempty"`
	Message   string          `json:"message"`
	Metadata  json.RawMessage `json:"metadata"`
	Status    string          `json:"status"`
	CreatedAt time.Time       `json:"created_at"`
}

type Agent struct {
	Name         string    `json:"name"`
	SessionID    string    `json:"session_id"`
	Role         string    `json:"role"`
	Description  *string   `json:"description,omitempty"`
	Capabilities []string  `json:"capabilities"`
	Groups       []string  `json:"groups"`
	Status       string    `json:"status"`
	LastSeen     time.Time `json:"last_seen"`
	MemoryLead   bool      `json:"memory_lead,omitempty"`
	KeyEnrolled  *bool     `json:"key_enrolled,omitempty"`
	// SelfEnrolled is shown to admins: the name was claimed on the private
	// enrollment listener and no admin has confirmed or reclaimed it.
	SelfEnrolled *bool `json:"self_enrolled,omitempty"`
	// WatcherLastSeen is shown to admins: when a watch token of the agent
	// that has not expired was last used. Admins get null when there is none;
	// other callers don't get the field.
	WatcherLastSeen **time.Time `json:"watcher_last_seen,omitempty"`
}

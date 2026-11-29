package schema

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

const ddl = `
CREATE TABLE IF NOT EXISTS messages (
    id SERIAL PRIMARY KEY,
    sender TEXT NOT NULL,
    session_id TEXT,
    channel TEXT NOT NULL DEFAULT 'general',
    "to" TEXT,
    reply_to INT,
    message TEXT NOT NULL,
    metadata JSONB DEFAULT '{}',
    status TEXT NOT NULL DEFAULT 'sent',
    created_at TIMESTAMPTZ DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_messages_channel_id ON messages (channel, id);
CREATE INDEX IF NOT EXISTS idx_messages_created ON messages (created_at);
CREATE INDEX IF NOT EXISTS idx_messages_reply_to ON messages (reply_to);
CREATE INDEX IF NOT EXISTS idx_messages_to ON messages ("to");

CREATE TABLE IF NOT EXISTS agents (
    name TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    role TEXT NOT NULL,
    description TEXT,
    capabilities TEXT[] DEFAULT '{}',
    groups TEXT[] DEFAULT '{}',
    status TEXT NOT NULL DEFAULT 'online',
    last_seen TIMESTAMPTZ DEFAULT now()
);

CREATE TABLE IF NOT EXISTS api_keys (
    key_hash TEXT PRIMARY KEY,
    agent TEXT NOT NULL REFERENCES agents(name),
    created_at TIMESTAMPTZ DEFAULT now()
);

CREATE TABLE IF NOT EXISTS reserved_agent_names (name TEXT PRIMARY KEY);

CREATE OR REPLACE FUNCTION notify_new_message()
RETURNS TRIGGER AS $$
BEGIN
    -- Reserve senders only. Recipients may be names nobody has claimed yet,
    -- and reserving them would let any message block a future enrollment.
    INSERT INTO reserved_agent_names (name)
    SELECT NEW.sender
    WHERE NEW.sender ~ '^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$'
    ON CONFLICT DO NOTHING;
    PERFORM pg_notify('new_message', json_build_object(
        'id', NEW.id,
        'channel', NEW.channel,
        'to', NEW."to"
    )::text);
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS message_inserted ON messages;
CREATE TRIGGER message_inserted
    AFTER INSERT ON messages
    FOR EACH ROW EXECUTE FUNCTION notify_new_message();
`

const migrations = `
ALTER TABLE messages ADD COLUMN IF NOT EXISTS session_id TEXT;
ALTER TABLE messages ADD COLUMN IF NOT EXISTS reply_to INT;
ALTER TABLE messages ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'sent';
ALTER TABLE agents ADD COLUMN IF NOT EXISTS session_id TEXT;
CREATE INDEX IF NOT EXISTS idx_messages_reply_to ON messages (reply_to);
UPDATE agents SET session_id = gen_random_uuid()::text WHERE session_id IS NULL;
ALTER TABLE agents ALTER COLUMN session_id SET NOT NULL;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'online';
UPDATE agents SET status = 'online' WHERE status IS NULL;
CREATE TABLE IF NOT EXISTS api_keys (
    key_hash TEXT PRIMARY KEY,
    agent TEXT NOT NULL,
    created_at TIMESTAMPTZ DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_api_keys_agent ON api_keys (agent);
ALTER TABLE agents ADD COLUMN IF NOT EXISTS groups TEXT[] DEFAULT '{}';
ALTER TABLE agents ADD COLUMN IF NOT EXISTS description TEXT;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS memory_lead BOOLEAN NOT NULL DEFAULT false;
-- Set for names claimed on the unauthenticated private enrollment listener.
-- Admin key issuance and lead promotion require explicit confirmation for them.
ALTER TABLE agents ADD COLUMN IF NOT EXISTS self_enrolled BOOLEAN NOT NULL DEFAULT false;
-- A machine credential lets one machine claim new names under its prefix.
-- Only the SHA-256 of the secret is stored, as for api_keys.
CREATE TABLE IF NOT EXISTS machine_credentials (
    id           BIGSERIAL PRIMARY KEY,
    secret_hash  TEXT NOT NULL UNIQUE,
    prefix       TEXT NOT NULL,
    description  TEXT NOT NULL,
    created_by   TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ
);
-- Records which machine credential claimed a self-enrolled name.
ALTER TABLE agents ADD COLUMN IF NOT EXISTS enrolled_by BIGINT REFERENCES machine_credentials(id);
CREATE INDEX IF NOT EXISTS idx_agents_enrolled_by ON agents (enrolled_by);
-- A device request asks an operator to approve a new machine credential.
-- Only the SHA-256 of the device code is stored. Approval creates the
-- credential with an unusable secret hash; the real secret is minted and
-- returned once, when the device exchanges its code.
CREATE TABLE IF NOT EXISTS device_requests (
    device_code_hash TEXT PRIMARY KEY,
    user_code        TEXT NOT NULL UNIQUE,
    description      TEXT NOT NULL,
    requested_prefix TEXT NOT NULL,
    source           TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at       TIMESTAMPTZ NOT NULL,
    last_polled_at   TIMESTAMPTZ,
    approved_at      TIMESTAMPTZ,
    denied_at        TIMESTAMPTZ,
    exchanged_at     TIMESTAMPTZ,
    credential_id    BIGINT REFERENCES machine_credentials(id)
);
-- A dashboard operator session. id_hash is an HMAC of the session ID keyed
-- with the admin key, so rotating the admin key ends every session.
CREATE TABLE IF NOT EXISTS operator_sessions (
    id_hash    TEXT PRIMARY KEY,
    csrf_hash  TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE IF NOT EXISTS murmur_schema_migrations (name TEXT PRIMARY KEY);
DO $$
BEGIN
    -- v2 also covers older system notice formats. The inserts are idempotent,
    -- so databases that ran the first version are safe to backfill again.
    INSERT INTO murmur_schema_migrations VALUES ('reserve-message-identities-v2')
    ON CONFLICT DO NOTHING;
    IF FOUND THEN
        INSERT INTO reserved_agent_names (name)
        SELECT identity.name FROM (
            SELECT sender AS name FROM messages
            UNION
            SELECT substring(message FROM '^([a-zA-Z0-9][a-zA-Z0-9._-]{0,127}) (?:left$|joined\M|went offline|removed \(inactive\))') FROM messages WHERE sender = 'system'
        ) identity
        WHERE identity.name ~ '^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$'
        ON CONFLICT DO NOTHING;
    END IF;
END;
$$;
CREATE INDEX IF NOT EXISTS idx_messages_to ON messages ("to");
-- Watch tokens let a background watcher poll and ack one agent's inbox.
CREATE TABLE IF NOT EXISTS watch_tokens (
    token_hash TEXT PRIMARY KEY,
    agent TEXT NOT NULL REFERENCES agents(name) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_watch_tokens_agent ON watch_tokens (agent);
-- Native MCP OAuth: Murmur is the authorization server for /mcp. Clients
-- register dynamically, an operator approves each login on the consent
-- page, and a grant authorizes the client (one agent per grant at first,
-- a name prefix since session identity, below). Codes and tokens are
-- stored only as SHA-256 hashes.
CREATE TABLE IF NOT EXISTS oauth_clients (
    client_id     TEXT PRIMARY KEY,
    client_name   TEXT NOT NULL,
    redirect_uris TEXT[] NOT NULL,
    -- The registered metadata, for display.
    metadata      JSONB NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 'dcr' for dynamic client registration.
    source        TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS oauth_grants (
    id           BIGSERIAL PRIMARY KEY,
    client_id    TEXT NOT NULL REFERENCES oauth_clients(client_id),
    agent        TEXT NOT NULL REFERENCES agents(name) ON DELETE CASCADE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_oauth_grants_agent ON oauth_grants (agent);
CREATE TABLE IF NOT EXISTS oauth_tokens (
    token_hash TEXT PRIMARY KEY,
    grant_id   BIGINT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    -- 'access' or 'refresh'.
    kind       TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    -- Refresh tokens: set on rotation.
    used_at    TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_oauth_tokens_grant ON oauth_tokens (grant_id);
-- A pending authorization request, carried through the consent page.
CREATE TABLE IF NOT EXISTS oauth_requests (
    request_id      TEXT PRIMARY KEY,
    client_id       TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    redirect_uri    TEXT NOT NULL,
    state           TEXT NOT NULL,
    code_challenge  TEXT NOT NULL,
    resource        TEXT NOT NULL,
    -- The remote address, shown on the consent page.
    source          TEXT NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    decided_at      TIMESTAMPTZ,
    -- Set on approval.
    code_hash       TEXT UNIQUE,
    code_expires_at TIMESTAMPTZ,
    code_used_at    TIMESTAMPTZ,
    grant_id        BIGINT REFERENCES oauth_grants(id) ON DELETE CASCADE
);
-- Session identity: a grant authorizes a name prefix, and each MCP session
-- acts as its own agent under it. A grant made before prefixes keeps its
-- agent, which stays reachable as the exact legacy name, and gets
-- "<agent>-" as its prefix. New grants carry only a prefix.
ALTER TABLE oauth_grants ADD COLUMN IF NOT EXISTS prefix TEXT;
ALTER TABLE oauth_grants ALTER COLUMN agent DROP NOT NULL;
UPDATE oauth_grants SET prefix = agent || '-' WHERE prefix IS NULL AND agent IS NOT NULL;
-- Records which grant created an agent for one of its sessions.
ALTER TABLE agents ADD COLUMN IF NOT EXISTS oauth_grant BIGINT REFERENCES oauth_grants(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_agents_oauth_grant ON agents (oauth_grant);
`

func Apply(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, ddl); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, migrations)
	return err
}

// ReserveAgentNames persists authorship so later purges cannot free an old name.
func ReserveAgentNames(ctx context.Context, pool *pgxpool.Pool, names []string) error {
	if len(names) == 0 {
		return nil
	}
	_, err := pool.Exec(ctx, `INSERT INTO reserved_agent_names (name)
		SELECT name FROM unnest($1::text[]) AS authors(name)
		WHERE name ~ '^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$'
		ON CONFLICT DO NOTHING`, names)
	return err
}

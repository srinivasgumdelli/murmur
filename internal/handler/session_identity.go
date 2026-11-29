package handler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/srinivasgumdelli/murmur/internal/model"
)

// Session identity: an OAuth login authorizes a name prefix, and each MCP
// session acts as its own agent under it. A session has no agent until it
// calls register: without a name, register uses the prefix plus the
// basename of the client's first root. One live session holds a name at a
// time; another session of the same grant may take over a name whose
// holder has made no tool call for sessionIdleLimit. The map lives in
// memory, so a restart clears it and clients register again.
//
// Agent keys and the admin key never use this: their sessions act as the
// key's agent, as before.

const (
	sessionRootsTimeout = 5 * time.Second
	maxSessionNameLen   = 48
	maxAgentNameLen     = 128
)

// sessionIdleLimit is how long a session holding a name may make no tool
// call before another session of its grant can take the name over. Tests
// shorten it before starting a server.
var sessionIdleLimit = 10 * time.Minute

var (
	errSessionNeedsName     = errors.New("call register with a name first")
	errSessionNotRegistered = errors.New("call register first (omit name to use this project's default)")
	errSessionNameInUse     = errors.New("name in use by another session; call register with a different name")
	errSessionTakenOver     = errors.New("name taken over by another session; call register")
	errSessionNoSession     = errors.New("this login acts per MCP session; reconnect to start a session")
	errSessionNameEmpty     = errors.New("name has no letters or digits; use lowercase letters, digits, '.', '_' or '-'")
	errSessionAgentNotOwned = errors.New("your agent was removed or no longer belongs to this login; call register first (omit name to use this project's default)")
)

type sessionNameRefused struct{ name, reason string }

func (e *sessionNameRefused) Error() string {
	return "name " + e.name + " " + e.reason + "; call register with a different name"
}

type sessionIdentities struct {
	pool *pgxpool.Pool
	idle time.Duration
	now  func() time.Time

	mu sync.Mutex
	// agents maps an MCP session ID to the agent it acts as.
	agents map[string]string
	// holders maps a lowercased agent name to the session holding it,
	// including a session whose claim is still in flight.
	holders map[string]nameHolder
	// lastSeen is each session's last tool call.
	lastSeen map[string]time.Time
	// takenOver records sessions whose name another session took over.
	takenOver map[string]bool
	// watched records sessions with a goroutine waiting to release them.
	watched map[string]bool
}

// nameHolder is the session holding a name, and its grant. Only sessions of
// one grant compete for a name in memory: the database decides between
// grants.
type nameHolder struct {
	session string
	grant   int64
}

func newSessionIdentities(pool *pgxpool.Pool) *sessionIdentities {
	return &sessionIdentities{pool: pool, idle: sessionIdleLimit, now: time.Now,
		agents: map[string]string{}, holders: map[string]nameHolder{}, lastSeen: map[string]time.Time{},
		takenOver: map[string]bool{}, watched: map[string]bool{}}
}

// sanitizeSessionName lowercases name, turns characters outside
// [a-z0-9._-] into "-", collapses and trims runs of "-", and keeps at most
// 48 characters. It returns "" when nothing is left.
func sanitizeSessionName(name string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			c = '-'
		}
		if c == '-' && strings.HasSuffix(b.String(), "-") {
			continue
		}
		b.WriteRune(c)
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > maxSessionNameLen {
		out = strings.TrimRight(out[:maxSessionNameLen], "-")
	}
	if strings.Trim(out, "._") == "" {
		return ""
	}
	return out
}

// rootBasename returns the last path element of a root URI, which is a
// file:// URI for Claude Code's working directory.
func rootBasename(uri string) string {
	p := uri
	if u, err := url.Parse(uri); err == nil && u.Scheme != "" {
		p = u.Path
	}
	p = strings.TrimRight(strings.ReplaceAll(p, "\\", "/"), "/")
	if p == "" {
		return ""
	}
	return path.Base(p)
}

// actor returns the principal a tool call acts as. A key or admin login is
// returned as is. An OAuth login gets the agent its session registered as.
func (s *sessionIdentities) actor(ctx context.Context, req *mcp.CallToolRequest) (principal, error) {
	p := toolPrincipal(req)
	if p.oauthGrant == 0 {
		return p, nil
	}
	id := sessionID(req)
	if id == "" || s.pool == nil {
		return principal{}, errSessionNoSession
	}
	name, takenOver := s.touch(id)
	switch {
	case takenOver:
		return principal{}, errSessionTakenOver
	case name == "":
		return principal{}, errSessionNotRegistered
	}
	lead, ok, err := s.check(ctx, p, name)
	if err != nil {
		return principal{}, err
	}
	if !ok {
		s.unbind(id, name)
		return principal{}, errSessionAgentNotOwned
	}
	p.agent, p.lead = name, lead
	return p, nil
}

// login returns the principal for tools that need only a valid login. An
// OAuth session that has not registered yet acts as its grant's prefix,
// which no agent can hold.
func (s *sessionIdentities) login(req *mcp.CallToolRequest) principal {
	p := toolPrincipal(req)
	if p.oauthGrant == 0 {
		return p
	}
	if id := sessionID(req); id != "" {
		if name, _ := s.touch(id); name != "" {
			p.agent = name
			return p
		}
	}
	p.agent = p.oauthPrefix
	return p
}

// register binds an OAuth session to a name given to the register tool:
// nil means the root default, "" the grant's legacy agent, and anything else
// prefix+name.
func (s *sessionIdentities) register(ctx context.Context, req *mcp.CallToolRequest, name *string) (principal, error) {
	p := toolPrincipal(req)
	id := sessionID(req)
	if id == "" || s.pool == nil {
		return principal{}, errSessionNoSession
	}
	s.touch(id)
	var full string
	switch {
	case name == nil:
		var err error
		if full, err = s.rootName(ctx, p, req.Session); err != nil {
			return principal{}, err
		}
	case *name == "":
		if p.oauthLegacy == "" {
			return principal{}, errors.New(`name "" selects the agent of a login approved before prefixes, and this login has none`)
		}
		full = p.oauthLegacy
	default:
		clean := sanitizeSessionName(*name)
		if clean == "" {
			return principal{}, errSessionNameEmpty
		}
		full = p.oauthPrefix + clean
	}
	if len(full) > maxAgentNameLen {
		return principal{}, fmt.Errorf("name too long: %s is %d characters, and agent names have at most %d; use a shorter name", full, len(full), maxAgentNameLen)
	}
	return s.bind(ctx, p, req.Session, full)
}

// rootName derives the session's default name from the client's first
// root.
func (s *sessionIdentities) rootName(ctx context.Context, p principal, ss *mcp.ServerSession) (string, error) {
	init := ss.InitializeParams()
	if init == nil || init.Capabilities == nil || init.Capabilities.RootsV2 == nil {
		return "", errSessionNeedsName
	}
	ctx, cancel := context.WithTimeout(ctx, sessionRootsTimeout)
	defer cancel()
	roots, err := ss.ListRoots(ctx, nil)
	if err != nil || roots == nil || len(roots.Roots) == 0 || roots.Roots[0] == nil {
		return "", errSessionNeedsName
	}
	base := sanitizeSessionName(rootBasename(roots.Roots[0].URI))
	if base == "" {
		return "", errSessionNeedsName
	}
	return p.oauthPrefix + base, nil
}

// touch records a tool call by session id and returns its agent, and
// whether another session took its name over.
func (s *sessionIdentities) touch(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSeen[id] = s.now()
	return s.agents[id], s.takenOver[id]
}

func (s *sessionIdentities) unbind(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agents[id] == name {
		delete(s.agents, id)
	}
	if key := strings.ToLower(name); s.holders[key].session == id {
		delete(s.holders, key)
	}
}

// release frees everything a closed session held.
func (s *sessionIdentities) release(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.agents, id)
	delete(s.watched, id)
	delete(s.lastSeen, id)
	delete(s.takenOver, id)
	for name, holder := range s.holders {
		if holder.session == id {
			delete(s.holders, name)
		}
	}
}

// bind makes the session act as name: it takes the name lock, claims or
// checks the agent in the database, then switches the session to it. A
// same-grant holder idle for s.idle loses the name to this session.
func (s *sessionIdentities) bind(ctx context.Context, p principal, ss *mcp.ServerSession, name string) (principal, error) {
	id, key := ss.ID(), strings.ToLower(name)
	s.mu.Lock()
	held, taken := s.holders[key]
	evict := ""
	if taken && held.session != id && held.grant == p.oauthGrant {
		if seen, ok := s.lastSeen[held.session]; ok && s.now().Sub(seen) < s.idle {
			s.mu.Unlock()
			return principal{}, errSessionNameInUse
		}
		evict = held.session
	}
	// Hold the name before the database claim, whoever held it, so two
	// sessions of this grant cannot both claim it.
	s.holders[key] = nameHolder{id, p.oauthGrant}
	s.mu.Unlock()

	var evictIdle time.Duration
	if evict != "" {
		evictIdle = s.idle
	}
	lead, err := claimSessionAgent(ctx, s.pool, p, name, evictIdle)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if s.holders[key].session == id && !strings.EqualFold(s.agents[id], name) {
			if taken {
				s.holders[key] = held
			} else {
				delete(s.holders, key)
			}
		}
		return principal{}, err
	}
	if evict != "" && strings.EqualFold(s.agents[evict], name) {
		delete(s.agents, evict)
		s.takenOver[evict] = true
	}
	// Drop every other name this session holds, including one a
	// concurrent register call left behind.
	for other, holder := range s.holders {
		if holder.session == id && other != key {
			delete(s.holders, other)
		}
	}
	s.agents[id] = name
	s.holders[key] = nameHolder{id, p.oauthGrant}
	delete(s.takenOver, id)
	// A session that closed while this claim ran gets a watcher whose Wait
	// returns at once, so its entries never outlive it.
	if !s.watched[id] {
		s.watched[id] = true
		go func() {
			_ = ss.Wait()
			s.release(id)
		}()
	}
	p.agent, p.lead = name, lead
	return p, nil
}

// check reports whether the session's agent is still one this login may act
// as, with its lead flag.
func (s *sessionIdentities) check(ctx context.Context, p principal, name string) (lead, ok bool, err error) {
	err = s.pool.QueryRow(ctx, `SELECT COALESCE(a.memory_lead AND a.role = 'lead', false) FROM agents a JOIN oauth_grants g ON g.id = $2
		WHERE a.name = $1 AND `+grantOwnsAgentSQL, name, p.oauthGrant).Scan(&lead)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		log.Printf("session identity: check agent: %v", err)
		return false, false, errInternal
	}
	return lead, true, nil
}

// claimSessionAgent checks that p's grant may act as name, creating the
// agent through the claim path on first use. An agent whose grant was
// revoked or abandoned is taken over by a grant with exactly the same
// prefix, unless it has agent keys. An agent of a live grant, a key or a machine, a
// reserved name and a letter-case look-alike are refused; the only name
// outside the prefix is the grant's legacy agent.
//
// evictIdle is set when this claim takes the name from an idle session of
// the same grant. The claim then fails with errSessionNameInUse if the
// agent's watcher polled within evictIdle, and otherwise deletes the
// agent's watch tokens, so the old session's watcher stops.
func claimSessionAgent(ctx context.Context, pool *pgxpool.Pool, p principal, name string, evictIdle time.Duration) (bool, error) {
	var lead bool
	if p.oauthLegacy != "" && name == p.oauthLegacy {
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `SELECT COALESCE(a.memory_lead AND a.role = 'lead', false)
				FROM oauth_grants g JOIN agents a ON a.name = g.agent WHERE g.id = $1 AND g.revoked_at IS NULL`, p.oauthGrant).Scan(&lead)
			if errors.Is(err, pgx.ErrNoRows) {
				return &sessionNameRefused{name, "no longer exists"}
			}
			if err != nil {
				return err
			}
			return evictWatcher(ctx, tx, name, evictIdle)
		})
		var refused *sessionNameRefused
		switch {
		case err == nil:
			return lead, nil
		case errors.As(err, &refused), errors.Is(err, errSessionNameInUse):
			return false, err
		}
		log.Printf("session identity: look up legacy agent: %v", err)
		return false, errInternal
	}
	if !nameUnderPrefix(name, p.oauthPrefix) || !model.ValidAgentName(name) || strings.EqualFold(name, "system") {
		return false, &sessionNameRefused{name, "is not a valid agent name under " + p.oauthPrefix}
	}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// Hold the grant before the name lock, so revocation orders with
		// this claim.
		var live bool
		err := tx.QueryRow(ctx, `SELECT true FROM oauth_grants WHERE id = $1 AND revoked_at IS NULL FOR SHARE`, p.oauthGrant).Scan(&live)
		if errors.Is(err, pgx.ErrNoRows) {
			return errKeyRevoked
		}
		if err != nil {
			return err
		}
		if err := lockAgentName(ctx, tx, name); err != nil {
			return err
		}
		var grant *int64
		var orphaned, keyed bool
		var oldPrefix string
		err = tx.QueryRow(ctx, `SELECT a.oauth_grant, COALESCE(a.memory_lead AND a.role = 'lead', false),
				COALESCE(NOT (`+oauthGrantLiveSQL+`), false), COALESCE(g.prefix, g.agent || '-', ''),
				EXISTS (SELECT 1 FROM api_keys k WHERE k.agent = a.name)
			FROM agents a LEFT JOIN oauth_grants g ON g.id = a.oauth_grant WHERE a.name = $1 FOR UPDATE OF a`, name).
			Scan(&grant, &lead, &orphaned, &oldPrefix, &keyed)
		if err == nil {
			switch {
			case grant != nil && *grant == p.oauthGrant:
				return evictWatcher(ctx, tx, name, evictIdle)
			case grant != nil && orphaned && !keyed && oldPrefix == p.oauthPrefix:
				// Its grant was revoked or abandoned, as a logout leaves it.
				// A login with the same prefix takes the agent over, and the
				// old login's watch tokens stop working.
				if _, err := tx.Exec(ctx, `DELETE FROM watch_tokens WHERE agent = $1`, name); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `UPDATE agents SET oauth_grant = $2 WHERE name = $1`, name, p.oauthGrant)
				return err
			}
			// A live grant's agent, one under another prefix, or one from a
			// key or machine.
			return &sessionNameRefused{name, "belongs to another agent"}
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		inserted, err := insertClaimedAgent(ctx, tx, name, false, nil)
		if errors.Is(err, errEnrollmentConflict) || (err == nil && !inserted) {
			return &sessionNameRefused{name, "is reserved or taken"}
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE agents SET oauth_grant = $2 WHERE name = $1`, name, p.oauthGrant)
		return err
	})
	var refused *sessionNameRefused
	switch {
	case err == nil:
		return lead, nil
	case errors.As(err, &refused), errors.Is(err, errKeyRevoked), errors.Is(err, errSessionNameInUse):
		return false, err
	}
	log.Printf("session identity: claim agent: %v", err)
	return false, errInternal
}

// evictWatcher, for a claim that takes name from an idle session (idle >
// 0), refuses when one of the agent's watch tokens was used within idle,
// since a running watcher keeps its session alive, and otherwise deletes
// the agent's watch tokens. A watch token records its use at most once a
// minute.
func evictWatcher(ctx context.Context, tx pgx.Tx, name string, idle time.Duration) error {
	if idle <= 0 {
		return nil
	}
	var watching bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM watch_tokens WHERE agent = $1 AND expires_at > now()
		AND last_used_at > now() - make_interval(secs => $2))`, name, idle.Seconds()).Scan(&watching); err != nil {
		return err
	}
	if watching {
		return errSessionNameInUse
	}
	_, err := tx.Exec(ctx, `DELETE FROM watch_tokens WHERE agent = $1`, name)
	return err
}

// oauthGrantLiveSQL is true for a grant g that is not revoked and not
// abandoned. A grant is abandoned once it has no unused, unexpired refresh
// token; a grant made in the last hour still waiting for its code exchange
// counts as live.
const oauthGrantLiveSQL = `(g.revoked_at IS NULL AND (g.created_at > now() - interval '1 hour'
	OR EXISTS (SELECT 1 FROM oauth_tokens rt WHERE rt.grant_id = g.id AND rt.kind = 'refresh' AND rt.used_at IS NULL AND rt.expires_at > now())))`

// grantOwnsAgentSQL is true when the live grant g owns agent a: its
// sessions created or took over a, or a is its legacy agent.
const grantOwnsAgentSQL = `g.revoked_at IS NULL AND (a.oauth_grant = g.id OR a.name = g.agent)`

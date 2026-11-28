package handler

import (
	"context"
	"errors"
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
// session acts as its own agent under it. The session's name defaults to
// the prefix plus the basename of the client's first root, and register can
// set another. One live session holds a name at a time. The map lives in
// memory, so a restart clears it and clients resolve again.
//
// Agent keys and the admin key never use this: their sessions act as the
// key's agent, as before.

const (
	sessionRootsTimeout = 5 * time.Second
	maxSessionNameLen   = 48
)

var (
	errSessionNeedsName = errors.New("call register with a name first")
	errSessionNameInUse = errors.New("name in use by another session; call register with a different name")
	errSessionNoSession = errors.New("this login acts per MCP session; reconnect to start a session")
	errSessionNameEmpty = errors.New("name has no letters or digits; use lowercase letters, digits, '.', '_' or '-'")
)

type sessionNameRefused struct{ name, reason string }

func (e *sessionNameRefused) Error() string {
	return "name " + e.name + " " + e.reason + "; call register with a different name"
}

type sessionIdentities struct {
	pool *pgxpool.Pool

	mu sync.Mutex
	// agents maps an MCP session ID to the agent it acts as.
	agents map[string]string
	// holders maps a lowercased agent name to the session holding it,
	// including a session whose claim is still in flight.
	holders map[string]nameHolder
	// watched records sessions with a goroutine waiting to release them.
	watched map[string]bool
}

// nameHolder is the session holding a name, and its grant. Only sessions of
// one grant compete for a name in memory: the database already refuses a
// name to every other grant, so a session lingering after its grant was
// revoked never blocks anyone.
type nameHolder struct {
	session string
	grant   int64
}

func newSessionIdentities(pool *pgxpool.Pool) *sessionIdentities {
	return &sessionIdentities{pool: pool, agents: map[string]string{}, holders: map[string]nameHolder{}, watched: map[string]bool{}}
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
// returned as is. An OAuth login gets its session's agent, resolved from
// the client's roots on first use.
func (s *sessionIdentities) actor(ctx context.Context, req *mcp.CallToolRequest) (principal, error) {
	p := toolPrincipal(req)
	if p.oauthGrant == 0 {
		return p, nil
	}
	id := sessionID(req)
	if id == "" || s.pool == nil {
		return principal{}, errSessionNoSession
	}
	if name := s.bound(id); name != "" {
		lead, ok, err := s.check(ctx, p, name)
		if err != nil {
			return principal{}, err
		}
		if ok {
			p.agent, p.lead = name, lead
			return p, nil
		}
		// The agent was deleted or revoked. Resolve again, which refuses
		// the name if it can no longer be used.
		s.unbind(id, name)
	}
	name, err := s.rootName(ctx, p, req.Session)
	if err != nil {
		return principal{}, err
	}
	return s.bind(ctx, p, req.Session, name)
}

// login returns the principal for tools that need only a valid login. An
// OAuth session that has not resolved an agent yet acts as its grant's
// prefix, which no agent can hold.
func (s *sessionIdentities) login(req *mcp.CallToolRequest) principal {
	p := toolPrincipal(req)
	if p.oauthGrant == 0 {
		return p
	}
	if id := sessionID(req); id != "" {
		if name := s.bound(id); name != "" {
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
	if sessionID(req) == "" || s.pool == nil {
		return principal{}, errSessionNoSession
	}
	switch {
	case name == nil:
		full, err := s.rootName(ctx, p, req.Session)
		if err != nil {
			return principal{}, err
		}
		return s.bind(ctx, p, req.Session, full)
	case *name == "":
		if p.oauthLegacy == "" {
			return principal{}, errors.New(`name "" selects the agent of a login approved before prefixes, and this login has none`)
		}
		return s.bind(ctx, p, req.Session, p.oauthLegacy)
	}
	clean := sanitizeSessionName(*name)
	if clean == "" {
		return principal{}, errSessionNameEmpty
	}
	return s.bind(ctx, p, req.Session, p.oauthPrefix+clean)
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

func (s *sessionIdentities) bound(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agents[id]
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
	for name, holder := range s.holders {
		if holder.session == id {
			delete(s.holders, name)
		}
	}
}

// bind makes the session act as name: it takes the name lock, claims or
// checks the agent in the database, then switches the session to it.
func (s *sessionIdentities) bind(ctx context.Context, p principal, ss *mcp.ServerSession, name string) (principal, error) {
	id, key := ss.ID(), strings.ToLower(name)
	s.mu.Lock()
	previous := s.agents[id]
	held, taken := s.holders[key]
	if taken && held.session != id && held.grant == p.oauthGrant {
		s.mu.Unlock()
		return principal{}, errSessionNameInUse
	}
	if !taken || held.grant == p.oauthGrant {
		s.holders[key] = nameHolder{id, p.oauthGrant}
	}
	s.mu.Unlock()

	lead, err := claimSessionAgent(ctx, s.pool, p, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if s.holders[key].session == id && !strings.EqualFold(previous, name) {
			delete(s.holders, key)
		}
		return principal{}, err
	}
	if previous != "" && !strings.EqualFold(previous, name) && s.holders[strings.ToLower(previous)].session == id {
		delete(s.holders, strings.ToLower(previous))
	}
	s.agents[id] = name
	s.holders[key] = nameHolder{id, p.oauthGrant}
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
		WHERE a.name = $1 AND g.revoked_at IS NULL AND (a.oauth_grant = g.id OR a.name = g.agent)`, name, p.oauthGrant).Scan(&lead)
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
// revoked is taken over. An agent of a live grant, a key or a machine, a
// reserved name and a letter-case look-alike are refused; the only name
// outside the prefix is the grant's legacy agent.
func claimSessionAgent(ctx context.Context, pool *pgxpool.Pool, p principal, name string) (bool, error) {
	var lead bool
	if p.oauthLegacy != "" && name == p.oauthLegacy {
		err := pool.QueryRow(ctx, `SELECT COALESCE(a.memory_lead AND a.role = 'lead', false)
			FROM oauth_grants g JOIN agents a ON a.name = g.agent WHERE g.id = $1 AND g.revoked_at IS NULL`, p.oauthGrant).Scan(&lead)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, &sessionNameRefused{name, "no longer exists"}
		}
		if err != nil {
			log.Printf("session identity: look up legacy agent: %v", err)
			return false, errInternal
		}
		return lead, nil
	}
	if !nameUnderPrefix(name, p.oauthPrefix) || !model.ValidAgentName(name) || strings.EqualFold(name, "system") {
		return false, &sessionNameRefused{name, "is not a valid agent name under " + p.oauthPrefix}
	}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// Hold the grant before the name lock. Revocation updates this row
		// first, so it waits for this claim and then revokes its agent.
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
		var orphaned bool
		err = tx.QueryRow(ctx, `SELECT a.oauth_grant, COALESCE(a.memory_lead AND a.role = 'lead', false), COALESCE(g.revoked_at IS NOT NULL, false)
			FROM agents a LEFT JOIN oauth_grants g ON g.id = a.oauth_grant WHERE a.name = $1 FOR UPDATE OF a`, name).
			Scan(&grant, &lead, &orphaned)
		if err == nil {
			switch {
			case grant != nil && *grant == p.oauthGrant:
				return nil
			case grant != nil && orphaned:
				// Its grant was revoked, as a logout does. A login whose
				// prefix covers the name takes the agent over.
				_, err := tx.Exec(ctx, `UPDATE agents SET oauth_grant = $2 WHERE name = $1`, name, p.oauthGrant)
				return err
			}
			// A live grant's agent, or one from a key or machine.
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
	case errors.As(err, &refused), errors.Is(err, errKeyRevoked):
		return false, err
	}
	log.Printf("session identity: claim agent: %v", err)
	return false, errInternal
}

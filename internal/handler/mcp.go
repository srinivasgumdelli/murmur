package handler

import (
	"context"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/srinivasgumdelli/murmur/internal/memory"
)

const (
	// mcpSessionTimeout closes an idle MCP session, releasing its name.
	mcpSessionTimeout = 24 * time.Hour
	// principalExtra is the TokenInfo.Extra key that carries the request's
	// principal to tool handlers.
	principalExtra = "murmur-principal"
	// mcpPlaceholderBearer replaces the credential header that the SDK's
	// bearer middleware reads. The principal is already authenticated, and
	// the placeholder keeps the real credential out of request metadata.
	mcpPlaceholderBearer = "Bearer murmur-authenticated"
)

// MCP serves Murmur's MCP server at /mcp. It carries the messaging tools when
// pool is set and the memory tools when svc is set. Every call needs
// MURMUR_AUTH=required and a valid key or OAuth login.
func MCP(pool *pgxpool.Pool, svc *memory.Service, authMode string) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "murmur", Version: murmurBuildVersion()}, nil)
	ids := newSessionIdentities(pool)
	if pool != nil {
		addMessagingTools(server, pool, ids)
	}
	if svc != nil {
		addMemoryTools(server, svc, ids)
	}

	// Stateful, so every MCP session has its own ID and the server can ask
	// the client for its roots, which needs a streaming response.
	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{SessionTimeout: mcpSessionTimeout})
	// The SDK binds each session to the TokenInfo user that created it and
	// refuses the session ID to anyone else, and hands each request's
	// TokenInfo to the tools, so a call acts with the credential it carries.
	tokenInfo := auth.RequireBearerToken(func(_ context.Context, _ string, r *http.Request) (*auth.TokenInfo, error) {
		p := principalFromContext(r.Context())
		if !p.authenticated() {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: sessionOwner(p), Expiration: time.Now().Add(time.Hour), Extra: map[string]any{principalExtra: p}}, nil
	}, nil)(transport)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authMode != "required" {
			http.Error(w, "Murmur MCP (messaging and memory tools) requires MURMUR_AUTH=required; with chat authentication off, use the REST routes described at GET /connect", http.StatusServiceUnavailable)
			return
		}
		if !principalFromContext(r.Context()).authenticated() {
			memoryError(w, memory.ErrUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		r = withBaseURL(r)
		r.Header = r.Header.Clone()
		r.Header.Del("X-Murmur-Key")
		r.Header.Set("Authorization", mcpPlaceholderBearer)
		tokenInfo.ServeHTTP(w, r)
	})
}

// sessionOwner names who a session belongs to: one OAuth grant, one agent,
// or the admin.
func sessionOwner(p principal) string {
	switch {
	case p.oauthGrant != 0:
		return "oauth-grant:" + strconv.FormatInt(p.oauthGrant, 10)
	case p.admin:
		return "admin"
	}
	return "agent:" + p.agent
}

// toolPrincipal returns the principal of the HTTP request that carried a
// tool call. In a stateful session the handler's context belongs to the
// session, so the principal travels in the request's TokenInfo.
func toolPrincipal(req *mcp.CallToolRequest) principal {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return principal{}
	}
	p, _ := req.Extra.TokenInfo.Extra[principalExtra].(principal)
	return p
}

func sessionID(req *mcp.CallToolRequest) string {
	if req == nil || req.Session == nil {
		return ""
	}
	return req.Session.ID()
}

// withPrincipal returns ctx acting as p, for the helpers shared with the
// REST routes.
func withPrincipal(ctx context.Context, p principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func murmurBuildVersion() string {
	const development = "0.0.0-dev"
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return development
	}
	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && setting.Value != "" {
			return development + "+" + setting.Value
		}
	}
	return development
}

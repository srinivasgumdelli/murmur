package handler

import (
	"net/http"
	"runtime/debug"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/srinivasgumdelli/murmur/internal/memory"
)

// MCP serves Murmur's MCP server at /mcp. It carries the messaging tools when
// pool is set and the memory tools when svc is set. Every call needs
// MURMUR_AUTH=required and a valid key.
func MCP(pool *pgxpool.Pool, svc *memory.Service, authMode string) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "murmur", Version: murmurBuildVersion()}, nil)
	if pool != nil {
		addMessagingTools(server, pool)
	}
	if svc != nil {
		addMemoryTools(server, svc)
	}

	transport := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authMode != "required" {
			http.Error(w, "Murmur MCP (messaging and memory tools) requires MURMUR_AUTH=required; with chat authentication off, use the REST routes described at GET /connect", http.StatusServiceUnavailable)
			return
		}
		if p := memoryActorFromContext(r.Context()); p.Name() == "" {
			memoryError(w, memory.ErrUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		transport.ServeHTTP(w, withBaseURL(r))
	})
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

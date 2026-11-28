package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/connect"
	"github.com/srinivasgumdelli/murmur/internal/handler"
	"github.com/srinivasgumdelli/murmur/internal/memory"
	"github.com/srinivasgumdelli/murmur/internal/schema"
	"github.com/srinivasgumdelli/murmur/internal/ui"
)

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func positiveSetting(key string, fallback, max int) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 || value > max {
		return 0, fmt.Errorf("%s must be an integer between 1 and %d", key, max)
	}
	return value, nil
}

func main() {
	if len(os.Args) > 1 {
		signals := []os.Signal{syscall.SIGTERM}
		if os.Args[1] != "connect" {
			signals = append(signals, os.Interrupt)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), signals...)
		err := connect.Run(ctx, os.Args[1:])
		cancel()
		if child, ok := err.(*exec.ExitError); ok && child.ExitCode() > 0 {
			os.Exit(child.ExitCode())
		}
		var exit *connect.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.Code)
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	dbURL := getenv("BUS_DATABASE_URL", "postgres://murmur:murmur@localhost:5432/murmur?sslmode=disable")
	port := getenv("BUS_PORT", "4444")
	adminKey := getenv("MURMUR_ADMIN_KEY", "")
	authMode := getenv("MURMUR_AUTH", "off")
	messageTTL := getenv("MURMUR_MESSAGE_TTL", "")
	publicURL := ""
	if raw := os.Getenv("MURMUR_PUBLIC_URL"); raw != "" {
		parsed, err := handler.ParsePublicURL(raw)
		if err != nil {
			return err
		}
		publicURL = parsed
	}
	enrollmentMode := os.Getenv("MURMUR_DOCKER_SELF_ENROLL")
	switch enrollmentMode {
	case "", "0", "1", "auto":
	default:
		return fmt.Errorf("invalid MURMUR_DOCKER_SELF_ENROLL %q; use 0, 1, or auto", enrollmentMode)
	}
	if enrollmentMode == "auto" && authMode != "required" {
		log.Printf("private enrollment inactive with chat auth %q", authMode)
	}
	privateEnroll := enrollmentMode == "1" || (enrollmentMode == "auto" && authMode == "required")
	if privateEnroll && authMode != "required" {
		return errors.New("MURMUR_DOCKER_SELF_ENROLL requires MURMUR_AUTH=required")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	defer func() {
		cancel()
		pool.Close()
	}()

	if err := schema.Apply(ctx, pool); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	log.Printf("schema applied")

	notifier := handler.NewNotifier()
	notifier.Listen(ctx, pool)

	var memoryService *memory.Service
	var memoryCheck func(context.Context) error
	var reapMemory func(context.Context) error
	if authMode == "required" {
		ttlDays, err := positiveSetting("MURMUR_MEMORY_TTL_DAYS", 90, 36500)
		if err != nil {
			return err
		}
		scopeCap, err := positiveSetting("MURMUR_MEMORY_SCOPE_CAP", 1000, 1<<31-1)
		if err != nil {
			return err
		}
		keepExpiredDays, err := positiveSetting("MURMUR_MEMORY_KEEP_EXPIRED_DAYS", 30, 36500)
		if err != nil {
			return err
		}

		store, closeStore, err := openMemoryStore(ctx, pool)
		if err != nil {
			return err
		}
		if closeStore != nil {
			defer func() {
				cancel()
				closeStore()
			}()
		}
		// Author reservation only matters while names can be self-claimed.
		// Enabling enrollment later reruns it at that startup.
		if privateEnroll {
			authors, err := store.Authors(ctx)
			if err == nil {
				err = schema.ReserveAgentNames(ctx, pool, authors)
			}
			if err != nil {
				log.Printf("private enrollment disabled: preserve memory authors: %v", err)
				privateEnroll = false
			}
		}
		var reserveAuthor func(context.Context, string) error
		if privateEnroll {
			reserveAuthor = func(ctx context.Context, author string) error {
				return schema.ReserveAgentNames(ctx, pool, []string{author})
			}
		}

		memoryService = memory.NewService(store, memory.Config{
			AuthMode:      authMode,
			TTLDays:       ttlDays,
			ScopeCap:      scopeCap,
			Publish:       notifier.PublishMemory,
			ReserveAuthor: reserveAuthor,
		})
		memoryCheck = memoryService.Health
		reapMemory = func(ctx context.Context) error {
			return memoryService.Reap(ctx, time.Duration(keepExpiredDays)*24*time.Hour)
		}
	}

	var enrollmentListener net.Listener
	if privateEnroll {
		// No default address: Docker Desktop forwards host.docker.internal to
		// host loopback, so even 127.0.0.1 is reachable from every container.
		// Compose sets the service address on its private network.
		if addr := os.Getenv("MURMUR_DOCKER_ENROLL_ADDR"); addr == "" {
			log.Printf("private enrollment disabled: set MURMUR_DOCKER_ENROLL_ADDR to an address only trusted containers can reach")
		} else if enrollmentListener, err = listenPrivateEnrollment(addr); err != nil {
			log.Printf("private enrollment disabled: %v", err)
		}
	}
	var enrollmentPort atomic.Int64
	if enrollmentListener != nil {
		if tcp, ok := enrollmentListener.Addr().(*net.TCPAddr); ok {
			enrollmentPort.Store(int64(tcp.Port))
		}
	}

	startTime := time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("/messages/stream", handler.MemoryStream(notifier, authMode, pool, handler.Stream(pool)))
	mux.HandleFunc("/messages/poll", handler.Poll(pool, notifier))
	mux.HandleFunc("/messages/", handler.Messages(pool))
	mux.HandleFunc("/messages", handler.Messages(pool))
	mux.HandleFunc("/agents/", handler.Agents(pool))
	mux.HandleFunc("/agents", handler.Agents(pool))
	mux.HandleFunc("/keys", handler.Keys(pool, adminKey))
	handler.InstallMachineCredentialRoutes(mux, pool, adminKey)
	handler.InstallOperatorSessionRoutes(mux, pool, adminKey)
	handler.InstallDeviceRoutes(mux, pool, adminKey)
	handler.InstallOAuthRoutes(mux, pool)
	handler.InstallOAuthLoginRoutes(mux, pool, authMode, adminKey)
	mux.HandleFunc("GET /identity", handler.Identity(authMode))
	mux.HandleFunc("/health", handler.Health(pool, startTime, memoryCheck, func() int { return int(enrollmentPort.Load()) }))
	handler.InstallMemoryRoutes(mux, memoryService, authMode)
	// /mcp carries the messaging tools, and the memory tools when memory is on.
	mux.Handle("/mcp", handler.MCP(pool, memoryService, authMode))
	// The bus URL itself is the onboarding entry point: agents and curl get
	// connection instructions, browsers get the dashboard.
	connectInfo := handler.ConnectInfo(authMode, func() int { return int(enrollmentPort.Load()) })
	dashboard := ui.Handler()
	mux.HandleFunc("/connect", connectInfo)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Vary", "Accept")
			if !handler.PrefersHTML(r) {
				connectInfo(w, r)
				return
			}
		}
		dashboard(w, r)
	})

	// Operator sessions wrap the auth middleware. The session cookie only
	// reaches the device approval routes, which check it themselves.
	srv := handler.WithPublicURL(publicURL, handler.OperatorSessions(pool, adminKey, handler.AuthMiddleware(pool, authMode, adminKey, mux)))
	if authMode != "" && authMode != "off" {
		log.Printf("auth mode: %s", authMode)
	}

	if enrollmentListener != nil {
		privateServer := &http.Server{
			Handler:           handler.PrivateEnrollment(pool),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       15 * time.Second,
		}
		defer privateServer.Close()
		go func() {
			err := privateServer.Serve(enrollmentListener)
			enrollmentPort.Store(0)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("private enrollment listener stopped: %v", err)
			}
		}()
		log.Printf("private enrollment ready on %s", enrollmentListener.Addr())
	}

	handler.StartReaper(ctx, pool, messageTTL, reapMemory)
	log.Printf("murmur ready on :%s", port)
	return http.ListenAndServe(":"+port, srv)
}

// listenPrivateEnrollment refuses wildcard addresses. The enrollment endpoint
// is unauthenticated, so it must bind to a named private network address.
func listenPrivateEnrollment(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("MURMUR_DOCKER_ENROLL_ADDR %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		return nil, fmt.Errorf("MURMUR_DOCKER_ENROLL_ADDR %q binds every interface; use the Compose service name, such as murmur:4445", addr)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	// Forms such as "0:4445" or a name resolving to 0.0.0.0 pass the parse
	// check above but still bind every interface.
	if tcp, ok := l.Addr().(*net.TCPAddr); !ok || tcp.IP.IsUnspecified() {
		l.Close()
		return nil, fmt.Errorf("MURMUR_DOCKER_ENROLL_ADDR %q binds every interface; use the Compose service name, such as murmur:4445", addr)
	}
	return l, nil
}

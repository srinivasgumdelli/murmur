package handler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/srinivasgumdelli/murmur/internal/model"
)

// Machine secrets carry their own prefix, so the auth middleware can refuse
// them on every route except POST /enroll without a lookup for agent keys.
const machineSecretPrefix = "mmc_"

const (
	maxMachinePrefixLen      = 64
	maxMachineDescriptionLen = 256
)

func generateMachineSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return machineSecretPrefix + hex.EncodeToString(b), nil
}

// isMachineSecret reports whether key is a machine credential secret,
// revoked or not.
func isMachineSecret(ctx context.Context, pool keyLookup, key string) (bool, error) {
	var found bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM machine_credentials WHERE secret_hash = $1)`, hashKey(key)).Scan(&found)
	return found, err
}

// validMachinePrefix accepts a prefix that is itself a valid agent name,
// ends in "-", and cannot stand for the system sender.
func validMachinePrefix(prefix string) bool {
	return len(prefix) <= maxMachinePrefixLen &&
		strings.HasSuffix(prefix, "-") &&
		model.ValidAgentName(prefix) &&
		!strings.EqualFold(prefix, "system") &&
		!strings.EqualFold(strings.TrimSuffix(prefix, "-"), "system")
}

// nameUnderPrefix reports whether name starts with prefix, ignoring letter
// case, and has at least one character after it. Agent names are ASCII.
func nameUnderPrefix(name, prefix string) bool {
	return len(name) > len(prefix) && strings.EqualFold(name[:len(prefix)], prefix)
}

// InstallMachineCredentialRoutes adds the admin routes that manage machine
// credentials and the POST /enroll route that claims names with one.
func InstallMachineCredentialRoutes(mux *http.ServeMux, pool *pgxpool.Pool, adminKey string) {
	installMachineCredentialRoutes(mux, pool, adminKey, &claimLimiter{limit: enrollmentLimit, window: enrollmentWindow, now: time.Now})
}

func installMachineCredentialRoutes(mux *http.ServeMux, pool *pgxpool.Pool, adminKey string, limiter *claimLimiter) {
	admin := func(handle func(*pgxpool.Pool, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if adminKey == "" {
				http.Error(w, "machine credentials disabled (MURMUR_ADMIN_KEY not set)", http.StatusNotFound)
				return
			}
			key := requestKey(r)
			if key == "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if !matchesAdminKey(key, adminKey) {
				http.Error(w, "forbidden: machine credentials require the admin key", http.StatusForbidden)
				return
			}
			handle(pool, w, r)
		}
	}
	mux.HandleFunc("POST /machine-credentials", admin(createMachineCredential))
	mux.HandleFunc("GET /machine-credentials", admin(listMachineCredentials))
	mux.HandleFunc("DELETE /machine-credentials/{id}", admin(revokeMachineCredential))
	mux.HandleFunc("POST /enroll", machineEnroll(pool, limiter))
}

type machineCredential struct {
	ID          int64                    `json:"id"`
	Prefix      string                   `json:"prefix"`
	Description string                   `json:"description"`
	CreatedBy   string                   `json:"created_by"`
	CreatedAt   time.Time                `json:"created_at"`
	LastUsedAt  *time.Time               `json:"last_used_at"`
	RevokedAt   *time.Time               `json:"revoked_at"`
	Agents      []machineCredentialAgent `json:"agents"`
}

type machineCredentialAgent struct {
	Name string `json:"name"`
	// KeyEnrolled is false once the agent's keys were revoked.
	KeyEnrolled bool `json:"key_enrolled"`
}

func createMachineCredential(pool *pgxpool.Pool, w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	var req struct {
		Prefix      string `json:"prefix"`
		Description string `json:"description"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid machine credential request", http.StatusBadRequest)
		return
	}
	if !validMachinePrefix(req.Prefix) {
		http.Error(w, `prefix must be a valid agent name of at most 64 characters ending in "-", and not "system-"`, http.StatusBadRequest)
		return
	}
	req.Description = strings.TrimSpace(req.Description)
	if req.Description == "" || len(req.Description) > maxMachineDescriptionLen {
		http.Error(w, "description is required and must be at most 256 bytes", http.StatusBadRequest)
		return
	}

	secret, err := generateMachineSecret()
	if err != nil {
		log.Printf("generate machine secret: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	id, err := insertMachineCredential(r.Context(), pool, hashKey(secret), req.Prefix, req.Description, "installer")
	if err != nil {
		log.Printf("insert machine credential: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(struct {
		ID     int64  `json:"id"`
		Secret string `json:"secret"`
	}{ID: id, Secret: secret})
}

// insertMachineCredential stores a credential by the hash of its secret.
func insertMachineCredential(ctx context.Context, q keyLookup, secretHash, prefix, description, createdBy string) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO machine_credentials (secret_hash, prefix, description, created_by)
		VALUES ($1, $2, $3, $4) RETURNING id`, secretHash, prefix, description, createdBy).Scan(&id)
	return id, err
}

func listMachineCredentials(pool *pgxpool.Pool, w http.ResponseWriter, r *http.Request) {
	rows, err := pool.Query(r.Context(), `SELECT c.id, c.prefix, c.description, c.created_by, c.created_at, c.last_used_at, c.revoked_at,
			COALESCE(array_agg(a.name ORDER BY a.name) FILTER (WHERE a.name IS NOT NULL), '{}'),
			COALESCE(array_agg(a.keyed ORDER BY a.name) FILTER (WHERE a.name IS NOT NULL), '{}')
		FROM machine_credentials c
		LEFT JOIN (
			SELECT name, enrolled_by, EXISTS (SELECT 1 FROM api_keys k WHERE k.agent = agents.name) AS keyed
			FROM agents WHERE enrolled_by IS NOT NULL
		) a ON a.enrolled_by = c.id
		GROUP BY c.id ORDER BY c.id`)
	if err != nil {
		log.Printf("query machine credentials: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	creds := []machineCredential{}
	for rows.Next() {
		var c machineCredential
		var names []string
		var keyed []bool
		if err := rows.Scan(&c.ID, &c.Prefix, &c.Description, &c.CreatedBy, &c.CreatedAt, &c.LastUsedAt, &c.RevokedAt, &names, &keyed); err != nil {
			log.Printf("scan machine credential: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		c.Agents = make([]machineCredentialAgent, len(names))
		for i, name := range names {
			c.Agents[i] = machineCredentialAgent{Name: name, KeyEnrolled: i < len(keyed) && keyed[i]}
		}
		creds = append(creds, c)
	}
	if err := rows.Err(); err != nil {
		log.Printf("list machine credentials: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(creds)
}

func revokeMachineCredential(pool *pgxpool.Pool, w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		http.Error(w, "invalid machine credential id", http.StatusBadRequest)
		return
	}
	var withAgents bool
	switch r.URL.Query().Get("agents") {
	case "", "false":
	case "true":
		withAgents = true
	default:
		http.Error(w, "agents must be true or false", http.StatusBadRequest)
		return
	}

	var out struct {
		ID            int64     `json:"id"`
		Prefix        string    `json:"prefix"`
		RevokedAt     time.Time `json:"revoked_at"`
		RevokedAgents []string  `json:"revoked_agents"`
	}
	out.RevokedAgents = []string{}
	err = pgx.BeginFunc(r.Context(), pool, func(tx pgx.Tx) error {
		// Update the row before reading its agents. In-flight claims hold it
		// shared, so this waits for them and then sees their agents.
		if err := tx.QueryRow(r.Context(), `UPDATE machine_credentials SET revoked_at = COALESCE(revoked_at, now())
			WHERE id = $1 RETURNING id, prefix, revoked_at`, id).Scan(&out.ID, &out.Prefix, &out.RevokedAt); err != nil {
			return err
		}
		if !withAgents {
			return nil
		}
		rows, err := tx.Query(r.Context(), `SELECT name FROM agents WHERE enrolled_by = $1 ORDER BY name`, id)
		if err != nil {
			return err
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := lockAgentName(r.Context(), tx, name); err != nil {
				return err
			}
			// An admin reclaim may have taken the name between the query
			// above and the lock. It then belongs to the operator, so skip it.
			var stillEnrolled bool
			if err := tx.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM agents WHERE name = $1 AND enrolled_by = $2)`,
				name, id).Scan(&stillEnrolled); err != nil {
				return err
			}
			if !stillEnrolled {
				continue
			}
			if err := revokeAgent(r.Context(), tx, name); err != nil {
				return err
			}
			out.RevokedAgents = append(out.RevokedAgents, name)
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "machine credential not found", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("revoke machine credential %d: %v", id, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// machineEnroll claims an unused name under the credential's prefix. The
// claim rules are the private listener's; only the authentication differs.
func machineEnroll(pool *pgxpool.Pool, limiter *claimLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		scheme, secret, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		secret = strings.TrimSpace(secret)
		if !ok || !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(secret, machineSecretPrefix) {
			http.Error(w, "unauthorized: machine credential required", http.StatusUnauthorized)
			return
		}
		// Look the secret up by its hash, as agent keys are. The secret
		// itself is never compared or stored.
		var credentialID int64
		var prefix string
		err := pool.QueryRow(r.Context(), `UPDATE machine_credentials SET last_used_at = now()
			WHERE secret_hash = $1 AND revoked_at IS NULL RETURNING id, prefix`, hashKey(secret)).Scan(&credentialID, &prefix)
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "unauthorized: machine credential required", http.StatusUnauthorized)
			return
		}
		if err != nil {
			log.Printf("machine enrollment: look up credential: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		req, ok := decodeEnrollRequest(w, r)
		if !ok {
			return
		}
		if !nameUnderPrefix(req.Agent, prefix) {
			http.Error(w, "forbidden: this machine credential only claims names starting with "+prefix, http.StatusForbidden)
			return
		}
		if !limiter.allow(strconv.FormatInt(credentialID, 10)) {
			http.Error(w, "too many enrollment attempts; retry later or ask an administrator", http.StatusTooManyRequests)
			return
		}

		switch err := claimAgent(r.Context(), pool, req.Agent, req.KeyHash, &credentialID); {
		case errors.Is(err, errEnrollmentConflict):
			http.Error(w, errEnrollmentConflict.Error(), http.StatusConflict)
		case errors.Is(err, errCredentialRevoked):
			http.Error(w, "unauthorized: machine credential required", http.StatusUnauthorized)
		case err != nil:
			log.Printf("machine enrollment: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(struct {
				Agent string `json:"agent"`
			}{Agent: req.Agent})
		}
	}
}

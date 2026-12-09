// Package bootstrap implements the Awo framework startup sequence.
//
// Startup order (hard dependency chain):
//
//  1. Config load & validate
//  2. PostgreSQL pool init (ping)
//  3. Redis client init (ping)
//  4. EntityRegistry init + system entity registration (all modules via init())
//  5. Fiber app init + route registration (derived from EntityRegistry)
//  6. Fiber server start
//  7. Temporal worker start (concurrent with server, degraded-ok)
//
// EntityRegistry failure is fatal — the process exits because it cannot serve
// requests without registered routes. Temporal failure is degraded — CRUD
// works but workflow starts fail gracefully.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	goredis "github.com/go-redis/redis/v8"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/audit"
	"awo.so/awo/compiler"
	"awo.so/awo/registry"
)

// Config holds all required bootstrap configuration. All fields are required;
// Bootstrap returns an error if any are zero-valued.
type Config struct {
	// DatabaseURL is the pgx-compatible PostgreSQL DSN.
	// Required. Must include the database name.
	DatabaseURL string

	// RedisURL is the go-redis compatible URL (redis://host:port/db).
	// Required. Redis failure during startup is fatal.
	RedisURL string

	// AppName is used in observability labels and log context.
	AppName string

	// ConnectTimeout is how long to wait for initial DB and Redis connections.
	// Default: 10 seconds.
	ConnectTimeout time.Duration
}

func (c *Config) applyDefaults() {
	if c.ConnectTimeout == 0 {
		c.ConnectTimeout = 10 * time.Second
	}
	if c.AppName == "" {
		c.AppName = "awo"
	}
}

func (c *Config) validate() error {
	if c.DatabaseURL == "" {
		return errors.New("bootstrap: DatabaseURL is required")
	}
	if c.RedisURL == "" {
		return errors.New("bootstrap: RedisURL is required")
	}
	return nil
}

// Result holds the initialized infrastructure after a successful Bootstrap call.
type Result struct {
	Pool   *pgxpool.Pool
	Redis  *goredis.Client
	Schema *compiler.CompiledSchema
}

// Run initialises all framework infrastructure in dependency order.
// It returns a Result on success. Any failure is fatal — callers should log
// the error and exit the process.
//
// Run does NOT start the HTTP server or Temporal worker. Those are the
// caller's responsibility after receiving the Result.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	// Step 1: PostgreSQL.
	pool, err := initPostgres(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: postgres: %w", err)
	}
	slog.Info("postgres connected", "app", cfg.AppName)

	if err := validateServingRole(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("bootstrap: postgres role safety: %w", err)
	}

	// Step 2: Redis.
	rdb, err := initRedis(ctx, cfg)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("bootstrap: redis: %w", err)
	}
	slog.Info("redis connected", "app", cfg.AppName)

	// Step 3: Build and compile entity registry.
	// All platform and business modules must have registered their definitions
	// via init() before this point. Import side effects drive registration.
	reg := registry.Build()
	slog.Info("entity registry built", "entities", len(reg.All()))

	// Seal the audit config registry — no further Register calls are permitted.
	// This must happen after all init() functions have run (guaranteed by the
	// time Run is called) and before any request is served.
	audit.Seal()

	schema, err := compiler.Compile(reg)
	if err != nil {
		pool.Close()
		_ = rdb.Close()
		return nil, fmt.Errorf("bootstrap: compile schema: %w", err)
	}
	slog.Info("schema compiled",
		"entities", len(schema.Entities),
		"routes", len(schema.Routes),
		"capability_grants", len(schema.CapabilityGrants),
	)

	return &Result{Pool: pool, Redis: rdb, Schema: schema}, nil
}

// Shutdown gracefully closes all infrastructure connections.
// Call with a deadline context to bound the shutdown time.
func Shutdown(_ context.Context, r *Result) {
	if r.Pool != nil {
		r.Pool.Close()
	}
	if r.Redis != nil {
		_ = r.Redis.Close()
	}
}

func initPostgres(ctx context.Context, cfg Config) (*pgxpool.Pool, error) {
	pctx, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
	defer cancel()

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(pctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return pool, nil
}

func initRedis(ctx context.Context, cfg Config) (*goredis.Client, error) {
	opts, err := goredis.ParseURL(cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	rdb := goredis.NewClient(opts)

	pctx, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
	defer cancel()

	if err := rdb.Ping(pctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return rdb, nil
}

// validateServingRole rejects any PostgreSQL role — the connecting role
// itself, or any role it is a MEMBER of and could therefore SET ROLE to —
// that can bypass Row Level Security. FORCE ROW LEVEL SECURITY cannot stop
// a superuser or BYPASSRLS role; CREATEROLE is rejected too as zero-cost
// least-privilege defense-in-depth (a serving role never needs it, and it
// was a real self-escalation surface on PostgreSQL versions before 16).
//
// pg_has_role(..., 'MEMBER') is used deliberately instead of the more
// precise PostgreSQL 16+ 'SET' privilege type: 'SET' does not exist before
// 16 (this project documents 14+ as supported), and 'MEMBER' is a strict
// superset of 'SET' — a role granted membership WITH SET FALSE still
// reports true for 'MEMBER' even though it genuinely cannot SET ROLE to
// the target. That makes 'MEMBER' unable to miss a real escalation path on
// any supported version, at the cost of rejecting a handful of deliberately
// locked-down configurations that posed no real risk — the correct
// trade-off for a fail-closed startup gate.
func validateServingRole(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, `
		SELECT r.rolname, r.rolsuper, r.rolbypassrls, r.rolcreaterole
		FROM pg_roles r
		WHERE pg_has_role(current_user, r.rolname, 'MEMBER')
		  AND (r.rolsuper OR r.rolbypassrls OR r.rolcreaterole)
	`)
	if err != nil {
		return fmt.Errorf("query role attributes: %w", err)
	}
	defer rows.Close()

	var unsafe []string
	for rows.Next() {
		var rolname string
		var rolsuper, rolbypassrls, rolcreaterole bool
		if err := rows.Scan(&rolname, &rolsuper, &rolbypassrls, &rolcreaterole); err != nil {
			return fmt.Errorf("scan role attributes: %w", err)
		}
		var reasons []string
		if rolsuper {
			reasons = append(reasons, "superuser")
		}
		if rolbypassrls {
			reasons = append(reasons, "bypassrls")
		}
		if rolcreaterole {
			reasons = append(reasons, "createrole")
		}
		unsafe = append(unsafe, fmt.Sprintf("%s (%s)", rolname, strings.Join(reasons, ", ")))
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read role attributes: %w", err)
	}
	if len(unsafe) == 0 {
		return nil
	}

	return fmt.Errorf(
		"the connecting role can bypass Row Level Security via: %s — "+
			"FORCE ROW LEVEL SECURITY cannot stop a superuser, bypassrls, or createrole-privileged role. "+
			"Configure DATABASE_URL to use a restricted role (NOSUPERUSER NOBYPASSRLS NOCREATEROLE) for serving "+
			"(cmd/server / awo serve); use a separate, privileged role only for migrations (cmd/migrate / awo migrate). "+
			"See docs/18-security/SECURITY_MODEL.md and README.md for how to create one",
		strings.Join(unsafe, "; "),
	)
}

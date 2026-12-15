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

// validateServingRole is the fail-closed startup gate that refuses to serve
// traffic on a PostgreSQL connection that can defeat tenant isolation. It
// runs immediately after the pool is established, before Redis and before
// any route is registered, and reports every problem it finds at once so an
// operator can fix the role in a single pass.
//
// It rejects two independent classes of unsafe configuration:
//
//  1. Role attributes. The connecting role, or any role it could SET ROLE
//     to, holds rolsuper or rolbypassrls — either of which bypasses Row
//     Level Security outright. rolcreaterole is rejected with them as
//     zero-cost least-privilege defense-in-depth: a serving role never
//     needs it, and it was a real self-escalation surface on PostgreSQL
//     versions before 16.
//
//  2. Ownership of RLS-protected tables. The connecting role, or any role
//     it could SET ROLE to, owns a table that has RLS enabled. This is a
//     security requirement in its own right and is NOT covered by check 1
//     or by FORCE ROW LEVEL SECURITY. FORCE RLS only subjects an owner to
//     the policies during normal queries; it does nothing to stop that same
//     owner from issuing ALTER TABLE ... DISABLE ROW LEVEL SECURITY,
//     ALTER TABLE ... NO FORCE ROW LEVEL SECURITY, DROP POLICY, or
//     CREATE POLICY ... USING (true) and then reading every tenant's rows.
//     Ownership is therefore a latent, one-statement bypass, which is why
//     schema ownership must stay with a separate migration role.
//
// Tables are identified from the catalog (pg_class.relrowsecurity) rather
// than from a hardcoded list of names, so a table added by any future
// migration is covered automatically and a renamed one cannot slip through.
//
// Legitimate ownership by a separate migration role is deliberately NOT
// flagged: the predicate asks only whether *this* connection could act as
// the owner. A restricted serving role that merely has DML grants on tables
// owned by the migration role passes, which is exactly the two-role
// configuration README.md prescribes.
//
// # Why 'MEMBER' rather than PostgreSQL 16's 'SET'
//
// pg_has_role(..., 'MEMBER') is used deliberately instead of the narrower
// 'SET' privilege type that would most precisely answer "can this role
// actually SET ROLE to that one". Two reasons:
//
//   - 'SET' does not exist before PostgreSQL 16, and this project's ratified
//     minimum is PostgreSQL 15 (docs/00-overview/ARCH_OVERVIEW.md). Querying
//     it would make the gate itself error out on a supported server.
//   - 'MEMBER' is a strict superset of 'SET'. Verified empirically against
//     PostgreSQL 18.7: a membership granted WITH SET FALSE, INHERIT FALSE
//     reports MEMBER = true while both SET and USAGE report false, and that
//     role genuinely cannot SET ROLE to the target.
//
// So 'MEMBER' cannot miss a real escalation path on any supported version.
// The cost is that it is strictly stricter than necessary: it also rejects
// a deliberately locked-down WITH SET FALSE membership that poses no actual
// risk. For a fail-closed startup gate guarding tenant isolation, rejecting
// a safe-but-unusual configuration is the correct direction to err in — the
// operator can drop the unused membership and start.
func validateServingRole(ctx context.Context, pool *pgxpool.Pool) error {
	attrProblems, err := unsafeRoleAttributes(ctx, pool)
	if err != nil {
		return err
	}
	ownerProblems, err := unsafeTableOwnership(ctx, pool)
	if err != nil {
		return err
	}
	if len(attrProblems) == 0 && len(ownerProblems) == 0 {
		return nil
	}

	var b strings.Builder
	b.WriteString("the configured serving role can defeat tenant isolation:")
	for _, p := range append(attrProblems, ownerProblems...) {
		b.WriteString("\n  - ")
		b.WriteString(p)
	}
	b.WriteString(
		"\nWhy this is unsafe: Row Level Security is the only thing separating one tenant's rows" +
			" from another's, and each problem above lets the serving connection read or modify every" +
			" tenant's data. FORCE ROW LEVEL SECURITY cannot help: it does not apply to a superuser or" +
			" a BYPASSRLS role at all, and against a table owner it only constrains ordinary queries" +
			" while leaving that owner free to DISABLE ROW LEVEL SECURITY, DROP POLICY or add a" +
			" permissive policy of its own." +
			"\nHow to fix: run the application server (cmd/server / awo serve) as a restricted serving" +
			" role created with NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE, holding only DML" +
			" grants and owning no application table; run migrations (cmd/migrate / awo migrate) as a" +
			" separate privileged migration role that owns the schema. Point DATABASE_URL at the" +
			" restricted role for serving and at the migration role only for migration commands." +
			"\nSee README.md (\"Database roles: migration vs. serving\") and docs/18-security/SECURITY_MODEL.md.")
	return errors.New(b.String())
}

// unsafeRoleAttributes returns one human-readable problem string per role —
// the connecting role itself or any role it could SET ROLE to — that carries
// an RLS-bypassing or self-escalating attribute.
func unsafeRoleAttributes(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	rows, err := pool.Query(ctx, `
		SELECT r.rolname,
		       r.rolname = current_user AS is_self,
		       r.rolsuper, r.rolbypassrls, r.rolcreaterole
		FROM pg_roles r
		WHERE pg_has_role(current_user, r.oid, 'MEMBER')
		  AND (r.rolsuper OR r.rolbypassrls OR r.rolcreaterole)
		ORDER BY r.rolname
	`)
	if err != nil {
		return nil, fmt.Errorf("query role attributes: %w", err)
	}
	defer rows.Close()

	var problems []string
	for rows.Next() {
		var rolname string
		var isSelf, rolsuper, rolbypassrls, rolcreaterole bool
		if err := rows.Scan(&rolname, &isSelf, &rolsuper, &rolbypassrls, &rolcreaterole); err != nil {
			return nil, fmt.Errorf("scan role attributes: %w", err)
		}
		var attrs []string
		if rolsuper {
			attrs = append(attrs, "SUPERUSER")
		}
		if rolbypassrls {
			attrs = append(attrs, "BYPASSRLS")
		}
		if rolcreaterole {
			attrs = append(attrs, "CREATEROLE")
		}
		if isSelf {
			problems = append(problems, fmt.Sprintf(
				"the connecting role %q has %s",
				rolname, strings.Join(attrs, " + ")))
			continue
		}
		problems = append(problems, fmt.Sprintf(
			"the connecting role can SET ROLE to %q, which has %s",
			rolname, strings.Join(attrs, " + ")))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read role attributes: %w", err)
	}
	return problems, nil
}

// unsafeTableOwnership returns one problem string per owner role, reachable
// from this connection, that owns at least one RLS-enabled table. See
// validateServingRole's doc comment for why ownership is a bypass vector
// that FORCE ROW LEVEL SECURITY does not close.
func unsafeTableOwnership(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	rows, err := pool.Query(ctx, `
		SELECT pg_get_userbyid(c.relowner) AS owner,
		       pg_get_userbyid(c.relowner) = current_user AS is_self,
		       count(*) AS total,
		       (array_agg(n.nspname || '.' || c.relname ORDER BY n.nspname, c.relname))[1:3] AS sample
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p')
		  AND c.relrowsecurity
		  AND n.nspname <> 'information_schema'
		  AND n.nspname NOT LIKE 'pg\_%'
		  AND pg_has_role(current_user, c.relowner, 'MEMBER')
		GROUP BY c.relowner
		ORDER BY owner
	`)
	if err != nil {
		return nil, fmt.Errorf("query table ownership: %w", err)
	}
	defer rows.Close()

	var problems []string
	for rows.Next() {
		var owner string
		var isSelf bool
		var total int
		var sample []string
		if err := rows.Scan(&owner, &isSelf, &total, &sample); err != nil {
			return nil, fmt.Errorf("scan table ownership: %w", err)
		}
		listed := strings.Join(sample, ", ")
		if total > len(sample) {
			listed = fmt.Sprintf("%s, and %d more", listed, total-len(sample))
		}
		if isSelf {
			problems = append(problems, fmt.Sprintf(
				"the connecting role %q owns %d RLS-protected table(s) (%s) — "+
					"an owner can disable RLS or rewrite its policies",
				owner, total, listed))
			continue
		}
		problems = append(problems, fmt.Sprintf(
			"the connecting role is a member of role %q, which owns %d RLS-protected table(s) (%s) — "+
				"it can SET ROLE to that owner and then disable RLS or rewrite its policies",
			owner, total, listed))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read table ownership: %w", err)
	}
	return problems, nil
}

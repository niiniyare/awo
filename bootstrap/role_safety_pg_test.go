package bootstrap

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	// Side-effect imports: registry.Build() (called by Run) panics if no
	// EntityDefinition is registered. This mirrors the exact set
	// cmd/server/main.go blank-imports for entity registration (not its
	// sdui/workflow/observability wiring, which Run never touches).
	_ "awo.so/awo/examples/expense"
	_ "awo.so/awo/platform/attachment"
	_ "awo.so/awo/platform/audit"
	_ "awo.so/awo/platform/flags"
	_ "awo.so/awo/platform/iam"
	_ "awo.so/awo/platform/mail"
	_ "awo.so/awo/platform/metadata"
	_ "awo.so/awo/platform/notification"
	_ "awo.so/awo/platform/organization"
	_ "awo.so/awo/platform/registry"
	_ "awo.so/awo/platform/settings"
	_ "awo.so/awo/platform/tenant"
)

// ── Test infrastructure helpers ──────────────────────────────────────────────

// testDBURL returns TEST_DATABASE_URL or skips the test if it is unset.
func testDBURL(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping PostgreSQL role-safety integration test")
	}
	return dsn
}

// testRedisURL returns REDIS_URL, or a sensible local default.
func testRedisURL() string {
	if v := os.Getenv("REDIS_URL"); v != "" {
		return v
	}
	return "redis://localhost:6379"
}

// openRootPool opens a pool against dsn (expected to be a privileged/owner
// role, e.g. TEST_DATABASE_URL itself) for test setup/teardown DDL, and
// registers it to close on test cleanup.
func openRootPool(t *testing.T, ctx context.Context, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("openRootPool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("openRootPool: ping: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// dsnWithCredentials returns base with its user/password replaced.
func dsnWithCredentials(t *testing.T, base, user, password string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("dsnWithCredentials: parse %q: %v", base, err)
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}

// createRole creates a uniquely-named PostgreSQL role with the given
// space-separated attrs (e.g. "LOGIN NOSUPERUSER BYPASSRLS NOINHERIT") and a
// random password, and registers cleanup to terminate any sessions using it
// and drop it. Returns the role name and password.
func createRole(t *testing.T, ctx context.Context, root *pgxpool.Pool, attrs string) (name, password string) {
	t.Helper()
	name = "awo_test_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	password = strings.ReplaceAll(uuid.New().String(), "-", "")
	sql := fmt.Sprintf(`CREATE ROLE %s PASSWORD '%s' %s`, name, password, attrs)
	if _, err := root.Exec(ctx, sql); err != nil {
		t.Fatalf("createRole %s %q: %v", name, attrs, err)
	}
	t.Cleanup(func() {
		cctx := context.Background()
		_, _ = root.Exec(cctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1`, name)
		// DROP OWNED BY first: a role with any granted privilege left on it
		// (e.g. GRANT EXECUTE ... TO <role>, which several tests do) cannot be
		// dropped directly — Postgres reports "cannot be dropped because some
		// objects depend on it" (confirmed empirically while cleaning up this
		// test's own leftovers during development).
		_, _ = root.Exec(cctx, fmt.Sprintf(`DROP OWNED BY %s CASCADE`, name))
		_, _ = root.Exec(cctx, fmt.Sprintf(`DROP ROLE IF EXISTS %s`, name))
	})
	return name, password
}

// createActiveTenant inserts a minimal ACTIVE platform_tenant row (required
// by set_tenant_context, which validates against this table) and registers
// cleanup to delete it.
func createActiveTenant(t *testing.T, ctx context.Context, root *pgxpool.Pool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	slug := "awo-test-" + strings.ReplaceAll(uuid.New().String(), "-", "")
	_, err := root.Exec(ctx,
		`INSERT INTO platform_tenant (id, name, slug, status, contact_email)
		 VALUES ($1, 'Role Safety Test Tenant', $2, 'ACTIVE', 'role-safety-test@awo.invalid')`,
		id, slug)
	if err != nil {
		t.Fatalf("createActiveTenant: %v", err)
	}
	t.Cleanup(func() {
		_, _ = root.Exec(context.Background(), `DELETE FROM platform_tenant WHERE id = $1`, id)
	})
	return id
}

// createRLSScratchTable creates a dedicated, FORCE-RLS, tenant_id-scoped
// table (independent of business_expense, which carries unrelated NOT NULL
// FK constraints to platform_tenant and iam_user that would otherwise have
// to be satisfied just to prove RLS behavior) and grants grantee DML on it.
// Registers cleanup to drop it.
func createRLSScratchTable(t *testing.T, ctx context.Context, root *pgxpool.Pool, grantee string) string {
	t.Helper()
	table := "awo_test_role_safety_rls"
	ddl := fmt.Sprintf(`
DROP TABLE IF EXISTS %[1]s;
CREATE TABLE %[1]s (
    id        uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL,
    label     text NOT NULL
);
ALTER TABLE %[1]s ENABLE ROW LEVEL SECURITY;
ALTER TABLE %[1]s FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON %[1]s USING (tenant_id = current_tenant_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON %[1]s TO %[2]s;
`, table, grantee)
	if _, err := root.Exec(ctx, ddl); err != nil {
		t.Fatalf("createRLSScratchTable: %v", err)
	}
	t.Cleanup(func() {
		_, _ = root.Exec(context.Background(), fmt.Sprintf(`DROP TABLE IF EXISTS %s`, table))
	})
	return table
}

// setupRestrictedServingResult creates a restricted (non-superuser,
// non-bypassrls, non-createrole) role, two active tenants, and an
// RLS-scoped scratch table granted to that role, then runs the real
// bootstrap.Run against it. Fails the test immediately if bootstrap.Run
// does not succeed (that specific rejection/acceptance behavior is its own
// test — TestValidateServingRole_AcceptsRestrictedRole — this helper is
// shared setup for the tests that need a *working* restricted-role result
// to then probe RLS behavior through).
func setupRestrictedServingResult(t *testing.T, ctx context.Context) (result *Result, table string, tenantA, tenantB uuid.UUID) {
	t.Helper()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	roleName, rolePassword := createRole(t, ctx, root, "LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")
	tenantA = createActiveTenant(t, ctx, root)
	tenantB = createActiveTenant(t, ctx, root)
	table = createRLSScratchTable(t, ctx, root, roleName)
	if _, err := root.Exec(ctx, `GRANT EXECUTE ON FUNCTION set_tenant_context(uuid) TO `+roleName); err != nil {
		t.Fatalf("grant execute on set_tenant_context: %v", err)
	}
	// set_tenant_context is SECURITY INVOKER (not SECURITY DEFINER — only
	// current_tenant_id() is), so it runs with the caller's own privileges and
	// needs SELECT on platform_tenant directly to validate the tenant exists.
	if _, err := root.Exec(ctx, `GRANT SELECT ON platform_tenant TO `+roleName); err != nil {
		t.Fatalf("grant select on platform_tenant: %v", err)
	}

	restrictedDSN := dsnWithCredentials(t, dsn, roleName, rolePassword)
	cfg := Config{DatabaseURL: restrictedDSN, RedisURL: testRedisURL(), AppName: "role-safety-test"}
	result, err := Run(ctx, cfg)
	if err != nil {
		t.Fatalf("bootstrap.Run with restricted role %q: %v", roleName, err)
	}
	t.Cleanup(func() { Shutdown(context.Background(), result) })
	return result, table, tenantA, tenantB
}

// ── Tests ─────────────────────────────────────────────────────────────────

func TestValidateServingRole_RejectsSuperuserRole(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t) // TEST_DATABASE_URL's own role ("admin") is a confirmed superuser.
	cfg := Config{DatabaseURL: dsn, RedisURL: testRedisURL(), AppName: "role-safety-test"}

	result, err := Run(ctx, cfg)
	if result != nil {
		Shutdown(ctx, result)
	}
	if err == nil {
		t.Fatal("expected bootstrap.Run to reject a superuser role, got nil error")
	}
	if !strings.Contains(err.Error(), "superuser") {
		t.Errorf("expected error to mention \"superuser\", got: %v", err)
	}
}

func TestValidateServingRole_RejectsBypassRLSRole(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	roleName, rolePassword := createRole(t, ctx, root, "LOGIN NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")
	cfg := Config{DatabaseURL: dsnWithCredentials(t, dsn, roleName, rolePassword), RedisURL: testRedisURL(), AppName: "role-safety-test"}

	result, err := Run(ctx, cfg)
	if result != nil {
		Shutdown(ctx, result)
	}
	if err == nil {
		t.Fatal("expected bootstrap.Run to reject a BYPASSRLS role, got nil error")
	}
	if !strings.Contains(err.Error(), "bypassrls") {
		t.Errorf("expected error to mention \"bypassrls\", got: %v", err)
	}
}

func TestValidateServingRole_RejectsRoleThatCanAssumeBypassViaMembership(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	// R1: never connected to directly, carries BYPASSRLS.
	r1, _ := createRole(t, ctx, root, "NOLOGIN NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")
	// R2: the role we actually connect as. NOINHERIT so R2 never automatically
	// gets R1's privileges — it can only get them by explicit SET ROLE, which
	// is exactly the escalation path this test proves the check catches.
	r2, r2Password := createRole(t, ctx, root, "LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")
	if _, err := root.Exec(ctx, fmt.Sprintf("GRANT %s TO %s", r1, r2)); err != nil {
		t.Fatalf("GRANT %s TO %s: %v", r1, r2, err)
	}

	cfg := Config{DatabaseURL: dsnWithCredentials(t, dsn, r2, r2Password), RedisURL: testRedisURL(), AppName: "role-safety-test"}
	result, err := Run(ctx, cfg)
	if result != nil {
		Shutdown(ctx, result)
	}
	if err == nil {
		t.Fatal("expected bootstrap.Run to reject a role that can assume BYPASSRLS via membership, got nil error")
	}
	if !strings.Contains(err.Error(), "bypassrls") {
		t.Errorf("expected error to mention \"bypassrls\", got: %v", err)
	}
}

func TestValidateServingRole_RejectsRoleWithCreaterole(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	roleName, rolePassword := createRole(t, ctx, root, "LOGIN NOSUPERUSER NOBYPASSRLS CREATEROLE NOCREATEDB NOINHERIT")
	cfg := Config{DatabaseURL: dsnWithCredentials(t, dsn, roleName, rolePassword), RedisURL: testRedisURL(), AppName: "role-safety-test"}

	result, err := Run(ctx, cfg)
	if result != nil {
		Shutdown(ctx, result)
	}
	if err == nil {
		t.Fatal("expected bootstrap.Run to reject a CREATEROLE role, got nil error")
	}
	if !strings.Contains(err.Error(), "createrole") {
		t.Errorf("expected error to mention \"createrole\", got: %v", err)
	}
}

func TestValidateServingRole_AcceptsRestrictedRole(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	roleName, rolePassword := createRole(t, ctx, root, "LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")
	cfg := Config{DatabaseURL: dsnWithCredentials(t, dsn, roleName, rolePassword), RedisURL: testRedisURL(), AppName: "role-safety-test"}

	result, err := Run(ctx, cfg)
	if err != nil {
		t.Fatalf("expected bootstrap.Run to accept a restricted role, got error: %v", err)
	}
	defer Shutdown(ctx, result)

	if result.Pool == nil {
		t.Error("result.Pool is nil")
	}
	if result.Schema == nil || len(result.Schema.Entities) == 0 {
		t.Error("expected a non-empty compiled schema")
	}
}

// withTenantContext runs fn inside one explicit transaction that first calls
// set_tenant_context(tenantID). This is required, not cosmetic: set_tenant_context
// sets its GUC via set_config(..., is_local=true), which reverts as soon as its
// own statement's transaction commits (confirmed empirically against a live
// session: a second, separate statement on the same connection sees no tenant
// context at all) — so the context-setting call and everything that depends on
// it must share one transaction, matching contrib/pgx's own real WithTx pattern
// (see migration/bootstrap/002_utilities.up.sql's doc comment on set_tenant_context).
func withTenantContext(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, fn func(pgx.Tx) error) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("withTenantContext: begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT set_tenant_context($1)`, tenantID); err != nil {
		t.Fatalf("withTenantContext: set_tenant_context: %v", err)
	}
	if err := fn(tx); err != nil {
		t.Fatalf("withTenantContext: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("withTenantContext: commit: %v", err)
	}
}

func TestValidateServingRole_CrossTenantAccessDenied(t *testing.T) {
	ctx := context.Background()
	result, table, tenantA, tenantB := setupRestrictedServingResult(t, ctx)

	// Insert one row per tenant directly (proving DB-level isolation, not the API),
	// each under its own matching tenant context — the insert itself is subject to
	// the same tenant_isolation policy (no WITH CHECK override), so it would be
	// rejected under the wrong or no context, not just silently misattributed.
	withTenantContext(t, ctx, result.Pool, tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (tenant_id, label) VALUES ($1, 'tenant-a-row')`, table), tenantA)
		return err
	})
	withTenantContext(t, ctx, result.Pool, tenantB, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (tenant_id, label) VALUES ($1, 'tenant-b-row')`, table), tenantB)
		return err
	})

	var count int
	var rowsAffected int64
	withTenantContext(t, ctx, result.Pool, tenantA, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, table)).Scan(&count); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET label = 'tampered' WHERE tenant_id = $1`, table), tenantB)
		if err != nil {
			return err
		}
		rowsAffected = tag.RowsAffected()
		return nil
	})

	if count != 1 {
		t.Errorf("expected exactly 1 row visible under tenant A's context (its own row only), got %d", count)
	}
	if rowsAffected != 0 {
		t.Errorf("expected 0 rows affected updating tenant B's row under tenant A's context, got %d", rowsAffected)
	}
}

func TestValidateServingRole_MissingTenantContextSeesNothing(t *testing.T) {
	ctx := context.Background()
	result, table, tenantA, _ := setupRestrictedServingResult(t, ctx)

	withTenantContext(t, ctx, result.Pool, tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (tenant_id, label) VALUES ($1, 'tenant-a-row')`, table), tenantA)
		return err
	})

	// Deliberately do NOT call set_tenant_context — fresh, standalone statement,
	// no context set (and the prior transaction's context, if any, already
	// reverted on commit regardless).
	var count int
	if err := result.Pool.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, table)).Scan(&count); err != nil {
		t.Fatalf("count with no tenant context: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 rows visible with no tenant context set (fail-closed), got %d — "+
			"contrast: the same query as the superuser role returns every tenant's rows regardless of context, "+
			"which is exactly the bypass this whole safety gate exists to prevent", count)
	}
}

func TestValidateServingRole_ConnectionPoolAppliesRoleToAllConnections(t *testing.T) {
	ctx := context.Background()
	result, table, tenantA, tenantB := setupRestrictedServingResult(t, ctx)

	withTenantContext(t, ctx, result.Pool, tenantA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (tenant_id, label) VALUES ($1, 'tenant-a-row')`, table), tenantA)
		return err
	})
	withTenantContext(t, ctx, result.Pool, tenantB, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (tenant_id, label) VALUES ($1, 'tenant-b-row')`, table), tenantB)
		return err
	})

	check := func() error {
		conn, err := result.Pool.Acquire(ctx)
		if err != nil {
			return fmt.Errorf("acquire: %w", err)
		}
		defer conn.Release()
		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin: %w", err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SELECT set_tenant_context($1)`, tenantA); err != nil {
			return fmt.Errorf("set_tenant_context: %w", err)
		}
		var count int
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, table)).Scan(&count); err != nil {
			return fmt.Errorf("count: %w", err)
		}
		if count != 1 {
			return fmt.Errorf("expected 1 row visible under tenant A's context, got %d", count)
		}
		return tx.Commit(ctx)
	}

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = check()
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent connection %d: %v", i, err)
		}
	}
}

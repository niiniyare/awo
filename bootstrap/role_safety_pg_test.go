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
	// "has SUPERUSER", not bare "superuser": the remediation text itself
	// contains the substring "NOSUPERUSER", which would make a bare
	// substring check pass even if the attribute were never detected.
	if !strings.Contains(err.Error(), "has SUPERUSER") {
		t.Errorf("expected error to report the SUPERUSER attribute, got: %v", err)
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
	if !strings.Contains(err.Error(), "has BYPASSRLS") {
		t.Errorf("expected error to report the BYPASSRLS attribute, got: %v", err)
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
	if !strings.Contains(err.Error(), "has BYPASSRLS") {
		t.Errorf("expected error to report the BYPASSRLS attribute, got: %v", err)
	}
	// The escalation path itself must be named, not just the attribute.
	if !strings.Contains(err.Error(), "can SET ROLE to") {
		t.Errorf("expected error to report the SET ROLE escalation path, got: %v", err)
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
	if !strings.Contains(err.Error(), "has CREATEROLE") {
		t.Errorf("expected error to report the CREATEROLE attribute, got: %v", err)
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

// ── Table-ownership safety ───────────────────────────────────────────────
//
// FORCE ROW LEVEL SECURITY subjects a table's owner to its policies during
// ordinary queries, which makes ownership look harmless. It is not: an owner
// can DISABLE ROW LEVEL SECURITY, NO FORCE ROW LEVEL SECURITY, DROP POLICY,
// or add a permissive policy of its own, and then read every tenant's rows.
// The tests below prove both halves of that argument — that the startup gate
// rejects a connection which owns (or can become the owner of) an
// RLS-protected table, and that a correctly restricted serving role is in
// fact powerless to touch RLS configuration or ownership.

// createRLSTableOwnedBy creates a uniquely-named RLS-enabled, FORCE-RLS
// table owned by owner, and registers cleanup to drop it. Creation runs as
// root and ownership is then transferred, because the owner role in these
// tests deliberately has no CREATE privilege of its own — what is under test
// is ownership, not the ability to create.
func createRLSTableOwnedBy(t *testing.T, ctx context.Context, root *pgxpool.Pool, owner string) string {
	t.Helper()
	table := "awo_test_owned_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	ddl := fmt.Sprintf(`
CREATE TABLE %[1]s (
    id        uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL,
    label     text NOT NULL
);
ALTER TABLE %[1]s ENABLE ROW LEVEL SECURITY;
ALTER TABLE %[1]s FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON %[1]s USING (tenant_id = current_tenant_id());
ALTER TABLE %[1]s OWNER TO %[2]s;
`, table, owner)
	if _, err := root.Exec(ctx, ddl); err != nil {
		t.Fatalf("createRLSTableOwnedBy(%s): %v", owner, err)
	}
	t.Cleanup(func() {
		_, _ = root.Exec(context.Background(), fmt.Sprintf(`DROP TABLE IF EXISTS %s`, table))
	})
	return table
}

// TestValidateServingRole_RejectsRoleOwningRLSProtectedTable covers the case
// FORCE ROW LEVEL SECURITY most convincingly appears to handle and does not:
// a role with no unsafe attribute at all, which simply owns a protected table.
func TestValidateServingRole_RejectsRoleOwningRLSProtectedTable(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	roleName, rolePassword := createRole(t, ctx, root,
		"LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")
	table := createRLSTableOwnedBy(t, ctx, root, roleName)

	cfg := Config{DatabaseURL: dsnWithCredentials(t, dsn, roleName, rolePassword),
		RedisURL: testRedisURL(), AppName: "role-safety-test"}
	result, err := Run(ctx, cfg)
	if result != nil {
		Shutdown(ctx, result)
	}
	if err == nil {
		t.Fatal("expected bootstrap.Run to reject a role that owns an RLS-protected table, got nil error")
	}
	if !strings.Contains(err.Error(), "owns") {
		t.Errorf("expected error to report table ownership, got: %v", err)
	}
	if !strings.Contains(err.Error(), table) {
		t.Errorf("expected error to name the offending table %q, got: %v", table, err)
	}
	if !strings.Contains(err.Error(), roleName) {
		t.Errorf("expected error to name the offending role %q, got: %v", roleName, err)
	}
}

// TestValidateServingRole_RejectsRoleThatCanAssumeTableOwner proves the gate
// follows the escalation path rather than only inspecting the login role: the
// connecting role owns nothing itself, but can SET ROLE to the role that does.
func TestValidateServingRole_RejectsRoleThatCanAssumeTableOwner(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	// ownerRole owns the protected table and is never connected to directly.
	ownerRole, _ := createRole(t, ctx, root,
		"NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")
	table := createRLSTableOwnedBy(t, ctx, root, ownerRole)

	// servingRole is what the application connects as. NOINHERIT so it never
	// passively holds ownerRole's rights — only an explicit SET ROLE reaches
	// them, which is precisely the path under test.
	servingRole, servingPassword := createRole(t, ctx, root,
		"LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")
	if _, err := root.Exec(ctx, fmt.Sprintf("GRANT %s TO %s", ownerRole, servingRole)); err != nil {
		t.Fatalf("GRANT %s TO %s: %v", ownerRole, servingRole, err)
	}

	cfg := Config{DatabaseURL: dsnWithCredentials(t, dsn, servingRole, servingPassword),
		RedisURL: testRedisURL(), AppName: "role-safety-test"}
	result, err := Run(ctx, cfg)
	if result != nil {
		Shutdown(ctx, result)
	}
	if err == nil {
		t.Fatal("expected bootstrap.Run to reject a role that can assume an RLS-protected table's owner, got nil error")
	}
	if !strings.Contains(err.Error(), "can SET ROLE to") {
		t.Errorf("expected error to report the SET ROLE escalation path, got: %v", err)
	}
	if !strings.Contains(err.Error(), ownerRole) {
		t.Errorf("expected error to name the owner role %q, got: %v", ownerRole, err)
	}
	if !strings.Contains(err.Error(), table) {
		t.Errorf("expected error to name the offending table %q, got: %v", table, err)
	}
}

// TestValidateServingRole_AcceptsServingRoleWhenMigrationRoleOwnsTables is the
// positive counterpart to the two tests above: the whole point of the
// ownership check is to force the two-role split, so it must not reject the
// very configuration it is pushing operators towards. Every RLS-protected
// table in TEST_DATABASE_URL is owned by the privileged migration role, and
// the restricted serving role holds only DML grants on them.
func TestValidateServingRole_AcceptsServingRoleWhenMigrationRoleOwnsTables(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	// Confirm the premise rather than assuming it: the migration role really
	// does own RLS-protected tables that the serving role will not own.
	var ownedByRoot int
	if err := root.QueryRow(ctx, `
		SELECT count(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r','p') AND c.relrowsecurity
		  AND n.nspname = 'public'
		  AND pg_get_userbyid(c.relowner) = current_user`).Scan(&ownedByRoot); err != nil {
		t.Fatalf("count migration-role-owned RLS tables: %v", err)
	}
	if ownedByRoot == 0 {
		t.Skip("TEST_DATABASE_URL's role owns no RLS-protected tables — nothing to separate from")
	}

	result, _, _, _ := setupRestrictedServingResult(t, ctx)
	if result == nil {
		t.Fatal("expected a serving result for a correctly separated restricted role")
	}
	t.Logf("accepted restricted serving role against %d RLS-protected tables owned by the migration role", ownedByRoot)
}

// TestValidateServingRole_RestrictedRoleCannotAlterRLSConfiguration proves the
// claim the startup gate rests on: once ownership is correctly separated, the
// serving role genuinely cannot reach RLS configuration. Without this, the
// gate would be asserting a protection nobody had confirmed PostgreSQL
// actually provides.
func TestValidateServingRole_RestrictedRoleCannotAlterRLSConfiguration(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	result, table, _, _ := setupRestrictedServingResult(t, ctx)

	var servingRole string
	if err := result.Pool.QueryRow(ctx, `SELECT current_user`).Scan(&servingRole); err != nil {
		t.Fatalf("read current_user: %v", err)
	}

	attacks := []struct {
		name string
		sql  string
	}{
		{"disable RLS", fmt.Sprintf(`ALTER TABLE %s DISABLE ROW LEVEL SECURITY`, table)},
		{"un-force RLS", fmt.Sprintf(`ALTER TABLE %s NO FORCE ROW LEVEL SECURITY`, table)},
		{"drop the tenant policy", fmt.Sprintf(`DROP POLICY tenant_isolation ON %s`, table)},
		{"add a permissive policy", fmt.Sprintf(`CREATE POLICY awo_test_open ON %s USING (true)`, table)},
		{"take ownership", fmt.Sprintf(`ALTER TABLE %s OWNER TO %s`, table, servingRole)},
	}
	for _, a := range attacks {
		if _, err := result.Pool.Exec(ctx, a.sql); err == nil {
			t.Errorf("restricted serving role was allowed to %s — RLS configuration is not protected", a.name)
		} else {
			t.Logf("%s correctly denied: %v", a.name, err)
		}
	}

	// Ground truth from the owner's own connection, not from the serving
	// role's view: RLS must still be enabled, still forced, and still carry
	// exactly its original policy.
	var rls, forced bool
	var policies int
	if err := root.QueryRow(ctx, `
		SELECT c.relrowsecurity, c.relforcerowsecurity,
		       (SELECT count(*) FROM pg_policy p WHERE p.polrelid = c.oid)
		FROM pg_class c WHERE c.relname = $1`, table).Scan(&rls, &forced, &policies); err != nil {
		t.Fatalf("read RLS state for %q: %v", table, err)
	}
	if !rls || !forced {
		t.Errorf("RLS state changed: relrowsecurity=%v relforcerowsecurity=%v (want true/true)", rls, forced)
	}
	if policies != 1 {
		t.Errorf("policy count on %q = %d, want 1 (the original tenant_isolation policy)", table, policies)
	}

	var owner string
	if err := root.QueryRow(ctx,
		`SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname = $1`, table).Scan(&owner); err != nil {
		t.Fatalf("read owner for %q: %v", table, err)
	}
	if owner == servingRole {
		t.Errorf("serving role %q became the owner of %q", servingRole, table)
	}
}

// TestValidateServingRole_RestrictedRoleCannotEscapeOwnershipSeparation checks
// the remaining escape routes out of the two-role split: granting itself into
// the owner role, switching to it, or simply giving itself BYPASSRLS. If any
// of these worked, the startup gate would be a one-time check the serving role
// could step around at runtime.
func TestValidateServingRole_RestrictedRoleCannotEscapeOwnershipSeparation(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)
	root := openRootPool(t, ctx, dsn)

	result, table, _, _ := setupRestrictedServingResult(t, ctx)

	var servingRole, ownerRole string
	if err := result.Pool.QueryRow(ctx, `SELECT current_user`).Scan(&servingRole); err != nil {
		t.Fatalf("read current_user: %v", err)
	}
	if err := root.QueryRow(ctx,
		`SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname = $1`, table).Scan(&ownerRole); err != nil {
		t.Fatalf("read owner for %q: %v", table, err)
	}
	if ownerRole == servingRole {
		t.Fatalf("test premise broken: serving role %q already owns %q", servingRole, table)
	}

	escapes := []struct {
		name string
		sql  string
	}{
		{"SET ROLE to the table owner", fmt.Sprintf(`SET ROLE %s`, ownerRole)},
		{"grant itself membership in the owner role", fmt.Sprintf(`GRANT %s TO %s`, ownerRole, servingRole)},
		{"grant itself BYPASSRLS", fmt.Sprintf(`ALTER ROLE %s BYPASSRLS`, servingRole)},
		{"grant itself SUPERUSER", fmt.Sprintf(`ALTER ROLE %s SUPERUSER`, servingRole)},
		{"create a new privileged role", `CREATE ROLE awo_test_escape_role BYPASSRLS`},
	}
	for _, e := range escapes {
		if _, err := result.Pool.Exec(ctx, e.sql); err == nil {
			t.Errorf("restricted serving role was allowed to %s — ownership separation is escapable", e.name)
			// Undo anything that unexpectedly succeeded so later tests and the
			// shared database are not left in a weakened state.
			_, _ = root.Exec(ctx, fmt.Sprintf(`ALTER ROLE %s NOBYPASSRLS NOSUPERUSER`, servingRole))
			_, _ = root.Exec(ctx, fmt.Sprintf(`REVOKE %s FROM %s`, ownerRole, servingRole))
			_, _ = root.Exec(ctx, `DROP ROLE IF EXISTS awo_test_escape_role`)
		} else {
			t.Logf("%s correctly denied: %v", e.name, err)
		}
	}

	// Re-run the gate against the same live connection: it must still pass,
	// proving none of the attempts above left a residue that changes the
	// verdict.
	if err := validateServingRole(ctx, result.Pool); err != nil {
		t.Errorf("serving role became unsafe after the escape attempts: %v", err)
	}
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/migration"
)

// testMigrateDBURL returns TEST_DATABASE_URL or skips the test if unset.
func testMigrateDBURL(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping migration completeness integration test")
	}
	return dsn
}

// withDatabase rewrites a PostgreSQL DSN to point at a different database on
// the same host, with the same credentials.
func withDatabase(t *testing.T, dsn, dbName string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	u.Path = "/" + dbName
	return u.String()
}

// setupIsolatedDatabase creates a throwaway PostgreSQL *database* (not merely
// an isolated schema) for the migration set to be applied into, and returns
// its DSN.
//
// A separate database — rather than the `search_path`-scoped schema pattern
// testutil/db uses for ordinary table-level tests — is required here
// specifically because this migration set installs PostgreSQL *extensions*
// (`migration/bootstrap/001_extensions.up.sql`, and the pg_trgm requirement
// of platform/settings + platform/metadata). Extensions are database-global
// objects installed into one schema, and `CREATE EXTENSION IF NOT EXISTS`
// resolves to the head of `search_path`. Under the isolated-schema pattern
// that means:
//
//   - the extension is installed *inside the ephemeral test schema*, so its
//     operator classes (e.g. `gin_trgm_ops`) vanish when the schema is
//     dropped — and worse, leak into the shared database until then, where a
//     later run's `IF NOT EXISTS` sees the extension as already present and
//     silently skips it, leaving operator classes unreachable from the new
//     schema's search_path (this exact failure mode was observed on the live
//     test database during Phase 0 verification); and
//   - `001_extensions.down.sql`'s `DROP EXTENSION` would drop extensions
//     *database-wide*, out from under the shared `public` schema, during the
//     down→up round trip below.
//
// Using a dedicated database makes the test both hermetic and faithful to
// production, where migrations run against `public` with no search_path
// games.
func setupIsolatedDatabase(t *testing.T, ctx context.Context, rootDSN string) string {
	t.Helper()

	root, err := pgxpool.New(ctx, rootDSN)
	if err != nil {
		t.Fatalf("connect root pool: %v", err)
	}
	defer root.Close()

	dbName := "awo_migtest_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	if _, err := root.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %q`, dbName)); err != nil {
		t.Fatalf("create isolated database: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		cleanupPool, err := pgxpool.New(cleanupCtx, rootDSN)
		if err != nil {
			t.Logf("cleanup: reconnect to drop %q: %v", dbName, err)
			return
		}
		defer cleanupPool.Close()
		// WITH (FORCE) terminates any lingering backend; PostgreSQL 13+.
		if _, err := cleanupPool.Exec(cleanupCtx,
			fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, dbName)); err != nil {
			t.Logf("cleanup: drop database %q: %v", dbName, err)
		}
	})

	return withDatabase(t, rootDSN, dbName)
}

// TestCompleteness_AllPlatformMigrationsApplyCleanly runs the complete,
// real migration.BuildFS() set (the same set cmd/migrate itself applies)
// against a freshly created, isolated database, and verifies every table
// it's supposed to produce actually exists, every RLS-enabled table is
// forced and policied (exhaustively, not a sample), every table carrying a
// tenant_id column is actually RLS-protected (a check that does not assume
// RLS was remembered), a representative set of indexes/constraints exist,
// re-running is a safe no-op, and a full down-then-up round trip succeeds.
func TestCompleteness_AllPlatformMigrationsApplyCleanly(t *testing.T) {
	ctx := context.Background()
	rootDSN := testMigrateDBURL(t)

	targetDSN := setupIsolatedDatabase(t, ctx, rootDSN)

	target, err := pgxpool.New(ctx, targetDSN)
	if err != nil {
		t.Fatalf("connect isolated-database pool: %v", err)
	}
	defer target.Close()

	vfs := migration.BuildFS()
	src, err := iofs.New(vfs, ".")
	if err != nil {
		t.Fatalf("build iofs source: %v", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, targetDSN)
	if err != nil {
		t.Fatalf("new migrate instance: %v", err)
	}
	defer func() { _, _ = m.Close() }()

	if err := m.Up(); err != nil {
		t.Fatalf("migrate up (fresh isolated database): %v", err)
	}

	expectedTables := []string{
		// Pre-existing modules — confirms the full set still applies together.
		"platform_tenant", "iam_user", "events_outbox", "business_expense",
		"platform_audit_log",
		// The five modules fixed in this phase.
		"platform_setting",
		"platform_feature_flag", "platform_flag_tenant_override",
		"platform_custom_field",
		"platform_module", "platform_tenant_module",
		"platform_organization", "platform_org_type", "platform_org_assignment",
	}
	for _, tbl := range expectedTables {
		if !tableExists(t, ctx, target, "public", tbl) {
			t.Errorf("expected table %q to exist after migrate up, it does not", tbl)
		}
	}

	assertAllRLSEnabledTablesAreForcedAndPolicied(t, ctx, target, "public")
	assertEveryTenantScopedTableHasRLS(t, ctx, target, "public")

	assertConstraintExists(t, ctx, target, "public", "platform_setting_unique")
	assertConstraintExists(t, ctx, target, "public", "platform_custom_field_unique")
	assertIndexExists(t, ctx, target, "public", "idx_platform_organization_tenant_code")

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Errorf("expected second migrate up to be a no-op, got: %v", err)
	}

	v, dirty, err := m.Version()
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if dirty {
		t.Error("expected a clean (non-dirty) migration state")
	}
	// The final version must be the highest version the registry actually
	// produces — computed from migration.All(), not hardcoded, so the test
	// cannot drift from the registry it is checking.
	if want := highestRegisteredVersion(t); uint(want) != v {
		t.Errorf("final migration version = %d, want %d (highest version in migration.All())", v, want)
	}
	t.Logf("final migration version: %d (highest registered: %d)", v, highestRegisteredVersion(t))

	if err := m.Down(); err != nil {
		t.Fatalf("migrate down (full rollback): %v", err)
	}
	if tableExists(t, ctx, target, "public", "platform_organization") {
		t.Error("expected platform_organization to be dropped after full migrate down")
	}
	if err := m.Up(); err != nil {
		t.Fatalf("migrate up (after full down, re-applying from scratch): %v", err)
	}
	if !tableExists(t, ctx, target, "public", "platform_organization") {
		t.Error("expected platform_organization to exist again after re-applying migrate up")
	}
}

// highestRegisteredVersion derives the highest global migration version the
// registry produces, using the same Priority*1000+LocalStep scheme
// migration.BuildFS uses, by reading the built virtual filesystem's own
// filenames rather than duplicating the arithmetic.
func highestRegisteredVersion(t *testing.T) int {
	t.Helper()
	entries, err := fs.ReadDir(migration.BuildFS(), ".")
	if err != nil {
		t.Fatalf("highestRegisteredVersion: readdir: %v", err)
	}
	highest := 0
	for _, e := range entries {
		name := e.Name()
		idx := strings.Index(name, "_")
		if idx < 1 {
			continue
		}
		v, err := strconv.Atoi(name[:idx])
		if err != nil {
			continue
		}
		if v > highest {
			highest = v
		}
	}
	if highest == 0 {
		t.Fatal("highestRegisteredVersion: no versioned migration files found in migration.BuildFS()")
	}
	return highest
}

func tableExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema, table string) bool {
	t.Helper()
	var exists bool
	err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = $1 AND table_name = $2)`,
		schema, table).Scan(&exists)
	if err != nil {
		t.Fatalf("tableExists(%q): %v", table, err)
	}
	return exists
}

// assertAllRLSEnabledTablesAreForcedAndPolicied checks every table in the
// schema that had ENABLE ROW LEVEL SECURITY run on it and asserts each one
// also has FORCE ROW LEVEL SECURITY and at least one policy. Per the
// operator's explicit instruction, this must cover every such table, not a
// representative subset.
func assertAllRLSEnabledTablesAreForcedAndPolicied(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema string) {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = $1 AND rowsecurity = true`, schema)
	if err != nil {
		t.Fatalf("query rowsecurity tables: %v", err)
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var tbl string
		if err := rows.Scan(&tbl); err != nil {
			t.Fatalf("scan rowsecurity table: %v", err)
		}
		tables = append(tables, tbl)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read rowsecurity tables: %v", err)
	}
	if len(tables) == 0 {
		t.Fatal("expected at least one RLS-enabled table after migrate up, found none — test setup is likely broken")
	}
	t.Logf("exhaustive RLS check covering %d RLS-enabled tables: %v", len(tables), tables)

	for _, tbl := range tables {
		var forced bool
		err := pool.QueryRow(ctx, `
			SELECT c.relforcerowsecurity
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2`, schema, tbl).Scan(&forced)
		if err != nil {
			t.Fatalf("query relforcerowsecurity for %q: %v", tbl, err)
		}
		if !forced {
			t.Errorf("table %q has ROW LEVEL SECURITY enabled but not FORCEd — "+
				"the table owner (and any role that owns it) would bypass RLS", tbl)
		}

		var policyCount int
		if err := pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM pg_policies WHERE schemaname = $1 AND tablename = $2`,
			schema, tbl).Scan(&policyCount); err != nil {
			t.Fatalf("query pg_policies for %q: %v", tbl, err)
		}
		if policyCount == 0 {
			t.Errorf("table %q has ROW LEVEL SECURITY enabled but no policy defined — every row is denied, not isolated", tbl)
		}
	}
}

// assertEveryTenantScopedTableHasRLS is the non-circular complement to
// assertAllRLSEnabledTablesAreForcedAndPolicied. That check defines
// "tenant-scoped" as "RLS is on", which cannot catch the inverse and more
// dangerous mistake: a table that genuinely holds per-tenant rows (it has a
// tenant_id column referencing platform_tenant) but on which
// ENABLE ROW LEVEL SECURITY was never run at all. Such a table reads as
// perfectly fine to a check keyed on rowsecurity = true, while in reality
// every tenant can read every other tenant's rows.
//
// Any legitimate exception must be listed explicitly below, with a reason —
// making a deliberate exemption a visible, reviewable decision instead of a
// silent omission.
func assertEveryTenantScopedTableHasRLS(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema string) {
	t.Helper()

	// Tables that carry a tenant_id column but deliberately do not use RLS,
	// each with the verdict reached by re-examining the IMPLEMENTATION rather
	// than the migration's own comments. That distinction matters: two of the
	// four were originally justified here by citing mechanisms (a Casbin
	// adapter, a naming-series writer) that do not exist, and a third —
	// platform_audit_log — was recorded as "deliberate, not a bug" while an
	// actual cross-tenant disclosure sat behind it (TECHNICAL_DEBT.md P0-A).
	//
	// For every table listed, the application layer is load-bearing for
	// isolation. Each entry states why that is acceptable TODAY; removing an
	// entry is the intended way to re-open the decision. Any NEW tenant-scoped
	// table that forgets RLS fails this test immediately.
	allowedWithoutRLS := map[string]string{
		"events_outbox": "conditionally safe: not a registered entity, so no CRUD or report route " +
			"reaches it; TenantID is set server-side only and the relay calls set_tenant_context " +
			"per event (events/outbox/relay.go restoreTenantContext). Condition: DomainEvent.TenantID " +
			"must always come from authenticated server-side state — see TECHNICAL_DEBT.md P1-5",
		"casbin_rule": "DEAD TABLE: no Go code reads or writes it. The live policy source is " +
			"iam_role_permissions via iam.AuthService.LoadRolePermissions. The migration's claim " +
			"that a 'Casbin adapter filters by tenant_id at query time' describes an adapter that " +
			"does not exist — exposure is zero because the table is unused, not because it is protected",
		"awo_naming_series": "DEAD TABLE: next_naming_series() has no Go caller. Live allocation is " +
			"Redis-backed with the tenant in the counter key (naming/service.go). The migration's " +
			"claim about platform-level writes describes code that does not exist",
		"platform_audit_log": "RLS-free by deliberate architectural decision — ADR-018 (Frozen) and " +
			"docs/12-audit/AUDIT_STORAGE.md §5 ('Do NOT add RLS policies'). ADR-018 assigns tenant " +
			"scoping for reads to the application layer; that filter was MISSING and caused a " +
			"cross-tenant disclosure (TECHNICAL_DEBT.md P0-A). It is now implemented and tested in " +
			"audit.queryHistory + api/handler/history.go. Enabling RLS here would break the " +
			"no-transaction audit write path (login/logout) and audit_retention_role",
	}

	// Partitions inherit their parent's exemption; platform_audit_log is
	// partitioned by month plus a default partition.
	isExemptPartition := func(tbl string) bool {
		return strings.HasPrefix(tbl, "platform_audit_log_")
	}

	rows, err := pool.Query(ctx, `
		SELECT c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid
		WHERE n.nspname = $1
		  AND c.relkind IN ('r', 'p')
		  AND a.attname = 'tenant_id'
		  AND a.attnum > 0
		  AND NOT a.attisdropped
		  AND NOT c.relrowsecurity
		ORDER BY c.relname`, schema)
	if err != nil {
		t.Fatalf("query tenant_id tables without RLS: %v", err)
	}
	defer rows.Close()

	for rows.Next() {
		var tbl string
		if err := rows.Scan(&tbl); err != nil {
			t.Fatalf("scan tenant_id table: %v", err)
		}
		if reason, ok := allowedWithoutRLS[tbl]; ok {
			t.Logf("table %q has a tenant_id column without RLS — documented exemption: %s", tbl, reason)
			continue
		}
		if isExemptPartition(tbl) {
			t.Logf("table %q is a partition of an exempt parent table", tbl)
			continue
		}
		t.Errorf("table %q has a tenant_id column but ROW LEVEL SECURITY is NOT enabled on it — "+
			"every tenant can read and write every other tenant's rows in this table. "+
			"Either enable+force RLS with a tenant_isolation policy, or add an explicit, "+
			"justified exemption to assertEveryTenantScopedTableHasRLS", tbl)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read tenant_id tables: %v", err)
	}
}

func assertConstraintExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema, constraint string) {
	t.Helper()
	var exists bool
	err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.table_constraints WHERE constraint_schema = $1 AND constraint_name = $2)`,
		schema, constraint).Scan(&exists)
	if err != nil {
		t.Fatalf("assertConstraintExists(%q): %v", constraint, err)
	}
	if !exists {
		t.Errorf("expected constraint %q to exist, it does not", constraint)
	}
}

func assertIndexExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool, schema, index string) {
	t.Helper()
	var exists bool
	err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = $1 AND indexname = $2)`,
		schema, index).Scan(&exists)
	if err != nil {
		t.Fatalf("assertIndexExists(%q): %v", index, err)
	}
	if !exists {
		t.Errorf("expected index %q to exist, it does not", index)
	}
}

// TestTenantIsolation_SettingAndCustomField_PG pins the two tenant-isolation
// defects found during Phase 0 verification in the two migrations this phase
// activated for the first time. Both were proven against live PostgreSQL with
// a real restricted (NOSUPERUSER NOBYPASSRLS) role, not mocked:
//
//  1. platform_setting's single USING-only policy also served as its
//     WITH CHECK, so any tenant could UPDATE shared system-scope rows and
//     INSERT rows (scope='system', or a blank scope_ref) that every other
//     tenant then read — a cross-tenant *write* path into shared config.
//  2. platform_custom_field's UNIQUE (entity_name, field_name) omitted
//     tenant_id, so the first tenant to define a field name on an entity
//     locked every other tenant out of that name and leaked its existence
//     through the constraint-violation error.
func TestTenantIsolation_SettingAndCustomField_PG(t *testing.T) {
	ctx := context.Background()
	rootDSN := testMigrateDBURL(t)

	targetDSN := setupIsolatedDatabase(t, ctx, rootDSN)

	admin, err := pgxpool.New(ctx, targetDSN)
	if err != nil {
		t.Fatalf("connect admin pool: %v", err)
	}
	defer admin.Close()

	src, err := iofs.New(migration.BuildFS(), ".")
	if err != nil {
		t.Fatalf("build iofs source: %v", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, targetDSN)
	if err != nil {
		t.Fatalf("new migrate instance: %v", err)
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Up(); err != nil {
		t.Fatalf("migrate up: %v", err)
	}

	const (
		tenantA = "11111111-1111-1111-1111-111111111111"
		tenantB = "22222222-2222-2222-2222-222222222222"
	)
	seed := []string{
		`INSERT INTO platform_tenant (id, slug, name, status, contact_email) VALUES
		   ('` + tenantA + `','ta','Tenant A','ACTIVE','a@example.test'),
		   ('` + tenantB + `','tb','Tenant B','ACTIVE','b@example.test')`,
		`INSERT INTO platform_setting (namespace, key, scope, scope_ref, value) VALUES
		   ('finance','rate','tenant','` + tenantA + `','"A-private"'),
		   ('finance','rate','tenant','` + tenantB + `','"B-private"'),
		   ('finance','rate','system','','"system-wide"')`,
	}
	for _, stmt := range seed {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// A real restricted serving role — the configuration
	// bootstrap.validateServingRole requires.
	roleName := "awo_rls_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:16]
	// Generated per run, not a reusable literal: a role that outlives a failed
	// run must not also carry a password that is committed to the repository.
	rolePassword := uuid.New().String()
	grants := []string{
		fmt.Sprintf(`CREATE ROLE %q LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT`, roleName, rolePassword),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %q`, roleName),
		fmt.Sprintf(`GRANT ALL ON ALL TABLES IN SCHEMA public TO %q`, roleName),
		fmt.Sprintf(`GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO %q`, roleName),
	}
	for _, stmt := range grants {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatalf("create restricted role: %v", err)
		}
	}
	// Cleanup must open its OWN connections rather than reuse `admin`.
	//
	// Go runs a test function's deferred calls when it returns, and only then
	// runs t.Cleanup callbacks. `defer admin.Close()` above therefore closes
	// the pool *before* this callback runs. The previous version used `admin`
	// here and discarded both errors with `_`, so every run silently leaked a
	// cluster-wide LOGIN role; four such roles were found accumulated on the
	// development cluster during review.
	//
	// Roles are cluster-wide while DROP OWNED BY is per-database, so the
	// privileges granted in the throwaway database are dropped first, from a
	// connection to that database, and the role itself afterwards. Errors are
	// reported — a leak must be visible in test output, not silent.
	//
	// Only this test's own uniquely-named role is touched; nothing matches on
	// a prefix or pattern, so no unrelated role can be affected.
	t.Cleanup(func() {
		cleanupCtx := context.Background()

		if tp, tErr := pgxpool.New(cleanupCtx, targetDSN); tErr == nil {
			defer tp.Close()
			if _, dErr := tp.Exec(cleanupCtx,
				fmt.Sprintf(`DROP OWNED BY %q CASCADE`, roleName)); dErr != nil {
				t.Logf("cleanup: DROP OWNED BY %s: %v", roleName, dErr)
			}
		} else {
			// The throwaway database may already be gone; the role drop below
			// is what actually matters for cluster hygiene.
			t.Logf("cleanup: connect to %s to drop owned objects of %s: %v",
				targetDSN, roleName, tErr)
		}

		rp, rErr := pgxpool.New(cleanupCtx, rootDSN)
		if rErr != nil {
			t.Errorf("cleanup: cannot connect to drop role %s — it will leak into the cluster: %v",
				roleName, rErr)
			return
		}
		defer rp.Close()
		if _, dErr := rp.Exec(cleanupCtx,
			fmt.Sprintf(`DROP ROLE IF EXISTS %q`, roleName)); dErr != nil {
			t.Errorf("cleanup: DROP ROLE %s failed, the role leaks into the cluster: %v",
				roleName, dErr)
		}
	})

	u, err := url.Parse(targetDSN)
	if err != nil {
		t.Fatalf("parse target DSN: %v", err)
	}
	u.User = url.UserPassword(roleName, rolePassword)
	restricted, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatalf("connect restricted pool: %v", err)
	}
	defer restricted.Close()

	// asTenant runs fn inside one transaction with tenant context set.
	// set_tenant_context uses set_config(..., is_local => true), which reverts
	// at the end of the enclosing transaction — so the context and the
	// statements relying on it must share a transaction, exactly as the
	// production contrib/pgx driver does.
	asTenant := func(t *testing.T, tenant string, fn func(tx pgx.Tx) error) error {
		t.Helper()
		tx, err := restricted.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT set_tenant_context($1)`, tenant); err != nil {
			t.Fatalf("set_tenant_context(%s): %v", tenant, err)
		}
		return fn(tx)
	}

	t.Run("SettingReadsOwnTenantAndSystemOnly", func(t *testing.T) {
		_ = asTenant(t, tenantA, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT scope, scope_ref FROM platform_setting ORDER BY scope`)
			if err != nil {
				t.Fatalf("select: %v", err)
			}
			defer rows.Close()
			var got []string
			for rows.Next() {
				var scope, ref string
				if err := rows.Scan(&scope, &ref); err != nil {
					t.Fatalf("scan: %v", err)
				}
				got = append(got, scope+":"+ref)
			}
			want := []string{"system:", "tenant:" + tenantA}
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Errorf("Tenant A sees %v, want %v (Tenant B's row must not be visible)", got, want)
			}
			return nil
		})
	})

	t.Run("SettingCrossTenantUpdateDenied", func(t *testing.T) {
		_ = asTenant(t, tenantA, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE platform_setting SET value = '"HACKED"' WHERE scope_ref = $1`, tenantB)
			if err != nil {
				t.Fatalf("update: %v", err)
			}
			if tag.RowsAffected() != 0 {
				t.Errorf("Tenant A updated %d of Tenant B's platform_setting rows, want 0", tag.RowsAffected())
			}
			return nil
		})
	})

	t.Run("SettingSystemScopeIsReadOnlyToTenants", func(t *testing.T) {
		_ = asTenant(t, tenantA, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE platform_setting SET value = '"HACKED"' WHERE scope = 'system'`)
			if err != nil {
				t.Fatalf("update system row: %v", err)
			}
			if tag.RowsAffected() != 0 {
				t.Errorf("Tenant A updated %d shared system-scope rows, want 0 — "+
					"system settings must be read-only to tenants", tag.RowsAffected())
			}
			return nil
		})
	})

	t.Run("SettingCannotPlantGloballyVisibleRow", func(t *testing.T) {
		for _, tc := range []struct{ name, scope, scopeRef string }{
			{"blank scope_ref", "tenant", ""},
			{"claimed system scope", "system", ""},
			{"another tenant's scope_ref", "tenant", tenantB},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := asTenant(t, tenantA, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx,
						`INSERT INTO platform_setting (namespace, key, scope, scope_ref, value)
						 VALUES ('evil', $1, $2, $3, '"planted"')`, tc.name, tc.scope, tc.scopeRef)
					return err
				})
				if err == nil {
					t.Errorf("Tenant A successfully inserted a platform_setting row with scope=%q scope_ref=%q — "+
						"RLS must reject it", tc.scope, tc.scopeRef)
				}
			})
		}
	})

	t.Run("SettingOwnTenantWriteStillAllowed", func(t *testing.T) {
		err := asTenant(t, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO platform_setting (namespace, key, scope, scope_ref, value)
				 VALUES ('ok', 'k', 'tenant', $1, '"mine"')`, tenantA)
			return err
		})
		if err != nil {
			t.Errorf("Tenant A could not write its own tenant-scoped setting: %v — "+
				"the write policy must not be so tight that legitimate writes fail", err)
		}
	})

	t.Run("CustomFieldNameIsUniquePerTenantNotGlobally", func(t *testing.T) {
		for _, tenant := range []string{tenantA, tenantB} {
			err := asTenant(t, tenant, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx,
					`INSERT INTO platform_custom_field (tenant_id, entity_name, field_name, field_type)
					 VALUES ($1, 'expense', 'cf_shared_name', 'data')`, tenant)
				if err != nil {
					return err
				}
				// Commit so the next tenant's insert races the real constraint.
				return tx.Commit(ctx)
			})
			if err != nil {
				t.Fatalf("tenant %s could not define cf_shared_name on expense: %v — "+
					"two tenants must each be able to use the same custom field name", tenant, err)
			}
		}
	})

	t.Run("CustomFieldNameStillUniqueWithinOneTenant", func(t *testing.T) {
		err := asTenant(t, tenantA, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO platform_custom_field (tenant_id, entity_name, field_name, field_type)
				 VALUES ($1, 'expense', 'cf_shared_name', 'data')`, tenantA)
			return err
		})
		if err == nil {
			t.Error("Tenant A defined the same custom field name twice on the same entity — " +
				"the tenant-scoped unique constraint must still reject a within-tenant duplicate")
		}
	})
}

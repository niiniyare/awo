package main

// Schema parity: does the database a complete migration run produces actually
// match what entity metadata says it should be?
//
// This is the test that makes "metadata is authoritative for the schema" a
// checkable claim rather than an aspiration. It runs the real migration set
// (migration.BuildFS — the same set cmd/migrate applies) into a fresh,
// isolated database, introspects what landed, derives what metadata says
// should have landed, and compares the two structurally.
//
// It deliberately does NOT compare generated SQL text against migration SQL
// text. Those differ in formatting, ordering and spelling for reasons that
// mean nothing (`varchar(255)` vs `character varying(255)`), and agree on
// nothing that matters unless the structures agree. The comparison is between
// two dbschema.Schema values: one built from metadata, one read out of
// PostgreSQL.

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/compiler"
	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/dbschema"
	"awo.so/awo/migration"
	"awo.so/awo/registry"

	// Every module's ENTITY DEFINITIONS must be registered for the comparison
	// to cover the real population. cmd/migrate's own main.go imports only the
	// migration wrappers — it never needs the definitions — so the definition
	// imports are added here, matching the set cmd/awo/cmds_schema.go carries
	// for exactly the same reason. A missing import here would make the
	// comparison silently narrower rather than failing, which is why the
	// tests below assert a non-zero table count.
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

// infrastructureTables are tables that exist by design without a
// corresponding EntityDefinition. Each is listed with the reason it is not a
// generated entity, because "it has no entity" is exactly the excuse that
// would otherwise hide a real omission.
//
// Keeping this list explicit — rather than suppressing extra tables wholesale
// — is what makes a NEW undeclared table show up as a finding.
var infrastructureTables = map[string]string{
	"schema_migrations":             "golang-migrate's own version ledger",
	"awo_naming_series":             "naming-series counter table, bootstrap-owned (migration/bootstrap/002)",
	"events_outbox":                 "transactional outbox; written by events/outbox, not an entity (ADR-025)",
	"casbin_rule":                   "Casbin policy storage, written by the Casbin adapter",
	"platform_audit_log":            "append-only partitioned audit log; written by audit.TransactionalWriter (ADR-018)",
	"platform_audit_log_default":    "partition of platform_audit_log",
	"platform_audit_checkpoint":     "audit verification checkpoints (platform/audit/migrations/002)",
	"platform_audit_config":         "runtime audit configuration (platform/audit/migrations/002)",
	"platform_audit_migration_log":  "audit migration bookkeeping (platform/audit/migrations/002)",
	"audit_sensitive_fields":        "runtime sensitive-field overrides consumed by audit.Sanitizer",
	"custom_entity_records":         "the single shared table every CustomDefinition entity stores rows in",
	"iam_roles":                     "role catalogue seeded by migration, no EntityDefinition",
	"iam_permissions":               "permission catalogue seeded by migration, no EntityDefinition",
	"iam_role_permissions":          "role→permission bindings seeded by migration, no EntityDefinition",
	"iam_login_audit":               "login audit rows written by the auth path",
	"platform_branch":               "legacy org-hierarchy table (see the sprint report's exception register)",
	"platform_org_unit":             "legacy org-hierarchy table (see the sprint report's exception register)",
	"platform_notification":         "notification rows; module registers no migrations.go wrapper",
	"platform_setting_definition":   "settings catalogue seeded by migration",
	"platform_tenant_setting":       "per-tenant setting overrides",
	"platform_flag_tenant_override": "per-tenant feature-flag overrides",
}

// acceptedDifferences is the explicit, justified allowlist the capability
// baseline's §3.3 acceptance criteria calls for: "failing on any divergence
// not covered by an explicit, justified allowlist".
//
// Every entry is a difference between entity metadata and the applied schema
// that has been looked at and deliberately NOT resolved, with the reason. The
// key is "<table>.<object>"; an entry with no object matches the whole table.
//
// Adding an entry is how a divergence stops failing CI. That is the point:
// it takes an edit and a sentence, so nobody silences a finding by accident.
var acceptedDifferences = map[string]string{
	// The applied columns are `integer`; metadata maps FieldTypeInt to
	// `bigint`, which is the right default for anything that counts money or
	// rows. All three are small ordinals (a display sort order, a tree
	// depth), so `integer` is genuinely adequate and `bigint` is genuinely
	// what a fresh table should get.
	//
	// Widening integer → bigint cannot lose data, but it rewrites the table
	// under an ACCESS EXCLUSIVE lock. Three table rewrites to change nothing
	// observable is a worse trade than carrying the difference, so it is
	// carried. The metadata contract has no way to say "32-bit is enough"
	// today; see the sprint report's "Next recommendation".
	"platform_custom_field.sort_order": "FieldTypeInt maps to bigint; applied column is integer. " +
		"Widening is safe but rewrites the table for no observable gain.",
	"platform_org_type.sort_order": "FieldTypeInt maps to bigint; applied column is integer. " +
		"Widening is safe but rewrites the table for no observable gain.",
	"platform_organization.depth": "FieldTypeInt maps to bigint; applied column is integer. " +
		"Widening is safe but rewrites the table for no observable gain.",
}

// unacceptedChanges filters out the differences the register accepts.
func unacceptedChanges(d *dbschema.Diff) []dbschema.Change {
	var out []dbschema.Change
	for _, c := range d.Changes {
		if _, ok := acceptedDifferences[c.Table+"."+c.Object]; ok {
			continue
		}
		if _, ok := acceptedDifferences[c.Table]; ok {
			continue
		}
		out = append(out, c)
	}
	return out
}

// partitionSuffixes identifies audit-log partitions, which are created
// dynamically per month and cannot be enumerated statically.
func isAuditPartition(name string) bool {
	return strings.HasPrefix(name, "platform_audit_log_")
}

// compileRealRegistry builds the schema from every definition this binary
// registers — the real population, not a convenient subset.
func compileRealRegistry(t *testing.T) *compiler.CompiledSchema {
	t.Helper()
	cs, err := compiler.Compile(registry.Build())
	if err != nil {
		t.Fatalf("compile the real registry: %v", err)
	}
	return cs
}

// migrateFresh applies the complete registered migration set to a new
// isolated database and returns a pool connected to it.
func migrateFresh(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	rootDSN := testMigrateDBURL(t)
	targetDSN := setupIsolatedDatabase(t, ctx, rootDSN)

	src, err := iofs.New(migration.BuildFS(), ".")
	if err != nil {
		t.Fatalf("build migration source: %v", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, targetDSN)
	if err != nil {
		t.Fatalf("new migrate instance: %v", err)
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Up(); err != nil {
		t.Fatalf("migrate up: %v", err)
	}

	pool, err := pgxpool.New(ctx, targetDSN)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestSchemaParity_FreshDatabase_PG is the sprint's central claim, executed:
// a clean installation produced by the migration set matches the schema entity
// metadata describes.
func TestSchemaParity_FreshDatabase_PG(t *testing.T) {
	ctx := context.Background()
	pool := migrateFresh(t, ctx)

	desired, err := dbschema.Build(compileRealRegistry(t), dbschema.Options{})
	if err != nil {
		t.Fatalf("build desired schema from metadata: %v", err)
	}
	current, err := dbschema.Introspect(ctx, contribpgx.NewSchemaQuerier(pool), "public")
	if err != nil {
		t.Fatalf("introspect migrated database: %v", err)
	}

	t.Logf("metadata describes %d table(s); the migrated database has %d",
		len(desired.Tables), len(current.Tables))

	ignore := ignoredTables(compileRealRegistry(t), current)

	diff := dbschema.Compare(desired, current, dbschema.DiffOptions{IgnoreTables: ignore})
	if remaining := unacceptedChanges(diff); len(remaining) > 0 {
		t.Errorf("a freshly migrated database does not match entity metadata "+
			"(%d difference(s) not covered by the accepted-difference register).\n\n%s\n"+
			"Every line above is either a migration that was never written, a metadata "+
			"declaration that does not describe the real table, or a difference that "+
			"belongs in acceptedDifferences with a stated reason. None of them is noise: "+
			"representation-only differences (varchar vs character varying, NOW() vs now(), "+
			"IN (...) vs = ANY (ARRAY[...])) are normalised away before this comparison.",
			len(remaining), (&dbschema.Diff{Changes: remaining}).Summary())
	}
	t.Logf("schema parity verified across %d entity tables; %d accepted difference(s)",
		len(desired.Tables), len(diff.Changes))
}

// TestSchemaParity_ExistingDatabaseUpgrade_PG covers the OTHER installation
// shape: a database that already carries migration history, which then has the
// newer migrations applied to it.
//
// A clean install and an upgrade can disagree — a migration that creates a
// table with a column and a later one that adds the same column to an existing
// table are different code paths, and only the second runs on an upgrade. This
// applies the migration set in two stages and asserts parity at the end, so
// both paths are covered rather than only the one a fresh test database takes.
func TestSchemaParity_ExistingDatabaseUpgrade_PG(t *testing.T) {
	ctx := context.Background()
	rootDSN := testMigrateDBURL(t)
	targetDSN := setupIsolatedDatabase(t, ctx, rootDSN)

	src, err := iofs.New(migration.BuildFS(), ".")
	if err != nil {
		t.Fatalf("build migration source: %v", err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, targetDSN)
	if err != nil {
		t.Fatalf("new migrate instance: %v", err)
	}
	defer func() { _, _ = m.Close() }()

	// Stage 1: migrate to an intermediate version, standing in for a
	// deployment that predates this sprint's migrations.
	versions := registeredVersions(t)
	if len(versions) < 3 {
		t.Fatalf("expected several registered migrations, found %d", len(versions))
	}
	intermediate := versions[len(versions)-2]
	if err := m.Migrate(uint(intermediate)); err != nil {
		t.Fatalf("migrate to intermediate version %d: %v", intermediate, err)
	}
	v, dirty, err := m.Version()
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if dirty || uint(intermediate) != v {
		t.Fatalf("expected a clean database at version %d, got %d (dirty=%v)", intermediate, v, dirty)
	}
	t.Logf("stage 1: database at version %d (an installation predating the newest migrations)", v)

	// Stage 2: upgrade the existing database the rest of the way.
	if err := m.Up(); err != nil {
		t.Fatalf("upgrade an existing database to the latest version: %v", err)
	}

	pool, err := pgxpool.New(ctx, targetDSN)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	cs := compileRealRegistry(t)
	desired, err := dbschema.Build(cs, dbschema.Options{})
	if err != nil {
		t.Fatalf("build desired schema: %v", err)
	}
	current, err := dbschema.Introspect(ctx, contribpgx.NewSchemaQuerier(pool), "public")
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}

	diff := dbschema.Compare(desired, current, dbschema.DiffOptions{
		IgnoreTables: ignoredTables(cs, current),
	})
	if remaining := unacceptedChanges(diff); len(remaining) > 0 {
		t.Errorf("an UPGRADED database does not match entity metadata, though a fresh one does "+
			"(%d difference(s)).\n\n%s\n"+
			"A difference that appears only here is a migration that creates the object "+
			"correctly on a new table but never adds it to an existing one.",
			len(remaining), (&dbschema.Diff{Changes: remaining}).Summary())
	}
	t.Logf("upgrade path verified: an existing database reaches the same schema as a clean install")
}

// registeredVersions returns every global migration version, ascending.
func registeredVersions(t *testing.T) []int {
	t.Helper()
	entries, err := fs.ReadDir(migration.BuildFS(), ".")
	if err != nil {
		t.Fatalf("read migration FS: %v", err)
	}
	seen := map[int]bool{}
	for _, e := range entries {
		name := e.Name()
		idx := strings.Index(name, "_")
		if idx < 1 {
			continue
		}
		v, convErr := strconv.Atoi(name[:idx])
		if convErr != nil {
			continue
		}
		seen[v] = true
	}
	out := make([]int, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

// TestSchemaParity_NoUndeclaredEntityTables_PG asserts that every table in a
// migrated database is either described by an EntityDefinition or listed as
// infrastructure with a stated reason.
//
// This is the half of parity the diff above deliberately does not enforce by
// itself: a table nothing declares is not necessarily wrong, but it must be a
// decision someone wrote down.
func TestSchemaParity_NoUndeclaredEntityTables_PG(t *testing.T) {
	ctx := context.Background()
	pool := migrateFresh(t, ctx)

	desired, err := dbschema.Build(compileRealRegistry(t), dbschema.Options{})
	if err != nil {
		t.Fatalf("build desired schema: %v", err)
	}
	current, err := dbschema.Introspect(ctx, contribpgx.NewSchemaQuerier(pool), "public")
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}

	declared := map[string]bool{}
	for _, tbl := range desired.Tables {
		declared[tbl.Name] = true
	}
	for _, n := range dbschema.ExternalTables(compileRealRegistry(t)) {
		declared[n] = true
	}

	var undeclared []string
	for _, tbl := range current.Tables {
		if declared[tbl.Name] || isAuditPartition(tbl.Name) {
			continue
		}
		if _, known := infrastructureTables[tbl.Name]; known {
			continue
		}
		undeclared = append(undeclared, tbl.Name)
	}
	sort.Strings(undeclared)

	if len(undeclared) > 0 {
		t.Errorf("%d table(s) exist after a complete migration run with neither an "+
			"EntityDefinition nor an entry in the infrastructure exception register:\n  - %s\n\n"+
			"Resolve each deliberately: declare the entity, or add it to "+
			"infrastructureTables with the reason it is not one. A table nobody has "+
			"decided about is how metadata and schema drift apart.",
			len(undeclared), strings.Join(undeclared, "\n  - "))
	}
	t.Logf("every one of the %d migrated tables is either a declared entity or a registered exception",
		len(current.Tables))
}

// TestSchemaParity_TenantScopedTablesAreRLSProtected_PG re-asserts the
// security property from the schema model's point of view: anything metadata
// says is tenant-scoped must have RLS enabled, FORCEd, and a policy.
//
// cmd/migrate's completeness test already checks this from the database's
// point of view ("every table with a tenant_id column"). Checking it from
// metadata's as well closes the other direction: a tenant-scoped entity whose
// migration forgot the tenant_id column entirely would satisfy the
// database-side check vacuously.
func TestSchemaParity_TenantScopedTablesAreRLSProtected_PG(t *testing.T) {
	ctx := context.Background()
	pool := migrateFresh(t, ctx)

	desired, err := dbschema.Build(compileRealRegistry(t), dbschema.Options{})
	if err != nil {
		t.Fatalf("build desired schema: %v", err)
	}
	current, err := dbschema.Introspect(ctx, contribpgx.NewSchemaQuerier(pool), "public")
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}

	checked := 0
	for _, want := range desired.Tables {
		if want.RLS == nil || !want.RLS.Enabled {
			continue
		}
		have := current.Table(want.Name)
		if have == nil {
			t.Errorf("tenant-scoped entity %q has no table", want.Name)
			continue
		}
		checked++
		if _, ok := have.Column(dbschema.ColTenantID); !ok {
			t.Errorf("%s: metadata says tenant-scoped but the table has no %s column",
				want.Name, dbschema.ColTenantID)
		}
		if have.RLS == nil || !have.RLS.Enabled {
			t.Errorf("%s: row-level security is not enabled — the serving role reads every tenant's rows", want.Name)
			continue
		}
		if !have.RLS.Forced {
			t.Errorf("%s: row-level security is enabled but not FORCEd — the table owner bypasses every policy", want.Name)
		}
		if len(have.RLS.Policies) == 0 {
			t.Errorf("%s: row-level security is enabled with no policy — every row is denied, not isolated", want.Name)
		}
	}
	if checked == 0 {
		t.Fatal("no tenant-scoped entity tables were checked — the fixture is broken")
	}
	t.Logf("verified RLS enabled + forced + policied on %d tenant-scoped entity tables", checked)
}

// TestSchemaParity_GeneratedDDLAppliesToACleanDatabase_PG proves the other
// direction of authority: the DDL generated from metadata, applied on its own
// to an empty database, produces a schema that matches that same metadata.
//
// Without this, "the generator is authoritative" could be true of a generator
// whose output does not even execute — which is precisely what the previous
// generator's output did, having omitted the custom_fields column every read
// of every entity selects.
func TestSchemaParity_GeneratedDDLAppliesToACleanDatabase_PG(t *testing.T) {
	ctx := context.Background()
	rootDSN := testMigrateDBURL(t)
	targetDSN := setupIsolatedDatabase(t, ctx, rootDSN)

	pool, err := pgxpool.New(ctx, targetDSN)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	// Bootstrap first: generated entity DDL references extensions and the
	// functions bootstrap owns (current_tenant_id, set_updated_at) and FKs
	// platform_tenant. That dependency is the point — the generator does not
	// redefine infrastructure.
	for _, step := range bootstrapAndTenantSQL(t) {
		if _, err := pool.Exec(ctx, step); err != nil {
			t.Fatalf("apply prerequisite migration: %v", err)
		}
	}

	cs := compileRealRegistry(t)
	desired, err := dbschema.Build(cs, dbschema.Options{})
	if err != nil {
		t.Fatalf("build desired schema: %v", err)
	}

	// Which tables this test can stand up on its own.
	//
	// A generated table whose foreign key points at an ExternalSchema entity
	// cannot be created from generated DDL alone: the generator deliberately
	// does not produce that target's table (its isolation model has no
	// metadata vocabulary — see def.SystemDefinition.ExternalSchema), so the
	// reference has nothing to resolve against. That is a real property of
	// the design, not a gap in it: generated DDL and hand-maintained DDL
	// together form the schema, which is what the fresh-database parity test
	// above verifies. This test covers the generated half in isolation, and
	// names what it had to leave out rather than quietly passing on a subset.
	generated := map[string]bool{}
	for _, t := range desired.Tables {
		generated[t.Name] = true
	}
	resolvable := func(tbl *dbschema.Table) bool {
		for _, fk := range tbl.ForeignKeys {
			if fk.RefTable == tbl.Name || fk.RefTable == dbschema.TenantTable {
				continue // self-reference, or the tenant table applied above
			}
			if !generated[fk.RefTable] {
				return false
			}
		}
		return true
	}

	var skipped []string
	applied := 0
	for _, name := range desired.CreateOrder() {
		tbl := desired.Table(name)
		if !resolvable(tbl) {
			skipped = append(skipped, name)
			continue
		}
		if _, err := pool.Exec(ctx, dbschema.CreateTableSQL(tbl)); err != nil {
			t.Fatalf("generated DDL for %q does not execute: %v\n\n%s",
				name, err, dbschema.CreateTableSQL(tbl))
		}
		applied++
	}
	if len(skipped) > 0 {
		t.Logf("not created from generated DDL alone (foreign key into a hand-maintained table): %s",
			strings.Join(skipped, ", "))
	}
	if applied == 0 {
		t.Fatal("no generated table could be applied — the fixture is broken")
	}

	current, err := dbschema.Introspect(ctx, contribpgx.NewSchemaQuerier(pool), "public")
	if err != nil {
		t.Fatalf("introspect: %v", err)
	}
	// Only the tables this test actually created can be compared; the skipped
	// ones are absent by construction.
	ignore := map[string]bool{}
	for _, name := range skipped {
		ignore[name] = true
	}
	diff := dbschema.Compare(desired, current, dbschema.DiffOptions{
		IgnoreExtraTables: true,
		IgnoreTables:      ignore,
	})
	if remaining := unacceptedChanges(diff); len(remaining) > 0 {
		t.Errorf("generated DDL applied to a clean database does not reproduce the schema it was "+
			"generated from — the generator and its own output disagree:\n\n%s",
			(&dbschema.Diff{Changes: remaining}).Summary())
	}
	t.Logf("generated DDL for %d entity tables applied cleanly and matched the metadata it came from", applied)
}

// bootstrapAndTenantSQL returns the prerequisite migrations generated entity
// DDL depends on: extensions, the tenant-context functions, set_updated_at,
// and platform_tenant itself (every tenant_id column has a foreign key to it).
func bootstrapAndTenantSQL(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, step := range []struct{ module, file string }{
		{"bootstrap", "001_extensions.up.sql"},
		{"bootstrap", "002_utilities.up.sql"},
		// 003 installs pg_trgm, which every generated trigram index needs.
		{"bootstrap", "003_trigram_extension.up.sql"},
	} {
		out = append(out, readModuleMigration(t, step.module, step.file))
	}
	out = append(out, readRepoFile(t, "platform/tenant/migrations/001_platform_tenant.up.sql"))
	return out
}

func readModuleMigration(t *testing.T, module, file string) string {
	t.Helper()
	switch module {
	case "bootstrap":
		return readRepoFile(t, fmt.Sprintf("migration/bootstrap/%s", file))
	}
	t.Fatalf("unknown module %q", module)
	return ""
}

// readRepoFile reads a file relative to the repository root.
func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

// ignoredTables is the set a metadata-vs-database comparison must leave alone:
// infrastructure with no entity behind it, dynamically created audit
// partitions, and entities whose table is hand-maintained
// (def.SystemDefinition.ExternalSchema) and therefore has no generated
// counterpart to compare against.
func ignoredTables(cs *compiler.CompiledSchema, current *dbschema.Schema) map[string]bool {
	ignore := make(map[string]bool, len(infrastructureTables)+8)
	for name := range infrastructureTables {
		ignore[name] = true
	}
	for _, n := range dbschema.ExternalTables(cs) {
		ignore[n] = true
	}
	for _, tbl := range current.Tables {
		if isAuditPartition(tbl.Name) {
			ignore[tbl.Name] = true
		}
	}
	return ignore
}

package main

import (
	"context"
	"errors"
	"io/fs"
	"sort"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/migration"
)

// phase0RegisteredModules are the migration sources that did not exist in the
// registry before Phase 0. Excluding them reproduces a genuine pre-Phase-0
// database, built by the real migration runner rather than stamped by hand.
var phase0RegisteredModules = map[string]bool{
	"settings":     true,
	"flags":        true,
	"metadata":     true,
	"registry":     true,
	"organization": true,
	"backfill":     true,
	// rowversion is later still than Phase 0, and depends on every module
	// above. A genuine pre-Phase-0 database did not have it either, and
	// leaving it in the subset would make topoSort refuse a dependency set
	// the subset deliberately omits.
	"rowversion": true,
	// idempotency (priority 52) is later again. Left in the subset it lifts
	// the simulated pre-Phase-0 watermark to 52001, above every Phase 0
	// module, so `migrate up` would skip them and the two paths would
	// diverge — which is the very defect this test exists to catch, reported
	// against the wrong cause.
	"idempotency": true,
}

// TestUpgradePath_ExistingDatabaseConvergesWithFreshInstall is the regression
// test for the defect that golang-migrate's single-watermark design hides.
//
// The runner stores one integer in schema_migrations and applies only versions
// strictly greater than it. Phase 0 registered five modules at priorities
// 21-26, producing versions 21001-26002 — below the 40002 watermark a
// pre-Phase-0 database already carries. `migrate up` on such a database
// therefore prints "up complete", exits 0, and creates none of their tables.
// Nothing about that is distinguishable from success, which is exactly why it
// needs a test rather than a runbook note.
//
// The test builds both paths with the real runner and requires them to end in
// the same place:
//
//	A. fresh      — the complete registry against an empty database
//	B. existing   — the pre-Phase-0 registry only (so it genuinely reaches
//	                40002 on its own), real data inserted, then the complete
//	                registry applied as an upgrade
//
// It then compares a comprehensive schema fingerprint of the two. That
// comparison is deliberately generic rather than a list of the nine tables
// Phase 0 happened to miss: any future module registered below the current
// watermark reintroduces this defect, and a fingerprint diff catches it
// without anyone remembering to extend a hardcoded list.
func TestUpgradePath_ExistingDatabaseConvergesWithFreshInstall(t *testing.T) {
	ctx := context.Background()
	rootDSN := testMigrateDBURL(t)

	all := migration.All()
	var prePhase0 []migration.Source
	for _, s := range all {
		if !phase0RegisteredModules[s.Module] {
			prePhase0 = append(prePhase0, s)
		}
	}
	if len(prePhase0) == len(all) {
		t.Fatal("no Phase 0 modules found in the registry — this test can no longer " +
			"reproduce a pre-Phase-0 database and must be updated")
	}

	// ── Path A: fresh install, complete registry ────────────────────────────
	freshDSN := setupIsolatedDatabase(t, ctx, rootDSN)
	freshVersion := applyMigrations(t, freshDSN, migration.BuildFS(), "fresh install")

	freshPool, err := pgxpool.New(ctx, freshDSN)
	if err != nil {
		t.Fatalf("connect fresh pool: %v", err)
	}
	defer freshPool.Close()

	// ── Path B: existing database at the pre-Phase-0 watermark ──────────────
	existingDSN := setupIsolatedDatabase(t, ctx, rootDSN)
	oldVersion := applyMigrations(t, existingDSN, migration.BuildFSFrom(prePhase0), "pre-Phase-0 subset")

	existingPool, err := pgxpool.New(ctx, existingDSN)
	if err != nil {
		t.Fatalf("connect existing pool: %v", err)
	}
	defer existingPool.Close()

	// The premise: this database must really be missing the Phase 0 schemas,
	// and must really be at a watermark above the versions that create them.
	for _, tbl := range []string{
		"platform_setting", "platform_feature_flag", "platform_custom_field",
		"platform_module", "platform_organization",
	} {
		if tableExists(t, ctx, existingPool, "public", tbl) {
			t.Fatalf("test premise broken: %q already exists in the pre-Phase-0 database", tbl)
		}
	}
	lowest := lowestVersionOf(t, prePhase0, phase0RegisteredModules)
	if oldVersion <= lowest {
		t.Fatalf("test premise broken: pre-Phase-0 watermark %d is not above the Phase 0 "+
			"modules' lowest version %d, so `up` would apply them normally and there would "+
			"be nothing to reproduce", oldVersion, lowest)
	}
	t.Logf("pre-Phase-0 database reached version %d; Phase 0 modules start at %d (below it)",
		oldVersion, lowest)

	// Real data, to prove the upgrade preserves rather than recreates.
	sentinel := uuid.New()
	if _, err := existingPool.Exec(ctx,
		`INSERT INTO platform_tenant (id, name, slug, status, contact_email)
		 VALUES ($1, 'Upgrade Sentinel', $2, 'ACTIVE', 'sentinel@awo.invalid')`,
		sentinel, "upgrade-sentinel-"+strings.ReplaceAll(sentinel.String(), "-", "")); err != nil {
		t.Fatalf("insert sentinel tenant: %v", err)
	}

	// ── The upgrade ─────────────────────────────────────────────────────────
	upgradedVersion := applyMigrations(t, existingDSN, migration.BuildFS(), "upgrade")

	if upgradedVersion != freshVersion {
		t.Errorf("upgraded database is at version %d but a fresh install reaches %d",
			upgradedVersion, freshVersion)
	}

	// Existing data survived.
	var sentinelCount int
	if err := existingPool.QueryRow(ctx,
		`SELECT count(*) FROM platform_tenant WHERE id = $1`, sentinel).Scan(&sentinelCount); err != nil {
		t.Fatalf("read sentinel tenant: %v", err)
	}
	if sentinelCount != 1 {
		t.Errorf("sentinel tenant row count = %d, want 1 — the upgrade did not preserve existing data", sentinelCount)
	}

	// ── Convergence ─────────────────────────────────────────────────────────
	freshFP := schemaFingerprint(t, ctx, freshPool)
	upgradedFP := schemaFingerprint(t, ctx, existingPool)
	assertFingerprintsMatch(t, freshFP, upgradedFP)
	t.Logf("fresh and upgraded schemas match across %d fingerprint entries", len(freshFP))

	// ── Idempotency of the upgraded database ────────────────────────────────
	if v := applyMigrations(t, existingDSN, migration.BuildFS(), "upgrade re-run"); v != upgradedVersion {
		t.Errorf("re-running the upgrade changed the version from %d to %d", upgradedVersion, v)
	}
	afterRerun := schemaFingerprint(t, ctx, existingPool)
	assertFingerprintsMatch(t, upgradedFP, afterRerun)

	// ── Idempotency on a fresh install too ──────────────────────────────────
	// The backfill re-applies SQL that ran moments earlier here, so a fresh
	// install is the stricter idempotency test of the two.
	if v := applyMigrations(t, freshDSN, migration.BuildFS(), "fresh re-run"); v != freshVersion {
		t.Errorf("re-running migrations on a fresh install changed the version from %d to %d", freshVersion, v)
	}
	assertFingerprintsMatch(t, freshFP, schemaFingerprint(t, ctx, freshPool))
}

// applyMigrations runs Up() with the given source set against dsn and returns
// the resulting version, failing the test on error or on a dirty end state.
// ErrNoChange is success: it is what a correct no-op re-run reports.
func applyMigrations(t *testing.T, dsn string, vfs fs.FS, label string) uint {
	t.Helper()

	src, err := iofs.New(vfs, ".")
	if err != nil {
		t.Fatalf("%s: build iofs source: %v", label, err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, dsn)
	if err != nil {
		t.Fatalf("%s: new migrate instance: %v", label, err)
	}
	defer func() { _, _ = m.Close() }()

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("%s: migrate up: %v", label, err)
	}

	version, dirty, err := m.Version()
	if err != nil {
		t.Fatalf("%s: read version: %v", label, err)
	}
	if dirty {
		t.Fatalf("%s: database is dirty at version %d — a migration failed part-way "+
			"through and the runner will refuse every later migration until an "+
			"operator forces a version", label, version)
	}
	return version
}

// lowestVersionOf returns the lowest global version produced by the sources
// that were excluded from the pre-Phase-0 set.
func lowestVersionOf(t *testing.T, included []migration.Source, excluded map[string]bool) uint {
	t.Helper()
	lowest := ^uint(0)
	for _, s := range migration.All() {
		if !excluded[s.Module] || s.Module == "backfill" {
			continue
		}
		v := uint(s.Priority * 1000)
		if v < lowest {
			lowest = v
		}
	}
	if lowest == ^uint(0) {
		t.Fatal("lowestVersionOf: no excluded modules found")
	}
	return lowest
}

// schemaFingerprint captures every schema property the two paths must agree
// on. A bare table list would pass even if the upgrade produced a table with
// the wrong column types, a missing index, or — the one that matters most
// here — RLS switched off or a policy with a different expression.
func schemaFingerprint(t *testing.T, ctx context.Context, pool *pgxpool.Pool) []string {
	t.Helper()
	queries := []string{
		`SELECT 'COL|'||table_name||'|'||column_name||'|'||data_type||'|'||is_nullable||'|'||coalesce(column_default,'-')
		 FROM information_schema.columns WHERE table_schema='public'`,
		`SELECT 'CON|'||rel.relname||'|'||con.conname||'|'||pg_get_constraintdef(con.oid)
		 FROM pg_constraint con JOIN pg_class rel ON rel.oid=con.conrelid
		 JOIN pg_namespace n ON n.oid=rel.relnamespace WHERE n.nspname='public'`,
		`SELECT 'IDX|'||tablename||'|'||indexname||'|'||indexdef FROM pg_indexes WHERE schemaname='public'`,
		`SELECT 'RLS|'||c.relname||'|'||c.relrowsecurity||'|'||c.relforcerowsecurity
		 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		 WHERE n.nspname='public' AND c.relkind IN ('r','p')`,
		`SELECT 'POL|'||tablename||'|'||policyname||'|'||cmd||'|'||coalesce(qual,'-')||'|'||coalesce(with_check,'-')
		 FROM pg_policies WHERE schemaname='public'`,
		`SELECT 'TRG|'||c.relname||'|'||t.tgname||'|'||pg_get_triggerdef(t.oid)
		 FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace
		 WHERE n.nspname='public' AND NOT t.tgisinternal`,
		`SELECT 'GRA|'||table_name||'|'||grantee||'|'||privilege_type
		 FROM information_schema.role_table_grants WHERE table_schema='public'`,
	}

	var out []string
	for _, q := range queries {
		rows, err := pool.Query(ctx, q)
		if err != nil {
			t.Fatalf("schemaFingerprint query: %v", err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				rows.Close()
				t.Fatalf("schemaFingerprint scan: %v", err)
			}
			out = append(out, s)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatalf("schemaFingerprint rows: %v", err)
		}
	}
	// schema_migrations itself legitimately differs in content, never shape;
	// exclude nothing, but sort so comparison is order-independent.
	sort.Strings(out)
	return out
}

func assertFingerprintsMatch(t *testing.T, want, got []string) {
	t.Helper()
	w := map[string]bool{}
	for _, s := range want {
		w[s] = true
	}
	g := map[string]bool{}
	for _, s := range got {
		g[s] = true
	}
	var missing, extra []string
	for s := range w {
		if !g[s] {
			missing = append(missing, s)
		}
	}
	for s := range g {
		if !w[s] {
			extra = append(extra, s)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	for _, s := range missing {
		t.Errorf("schema entry present in the reference but missing after the other path: %s", s)
	}
	for _, s := range extra {
		t.Errorf("schema entry present after the other path but not in the reference: %s", s)
	}
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("fingerprint mismatch: %d missing, %d extra", len(missing), len(extra))
	}
}

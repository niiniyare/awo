package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/compiler"
	"awo.so/awo/migration"
	"awo.so/awo/registry"
)

// TestEntityPersistence_EveryCompiledEntityHasATable_PG is the structural
// guard for the defect class behind TECHNICAL_DEBT.md P0-2: an entity that is
// registered, compiled and route-generating, with no table behind it.
//
// Four entities were in that state — iam_audit_log, platform_attachment,
// platform_mail_record and platform_notification. Each produced a full set of
// generated CRUD routes (and an SDUI surface) that returned 500 "relation
// ... does not exist" on first use. Nothing in the build, the test suite or
// startup noticed; it was found only by diffing the compiled registry against
// a migrated database by hand.
//
// This test does that diff automatically, and it lives in cmd/awo because
// that is the one binary whose imports include BOTH every entity definition
// (cmds_schema.go) and every migration (migrate.go) — so the two halves it
// compares are the real, complete production sets rather than a subset.
//
// It deliberately derives both sides from the system rather than from a
// hardcoded list, so a newly added entity is covered the day it is written:
// registering an entity without persistence fails this test immediately, and
// the fix is either to add the migration or not to register it yet.
func TestEntityPersistence_EveryCompiledEntityHasATable_PG(t *testing.T) {
	ctx := context.Background()
	rootDSN := requirePersistenceTestDB(t)

	targetDSN := newPersistenceTestDatabase(t, ctx, rootDSN)

	// Apply the real, complete migration set.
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

	// Compile the real registry — every definition this binary registers.
	reg := registry.Build()
	schema, err := compiler.Compile(reg)
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}

	pool, err := pgxpool.New(ctx, targetDSN)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	tables := map[string]bool{}
	rows, err := pool.Query(ctx, `
		SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		tables[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("read tables: %v", err)
	}
	if len(tables) == 0 {
		t.Fatal("no tables found after migrate up — test setup is broken")
	}

	var missing []string
	checked := 0
	for _, es := range schema.Entities {
		// Custom (JSONB) entities deliberately share one physical table;
		// TableName already reflects that, so the check is uniform.
		if es.TableName == "" {
			continue
		}
		checked++
		if !tables[es.TableName] {
			missing = append(missing, fmt.Sprintf("%s (table %q, routes under /api/v1/%s/%s)",
				es.QualifiedName, es.TableName, es.Module, es.APIResource))
		}
	}
	sort.Strings(missing)

	if len(missing) > 0 {
		t.Errorf("%d compiled entit(ies) have no table after a complete migration run, so every "+
			"generated route for them returns 500 \"relation does not exist\":\n  - %s\n\n"+
			"Resolve each one deliberately: add the migration (awo generate migrations can emit it "+
			"from the definition), or do not register the entity until it is implemented. Do not "+
			"silently leave it registered.",
			len(missing), strings.Join(missing, "\n  - "))
	}
	t.Logf("verified %d compiled entities against %d migrated tables", checked, len(tables))
}

// ── helpers ──────────────────────────────────────────────────────────────────

func requirePersistenceTestDB(t *testing.T) string {
	t.Helper()
	dsn := osGetenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping entity-persistence guard")
	}
	return dsn
}

// newPersistenceTestDatabase provisions a throwaway database. A whole database
// (not a schema) because the migration set installs PostgreSQL extensions,
// which are database-global and resolve against search_path.
func newPersistenceTestDatabase(t *testing.T, ctx context.Context, rootDSN string) string {
	t.Helper()

	root, err := pgxpool.New(ctx, rootDSN)
	if err != nil {
		t.Fatalf("connect root pool: %v", err)
	}
	defer root.Close()

	dbName := "awo_entcheck_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	if _, err := root.Exec(ctx, fmt.Sprintf(`CREATE DATABASE %q`, dbName)); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		pool, cErr := pgxpool.New(cleanupCtx, rootDSN)
		if cErr != nil {
			t.Errorf("cleanup: reconnect to drop %q: %v", dbName, cErr)
			return
		}
		defer pool.Close()
		if _, dErr := pool.Exec(cleanupCtx,
			fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, dbName)); dErr != nil {
			t.Errorf("cleanup: drop database %q: %v", dbName, dErr)
		}
	})

	return rewriteDatabase(t, rootDSN, dbName)
}

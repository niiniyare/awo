// Command migrate runs database migrations for the AWO framework.
//
// Two modes are supported:
//
//	-mode=embedded (default)
//	    Uses all migrations registered by framework module init() functions.
//	    Import side effects from the blank imports below drive registration.
//	    This is the standard production mode — no separate SQL directory needed.
//
//	-mode=file
//	    Reads SQL files from -dir (default: ./db/migration).
//	    Preserved for local development and emergency manual overrides.
//
// Usage:
//
//	migrate [-mode=embedded|file] [-dir ./db/migration] -db $DATABASE_URL up
//	migrate [-mode=embedded|file] [-dir ./db/migration] -db $DATABASE_URL down [N]
//	migrate [-mode=embedded|file] [-dir ./db/migration] -db $DATABASE_URL version
//	migrate [-mode=embedded|file] [-dir ./db/migration] -db $DATABASE_URL force <version>
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	"awo.so/awo/migration"

	// Blank imports register all framework module migrations.
	// Add new framework modules here as they are created.
	//
	// NOTE (see docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md
	// §B "orphaned platform migrations" and docs/audit/TECHNICAL_DEBT.md P0-2):
	// platform/organization, settings, flags, metadata, and registry were
	// previously unregistered here (real migrations/*.sql files existed on
	// disk but were never applied by this binary) — fixed in Phase 0. Their
	// filenames were also renumbered from a stale 14-digit timestamp
	// convention to the 3-digit convention migration.BuildFS actually reads;
	// none had ever been successfully applied anywhere, so renumbering them
	// changed no previously-applied migration's identity.
	//
	// platform/notifications (plural) is deliberately NOT registered here.
	// A separate, simpler package, platform/notification (singular, imported
	// below), already registers the live "platform.notification" entity that
	// cmd/server actually serves; the plural package declares an entity with
	// the identical Name+Module and an incompatible column set, and is
	// referenced only by the already-stale tests/integration/db_test.go
	// (never a live binary). Registering its migration would create a table
	// for an entity nothing registers today — see docs/audit/TECHNICAL_DEBT.md
	// for the full analysis before touching this.
	//
	// platform/tenant's org_unit/branch tables are also deliberately left
	// unmigrated: platform_organization (below) is their live successor,
	// confirmed by zero Go references to org_unit/OrgUnit/platform_branch
	// anywhere in this repository.
	_ "awo.so/awo/events/outbox/migrations"
	_ "awo.so/awo/examples/expense/migrations"
	// platform schema backfill — MUST stay registered. golang-migrate keeps a
	// single version watermark, not a ledger, and applies only versions above
	// it, so the settings/flags/metadata/registry/organization migrations
	// (versions 21001-26002) are silently skipped on any database whose
	// watermark is already 40002. This source re-applies them at version
	// 50001, above every pre-existing watermark. It is a no-op on a fresh
	// install. See migration/backfill for the idempotency audit.
	_ "awo.so/awo/migration/backfill"
	_ "awo.so/awo/migration/bootstrap"
	_ "awo.so/awo/platform/audit/migrations"
	_ "awo.so/awo/platform/flags/migrations"
	_ "awo.so/awo/platform/iam/migrations"
	_ "awo.so/awo/platform/metadata/migrations"
	_ "awo.so/awo/platform/organization/migrations"
	_ "awo.so/awo/platform/registry/migrations"
	_ "awo.so/awo/platform/settings/migrations"
	_ "awo.so/awo/platform/tenant/migrations"

	// Cross-cutting: adds row_version to every entity table (priority 51).
	_ "awo.so/awo/migration/rowversion"

	// Kernel execution infrastructure: the idempotency claim table
	// (priority 52).
	_ "awo.so/awo/migration/idempotency"
)

func main() {
	mode := flag.String("mode", "embedded", "migration source: embedded | file")
	dir := flag.String("dir", "./db/migration", "SQL files directory (file mode only)")
	db := flag.String("db", os.Getenv("DATABASE_URL"), "database connection URL")
	flag.Parse()

	if *db == "" {
		log.Fatal("migrate: -db or DATABASE_URL is required")
	}

	args := flag.Args()
	if len(args) == 0 {
		log.Fatal("migrate: command required: up | down [N] | version | force <version>")
	}

	m, err := newMigrate(*mode, *db, *dir)
	if err != nil {
		log.Fatalf("migrate: init: %v", err)
	}
	defer func() { src, db := m.Close(); _ = src; _ = db }()

	cmd := args[0]
	switch cmd {
	case "up":
		if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
			log.Fatalf("migrate up: %v", err)
		}
		fmt.Println("migrate: up complete")

	case "down":
		n := 1
		if len(args) > 1 {
			v, err := strconv.Atoi(args[1])
			if err != nil {
				log.Fatalf("migrate: invalid N for down: %v", err)
			}
			n = v
		}
		if err := m.Steps(-n); err != nil && !errors.Is(err, migrate.ErrNoChange) {
			log.Fatalf("migrate down: %v", err)
		}
		fmt.Printf("migrate: down %d complete\n", n)

	case "version":
		version, dirty, err := m.Version()
		if err != nil {
			log.Fatalf("migrate version: %v", err)
		}
		fmt.Printf("version: %d, dirty: %v\n", version, dirty)

	case "force":
		if len(args) < 2 {
			log.Fatal("migrate force: version required")
		}
		v, err := strconv.Atoi(args[1])
		if err != nil {
			log.Fatalf("migrate force: invalid version: %v", err)
		}
		if err := m.Force(v); err != nil {
			log.Fatalf("migrate force: %v", err)
		}
		fmt.Printf("migrate: forced to version %d\n", v)

	default:
		log.Fatalf("migrate: unknown command %q", cmd)
	}
}

func newMigrate(mode, dbURL, dir string) (*migrate.Migrate, error) {
	switch mode {
	case "embedded":
		vfs := migration.BuildFS()
		d, err := iofs.New(vfs, ".")
		if err != nil {
			return nil, fmt.Errorf("build iofs source: %w", err)
		}
		return migrate.NewWithSourceInstance("iofs", d, dbURL)
	case "file":
		return migrate.New("file://"+dir, dbURL)
	default:
		return nil, fmt.Errorf("unknown mode %q; use embedded or file", mode)
	}
}

// Package backfill registers the platform-schema backfill migration.
//
// It exists because golang-migrate stores a single version watermark rather
// than a ledger of applied migrations, and applies only versions strictly
// greater than that watermark. The settings, flags, metadata, registry and
// organization modules were registered at priorities 21-26 and so produce
// versions 21001-26002 — below the 40002 watermark that any database migrated
// before those modules were registered already carries. On such a database
// `migrate up` succeeds, exits 0, and creates none of their tables.
//
// This source is registered at priority 50 so its version (50001) sits above
// every pre-existing watermark and is therefore always reached. Its SQL
// re-applies the five modules' own forward statements, every one of which is
// idempotent, so the migration is a no-op on a fresh install and a repair on
// an existing one. See the SQL file's header for the full idempotency audit.
//
// Import with a blank import to activate:
//
//	import _ "awo.so/awo/migration/backfill"
package backfill

import (
	"embed"

	"awo.so/awo/migration"

	// These blank imports are load-bearing, not decorative. Go runs an
	// imported package's init() before the importer's, so importing the five
	// modules here guarantees they are registered before this source is —
	// which is what lets DependsOn below name them without depending on the
	// order the migrate binaries happen to list their imports in.
	_ "awo.so/awo/platform/flags/migrations"
	_ "awo.so/awo/platform/metadata/migrations"
	_ "awo.so/awo/platform/organization/migrations"
	_ "awo.so/awo/platform/registry/migrations"
	_ "awo.so/awo/platform/settings/migrations"
)

//go:embed *.sql
var sqlFS embed.FS

// Priority is the backfill's migration priority. It must remain the highest
// of any registered source: the backfill can only repair a database whose
// watermark is below its own version, so anything registered above it would
// be applied first and could not be covered by a later backfill run.
const Priority = 50

func init() {
	migration.Register(migration.Source{
		Module:   "backfill",
		Priority: Priority,
		// The five modules this backfills, plus the foundations their SQL
		// references (bootstrap utilities, platform_tenant, iam_user).
		DependsOn: []string{
			"bootstrap", "tenant", "iam",
			"settings", "flags", "metadata", "registry", "organization",
		},
		FS: sqlFS,
	})
}

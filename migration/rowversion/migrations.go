// Package rowversion registers the migration that adds the framework-managed
// row_version column to every entity table.
//
// # Why this is its own source
//
// The column belongs to no module. It is a property of being an entity table
// at all, written and incremented by the shared repository rather than by any
// module's own code, so adding it through each module's migrations would make
// that module's priority govern part of one cross-cutting change — and would
// make the column's presence depend on which modules a deployment registers.
//
// # Why priority 51
//
// golang-migrate stores a single version watermark and applies only versions
// strictly greater than it. migration/backfill is registered at 50 (version
// 50001) and its own doc comment requires it to stay the highest *repair*
// source. 51 sits above it, so this migration is reached on a fresh install
// and on every existing database, whatever watermark it already carries.
// Ordering relative to the tables altered here comes from DependsOn, which
// the engine enforces by topological sort — not from the priority number.
//
// Import with a blank import to activate:
//
//	import _ "awo.so/awo/migration/rowversion"
package rowversion

import (
	"embed"

	"awo.so/awo/migration"

	// Load-bearing, not decorative: Go runs an imported package's init()
	// before the importer's, so importing every module that owns a table
	// altered here guarantees those sources are registered before this one,
	// letting DependsOn name them regardless of the order the migrate
	// binaries list their own imports in.
	_ "awo.so/awo/examples/expense/migrations"
	_ "awo.so/awo/migration/backfill"
	_ "awo.so/awo/platform/flags/migrations"
	_ "awo.so/awo/platform/iam/migrations"
	_ "awo.so/awo/platform/metadata/migrations"
	_ "awo.so/awo/platform/organization/migrations"
	_ "awo.so/awo/platform/registry/migrations"
	_ "awo.so/awo/platform/settings/migrations"
	_ "awo.so/awo/platform/tenant/migrations"
)

//go:embed *.sql
var sqlFS embed.FS

func init() {
	migration.Register(migration.Source{
		Module:   "rowversion",
		Priority: 51,
		DependsOn: []string{
			"bootstrap", "tenant", "iam", "settings", "flags",
			"metadata", "registry", "organization", "expense", "backfill",
		},
		FS: sqlFS,
	})
}

// SQLFS exposes the embedded migration files so integration tests can apply
// the real production schema rather than a hand-written copy of it, matching
// events/outbox/migrations.SQLFS.
func SQLFS() embed.FS { return sqlFS }

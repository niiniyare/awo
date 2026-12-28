// Package migrations registers the idempotency table's schema.
//
// It is its own source, at priority 52, for the same reasons
// migration/rowversion is: the table belongs to no business module — it is
// kernel execution infrastructure used by every mutation path — and priority
// 52 sits above migration/backfill (50) and rowversion (51), so the
// migration is reached on a fresh install and on every existing database
// whatever watermark it already carries. Ordering relative to
// platform_tenant comes from DependsOn, not from the number.
//
// Import with a blank import to activate:
//
//	import _ "awo.so/awo/migration/idempotency"
package migrations

import (
	"embed"

	"awo.so/awo/migration"

	// Load-bearing: Go runs an imported package's init() before the
	// importer's, so platform_tenant's source is registered before this one
	// and DependsOn can name it.
	_ "awo.so/awo/platform/tenant/migrations"
)

//go:embed *.sql
var sqlFS embed.FS

func init() {
	migration.Register(migration.Source{
		Module:    "idempotency",
		Priority:  52,
		DependsOn: []string{"bootstrap", "tenant"},
		FS:        sqlFS,
	})
}

// SQLFS exposes the embedded migration so integration tests apply the real
// production schema rather than a hand-written copy, matching
// events/outbox/migrations.SQLFS.
func SQLFS() embed.FS { return sqlFS }

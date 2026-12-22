// Package migrations registers the Operation Pipeline's schema migrations.
//
// Priority 25 places these tables after tenant (10) and iam (20) — the
// platform_operation tables reference platform_tenant — and before the
// business modules at 30+, which contribute the steps that write them.
//
// Import with a blank import to activate:
//
//	import _ "awo.so/awo/platform/operation/migrations"
package migrations

import (
	"embed"

	"awo.so/awo/migration"
)

//go:embed *.sql
var sqlFS embed.FS

func init() {
	migration.Register(migration.Source{
		Module:    "operation",
		Priority:  25,
		DependsOn: []string{"bootstrap", "tenant"},
		FS:        sqlFS,
	})
}

// SQLFS exposes the embedded migration files so integration tests can apply
// the real production schema rather than a hand-written copy of it, matching
// events/outbox/migrations.SQLFS.
func SQLFS() embed.FS { return sqlFS }

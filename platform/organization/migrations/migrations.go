// Package migrations registers platform_organization schema migrations.
//
// Import with a blank import to activate:
//
//	import _ "awo.so/awo/platform/organization/migrations"
package migrations

import (
	"embed"

	"awo.so/awo/migration"
)

//go:embed *.sql
var sqlFS embed.FS

func init() {
	migration.Register(migration.Source{
		Module:    "organization",
		Priority:  26,
		DependsOn: []string{"bootstrap", "tenant", "iam"},
		FS:        sqlFS,
	})
}

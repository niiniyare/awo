// Package migrations registers platform_module schema migrations.
//
// Import with a blank import to activate:
//
//	import _ "awo.so/awo/platform/registry/migrations"
package migrations

import (
	"embed"

	"awo.so/awo/migration"
)

//go:embed *.sql
var sqlFS embed.FS

func init() {
	migration.Register(migration.Source{
		Module:    "registry",
		Priority:  24,
		DependsOn: []string{"bootstrap", "tenant"},
		FS:        sqlFS,
	})
}

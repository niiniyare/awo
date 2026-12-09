// Package migrations registers platform_custom_field schema migrations.
//
// Import with a blank import to activate:
//
//	import _ "awo.so/awo/platform/metadata/migrations"
package migrations

import (
	"embed"

	"awo.so/awo/migration"
)

//go:embed *.sql
var sqlFS embed.FS

func init() {
	migration.Register(migration.Source{
		Module:    "metadata",
		Priority:  23,
		DependsOn: []string{"bootstrap", "tenant"},
		FS:        sqlFS,
	})
}

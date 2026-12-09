// Package migrations registers platform_feature_flag schema migrations.
//
// Import with a blank import to activate:
//
//	import _ "awo.so/awo/platform/flags/migrations"
package migrations

import (
	"embed"

	"awo.so/awo/migration"
)

//go:embed *.sql
var sqlFS embed.FS

func init() {
	migration.Register(migration.Source{
		Module:    "flags",
		Priority:  22,
		DependsOn: []string{"bootstrap", "tenant"},
		FS:        sqlFS,
	})
}

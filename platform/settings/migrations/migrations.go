// Package migrations registers platform_setting schema migrations.
//
// Import with a blank import to activate:
//
//	import _ "awo.so/awo/platform/settings/migrations"
package migrations

import (
	"embed"

	"awo.so/awo/migration"
)

//go:embed *.sql
var sqlFS embed.FS

func init() {
	migration.Register(migration.Source{
		Module:    "settings",
		Priority:  21,
		DependsOn: []string{"bootstrap"},
		FS:        sqlFS,
	})
}

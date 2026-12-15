package backfill

import (
	"awo.so/awo/migration"

	// The full registry, so TestBackfill_PriorityIsHighestRegistered sees
	// every source the migrate binaries do and not just this package's own
	// dependencies. Kept in a test-only file so the production package does
	// not pull in modules it has no reason to depend on.
	_ "awo.so/awo/events/outbox/migrations"
	_ "awo.so/awo/examples/expense/migrations"
	_ "awo.so/awo/migration/bootstrap"
	_ "awo.so/awo/platform/audit/migrations"
	_ "awo.so/awo/platform/iam/migrations"
	_ "awo.so/awo/platform/tenant/migrations"
)

func allRegisteredForTest() []migration.Source { return migration.All() }

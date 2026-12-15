package migration_test

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
)

// filenameConvention matches the 3-digit prefix convention migration.BuildFS
// actually reads (see migration.go's parseSQLFilename). Any file in a
// platform module's migrations directory that doesn't match this is
// silently ignored by the real loader — exactly the bug class this test
// exists to catch, for any future module, without a hardcoded list.
var filenameConvention = regexp.MustCompile(`^\d{3}_[a-z0-9_]+\.(up|down)\.sql$`)

// repoRoot resolves the repository root from this test file's own location,
// so the test works regardless of the working directory it's run from.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("repoRoot: runtime.Caller failed")
	}
	// This file lives at <root>/migration/platform_migration_discovery_test.go.
	return filepath.Dir(filepath.Dir(thisFile))
}

// TestPlatformMigrationDiscovery_EveryModuleIsRegisteredAndConforms walks
// every platform/*/migrations directory and asserts: (1) it has a
// migrations.go wrapper, (2) every *.sql file in it matches the 3-digit
// convention the real loader reads, and (3) both cmd/migrate/main.go and
// cmd/awo/migrate.go blank-import it. A module satisfying all three is
// genuinely discoverable and applied; a module failing any one of them is
// exactly the class of silent gap found in the Phase 0 audit.
func TestPlatformMigrationDiscovery_EveryModuleIsRegisteredAndConforms(t *testing.T) {
	root := repoRoot(t)

	dirs, err := filepath.Glob(filepath.Join(root, "platform", "*", "migrations"))
	if err != nil {
		t.Fatalf("glob platform/*/migrations: %v", err)
	}
	if len(dirs) == 0 {
		t.Fatal("expected at least one platform/*/migrations directory, found none — test setup is likely broken")
	}

	cmdMigrate, err := os.ReadFile(filepath.Join(root, "cmd", "migrate", "main.go"))
	if err != nil {
		t.Fatalf("read cmd/migrate/main.go: %v", err)
	}
	cmdAwoMigrate, err := os.ReadFile(filepath.Join(root, "cmd", "awo", "migrate.go"))
	if err != nil {
		t.Fatalf("read cmd/awo/migrate.go: %v", err)
	}

	// platform/notifications and platform/tenant's dormant org_unit/branch
	// files are deliberately excluded from this blank-import requirement —
	// see cmd/migrate/main.go's comment for why. This test still walks every
	// *.sql file in every platform/*/migrations directory for the filename
	// convention check (a dormant module's files following the wrong
	// convention is still worth flagging), but does not require those
	// specific two modules to have a passing import check.
	noImportRequired := map[string]bool{
		"notifications": true,
	}

	// Pre-existing dead/duplicate migration files, predating Phase 0 and
	// tracked separately in docs/audit/TECHNICAL_DEBT.md P2-3 as deferred
	// cleanup — NOT this phase's responsibility (the operator's explicit
	// instruction was to preserve Phase 0's scope, not absorb unrelated
	// debt). Excluding them here by exact name keeps this test meaningful
	// for genuinely NEW non-conforming files (the bug class Phase 0 fixed)
	// without failing the build over already-known, already-documented,
	// harmless dormant files nobody has asked to delete yet.
	knownDormantFiles := map[string]bool{
		"platform/audit/migrations/20260101000020_create_iam_audit_log.up.sql":                   true,
		"platform/audit/migrations/20260101000020_create_iam_audit_log.down.sql":                 true,
		"platform/audit/migrations/20260103000000_create_audit_log.up.sql":                       true,
		"platform/audit/migrations/20260103000000_create_audit_log.down.sql":                     true,
		"platform/tenant/migrations/20260101000000_create_platform_tenant.up.sql":                true,
		"platform/tenant/migrations/20260101000000_create_platform_tenant.down.sql":              true,
		"platform/tenant/migrations/20260101000001_create_platform_tenant.up.sql":                true,
		"platform/tenant/migrations/20260101000001_create_platform_tenant.down.sql":              true,
		"platform/tenant/migrations/20260101000002_create_platform_org_unit.up.sql":              true,
		"platform/tenant/migrations/20260101000002_create_platform_org_unit.down.sql":            true,
		"platform/tenant/migrations/20260101000003_create_platform_branch.up.sql":                true,
		"platform/tenant/migrations/20260101000003_create_platform_branch.down.sql":              true,
		"platform/notifications/migrations/20260101000070_create_platform_notification.up.sql":   true,
		"platform/notifications/migrations/20260101000070_create_platform_notification.down.sql": true,
	}

	for _, dir := range dirs {
		moduleName := filepath.Base(filepath.Dir(dir))

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}

		hasWrapper := false
		var sqlFiles []string
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if e.Name() == "migrations.go" {
				hasWrapper = true
				continue
			}
			if filepath.Ext(e.Name()) == ".sql" {
				sqlFiles = append(sqlFiles, e.Name())
			}
		}

		t.Run(moduleName, func(t *testing.T) {
			for _, name := range sqlFiles {
				if knownDormantFiles["platform/"+moduleName+"/migrations/"+name] {
					continue
				}
				if !filenameConvention.MatchString(name) {
					t.Errorf("platform/%s/migrations/%s does not match the 3-digit convention "+
						"(NNN_description.up|down.sql) that migration.BuildFS actually reads — "+
						"this file is silently ignored by the real loader", moduleName, name)
				}
			}

			if noImportRequired[moduleName] {
				return
			}

			if !hasWrapper {
				t.Errorf("platform/%s/migrations has no migrations.go wrapper calling migration.Register", moduleName)
			}

			importPath := `"awo.so/awo/platform/` + moduleName + `/migrations"`
			if !bytes.Contains(cmdMigrate, []byte(importPath)) {
				t.Errorf("cmd/migrate/main.go does not blank-import %s", importPath)
			}
			if !bytes.Contains(cmdAwoMigrate, []byte(importPath)) {
				t.Errorf("cmd/awo/migrate.go does not blank-import %s", importPath)
			}
		})
	}
}

// TestPlatformMigrationDiscovery_EveryUpHasAMatchingDown asserts that every
// conforming up migration in a platform module has a down migration with the
// identical version prefix and description, and vice versa.
//
// This is a distinct failure mode from the one the test above catches. A
// module can be perfectly registered, imported and named, and still be
// impossible to roll back — migration.BuildFS simply omits a step's down file
// when it is absent (readSteps leaves step.down empty), so golang-migrate
// reports no error at all and the gap only surfaces when an operator tries to
// roll back an incident and finds the step is one-way. Equally, a down file
// with no matching up is dead weight that will never run.
func TestPlatformMigrationDiscovery_EveryUpHasAMatchingDown(t *testing.T) {
	root := repoRoot(t)

	dirs, err := filepath.Glob(filepath.Join(root, "platform", "*", "migrations"))
	if err != nil {
		t.Fatalf("glob platform/*/migrations: %v", err)
	}
	if len(dirs) == 0 {
		t.Fatal("expected at least one platform/*/migrations directory, found none — test setup is likely broken")
	}

	for _, dir := range dirs {
		moduleName := filepath.Base(filepath.Dir(dir))
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}

		t.Run(moduleName, func(t *testing.T) {
			ups := map[string]bool{}
			downs := map[string]bool{}
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() || filepath.Ext(name) != ".sql" {
					continue
				}
				// Only conforming files are loadable at all; non-conforming
				// ones are already reported by the test above, and the known
				// dormant set is deliberately out of scope here too.
				if !filenameConvention.MatchString(name) {
					continue
				}
				switch {
				case bytes.HasSuffix([]byte(name), []byte(".up.sql")):
					ups[name[:len(name)-len(".up.sql")]] = true
				case bytes.HasSuffix([]byte(name), []byte(".down.sql")):
					downs[name[:len(name)-len(".down.sql")]] = true
				}
			}

			for stem := range ups {
				if !downs[stem] {
					t.Errorf("platform/%s/migrations/%s.up.sql has no matching %s.down.sql — "+
						"this step is silently irreversible: migration.BuildFS omits the down file "+
						"entirely rather than failing, so a rollback stops here with no error",
						moduleName, stem, stem)
				}
			}
			for stem := range downs {
				if !ups[stem] {
					t.Errorf("platform/%s/migrations/%s.down.sql has no matching %s.up.sql — "+
						"dead rollback SQL that can never run", moduleName, stem, stem)
				}
			}
		})
	}
}

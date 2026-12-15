package main

import (
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"testing"

	"awo.so/awo/migration"
)

// These tests exercise the real, fully-imported migration registry — this
// package's own main.go blank-imports every framework migration source, which
// makes cmd/migrate the one place where migration.All() and
// migration.BuildFS() reflect exactly what the production binary will apply.
//
// They need no database and therefore run on every `go test ./...`, which is
// the point: the Phase 0 audit's finding was that five platform modules were
// silently absent from the applied set, and nothing in the build or the test
// suite noticed. A gap of that class must fail fast and for free, not only
// when someone happens to run the PostgreSQL integration suite.

// parsedStep is one entry of the virtual filesystem BuildFS produces, decoded
// back into its components. BuildFS names files
// "{globalVersion:06d}_{module}_{step}.{up|down}.sql".
type parsedStep struct {
	version  int
	filename string
	stem     string // everything before .up.sql / .down.sql
	down     bool
}

func parseBuildFS(t *testing.T) []parsedStep {
	t.Helper()
	entries, err := fs.ReadDir(migration.BuildFS(), ".")
	if err != nil {
		t.Fatalf("read BuildFS: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("migration.BuildFS() is empty — no migration source is registered, " +
			"which means cmd/migrate would apply nothing at all")
	}

	steps := make([]parsedStep, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		var stem string
		var isDown bool
		switch {
		case strings.HasSuffix(name, ".down.sql"):
			stem, isDown = strings.TrimSuffix(name, ".down.sql"), true
		case strings.HasSuffix(name, ".up.sql"):
			stem, isDown = strings.TrimSuffix(name, ".up.sql"), false
		default:
			t.Errorf("BuildFS produced %q, which is neither an .up.sql nor a .down.sql file — "+
				"golang-migrate's iofs driver will not recognise it", name)
			continue
		}
		idx := strings.Index(stem, "_")
		if idx < 1 {
			t.Errorf("BuildFS produced %q with no version prefix", name)
			continue
		}
		v, err := strconv.Atoi(stem[:idx])
		if err != nil {
			t.Errorf("BuildFS produced %q whose version prefix %q is not numeric: %v", name, stem[:idx], err)
			continue
		}
		steps = append(steps, parsedStep{version: v, filename: name, stem: stem, down: isDown})
	}
	return steps
}

// TestMigrationRegistry_NoDuplicateVersions asserts that no two registered
// migrations share a global version number.
//
// migration.BuildFSFrom panics on a collision, so in principle this cannot
// happen silently — but a panic inside whichever test or binary happens to
// call BuildFS first is a hostile way to learn about it. More importantly, a
// collision is created by editing a Priority in a migrations.go file, which
// looks like a trivial reordering change; this test names the two colliding
// modules directly.
func TestMigrationRegistry_NoDuplicateVersions(t *testing.T) {
	seen := map[int]string{}
	for _, s := range parseBuildFS(t) {
		if s.down {
			continue // up and down deliberately share a version
		}
		if prev, dup := seen[s.version]; dup {
			t.Errorf("global migration version %d is produced twice: %q and %q — "+
				"two modules' Priority*1000+step collide, and one of them would be skipped",
				s.version, prev, s.filename)
			continue
		}
		seen[s.version] = s.filename
	}
}

// TestMigrationRegistry_EveryUpHasAMatchingDownAtTheSameVersion asserts
// up/down pairing at the level that actually matters: the assembled registry,
// after Priority*1000+step numbering has been applied.
//
// The filesystem-level pairing test in the migration package checks that the
// files exist side by side on disk. This checks that they survived assembly
// as a pair under one identical version — the property golang-migrate relies
// on to roll a step back, and the one that renumbering a module's files can
// silently break.
func TestMigrationRegistry_EveryUpHasAMatchingDownAtTheSameVersion(t *testing.T) {
	ups := map[string]int{}
	downs := map[string]int{}
	for _, s := range parseBuildFS(t) {
		if s.down {
			downs[s.stem] = s.version
			continue
		}
		ups[s.stem] = s.version
	}

	stems := make([]string, 0, len(ups))
	for stem := range ups {
		stems = append(stems, stem)
	}
	sort.Strings(stems)

	for _, stem := range stems {
		downVer, ok := downs[stem]
		if !ok {
			t.Errorf("%s.up.sql has no %s.down.sql in the assembled registry — "+
				"this step cannot be rolled back", stem, stem)
			continue
		}
		if downVer != ups[stem] {
			t.Errorf("%s: up is version %d but down is version %d — they must match",
				stem, ups[stem], downVer)
		}
	}
	for stem, v := range downs {
		if _, ok := ups[stem]; !ok {
			t.Errorf("%s.down.sql (version %d) has no matching up migration", stem, v)
		}
	}
}

// TestMigrationRegistry_EveryRegisteredModuleContributesMigrations asserts
// that no registered source is a no-op.
//
// A module whose migrations.go is correct but whose //go:embed pattern no
// longer matches any file (a rename, a moved directory) registers
// successfully and contributes nothing. migration.All() still reports it, so
// every count-based check keeps passing while its tables quietly stop being
// created — a quieter restatement of the exact Phase 0 defect.
func TestMigrationRegistry_EveryRegisteredModuleContributesMigrations(t *testing.T) {
	sources := migration.All()
	if len(sources) == 0 {
		t.Fatal("migration.All() is empty — no migration source is registered")
	}

	counts := map[string]int{}
	for _, s := range parseBuildFS(t) {
		if s.down {
			continue
		}
		// Filenames are "{version}_{module}_{step}.up.sql"; the module name
		// may itself contain underscores, so match against the known set
		// rather than splitting blindly.
		for _, src := range sources {
			if strings.HasPrefix(s.stem, fmt.Sprintf("%06d_%s_", s.version, src.Module)) {
				counts[src.Module]++
				break
			}
		}
	}

	for _, src := range sources {
		if counts[src.Module] == 0 {
			t.Errorf("registered module %q contributes zero migrations to BuildFS — "+
				"its //go:embed pattern probably no longer matches any .sql file, "+
				"so its tables are never created even though migration.All() lists it",
				src.Module)
		}
	}
	t.Logf("registered modules and their migration counts: %v", counts)
}

// TestMigrationRegistry_DependenciesAreRegisteredAndOrdered asserts that every
// DependsOn names a module that is actually registered, and that the
// topological order migration.All() returns really does place each dependency
// before its dependents.
//
// Ordering here is what keeps a foreign key from being declared against a
// table that does not exist yet. Priority alone does not guarantee it:
// Priority is only a tie-breaker, and a module can declare a dependency on a
// numerically later module. Verified against the real SQL during Phase 0 —
// flags, metadata and registry each carry a REFERENCES platform_tenant, and
// organization additionally carries REFERENCES iam_user, matching their
// declared DependsOn exactly.
func TestMigrationRegistry_DependenciesAreRegisteredAndOrdered(t *testing.T) {
	sources := migration.All()

	position := make(map[string]int, len(sources))
	for i, s := range sources {
		if prev, dup := position[s.Module]; dup {
			t.Errorf("module %q is registered twice (positions %d and %d)", s.Module, prev, i)
		}
		position[s.Module] = i
	}

	for i, s := range sources {
		for _, dep := range s.DependsOn {
			depPos, ok := position[dep]
			if !ok {
				t.Errorf("module %q declares DependsOn %q, which is not registered — "+
					"its migrations would run against a schema that dependency never built",
					s.Module, dep)
				continue
			}
			if depPos >= i {
				t.Errorf("module %q (position %d) runs before its dependency %q (position %d)",
					s.Module, i, dep, depPos)
			}
		}
	}
}

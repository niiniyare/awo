package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// This file pins the PostgreSQL-version compatibility of the startup gate.
//
// The project's ratified support floor is PostgreSQL 15
// (docs/00-overview/ARCH_OVERVIEW.md). validateServingRole runs before the
// application can do anything, so a catalog construct that does not exist on a
// supported server would not degrade a feature — it would make the server
// refuse to boot at all, on a database that is perfectly fine. That makes
// version compatibility a correctness property of this specific function, not
// a general portability nicety.
//
// Every construct the two queries use, with the release that introduced it:
//
//	pg_roles.rolsuper, .rolcreaterole            — long predating 9.5
//	pg_roles.rolbypassrls                        — 9.5
//	pg_has_role(name, oid, 'MEMBER')             — the oid overload and the
//	                                               'MEMBER' privilege type both
//	                                               long predate 9.5
//	pg_class.relrowsecurity                      — 9.5
//	pg_class.relkind = 'p' (partitioned table)   — 10
//	pg_get_userbyid()                            — long predating 9.5
//	array_agg(... ORDER BY ...)                  — 9.0
//	array slice [1:3]                            — long predating 9.5
//	LIKE 'pg\_%' with the default backslash escape — standard_conforming_strings
//	                                               has defaulted on since 9.1
//
// Nothing above requires PostgreSQL 16. The one 16-only construct that would
// have been a natural fit — pg_has_role(..., 'SET') — is deliberately not
// used; see validateServingRole's doc comment and TestRoleSafety_AvoidsPostgres16OnlyPrivilegeTypes.

// TestRoleSafety_CatalogQueriesRunOnThisServer executes the gate's two catalog
// queries against whatever PostgreSQL version the test database is running.
//
// Its value is as a standing compatibility probe rather than a check of logic:
// run it on 15, 16, 17 or 18 and it proves the queries parse and execute
// there. If CI gains a PostgreSQL 15 job, this test is what turns the floor
// from a documented claim into an executed one, with no further work.
func TestRoleSafety_CatalogQueriesRunOnThisServer(t *testing.T) {
	ctx := context.Background()
	dsn := testDBURL(t)

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	var version string
	if err := pool.QueryRow(ctx, "SHOW server_version").Scan(&version); err != nil {
		t.Fatalf("read server_version: %v", err)
	}

	// The real functions, not copies of their SQL — a copy could drift and
	// keep passing while the shipped queries broke.
	if _, err := unsafeRoleAttributes(ctx, pool); err != nil {
		t.Errorf("unsafeRoleAttributes failed on PostgreSQL %s: %v", version, err)
	}
	if _, err := unsafeTableOwnership(ctx, pool); err != nil {
		t.Errorf("unsafeTableOwnership failed on PostgreSQL %s: %v", version, err)
	}
	t.Logf("gate catalog queries executed successfully on PostgreSQL %s", version)
}

// TestRoleSafety_AvoidsPostgres16OnlyPrivilegeTypes guards the one real
// version trap in this code.
//
// 'SET' and 'USAGE' are the privilege types that most precisely answer "can
// this role actually SET ROLE to that one", and switching to them looks like a
// strict improvement — the earlier implementation's own comment even explains
// that 'MEMBER' is deliberately broader. But pg_has_role's 'SET' privilege
// type arrived in PostgreSQL 16. On PostgreSQL 15 the query would fail with
// "unrecognized privilege type", and because this gate runs during startup the
// result would be a server that cannot boot against a supported database.
//
// So the broader predicate is load-bearing, and this test fails the build if
// someone narrows it without also raising the documented floor.
func TestRoleSafety_AvoidsPostgres16OnlyPrivilegeTypes(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	src, err := os.ReadFile(filepath.Join(filepath.Dir(thisFile), "bootstrap.go"))
	if err != nil {
		t.Fatalf("read bootstrap.go: %v", err)
	}

	// Matches both the query call sites and the doc comment's references to
	// them, deliberately: documentation that says 'MEMBER' while the code says
	// 'SET' is its own kind of defect.
	calls := regexp.MustCompile(`pg_has_role\([^)]*\)`).FindAllString(string(src), -1)
	if len(calls) == 0 {
		t.Fatal("no pg_has_role call found in bootstrap.go — the role-safety gate no longer " +
			"checks role membership at all, which would let an assumable superuser through")
	}
	for _, call := range calls {
		for _, banned := range []string{"'SET'", "'USAGE'"} {
			if strings.Contains(call, banned) {
				t.Errorf("pg_has_role reference uses the PostgreSQL 16+ privilege type %s: %s\n"+
					"The ratified support floor is PostgreSQL 15, where this fails with "+
					"\"unrecognized privilege type\" — and because the gate runs at startup, "+
					"the server would refuse to boot against a supported database. Use 'MEMBER' "+
					"(a strict superset, so it cannot miss an escalation path) or raise the floor first.",
					banned, call)
			}
		}
		if !strings.Contains(call, "'MEMBER'") {
			t.Errorf("pg_has_role reference does not use the 'MEMBER' privilege type: %s", call)
		}
	}
	t.Logf("all %d pg_has_role references (query call sites plus doc comment) use the "+
		"version-portable 'MEMBER' privilege type", len(calls))
}

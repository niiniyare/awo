# Awo Framework

Awo is a Go-native framework for building multi-tenant ERP systems. This repository is the **standalone framework** — extracted from the original monorepo — and contains only the reusable kernel (`def`, `compiler`, `runtime`, `filter`, `driver`, the `platform/*` framework-native modules, SDUI, API layer, generators, CLI). It does **not** contain any business/application module (Finance, Inventory, etc.) — see [Finance module status](#finance-module-status) below.

For the full architecture, read [`docs/README.md`](docs/README.md) (the canonical, "frozen at v1.0" specification set) and [`AUDIT_REPORT.md`](AUDIT_REPORT.md) (an evidence-based audit of what in that specification is actually implemented today, including known gaps). [`tasks.md`](tasks.md) is the live, dependency-ordered implementation roadmap.

---

## Module path

```
module awo.so/awo
```

Every package in this repository imports itself as `awo.so/awo/<path>` (e.g. `awo.so/awo/def`, `awo.so/awo/platform/iam`). This is the sole, exclusive convention used throughout the source tree — there is no other active module path in this repository.

## Prerequisites

| Requirement | Notes |
|---|---|
| Go | Version pinned in [`go.mod`](go.mod) — use `go version` to check, or run `go build` and let the toolchain manage it |
| PostgreSQL | 14+ recommended. Required at runtime and for integration tests. RLS (`FORCE ROW LEVEL SECURITY`) is a core part of the tenancy security model — the test suite exercises real RLS policies against a real database, never a mock. |
| Redis | 7+ recommended. Required at runtime (sessions, cache, rate limiting) and for integration tests. |
| Temporal | Optional. The server runs in degraded mode (CRUD works, workflow starts are unavailable) if `TEMPORAL_HOST` is unset or unreachable. |

## Build

```bash
go build ./...
go vet ./...
gofmt -l .   # must print nothing
```

## Database roles: migration vs. serving

Awo needs **two different PostgreSQL roles**, never one:

- **A migration role** — runs `cmd/migrate`/`awo migrate` against the database. May be a superuser or the database owner; it only ever runs DDL, never serves tenant traffic.
- **A restricted serving role** — runs `cmd/server`/`awo serve`. It **must not** be a superuser, `BYPASSRLS` or `CREATEROLE`, and it **must not own any RLS-protected table**. Each of those defeats Row Level Security, and `FORCE ROW LEVEL SECURITY` stops none of them (this is PostgreSQL behavior, not an Awo limitation): it does not apply to superusers or `BYPASSRLS` roles at all, and against a table *owner* it constrains only ordinary queries while leaving that owner free to `DISABLE ROW LEVEL SECURITY`, `DROP POLICY`, or add a permissive policy of its own.

The server enforces all of this at startup (`bootstrap.validateServingRole`, run immediately after the connection pool opens and before anything else). If `DATABASE_URL` resolves to a role that holds an unsafe attribute, owns an RLS-protected table, or can `SET ROLE` to any role that does, it refuses to start and reports every offending role, attribute and table — rather than serving requests with tenant isolation silently defeated.

> **Why ownership matters as much as the attributes.** Keeping schema ownership with the migration role is not tidiness; it is the thing that makes the serving role's restrictions stick. A serving role that owned its tables could re-enable its own access with one `ALTER TABLE`, which is why the startup check treats ownership as disqualifying on its own.

Create the serving role once per database, after running migrations with the privileged role:

```sql
-- Run as the migration role, after `awo migrate up` has created the schema.
-- Replace `admin` below with your actual migration role if it differs — the
-- ALTER DEFAULT PRIVILEGES statements must name the role that will CREATE
-- future objects, or they silently cover nothing.

CREATE ROLE awo_serve LOGIN PASSWORD '<a-real-secret>'
    NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT;

-- Reach the schema, but never create objects in it (so it can never come to
-- own one). PostgreSQL 15+ already revokes CREATE on public from PUBLIC;
-- these are explicit so the posture does not depend on the server version.
GRANT USAGE ON SCHEMA public TO awo_serve;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
REVOKE CREATE ON SCHEMA public FROM awo_serve;

-- Row-level DML only. Deliberately NOT "ALL PRIVILEGES": that would also
-- grant TRUNCATE (bulk deletion no RLS policy can see), REFERENCES and
-- TRIGGER, none of which the application uses.
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO awo_serve;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO awo_serve;

-- Awo's own four functions, named one by one. Deliberately NOT
-- "GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public": on a migrated database
-- that schema holds ~294 functions, of which only these four are Awo's — the
-- rest belong to extensions (pgcrypto, uuid-ossp, pg_trgm, btree_gist).
-- current_tenant_id() is the only SECURITY DEFINER function Awo ships; it
-- reads one GUC and touches no table, which is why granting it is safe.
GRANT EXECUTE ON FUNCTION current_tenant_id() TO awo_serve;
GRANT EXECUTE ON FUNCTION set_tenant_context(uuid) TO awo_serve;
GRANT EXECUTE ON FUNCTION set_updated_at() TO awo_serve;
GRANT EXECUTE ON FUNCTION next_naming_series(varchar, uuid, integer) TO awo_serve;

-- Tables and sequences added by future migrations, covered automatically.
-- Note FOR ROLE admin: default privileges apply to objects created by the
-- named role, so this must be the migration role.
ALTER DEFAULT PRIVILEGES FOR ROLE admin IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO awo_serve;
ALTER DEFAULT PRIVILEGES FOR ROLE admin IN SCHEMA public
    GRANT USAGE, SELECT ON SEQUENCES TO awo_serve;
-- There is deliberately no default EXECUTE grant on FUNCTIONS: a future
-- SECURITY DEFINER function would otherwise be handed to the serving role
-- automatically. Grant new functions explicitly, after reviewing them.
```

Do not grant `awo_serve` membership in the migration role. Membership is an escalation path the startup check rejects outright, because it would let the serving connection `SET ROLE` to the schema owner.

Then use **different `DATABASE_URL` values for different invocations** — the privileged role when running migrations, the restricted role when running the server:

```bash
# Running migrations:
DATABASE_URL="postgres://admin:admin@localhost:5432/awo?sslmode=disable" awo migrate up

# Running the server — note the different role:
DATABASE_URL="postgres://awo_serve:<a-real-secret>@localhost:5432/awo?sslmode=disable" awo serve
```

If you point `cmd/server`/`awo serve` at the migration role by mistake, it will not start — the startup check (`bootstrap.validateServingRole`) catches it and tells you why.

The serving role needs `SELECT` on `iam_role_permissions`; the grants above cover it. **If it cannot read that table, the server refuses to start** rather than serving unauthenticated requests. Both supported entrypoints (`awo serve` and `cmd/server`) fail closed on any security-initialization failure — a missing RBAC mapping, an unbuildable authorization evaluator, or absent authentication or tenant resolution.

### Diagnosing an unsafe-role startup error

If the server exits immediately with `bootstrap: postgres role safety: the configured serving role can defeat tenant isolation`, the message lists every problem it found. Each line maps to one fix:

| Reported problem | What it means | Fix |
|---|---|---|
| `the connecting role "x" has SUPERUSER` / `BYPASSRLS` | `DATABASE_URL` points at a privileged role — most often the migration role. | Point the server at the restricted serving role. |
| `the connecting role "x" has CREATEROLE` | The role can create or alter roles, and so can grant itself more. | `ALTER ROLE x NOCREATEROLE;` |
| `the connecting role can SET ROLE to "y", which has ...` | `x` is not itself unsafe, but is a member of a role that is. | `REVOKE y FROM x;` |
| `the connecting role "x" owns N RLS-protected table(s)` | The serving role owns application tables and can rewrite their RLS. | Transfer them to the migration role: `ALTER TABLE <t> OWNER TO admin;` (or re-run migrations as the migration role against a fresh database). |
| `the connecting role can SET ROLE to "y", which owns N RLS-protected table(s)` | `x` can become the schema owner. | `REVOKE y FROM x;` |

Two things this error is **not**:

- It is not a missing-grant error. Insufficient privileges surface later, as PostgreSQL `permission denied` errors on specific objects, not as this check.
- It is not advisory. There is no flag to bypass it; the only resolution is a correctly restricted role. Verify yours with:

```sql
SELECT rolname, rolsuper, rolbypassrls, rolcreaterole FROM pg_roles WHERE rolname = current_user;
SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE c.relkind IN ('r','p') AND c.relrowsecurity
   AND pg_has_role(current_user, c.relowner, 'MEMBER');  -- must be 0
```

### Running without authentication (local sandboxes only)

For a throwaway local environment with no real data — for example, before migrations have been applied — you can run with authentication, RBAC and tenant resolution disabled. **Every request then runs as platform-admin.** It requires two deliberate signals:

```bash
AWO_ENV=development AWO_DEV_INSECURE_NO_AUTH=true awo serve
```

Either signal alone is refused, and setting `AWO_DEV_INSECURE_NO_AUTH` with any other `AWO_ENV` (including unset) is a **hard startup error**, not a silent downgrade — so a stray flag left in a deployment stops the server instead of opening it.

### Background workers

Both `awo serve` and `cmd/server` start the transactional outbox relay and subscribe the workflow-trigger subscriber. With `TEMPORAL_HOST` unset they run in degraded mode: workflow dispatch fails with a retry-eligible error and the intent stays in the outbox rather than being lost. Both stop the relay cleanly on SIGINT/SIGTERM.

## Test

Unit tests need no external services. Integration tests (RLS isolation, session storage, audit atomicity, etc.) need a real PostgreSQL database and a real Redis instance — **this framework's test suite deliberately never mocks the database or Redis for anything security-relevant** (see [`docs/16-testing/TEST_STRATEGY.md`](docs/16-testing/TEST_STRATEGY.md)).

```bash
# Point at a real PostgreSQL + Redis instance. A dedicated test database is
# recommended — integration tests create and drop isolated schemas within it.
# admin:admin here is the migration-privileged role, matching the official
# postgres Docker image's default superuser — fine for tests (which create
# their own restricted awo_app role per-test via testutil/db) and for running
# migrations, but never for serving real traffic (see "Database roles" above).
export DATABASE_URL="postgres://admin:admin@localhost:5432/awo?sslmode=disable"
export TEST_DATABASE_URL="$DATABASE_URL"
export REDIS_URL="redis://localhost:6379"

go test ./... -count=1
```

Integration tests that need `TEST_DATABASE_URL` skip themselves automatically if it's unset — you will still get a green run, just with reduced coverage of the security-critical paths. Set it to actually exercise RLS/tenant-isolation/session tests.

`go test -race ./...` is part of CI but is **not runnable on an android/arm64 host** (the Go toolchain does not ship a race-detector runtime for that platform — `-race is not supported on android/arm64`). Run it on any standard linux/amd64, linux/arm64 (non-Android), or macOS machine, or rely on CI.

## CI

[`.github/workflows/ci.yml`](.github/workflows/ci.yml) runs, on every push/PR: `gofmt` check, `go vet`, `go build`, a `go mod tidy` dependency-integrity check, the full test suite against real PostgreSQL + Redis service containers (with coverage reported), and `go test -race` on a supported runner.

## Finance module status

Both CLI entrypoints (`cmd/awo`, `cmd/server`) previously blank-imported `awo.so/modules/finance` — a package that was never carried over from the original monorepo into this standalone repository, which made the repository fail to build. This has been resolved: **Finance is not a framework-native module** (it is not among the seven platform modules listed in [`docs/00-overview/ARCH_OVERVIEW.md`](docs/00-overview/ARCH_OVERVIEW.md) §10 — Tenant, IAM, Feature Flags, Settings, Audit, Metadata, Module Registry), and [`docs/99-modules/FINANCE_MODULE_SPEC.md`](docs/99-modules/FINANCE_MODULE_SPEC.md) itself describes Finance as "the canonical **reference** module" — an example of how to author a business module, not part of the kernel.

The two `cmd/` binaries now build and run with only `platform/*` framework-native modules. An application that wants Finance (or any other business module) should depend on `awo.so/awo` as a library and provide its own `cmd/` entrypoint that blank-imports its business modules alongside the platform ones — exactly the pattern `cmd/server/main.go` and `cmd/awo/cmds_schema.go` demonstrate for platform modules today.

See `AUDIT_REPORT.md` §Investigation Method and `tasks.md` Phase 0.2 for the full reasoning behind this decision.

## Repository layout at a glance

```
def/, compiler/, registry/, runtime/, filter/, driver/   — framework core
contrib/pgx/, contrib/redis/                              — infrastructure adapters
platform/*                                                 — framework-native modules (tenant, iam, audit, flags, settings, metadata, organization, notification, attachment, mail)
api/*, sdui/*, generator/*, docgen/                        — API, UI-generation, and codegen layers
cmd/awo/, cmd/server/, cmd/migrate/                        — CLI, HTTP+Temporal server, migration runner
docs/                                                       — canonical specification (see docs/README.md)
```

## Documentation status

`docs/` is the canonical, "frozen at v1.0" specification set, but it was written at an earlier architectural snapshot and has not been fully updated as the framework grew — see `AUDIT_REPORT.md` §1 for the specific, evidence-based list of drift between `docs/` and the current source tree. Treat `docs/` as authoritative for the concepts it covers, and treat the current source tree as authoritative for anything `docs/` doesn't mention (roughly a quarter of the packages that exist today). `docs_legacy_framework_a/` is explicitly deprecated — do not use it.

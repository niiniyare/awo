# Phase 0: RLS Role Safety + Platform Migration Completeness Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the two P0 blockers from the MVP audit — (1) nothing stops Awo from serving traffic with a PostgreSQL role that bypasses Row Level Security, and (2) six platform modules' migrations are never discovered or applied — with the smallest possible change to the existing architecture.

**Architecture:** Add one fail-closed startup check in `bootstrap.Run` that inspects the connecting role's privileges (and everything it could `SET ROLE` to) via `pg_roles`/`pg_has_role`, rejecting any role that can bypass RLS. Separately, port six platform modules' already-written SQL from the dead 14-digit-timestamp convention to the live 3-digit `migration.Register` convention every other module already uses, fixing one latent ordering bug found along the way, and add a regression test that makes this exact class of gap structurally impossible to reintroduce silently.

**Tech Stack:** Go 1.27, `pgx/v5`/`pgxpool`, `golang-migrate/migrate/v4` (`iofs` source), PostgreSQL 16 (RLS, `pg_roles`, `pg_has_role`), the project's own `testutil/db`-style restricted-role test pattern.

**Spec:** The user's Phase 0 assignment message (this session, 2026-12-08) plus `docs/audit/MVP_ASSESSMENT.md`, `docs/audit/ARCHITECTURE_REVIEW.md` §2.2, `docs/audit/TECHNICAL_DEBT.md` P0-1/P0-2, `docs/audit/MVP_ROADMAP.md` Phase 0, and the project's own prior investigation `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md` §B.8 and its orphaned-migrations table (lines 61-66) — all four travel with this plan; executors should read the spec message in full before starting.

## Global Constraints

- Implement Phase 0 ONLY. Do not touch `router.RegisterOptions.Authz`, SDUI relation rendering, schema generation for `examples/expense`, a Phase 1 HTTP→Postgres e2e test, a second SDUI renderer, new business modules, or any broad refactor/unrelated cleanup.
- Never weaken, remove, or bypass an existing RLS policy or existing test assertion to make something pass.
- Use only an isolated test database for verification — never a production/operational database. (This session: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable`, already live.)
- Preserve already-applied migration identities. Do not create duplicate migration records or silently change the meaning of a previously-applied migration. (Verified precondition: none of the six affected modules' migrations have ever been applied anywhere — `schema_migrations.version=40001` on the live test DB, and the loader has always silently skipped their 14-digit filenames — so renumbering them is provably safe, not an assumption.)
- Run real integration tests against real PostgreSQL wherever practical, not mocks, consistent with the project's own stated test strategy.
- Do not commit or push (the operator will review and commit).
- Do not claim a test passed unless it was actually executed; if an existing test fails, investigate and report the real cause rather than editing the test to pass.

## Review Focus

1. **Transitive role membership, not just the connecting role's own attributes** — a restricted role that is a *member of* (but not directly) a superuser/`BYPASSRLS` role could still `SET ROLE` to it. The check must use `pg_has_role(current_user, r.rolname, 'MEMBER')` over `pg_roles`, not just inspect `current_user`'s own row. Covered in Task 1's `RejectsRoleThatCanAssumeBypassViaMembership` subtest.
2. **The existing local/CI default (`DATABASE_URL` pointed at the Postgres image's own superuser) must fail loudly and clearly, not crash obscurely or hang** — an operator following the current README literally must get one clear, actionable error naming the problem and the fix, with the pool cleanly closed. Covered in Task 1's `RejectsSuperuserRole` subtest and Task 4's live `cmd/server` boot demonstration.
3. **Up/down pairing must survive renumbering** — renaming only the `.up.sql` of a pair (or renumbering up and down to different numbers) would silently break rollback. Covered in Task 2's live down→up round trip for every renumbered module.
4. **Re-running migrations must stay a safe no-op, and the new version numbers must not collide with any already-applied version** (`5001, 10001, 20001-20011, 25001-25002, 40001` are already live on the test DB). Covered in Task 2's idempotent-second-`Up()` assertion and explicit version-number check.
5. **`platform_custom_field`'s migration is currently broken independent of the naming issue** — it creates the RLS policy against a `tenant_id` column before a later `ALTER TABLE` adds that column, so it would fail to apply even if discovered. This must be fixed as part of porting the file, not just renamed verbatim. Covered in Task 2's live apply assertion for that specific table.

---

### Task 1: PostgreSQL serving-role safety gate

**Files:**
- Modify: `bootstrap/bootstrap.go` (add the check; wire it into `Run`)
- Test: `bootstrap/role_safety_pg_test.go` (new)

**Interfaces:**
- Produces: `func validateServingRole(ctx context.Context, pool *pgxpool.Pool) error` (unexported, package `bootstrap`). Returns `nil` if the connected role (and everything it could `SET ROLE` to) cannot bypass RLS; otherwise a descriptive `error` naming every unsafe role found and what attribute makes it unsafe.
- Consumes: nothing new — uses the `*pgxpool.Pool` `Run` already has after `initPostgres` succeeds (`bootstrap/bootstrap.go:91-95`).
- `Run`'s Step 1 becomes: `initPostgres` → `validateServingRole` → (on error) `pool.Close()` + `return nil, fmt.Errorf("bootstrap: postgres role safety: %w", err)` → (on success) proceed to Step 2 (Redis) exactly as today.

- [ ] **Step 1: Write the failing tests in `bootstrap/role_safety_pg_test.go`** (package `bootstrap`, internal test file so it can call the unexported `validateServingRole` directly as well as the exported `Run`/`Shutdown`)

Skip the whole file with `t.Skip` if `os.Getenv("TEST_DATABASE_URL")` is empty, matching the convention `testutil/db.SetupTestDB` already uses. Parse `TEST_DATABASE_URL` once to get host/port/dbname for building alternate-role DSNs (same host/port/dbname, different user/password).

Add a test helper `createLoginRole(t *testing.T, rootPool *pgxpool.Pool, attrs string) (name, password string)` that: generates a unique role name (`"awo_test_" + strings.ReplaceAll(uuid.New().String(), "-", "")`), runs `CREATE ROLE <name> LOGIN PASSWORD '<password>' <attrs>;`, registers `t.Cleanup` to `DROP ROLE <name>` (after terminating any backend using it, e.g. `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '<name>'` before the drop, matching the care `testutil/db.go` already takes around role cleanup).

Subtests (table or individual funcs, implementer's choice, but every one of the following cases must exist):

- `TestValidateServingRole_RejectsSuperuserRole`: call `bootstrap.Run` with `cfg.DatabaseURL` built directly from `TEST_DATABASE_URL` (its role is `admin`, confirmed superuser in this environment) and a real `RedisURL` (`os.Getenv("REDIS_URL")`, default `redis://localhost:6379`). Assert `err != nil`, `result == nil`, and the error message contains both the unsafe role's name and the word `superuser` (or equivalent — pin on substring, not exact text, so the implementer's exact error copy isn't over-constrained).
- `TestValidateServingRole_RejectsBypassRLSRole`: using a root pool opened on `TEST_DATABASE_URL`, create a role via `createLoginRole(t, root, "NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")`. Build `cfg.DatabaseURL` with that role's credentials against the same host/port/dbname. Call `bootstrap.Run`; assert rejection, with the error mentioning `bypassrls` (or equivalent).
- `TestValidateServingRole_RejectsRoleThatCanAssumeBypassViaMembership`: create a bypass-capable role `R1` as above (`NOLOGIN` this time — it's never connected to directly), then create a second role `R2` with `createLoginRole(t, root, "NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")` and `GRANT R1 TO R2`. Build `cfg.DatabaseURL` using `R2`'s login credentials. Assert `bootstrap.Run` still rejects it — proving the check walks membership (`pg_has_role(..., 'MEMBER')`), not just the connecting role's own row.
- `TestValidateServingRole_AcceptsRestrictedRole`: create a role via `createLoginRole(t, root, "NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")` (no table grants needed — `registry.Build()`/`compiler.Compile()` are pure-Go and touch no tables). Call `bootstrap.Run` with that role's credentials and a real `RedisURL`; assert `err == nil`, `result != nil`, `result.Pool != nil`, `len(result.Schema.Entities) > 0`; `defer bootstrap.Shutdown(ctx, result)`.
- `TestValidateServingRole_CrossTenantAccessDenied`: reuse (or recreate) the restricted role from the previous case. As the root/admin pool, `GRANT SELECT, INSERT, UPDATE, DELETE ON business_expense TO <restricted role>` and confirm `GRANT EXECUTE ON FUNCTION set_tenant_context(uuid) TO <restricted role>` (grant unconditionally; harmless if already public). Using `result.Pool` from a successful `bootstrap.Run` with that role: as root, insert one `business_expense` row for tenant A and one for tenant B directly (bypassing the app layer is fine here — this is proving DB-level isolation, not the API). Then, via `result.Pool`, call `SELECT set_tenant_context($1)` for tenant A and assert a `SELECT COUNT(*) FROM business_expense` returns exactly the tenant-A row (not tenant B's), and an `UPDATE business_expense SET ... WHERE tenant_id = $1 (tenant B)` affects zero rows. This pins the earlier audit's empirical finding as a permanent regression test.
- `TestValidateServingRole_MissingTenantContextSeesNothing`: same restricted-role pool as above, but skip the `set_tenant_context` call entirely (fresh connection/session, no context set). Assert `SELECT COUNT(*) FROM business_expense` returns `0` — fail-closed, not fail-open — explicitly contrasted in the test comment with what the same query would return as the superuser (non-zero), to document why this matters.
- `TestValidateServingRole_ConnectionPoolAppliesRoleToAllConnections`: open the restricted-role pool with at least 2 max connections (`pool_max_conns=2` in the DSN or via `pgxpool.ParseConfig` + set `MaxConns`), fire two concurrent goroutines each running the same tenant-A-only assertion from `CrossTenantAccessDenied` against a different acquired connection, and confirm both see the same (correct, isolated) result — proving the safety gate's guarantee holds pool-wide, not just for the first connection checked at startup.

- [ ] **Step 2: Run the tests and verify they fail**

Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable REDIS_URL=redis://localhost:6379 go test ./bootstrap/... -run TestValidateServingRole -v`
Expected: compile error (`validateServingRole` undefined) or, once stubbed to return `nil` unconditionally, every `Rejects*` subtest fails because `bootstrap.Run` currently succeeds against a superuser/bypass role.

- [ ] **Step 3: Implement `validateServingRole(ctx context.Context, pool *pgxpool.Pool) error` in `bootstrap/bootstrap.go`, and wire it into `Run`**

Table ownership is deliberately not a separate check here: Postgres only exempts a table *owner* from RLS when `FORCE ROW LEVEL SECURITY` is absent, and every tenant-scoped table in this schema already has `FORCE ROW LEVEL SECURITY` set (verified in the prior audit and re-asserted by Task 2's test) — under `FORCE`, even the owner is subject to policies, so the only remaining bypass vectors are `rolsuper` and `rolbypassrls` (direct or via assumable membership), which is exactly what this query checks.

Query exactly:
```sql
SELECT r.rolname, r.rolsuper, r.rolbypassrls
FROM pg_roles r
WHERE pg_has_role(current_user, r.rolname, 'MEMBER')
  AND (r.rolsuper OR r.rolbypassrls)
```
via `pool.Query(ctx, ...)`. If it returns zero rows, return `nil`. If it returns one or more rows, collect each `(rolname, rolsuper, rolbypassrls)` and build a single `error` that: names every unsafe role found, states which attribute(s) make each one unsafe, states plainly that `FORCE ROW LEVEL SECURITY` cannot stop a superuser or a `BYPASSRLS` role, and tells the operator to point `DATABASE_URL` at a restricted role (`NOSUPERUSER NOBYPASSRLS`) for serving while keeping a separate, privileged role for `cmd/migrate`/`awo migrate` only — pointing to `docs/18-security/SECURITY_MODEL.md` and the new Quick Start section (Task 3) for exact `CREATE ROLE` commands. Wire the call into `Run` immediately after the existing `slog.Info("postgres connected", ...)` line (`bootstrap/bootstrap.go:95`), closing `pool` and returning `fmt.Errorf("bootstrap: postgres role safety: %w", err)` on failure, exactly mirroring the existing Redis-failure-closes-pool pattern two lines below it.

- [ ] **Step 4: Run the tests and verify they pass**

Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable REDIS_URL=redis://localhost:6379 go test ./bootstrap/... -run TestValidateServingRole -v`
Expected: all subtests `PASS`.

- [ ] **Step 5: Run the full existing test suite for packages that call `bootstrap.Run` to confirm nothing else broke**

Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable REDIS_URL=redis://localhost:6379 go test ./bootstrap/... ./cmd/... -v`
Expected: all pass. (Note for the delivery report, not a blocker: `tests/integration/db_test.go` also calls `bootstrap.Run` directly with a superuser-equivalent DSN, but it is gated behind `//go:build integration` and is never compiled by plain `go test ./...` — confirm this with `go vet ./...` and `go build ./...` both still clean, and record the stale-build-tag file as a known, out-of-scope latent incompatibility in the delivery report rather than editing it.)

- [ ] **Step 6: Commit**

```bash
git add bootstrap/bootstrap.go bootstrap/role_safety_pg_test.go
git commit -m "Add fail-closed startup check rejecting RLS-bypassing serving roles"
```

---

### Task 2: Platform migration completeness (six orphaned modules)

**Files:**
- Create: `platform/settings/migrations/migrations.go`, `platform/flags/migrations/migrations.go`, `platform/metadata/migrations/migrations.go`, `platform/registry/migrations/migrations.go`, `platform/organization/migrations/migrations.go`, `platform/notifications/migrations/migrations.go` — each follows the exact pattern already used by `platform/tenant/migrations/migrations.go` / `platform/audit/migrations/migrations.go` (`//go:embed *.sql`, `init()` → `migration.Register(migration.Source{...})`).
- Rename (via `git mv`, preserving history — safe because none of these six files have ever been applied anywhere, per Global Constraints):
  - `platform/settings/migrations/20260101000030_create_platform_setting.{up,down}.sql` → `platform/settings/migrations/001_platform_setting.{up,down}.sql`
  - `platform/flags/migrations/20260101000040_create_platform_feature_flag.{up,down}.sql` → `platform/flags/migrations/001_platform_feature_flag.{up,down}.sql`
  - `platform/metadata/migrations/20260101000050_create_platform_custom_field.{up,down}.sql` → `platform/metadata/migrations/001_platform_custom_field.{up,down}.sql`
  - `platform/registry/migrations/20260101000060_create_platform_module.{up,down}.sql` → `platform/registry/migrations/001_platform_module.{up,down}.sql`
  - `platform/organization/migrations/20260101000080_create_platform_organization.{up,down}.sql` → `platform/organization/migrations/001_platform_organization.{up,down}.sql`
  - `platform/notifications/migrations/20260101000070_create_platform_notification.{up,down}.sql` → `platform/notifications/migrations/001_platform_notification.{up,down}.sql`
- Modify: `platform/metadata/migrations/001_platform_custom_field.up.sql` (fix the ordering bug — see Review Focus item 5)
- Modify: `cmd/migrate/main.go` (add 6 blank imports; replace the now-stale comment block at lines 40-47 with a note that this was fixed in Phase 0)
- Modify: `cmd/awo/migrate.go` (add the identical 6 blank imports, per its own "must be kept in sync" comment)
- Modify: `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md` (mark the orphaned-migrations table, lines 61-66, as resolved by Phase 0, without deleting the historical investigation)
- Test: `cmd/migrate/completeness_pg_test.go` (new, package `main`)
- Test: `migration/platform_migration_discovery_test.go` (new, package `migration_test`)

**Interfaces:**
- Each new `migrations.go` registers one `migration.Source` (`migration/migration.go:49-76`'s existing, unchanged type). `Module`/`Priority`/`DependsOn` to use, exactly:
  - `settings`: `Priority: 21, DependsOn: []string{"bootstrap"}`
  - `flags`: `Priority: 22, DependsOn: []string{"bootstrap", "tenant"}`
  - `metadata`: `Priority: 23, DependsOn: []string{"bootstrap", "tenant"}`
  - `registry`: `Priority: 24, DependsOn: []string{"bootstrap", "tenant"}`
  - `organization`: `Priority: 26, DependsOn: []string{"bootstrap", "tenant", "iam"}`
  - `notifications`: `Priority: 27, DependsOn: []string{"bootstrap", "tenant", "iam"}`
  (Priority 25 is already `audit`'s — skip it; 20 is `iam`'s. These values only affect version-number spacing and same-tier ordering; correctness comes from `DependsOn`, already verified against each file's real foreign keys: `flags`/`metadata`/`registry` reference `platform_tenant(id)`; `organization`/`notifications` reference both `platform_tenant(id)` and `iam_user(id)`; `settings` has no FK to either.)
- Consumes: `migration.Register` and `migration.Source` exactly as `platform/tenant/migrations/migrations.go` already does — no changes to `migration/migration.go` itself.

**Note on `platform/tenant`:** the audit's Part B problem statement lists `platform/tenant` among the six affected modules, but direct inspection shows this is not a live functional gap — `platform/tenant`'s real migration (`001_platform_tenant.up.sql`) already applies successfully today (confirmed: `platform_tenant` table exists on the live test DB). The only orphaned files under `platform/tenant/migrations/` are `20260101000002_create_platform_org_unit.*` and `20260101000003_create_platform_branch.*`, and grepping the entire Go source tree for `org_unit`/`OrgUnit`/`platform_branch` returns zero matches anywhere — these tables have no application-layer consumer at all. `platform/organization/migrations/20260101000080_create_platform_organization.up.sql`'s own trailing comment confirms why: `platform_organization` is the live successor design that explicitly supersedes both (`"platform_org_unit → platform_organization (type preserved)"`, `"platform_branch → platform_organization (type = 'branch')"`). **Do not resurrect `org_unit`/`branch`** — doing so would reintroduce a retired data model with no code that uses it. This task leaves those two dead file pairs untouched (deleting them is unrelated cleanup, out of this phase's scope) and records this finding in the delivery report and in the `TECHNICAL_DEBT.md` update (Task 4) so it isn't mistaken for a remaining gap.

- [ ] **Step 1: Write the failing live-database test in `cmd/migrate/completeness_pg_test.go`** (package `main`, so it can call `migration.BuildFS()` directly and reuse this binary's own blank-import list)

Skip if `TEST_DATABASE_URL` unset. Create an isolated schema the same way `testutil/db.SetupTestDB` does (unique `test_<uuid>` schema, `search_path` pointed at it), so this test never touches the shared `public` schema's already-migrated state. Build `vfs := migration.BuildFS()`, `d, _ := iofs.New(vfs, ".")`, `m, _ := migrate.NewWithSourceInstance("iofs", d, <isolated-schema DSN>)`.

- Call `m.Up()`; assert `err == nil` (not even `migrate.ErrNoChange`, since the isolated schema starts empty).
- For every one of these table names, query `information_schema.tables` scoped to the isolated schema and assert it exists: `platform_tenant`, `platform_setting`, `platform_feature_flag`, `platform_flag_tenant_override`, `platform_custom_field`, `platform_module`, `platform_tenant_module`, `platform_organization`, `platform_org_type`, `platform_org_assignment`, `platform_notification_template`, `platform_notification` (plus the pre-existing `iam_*`/`platform_audit_*`/`events_outbox`/`business_expense` tables already covered by today's passing suite — assert a representative few of those too, e.g. `iam_user`, to prove the full set still applies together, not just the six new ones in isolation).
- For each of `platform_flag_tenant_override`, `platform_custom_field`, `platform_tenant_module`, `platform_organization`, `platform_org_type`, `platform_org_assignment`, `platform_notification` (the tenant-scoped ones among the new tables), query `pg_tables.rowsecurity` and `pg_class.relforcerowsecurity` and assert both `true`, and query `pg_policies` for at least one row.
- Assert a representative set of indexes and constraints exist via `pg_indexes`/`information_schema.table_constraints` in the isolated schema: `platform_setting_unique` (unique constraint on `platform_setting`), `idx_platform_organization_tenant_code` (index on `platform_organization`), and `platform_custom_field_unique` (unique constraint on `platform_custom_field` — also proves the ordering fix in Step 5 didn't drop any constraint). This is a representative sample, not an exhaustive check of every index in every file.
- Call `m.Up()` a second time; assert `errors.Is(err, migrate.ErrNoChange)` — idempotent.
- Call `v, _, _ := m.Version()`; assert `v` is the highest version actually registered (computed from the plan's own Priority table above — the implementer can compute it directly from `migration.All()`'s last source rather than hardcoding a number, to avoid the test itself drifting).
- Call `m.Down()` fully, then `m.Up()` fully again; assert both succeed with no error — proving every new up/down pair is correctly matched.
- `t.Cleanup` drops the isolated schema.

- [ ] **Step 2: Write the failing static discoverability test in `migration/platform_migration_discovery_test.go`** (package `migration_test`, no DB required — pure filesystem + text check, runs in every `go test ./...` invocation with no skip condition)

Resolve the repo root from the test file's own location (`runtime.Caller(0)` → one directory up from `migration/`). `filepath.Glob(filepath.Join(root, "platform", "*", "migrations"))`. For each matched directory:
- Assert it contains a `migrations.go` file.
- List its `*.sql` files and assert every single filename matches `^\d{3}_[a-z0-9_]+\.(up|down)\.sql$` (a local regex in the test — this is the generalized version of the exact bug class found in Phase 0: a stray file using any other naming convention in a platform module's migrations directory would now fail this test immediately, for any future module, without needing a hardcoded list).
- Read `cmd/migrate/main.go` and `cmd/awo/migrate.go` as plain text and assert both contain the substring `"awo.so/awo/platform/<module-name>/migrations"` as a blank import.

- [ ] **Step 3: Run both new tests and verify they fail**

Run: `go test ./migration/... -run TestPlatformMigrationDiscovery -v` — expected FAIL (missing `migrations.go` files / non-conforming filenames).
Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable go test ./cmd/migrate/... -run TestCompleteness -v` — expected FAIL (tables don't exist).

- [ ] **Step 4: Rename the twelve SQL files** with `git mv`, per the exact mapping in the Files section above.

- [ ] **Step 5: Fix `platform/metadata/migrations/001_platform_custom_field.up.sql`'s ordering bug**

Move the `ALTER TABLE platform_custom_field ADD COLUMN IF NOT EXISTS tenant_id uuid REFERENCES platform_tenant (id);` statement so it runs immediately after the `CREATE TABLE IF NOT EXISTS platform_custom_field (...)` block and strictly before `ALTER TABLE platform_custom_field ENABLE ROW LEVEL SECURITY;` — everything else in the file (indexes, the `CREATE POLICY`, their relative order) stays as-is; this is purely a statement-ordering fix, not a schema redesign.

- [ ] **Step 6: Create the six `migrations.go` files**, each matching `platform/tenant/migrations/migrations.go`'s exact structure (package doc comment, `//go:embed *.sql`, `init()` calling `migration.Register` with the `Module`/`Priority`/`DependsOn` values pinned above).

- [ ] **Step 7: Add the six blank imports to `cmd/migrate/main.go`** (alongside the existing six), and replace the stale comment at lines 40-47 that lists these modules as unregistered with a short note that the gap was closed in Phase 0 (link to `docs/audit/TECHNICAL_DEBT.md` P0-2).

- [ ] **Step 8: Add the identical six blank imports to `cmd/awo/migrate.go`**, keeping its existing "must be kept in sync with cmd/migrate/main.go" comment accurate.

- [ ] **Step 9: Run both tests again and verify they pass**

Run: `go test ./migration/... -run TestPlatformMigrationDiscovery -v` — expect PASS.
Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable go test ./cmd/migrate/... -run TestCompleteness -v` — expect PASS.

- [ ] **Step 10: Update `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md`'s orphaned-migrations table (lines 61-66) and §B.8** with a short "RESOLVED in Phase 0 — see `docs/audit/TECHNICAL_DEBT.md`" annotation at the top of each, leaving the original investigative narrative intact below it.

- [ ] **Step 11: Commit**

```bash
git add platform/settings/migrations platform/flags/migrations platform/metadata/migrations \
        platform/registry/migrations platform/organization/migrations platform/notifications/migrations \
        cmd/migrate/main.go cmd/awo/migrate.go migration/platform_migration_discovery_test.go \
        cmd/migrate/completeness_pg_test.go docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md
git commit -m "Register and fix the six orphaned platform module migrations"
```

---

### Task 3: Documentation (Part C)

**Files:**
- Modify: `README.md` (replace the single-role Quick Start instructions with a two-role setup)
- Modify: `docs/18-security/SECURITY_MODEL.md` (remove the false guarantee at line 55; describe the enforced check instead)

**Interfaces:**
- Consumes: Task 1's `validateServingRole` behavior and error wording; Task 2's module list, to describe accurately.
- Produces: nothing new in Go — this task is prose only, but every claim it makes must match what Task 1/2 actually built (no aspirational language).

- [ ] **Step 1: Rewrite `README.md`'s database setup instructions** (the block currently under `## Test`, lines 38-46) to document, in order: (a) the exact `CREATE ROLE` SQL for a migration role (may reuse the existing superuser/owner credentials already documented, or an explicitly-named privileged role — implementer's call, but must be explicit, not implied); (b) the exact `CREATE ROLE <name> LOGIN PASSWORD '...' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT;` for the restricted serving role, plus `GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA public TO <name>; GRANT ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public TO <name>; GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO <name>;` (run once after migrations apply) plus `ALTER DEFAULT PRIVILEGES ... GRANT ... TO <name>;` so future migrations' new objects are automatically covered; (c) that `cmd/migrate`/`awo migrate` should be run with the migration role's `DATABASE_URL`, and `cmd/server`/`awo serve` with the restricted role's `DATABASE_URL` — two different values of the same env var for two different invocations, no new config field; (d) one sentence stating plainly that step (c)'s separation is enforced at server startup (Task 1), not merely advised, and what the operator will see if they get it wrong (the exact error class, not the literal string).

- [ ] **Step 2: Edit `docs/18-security/SECURITY_MODEL.md` line 55.** Replace `"There is no application code path that bypasses RLS... The framework never connects with a superuser role for application queries."` with a factually accurate statement: the server validates at startup (naming `bootstrap.validateServingRole`) that the connecting role cannot bypass RLS (covering `rolsuper`, `rolbypassrls`, and transitive role membership), and refuses to start otherwise; cross-reference `README.md`'s new setup section for how to create a compliant role.

- [ ] **Step 3: Verify the false guarantee is gone and the new claim is accurate**

Run: `rg -n "never connects with a superuser" docs/18-security/SECURITY_MODEL.md` — expect no output.
Manually re-read both edited sections against Task 1's actual implemented behavior (query, error conditions) to confirm the docs describe exactly what the code does, not what was intended.

- [ ] **Step 4: Commit**

```bash
git add README.md docs/18-security/SECURITY_MODEL.md
git commit -m "Document the two-role setup and remove the false no-superuser-bypass claim"
```

---

### Task 4: Regression pass, debt-register update, and delivery report (Part D)

**Files:**
- Modify: `docs/audit/TECHNICAL_DEBT.md` (update P0-1 and P0-2 status)
- Modify: `docs/audit/MVP_ROADMAP.md` (update Phase 0's status only where this work justifies it)

**Interfaces:** None — this task is verification and reporting, consuming the real results of Tasks 1-3.

- [ ] **Step 1: Run the full standard verification sequence and record real output for each**

```bash
gofmt -l .
go vet ./...
go build ./...
TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable REDIS_URL=redis://localhost:6379 go test ./... -count=1
```
Record pass/fail for each command verbatim — do not summarize a failure as a pass, and do not edit any test to force a pass.

- [ ] **Step 2: Live-demonstrate the security fix end to end** (not just unit tests) — boot `cmd/server` twice against the local test DB: once with `DATABASE_URL` pointed at the `admin` (superuser) role, confirm it refuses to start with the new, clear error and exits non-zero; once with `DATABASE_URL` pointed at a freshly-created restricted role (reuse the Task 1 pattern, or create one ad hoc with `psql`), confirm it starts cleanly and serves `/health/ready` as `200`. Capture both real log transcripts for the delivery report.

- [ ] **Step 3: Live-demonstrate the migration fix end to end** — run `go run ./cmd/migrate -db <isolated-or-fresh-test-db> up` (or reuse the Task 2 test's own isolated-schema mechanism manually) and capture the real count of migration files discovered, migrations applied, and the final table list, matching what Task 2's test already asserts programmatically.

- [ ] **Step 4: Update `docs/audit/TECHNICAL_DEBT.md`'s P0-1 and P0-2 entries** with their real, independently-verified status (not "code written" — only mark resolved what Steps 1-3 actually proved), citing the new test names and the live-demonstration evidence from Steps 2-3.

- [ ] **Step 5: Update `docs/audit/MVP_ROADMAP.md`'s Phase 0 section** to reflect what shipped, only where Steps 1-4's evidence justifies a status change — leave Phases 1-3 untouched.

- [ ] **Step 6: Assemble the delivery report** in the chat response per the user's required 8 sections (implementation summary; files changed; security verification evidence; migration verification evidence; exact test commands and real results; remaining issues — including the stale `tests/integration/db_test.go` build-tag incompatibility and the `platform/tenant` org_unit/branch non-finding from Task 2 — anything requiring an architectural decision; the updated technical debt register; final `git status`). Do not commit or push.

- [ ] **Step 7: Do not commit this task's doc edits separately from Step 4-5's own content** — stage and leave uncommitted for the operator's review, per the session-level instruction not to commit. (If the execution method chosen below is subagent-driven and commits are part of its normal per-task flow, the final `git status`/summary in Step 6 must still clearly show everything uncommitted is intentional and awaiting the operator's own commit, not an oversight.)

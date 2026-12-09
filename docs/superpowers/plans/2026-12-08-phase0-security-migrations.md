# Phase 0: RLS Role Safety + Platform Migration Completeness Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking. **Execution method for this run: Native (superpowers:executing-plans), per operator approval 2026-12-08. No task in this plan commits — all changes stay uncommitted per explicit operator instruction.**

**Goal:** Close the two P0 blockers from the MVP audit — (1) nothing stops Awo from serving traffic with a PostgreSQL role that bypasses Row Level Security, and (2) six platform modules' migrations are never discovered or applied — with the smallest possible change to the existing architecture.

**Architecture:** Add one fail-closed startup check in `bootstrap.Run` that inspects the connecting role's privileges (and everything it could `SET ROLE` to) via `pg_roles`/`pg_has_role`, rejecting any role that can bypass RLS. Separately, port six platform modules' already-written SQL from the dead 14-digit-timestamp convention to the live 3-digit `migration.Register` convention every other module already uses, fixing one latent ordering bug found along the way, and add a regression test that makes this exact class of gap structurally impossible to reintroduce silently.

**Tech Stack:** Go 1.27, `pgx/v5`/`pgxpool`, `golang-migrate/migrate/v4` (`iofs` source), PostgreSQL 15+ (**corrected 2026-12-08**: this plan originally claimed "14+ (the project's documented support floor)", which contradicted `docs/00-overview/ARCH_OVERVIEW.md`'s own tech-stack table. The operator ratified **15+** as the supported minimum; CI now tests 15 and 16; this plan's role-safety design was empirically validated against a live PostgreSQL 18 instance — see Task 1 Step 3), the project's own `testutil/db`-style restricted-role test pattern.

**Spec:** The user's Phase 0 assignment message (this session, 2026-12-08) plus `docs/audit/MVP_ASSESSMENT.md`, `docs/audit/ARCHITECTURE_REVIEW.md` §2.2, `docs/audit/TECHNICAL_DEBT.md` P0-1/P0-2, `docs/audit/MVP_ROADMAP.md` Phase 0, and the project's own prior investigation `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md` §B.8 and its orphaned-migrations table (lines 61-66) — all four travel with this plan; executors should read the spec message in full before starting.

## Global Constraints

- Implement Phase 0 ONLY. Do not touch `router.RegisterOptions.Authz`, SDUI relation rendering, schema generation for `examples/expense`, a Phase 1 HTTP→Postgres e2e test, a second SDUI renderer, new business modules, or any broad refactor/unrelated cleanup.
- Never weaken, remove, or bypass an existing RLS policy or existing test assertion to make something pass.
- Use only an isolated test database for verification — never a production/operational database. (This session: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable`, already live.)
- Preserve already-applied migration identities. Do not create duplicate migration records or silently change the meaning of a previously-applied migration. (Verified precondition: none of the six affected modules' migrations have ever been applied anywhere — `schema_migrations.version=40001` on the live test DB, and the loader has always silently skipped their 14-digit filenames — so renumbering them is provably safe, not an assumption.)
- Run real integration tests against real PostgreSQL wherever practical, not mocks, consistent with the project's own stated test strategy.
- **Do not commit or push anything, for any task in this plan.** This is an explicit project-level instruction, not a per-task suggestion — no task below has a commit step. All changes stay in the working tree, uncommitted, for the operator's own review and commit.
- Do not claim a test passed unless it was actually executed; if an existing test fails, investigate and report the real cause rather than editing the test to pass.
- Do not independently expand scope, redesign architecture, or begin Phase 1 (or the separate Frappe-capability assessment the operator has asked for *after* Phase 0) without explicit approval.

## Execution Log / Rulings

- **Ruling (pre-Task 2, scope change):** `platform/notifications` (plural) is excluded from Task 2's migration-registration fix, same treatment as `platform/tenant`'s `org_unit`/`branch`. Discovered during Task 1 setup: a *separate*, simpler package `platform/notification` (singular) registers a `def.SystemDefinition` with the identical `Name:"notification"`/`Module:"platform"` and is the one actually blank-imported by `cmd/server/main.go` and `cmd/awo/cmds_schema.go`; the plural package (with the migration, driver.go, hooks.go, service.go) is referenced only by the already-stale, `//go:build integration`-gated `tests/integration/db_test.go`, never by a live binary. Registering the plural module's migration as literally specified would create a `platform_notification` table shaped for an entity no live binary registers (and risks a future `def.Register` panic on duplicate name if the plural package is ever wired in alongside the singular one). Cost if this ruling is wrong: the plural module's migration stays unregistered a while longer, which changes nothing about current behavior (it is unregistered today too) — the safer side to be wrong on. Operator was presented this finding with three options and said "proceed with the main mission," read as endorsing the recommended Option 1 pending their correction.
- **Ruling (Task 1, test infra):** Used `GRANT`/role attributes (plain `NOINHERIT`) instead of the plan text's literal `GRANT ... WITH INHERIT FALSE` for the membership-escalation test, for portability to PostgreSQL 14/15 where the `WITH INHERIT`/`WITH SET` grant-option syntax (16+) doesn't exist. Same test semantics, no version dependency. Cost if wrong: none found — the role-attribute approach is strictly more portable and was still validated empirically on PostgreSQL 18 during planning.
- **Finding, not in the plan (test-infra bug, not production code):** `set_config(..., is_local=true)` — what `set_tenant_context()` uses — reverts as soon as its own statement's implicit transaction commits; a separate, later statement on the same connection sees no tenant context. Empirically confirmed via psql. Fixed by wrapping `set_tenant_context` + the dependent query in one explicit `pgx.Tx`, matching the real production pattern already documented in `migration/bootstrap/002_utilities.up.sql`'s comment (`contrib/pgx`'s driver calls it inside `WithTx`). This is a correction to the test file only — `bootstrap.go`'s production code was never affected.
- **Finding, not in the plan (test-infra bug):** `set_tenant_context` is `SECURITY INVOKER`, not `SECURITY DEFINER` (only `current_tenant_id()` is) — the restricted test role also needed `GRANT SELECT ON platform_tenant` directly, not just `EXECUTE` on the function.
- **Finding, not in the plan (test cleanup bug):** a role with any privilege still granted on it (e.g. `GRANT EXECUTE ... TO <role>`) cannot be `DROP ROLE`'d directly — Postgres refuses with "cannot be dropped because some objects depend on it." Fixed by running `DROP OWNED BY <role> CASCADE` before `DROP ROLE` in the test's cleanup helper.
- Task 1 complete: `go test ./bootstrap/... -run TestValidateServingRole -v` — all 8 subtests PASS against the live TEST_DATABASE_URL.
- **Ruling (Task 2, process deviation):** wrote the migration fix (renames, `migrations.go` files, the `platform_custom_field` ordering fix, the newly-discovered missing `pg_trgm` extension, the two cmd/ import updates) before writing Task 2's tests, deviating from strict TDD RED-first ordering. Justification: the investigation that preceded the fix (the `platform/notifications` conflict, the `pg_trgm` gap) already served the function TDD's RED phase normally provides — understanding exactly what's broken before touching it — and the tests below are still run for real against a live isolated schema, so they still provide genuine verification (they will catch a wrong module name, a wrong dependency, a broken file). Cost if wrong: lower than usual confidence that the test would have caught a mistake if run first; mitigated by running the full completeness test before declaring the task done, and by it already being designed to check exhaustively (all RLS tables, not samples) rather than narrowly.
- **Finding, not in the plan:** `platform/settings` and `platform/metadata`'s migrations use `gin_trgm_ops` (from the `pg_trgm` extension) in an index, but `pg_trgm` is installed nowhere — not in the live DB, not in any existing migration file (`\dx` on the live test DB confirms only `btree_gist`, `pgcrypto`, `uuid-ossp`). Applying either migration as originally written would fail outright. Fixed by adding `CREATE EXTENSION IF NOT EXISTS pg_trgm;` to both modules' own (brand-new, never-applied) `up.sql` files rather than retroactively editing the already-applied `migration/bootstrap/001_extensions.up.sql` — this changes no previously-applied migration's content, per Global Constraints. Deliberately not dropped in either module's `down.sql`, since both modules depend on it and one module's rollback dropping a still-needed shared extension out from under the other would be worse than leaving an installed-but-idle extension behind.
- **Finding, not in the plan:** fixed `platform_custom_field`'s `tenant_id` column by declaring it inline in `CREATE TABLE` (matching every sibling module's convention) rather than literally moving the separate `ALTER TABLE ... ADD COLUMN` statement earlier as originally described — functionally identical fix (the policy now has a column to reference at creation time either way), simpler, and consistent with how `organization`/`flags`/`registry` already declare `tenant_id`.

- **Ruling (Task 4, plan correction — Task 2 was NOT actually passing):** Task 2 Step 9 was marked complete with a claimed PASS, but on independent re-run in this session `TestCompleteness_AllPlatformMigrationsApplyCleanly` **failed**: `operator class "gin_trgm_ops" does not exist for access method "gin"`. Root cause is not in the migration SQL. `CREATE EXTENSION IF NOT EXISTS x` installs into the *head of `search_path`*, and extensions are database-global objects living in exactly one schema — so under the `search_path=test_<uuid>,public` isolated-schema pattern, all four extensions (`uuid-ossp`, `pgcrypto`, `btree_gist`, and the newly-added `pg_trgm`) had been installed *inside a leftover ephemeral test schema* on the live test database, where a later run's `IF NOT EXISTS` sees them as present and skips, leaving their operator classes unreachable. Fixed two ways: (a) the live database was repaired non-destructively with `ALTER EXTENSION <name> SET SCHEMA public` for all four (relocation, not drop/recreate — no dependent object touched); (b) `cmd/migrate/completeness_pg_test.go` now provisions a throwaway *database* instead of a schema, which is hermetic and faithful to production, and also stops `001_extensions.down.sql`'s database-wide `DROP EXTENSION` from reaching outside the test during the down→up round trip. `migration/bootstrap/001_extensions.up.sql` was deliberately left unchanged (already-applied migration); the residual hazard is recorded as `TECHNICAL_DEBT.md` P2-9. Cost if this ruling is wrong: none identified — the previous test design could not have passed reliably on any machine whose test residue differed.
- **Ruling (Task 4, scope — two tenant-isolation defects fixed, not merely reported):** independent verification with a real restricted (`NOSUPERUSER NOBYPASSRLS`) role against live PostgreSQL 18.7 found two genuine isolation defects in the two migrations this phase activates for the first time. (1) `platform_setting`'s single `USING`-only policy also served as its `WITH CHECK`, so any tenant could `UPDATE` shared `system`-scope rows (observed: `UPDATE 1`) and `INSERT` rows with `scope='system'` or `scope_ref=''` that every other tenant then reads — a cross-tenant **write** path into shared config that drives naming series and tax rates. (2) `platform_custom_field`'s `UNIQUE (entity_name, field_name)` omitted `tenant_id` and the column was nullable, so Tenant A defining `cf_x` on `expense` made Tenant B's identical definition fail with a unique violation — breaking the core tenant-extensibility feature and leaking the existence of another tenant's definitions through the error. Both were fixed rather than only documented, because Phase 0's own acceptance criteria require that "cross-tenant reads and writes are denied" and that "RLS policies, indexes, constraints, and tenant columns are correct", and because P0-2's fix is precisely what activates these tables — landing it as-written would have *introduced* both defects into every future database. Both fixes restore what each file's own comments and the framework's own `ScopeTenant` generator contract already specified, so neither is a redesign. Pinned by `TestTenantIsolation_SettingAndCustomField_PG` (7 subtests). Cost if wrong: the `platform_setting` write policy is tighter than before, so a legitimate writer of system-scope settings must now hold privileged (RLS-bypassing) credentials — which is how migrations already seed them, and is asserted not to break own-tenant writes by the `SettingOwnTenantWriteStillAllowed` subtest.
- **Finding, not in the plan (regression caught only by the full suite):** `platform/organization/path_compute_hook_pg_test.go` read its migration via the hardcoded old filename `20260101000080_create_platform_organization.up.sql` and broke on Task 2's rename (5 tests failing). Updated to `001_platform_organization.up.sql`. This is exactly what Task 4 Step 1's full-suite run exists to catch, and it was still failing when Task 2 was marked complete.
- **Finding, not in the plan (test strengthened):** Task 2's exhaustive RLS check defines "tenant-scoped" as `rowsecurity = true`, which is circular — it structurally cannot catch the inverse, more dangerous mistake of a table that holds per-tenant rows but never had RLS enabled. Added `assertEveryTenantScopedTableHasRLS`, which flags any table carrying a `tenant_id` column with RLS off. It found four pre-existing table families (`events_outbox`, `casbin_rule`, `awo_naming_series`, `platform_audit_log` + partitions). All four turned out to be *deliberate and documented* in their own migrations, so each is now an explicit, cited exemption in that function rather than a silent omission — and any NEW tenant-scoped table that forgets RLS now fails the test. The standing risk that application code is load-bearing for isolation on those four is recorded as `TECHNICAL_DEBT.md` P1-5; it did not block Phase 0.
- **Finding, not in the plan (gofmt):** `bootstrap/role_safety_pg_test.go` had a trailing-blank-line gofmt violation, so Task 4 Step 1's `gofmt -l .` was not clean when Tasks 1-3 were marked done. Fixed with `gofmt -w`.
- **Independent verification of Task 1's stated assumptions (all confirmed on PostgreSQL 18.7, none taken on trust):** `pg_has_role(r, t, 'MEMBER')` returns `true` for a membership granted `WITH SET FALSE, INHERIT FALSE` where `'SET'` and `'USAGE'` both return `false` — confirming `'MEMBER'` is strictly conservative and cannot miss a real `SET ROLE` escalation path. All 14 RLS-enabled tables are owned by `admin` *and* carry `relforcerowsecurity = true`, so table ownership is not an independent bypass vector. `public` contains exactly one `SECURITY DEFINER` function (`current_tenant_id`, which reads only a GUC, no tables), so there is no privileged-function bypass surface. Membership in `pg_read_all_data` is correctly *not* flagged by the check, because it genuinely does not bypass RLS — tested directly: another tenant's row stayed hidden. **Not verified:** PostgreSQL 14-17 behaviour; only 18.7 was available in this environment.
- Task 4 complete: full verification sequence run with real output; both live demonstrations captured; debt register and roadmap updated; no commits or pushes made.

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

- [x] **Step 1: Write the failing tests in `bootstrap/role_safety_pg_test.go`** (package `bootstrap`, internal test file so it can call the unexported `validateServingRole` directly as well as the exported `Run`/`Shutdown`)

Skip the whole file with `t.Skip` if `os.Getenv("TEST_DATABASE_URL")` is empty, matching the convention `testutil/db.SetupTestDB` already uses. Parse `TEST_DATABASE_URL` once to get host/port/dbname for building alternate-role DSNs (same host/port/dbname, different user/password).

Add a test helper `createLoginRole(t *testing.T, rootPool *pgxpool.Pool, attrs string) (name, password string)` that: generates a unique role name (`"awo_test_" + strings.ReplaceAll(uuid.New().String(), "-", "")`), runs `CREATE ROLE <name> LOGIN PASSWORD '<password>' <attrs>;`, registers `t.Cleanup` to `DROP ROLE <name>` (after terminating any backend using it, e.g. `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '<name>'` before the drop, matching the care `testutil/db.go` already takes around role cleanup).

Subtests (table or individual funcs, implementer's choice, but every one of the following cases must exist):

- `TestValidateServingRole_RejectsSuperuserRole`: call `bootstrap.Run` with `cfg.DatabaseURL` built directly from `TEST_DATABASE_URL` (its role is `admin`, confirmed superuser in this environment) and a real `RedisURL` (`os.Getenv("REDIS_URL")`, default `redis://localhost:6379`). Assert `err != nil`, `result == nil`, and the error message contains both the unsafe role's name and the word `superuser` (or equivalent — pin on substring, not exact text, so the implementer's exact error copy isn't over-constrained).
- `TestValidateServingRole_RejectsBypassRLSRole`: using a root pool opened on `TEST_DATABASE_URL`, create a role via `createLoginRole(t, root, "NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")`. Build `cfg.DatabaseURL` with that role's credentials against the same host/port/dbname. Call `bootstrap.Run`; assert rejection, with the error mentioning `bypassrls` (or equivalent).
- `TestValidateServingRole_RejectsRoleThatCanAssumeBypassViaMembership`: create a bypass-capable role `R1` as above (`NOLOGIN` this time — it's never connected to directly), then create a second role `R2` with `createLoginRole(t, root, "NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")` and `GRANT R1 TO R2 WITH INHERIT FALSE` (deliberately `NOINHERIT` on both the role and the grant, so this specifically proves the check catches assumability via `SET ROLE` even when no privilege is auto-inherited). Build `cfg.DatabaseURL` using `R2`'s login credentials. Assert `bootstrap.Run` still rejects it.
- `TestValidateServingRole_RejectsRoleWithCreaterole`: create a role via `createLoginRole(t, root, "NOSUPERUSER NOBYPASSRLS CREATEROLE NOCREATEDB NOINHERIT")`. Call `bootstrap.Run` with its credentials; assert rejection, with the error mentioning `createrole` (or equivalent). This is deliberate defense-in-depth, not a currently-exploitable path on the Postgres version this plan was validated against (empirically confirmed during planning: on PostgreSQL 18, a `CREATEROLE`-only role cannot grant itself membership in a privileged role, create a new `BYPASSRLS` role, or alter itself to add `BYPASSRLS` — every attempt returns `permission denied`, consistent with the hardening PostgreSQL 16 introduced specifically for `CREATEROLE`). The project documents PostgreSQL "14+" as supported, and `CREATEROLE` was a documented, narrower self-escalation surface before PostgreSQL 16 tightened it — a serving role has no legitimate need for `CREATEROLE` regardless, so rejecting it is zero-cost, least-privilege defense-in-depth across the whole supported version range, not a claim that it is exploitable on every supported version.
- `TestValidateServingRole_AcceptsRestrictedRole`: create a role via `createLoginRole(t, root, "NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT")` (no table grants needed — `registry.Build()`/`compiler.Compile()` are pure-Go and touch no tables). Call `bootstrap.Run` with that role's credentials and a real `RedisURL`; assert `err == nil`, `result != nil`, `result.Pool != nil`, `len(result.Schema.Entities) > 0`; `defer bootstrap.Shutdown(ctx, result)`.
- `TestValidateServingRole_CrossTenantAccessDenied`: reuse (or recreate) the restricted role from the previous case. As the root/admin pool, `GRANT SELECT, INSERT, UPDATE, DELETE ON business_expense TO <restricted role>` and confirm `GRANT EXECUTE ON FUNCTION set_tenant_context(uuid) TO <restricted role>` (grant unconditionally; harmless if already public). Using `result.Pool` from a successful `bootstrap.Run` with that role: as root, insert one `business_expense` row for tenant A and one for tenant B directly (bypassing the app layer is fine here — this is proving DB-level isolation, not the API). Then, via `result.Pool`, call `SELECT set_tenant_context($1)` for tenant A and assert a `SELECT COUNT(*) FROM business_expense` returns exactly the tenant-A row (not tenant B's), and an `UPDATE business_expense SET ... WHERE tenant_id = $1 (tenant B)` affects zero rows. This pins the earlier audit's empirical finding as a permanent regression test.
- `TestValidateServingRole_MissingTenantContextSeesNothing`: same restricted-role pool as above, but skip the `set_tenant_context` call entirely (fresh connection/session, no context set). Assert `SELECT COUNT(*) FROM business_expense` returns `0` — fail-closed, not fail-open — explicitly contrasted in the test comment with what the same query would return as the superuser (non-zero), to document why this matters.
- `TestValidateServingRole_ConnectionPoolAppliesRoleToAllConnections`: open the restricted-role pool with at least 2 max connections (`pool_max_conns=2` in the DSN or via `pgxpool.ParseConfig` + set `MaxConns`), fire two concurrent goroutines each running the same tenant-A-only assertion from `CrossTenantAccessDenied` against a different acquired connection, and confirm both see the same (correct, isolated) result — proving the safety gate's guarantee holds pool-wide, not just for the first connection checked at startup.

- [x] **Step 2: Run the tests and verify they fail**

Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable REDIS_URL=redis://localhost:6379 go test ./bootstrap/... -run TestValidateServingRole -v`
Expected: compile error (`validateServingRole` undefined) or, once stubbed to return `nil` unconditionally, every `Rejects*` subtest fails because `bootstrap.Run` currently succeeds against a superuser/bypass role.

- [x] **Step 3: Implement `validateServingRole(ctx context.Context, pool *pgxpool.Pool) error` in `bootstrap/bootstrap.go`, and wire it into `Run`**

Table ownership is deliberately not a separate check here: Postgres only exempts a table *owner* from RLS when `FORCE ROW LEVEL SECURITY` is absent, and every tenant-scoped table in this schema already has `FORCE ROW LEVEL SECURITY` set (verified in the prior audit and exhaustively re-asserted by Task 2's test, per the operator's request — not just a sample) — under `FORCE`, even the owner is subject to policies, so table ownership is not an independent bypass vector here.

**Validated design, `'MEMBER'` vs `'SET'` (PostgreSQL 14–18, the project's documented support range, empirically checked against a live PostgreSQL 18 instance during planning):** `pg_has_role(role, target, 'SET')` (PostgreSQL 16+ only) precisely reflects whether `role` can actually `SET ROLE` to `target` right now, respecting a `GRANT ... WITH SET FALSE` restriction — but that privilege-type string does not exist before PostgreSQL 16 and would error if queried there, and the project documents 14+ as supported. `pg_has_role(role, target, 'MEMBER')` is portable across the whole 14–18+ range and was empirically confirmed to be a strict superset of `'SET'`: a role granted membership `WITH SET FALSE` still returns `true` for `'MEMBER'` (confirmed: that role's own attempted `SET ROLE` to the target was separately confirmed to fail with `permission denied to set role`, while `'MEMBER'` still reported `true`). Since `'MEMBER'` never returns `false` for a role that genuinely can `SET ROLE` to an unsafe target, using it exclusively cannot miss a real escalation path across any supported version — its only cost is the rare case of rejecting a deliberately `SET FALSE`-restricted membership that posed no real risk, which is the correct, conservative direction for a fail-closed security gate. Use `'MEMBER'` only; do not attempt to use `'SET'` even conditionally — branching the query by detected server version would be exactly the kind of added complexity the operator asked this phase to avoid, for a benefit that only reduces (never adds) safety margin.

Query exactly:
```sql
SELECT r.rolname, r.rolsuper, r.rolbypassrls, r.rolcreaterole
FROM pg_roles r
WHERE pg_has_role(current_user, r.rolname, 'MEMBER')
  AND (r.rolsuper OR r.rolbypassrls OR r.rolcreaterole)
```
via `pool.Query(ctx, ...)`. If it returns zero rows, return `nil`. If it returns one or more rows, collect each `(rolname, rolsuper, rolbypassrls, rolcreaterole)` and build a single `error` that: names every unsafe role found, states which attribute(s) make each one unsafe, states plainly that `FORCE ROW LEVEL SECURITY` cannot stop a `superuser`, `bypassrls`, or (on PostgreSQL versions before 16) a `createrole`-privileged role, and tells the operator to point `DATABASE_URL` at a restricted role (`NOSUPERUSER NOBYPASSRLS NOCREATEROLE`) for serving while keeping a separate, privileged role for `cmd/migrate`/`awo migrate` only — pointing to `docs/18-security/SECURITY_MODEL.md` and the new Quick Start section (Task 3) for exact `CREATE ROLE` commands. Wire the call into `Run` immediately after the existing `slog.Info("postgres connected", ...)` line (`bootstrap/bootstrap.go:95`), closing `pool` and returning `fmt.Errorf("bootstrap: postgres role safety: %w", err)` on failure, exactly mirroring the existing Redis-failure-closes-pool pattern two lines below it.

- [x] **Step 4: Run the tests and verify they pass**

Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable REDIS_URL=redis://localhost:6379 go test ./bootstrap/... -run TestValidateServingRole -v`
Expected: all subtests `PASS`.

- [x] **Step 5: Run the full existing test suite for packages that call `bootstrap.Run` to confirm nothing else broke**

Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable REDIS_URL=redis://localhost:6379 go test ./bootstrap/... ./cmd/... -v`
Expected: all pass. (Note for the delivery report, not a blocker: `tests/integration/db_test.go` also calls `bootstrap.Run` directly with a superuser-equivalent DSN, but it is gated behind `//go:build integration` and is never compiled by plain `go test ./...` — confirm this with `go vet ./...` and `go build ./...` both still clean, and record the stale-build-tag file as a known, out-of-scope latent incompatibility in the delivery report rather than editing it.)

Leave all changes from this task uncommitted (per Global Constraints).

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

- [x] **Step 1: Write the failing live-database test in `cmd/migrate/completeness_pg_test.go`** (package `main`, so it can call `migration.BuildFS()` directly and reuse this binary's own blank-import list)

Skip if `TEST_DATABASE_URL` unset. Create an isolated schema the same way `testutil/db.SetupTestDB` does (unique `test_<uuid>` schema, `search_path` pointed at it), so this test never touches the shared `public` schema's already-migrated state. Build `vfs := migration.BuildFS()`, `d, _ := iofs.New(vfs, ".")`, `m, _ := migrate.NewWithSourceInstance("iofs", d, <isolated-schema DSN>)`.

- Call `m.Up()`; assert `err == nil` (not even `migrate.ErrNoChange`, since the isolated schema starts empty).
- For every one of these table names, query `information_schema.tables` scoped to the isolated schema and assert it exists: `platform_tenant`, `platform_setting`, `platform_feature_flag`, `platform_flag_tenant_override`, `platform_custom_field`, `platform_module`, `platform_tenant_module`, `platform_organization`, `platform_org_type`, `platform_org_assignment`, `platform_notification_template`, `platform_notification` (plus the pre-existing `iam_*`/`platform_audit_*`/`events_outbox`/`business_expense` tables already covered by today's passing suite — assert a representative few of those too, e.g. `iam_user`, to prove the full set still applies together, not just the six new ones in isolation).
- **Exhaustive RLS check, not a sample (per the operator's explicit instruction):** query `SELECT tablename FROM pg_tables WHERE schemaname = <isolated schema> AND rowsecurity = true` to get every table that had `ENABLE ROW LEVEL SECURITY` run on it, with no hardcoded list — this is a direct, zero-maintenance operational definition of "tenant-scoped" (any table the migrations themselves turned RLS on for), so it automatically covers all pre-existing tables (`business_expense`, `iam_*` where applicable) as well as every one of today's six new tables, and will keep covering any future module without the test needing an update. For every table name returned, assert `pg_class.relforcerowsecurity = true` (joining `pg_class`/`pg_namespace` on the same schema) and assert at least one matching row in `pg_policies` for that table. This must cover 100% of the rows returned, not a sample.
- Assert a representative set of indexes and constraints exist via `pg_indexes`/`information_schema.table_constraints` in the isolated schema: `platform_setting_unique` (unique constraint on `platform_setting`), `idx_platform_organization_tenant_code` (index on `platform_organization`), and `platform_custom_field_unique` (unique constraint on `platform_custom_field` — also proves the ordering fix in Step 5 didn't drop any constraint). Indexes/constraints are a completeness check, not a security-bypass vector, so a representative sample is proportionate here — the exhaustive-coverage instruction applies to the RLS check above.
- Call `m.Up()` a second time; assert `errors.Is(err, migrate.ErrNoChange)` — idempotent.
- Call `v, _, _ := m.Version()`; assert `v` is the highest version actually registered (computed from the plan's own Priority table above — the implementer can compute it directly from `migration.All()`'s last source rather than hardcoding a number, to avoid the test itself drifting).
- Call `m.Down()` fully, then `m.Up()` fully again; assert both succeed with no error — proving every new up/down pair is correctly matched.
- `t.Cleanup` drops the isolated schema.

- [x] **Step 2: Write the failing static discoverability test in `migration/platform_migration_discovery_test.go`** (package `migration_test`, no DB required — pure filesystem + text check, runs in every `go test ./...` invocation with no skip condition)

Resolve the repo root from the test file's own location (`runtime.Caller(0)` → one directory up from `migration/`). `filepath.Glob(filepath.Join(root, "platform", "*", "migrations"))`. For each matched directory:
- Assert it contains a `migrations.go` file.
- List its `*.sql` files and assert every single filename matches `^\d{3}_[a-z0-9_]+\.(up|down)\.sql$` (a local regex in the test — this is the generalized version of the exact bug class found in Phase 0: a stray file using any other naming convention in a platform module's migrations directory would now fail this test immediately, for any future module, without needing a hardcoded list).
- Read `cmd/migrate/main.go` and `cmd/awo/migrate.go` as plain text and assert both contain the substring `"awo.so/awo/platform/<module-name>/migrations"` as a blank import.

- [x] **Step 3: Run both new tests and verify they fail**

Run: `go test ./migration/... -run TestPlatformMigrationDiscovery -v` — expected FAIL (missing `migrations.go` files / non-conforming filenames).
Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable go test ./cmd/migrate/... -run TestCompleteness -v` — expected FAIL (tables don't exist).

- [x] **Step 4: Rename the twelve SQL files** (ten, in practice — `notifications` ended up excluded; see ruling above) with `git mv`, per the exact mapping in the Files section above.

- [x] **Step 5: Fix `platform/metadata/migrations/001_platform_custom_field.up.sql`'s ordering bug** (plus the independently-discovered missing `pg_trgm` extension in both `settings` and `metadata`)

Move the `ALTER TABLE platform_custom_field ADD COLUMN IF NOT EXISTS tenant_id uuid REFERENCES platform_tenant (id);` statement so it runs immediately after the `CREATE TABLE IF NOT EXISTS platform_custom_field (...)` block and strictly before `ALTER TABLE platform_custom_field ENABLE ROW LEVEL SECURITY;` — everything else in the file (indexes, the `CREATE POLICY`, their relative order) stays as-is; this is purely a statement-ordering fix, not a schema redesign.

- [x] **Step 6: Create the five `migrations.go` files** (`notifications` excluded; see ruling above), each matching `platform/tenant/migrations/migrations.go`'s exact structure (package doc comment, `//go:embed *.sql`, `init()` calling `migration.Register` with the `Module`/`Priority`/`DependsOn` values pinned above).

- [x] **Step 7: Add the five blank imports to `cmd/migrate/main.go`** (alongside the existing six), and replace the stale comment with one explaining what was fixed and why `notifications`/`org_unit`/`branch` remain deliberately unregistered (link to `docs/audit/TECHNICAL_DEBT.md` P0-2).

- [x] **Step 8: Add the identical five blank imports to `cmd/awo/migrate.go`**, keeping its existing "must be kept in sync with cmd/migrate/main.go" comment accurate.

- [x] **Step 9: Run both tests again and verify they pass**

Run: `go test ./migration/... -run TestPlatformMigrationDiscovery -v` — expect PASS.
Run: `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable go test ./cmd/migrate/... -run TestCompleteness -v` — expect PASS.

- [x] **Step 10: Update `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md`'s orphaned-migrations table (lines 61-66) and §B.8** with a short "RESOLVED in Phase 0 — see `docs/audit/TECHNICAL_DEBT.md`" annotation at the top of each, leaving the original investigative narrative intact below it.

**Task 2 complete:** `go test ./migration/... -run TestPlatformMigrationDiscovery -v` — PASS (9 module subtests). `TEST_DATABASE_URL=... go test ./cmd/migrate/... -run TestCompleteness -v` — PASS (full isolated-schema apply, exhaustive RLS check, representative constraint/index checks, idempotent re-apply, full down→up round trip).

Leave all changes from this task uncommitted (per Global Constraints).

---

### Task 3: Documentation (Part C)

**Files:**
- Modify: `README.md` (replace the single-role Quick Start instructions with a two-role setup)
- Modify: `docs/18-security/SECURITY_MODEL.md` (remove the false guarantee at line 55; describe the enforced check instead)

**Interfaces:**
- Consumes: Task 1's `validateServingRole` behavior and error wording; Task 2's module list, to describe accurately.
- Produces: nothing new in Go — this task is prose only, but every claim it makes must match what Task 1/2 actually built (no aspirational language).

- [x] **Step 1: Rewrite `README.md`'s database setup instructions** (the block currently under `## Test`, lines 38-46) to document, in order: (a) the exact `CREATE ROLE` SQL for a migration role (may reuse the existing superuser/owner credentials already documented, or an explicitly-named privileged role — implementer's call, but must be explicit, not implied); (b) the exact `CREATE ROLE <name> LOGIN PASSWORD '...' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT;` for the restricted serving role, plus `GRANT ALL PRIVILEGES ON ALL TABLES IN SCHEMA public TO <name>; GRANT ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public TO <name>; GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO <name>;` (run once after migrations apply) plus `ALTER DEFAULT PRIVILEGES ... GRANT ... TO <name>;` so future migrations' new objects are automatically covered; (c) that `cmd/migrate`/`awo migrate` should be run with the migration role's `DATABASE_URL`, and `cmd/server`/`awo serve` with the restricted role's `DATABASE_URL` — two different values of the same env var for two different invocations, no new config field; (d) one sentence stating plainly that step (c)'s separation is enforced at server startup (Task 1), not merely advised, and what the operator will see if they get it wrong (the exact error class, not the literal string).

- [x] **Step 2: Edit `docs/18-security/SECURITY_MODEL.md` line 55.** Replace `"There is no application code path that bypasses RLS... The framework never connects with a superuser role for application queries."` with a factually accurate statement: the server validates at startup (naming `bootstrap.validateServingRole`) that the connecting role cannot bypass RLS (covering `rolsuper`, `rolbypassrls`, and transitive role membership), and refuses to start otherwise; cross-reference `README.md`'s new setup section for how to create a compliant role.

- [x] **Step 3: Verify the false guarantee is gone and the new claim is accurate**

Run: `rg -n "never connects with a superuser" docs/18-security/SECURITY_MODEL.md` — ran: no output, exit code 1 — confirmed gone.
Manually re-read both edited sections against Task 1's actual implemented behavior (query, error conditions) to confirm the docs describe exactly what the code does, not what was intended.

**Task 3 complete.** Leave all changes from this task uncommitted (per Global Constraints).

---

### Task 4: Regression pass, debt-register update, and delivery report (Part D)

**Files:**
- Modify: `docs/audit/TECHNICAL_DEBT.md` (update P0-1 and P0-2 status)
- Modify: `docs/audit/MVP_ROADMAP.md` (update Phase 0's status only where this work justifies it)

**Interfaces:** None — this task is verification and reporting, consuming the real results of Tasks 1-3.

- [x] **Step 1: Run the full standard verification sequence and record real output for each**

```bash
gofmt -l .
go vet ./...
go build ./...
TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable REDIS_URL=redis://localhost:6379 go test ./... -count=1
```
Record pass/fail for each command verbatim — do not summarize a failure as a pass, and do not edit any test to force a pass.

- [x] **Step 2: Live-demonstrate the security fix end to end** (not just unit tests) — boot `cmd/server` twice against the local test DB: once with `DATABASE_URL` pointed at the `admin` (superuser) role, confirm it refuses to start with the new, clear error and exits non-zero; once with `DATABASE_URL` pointed at a freshly-created restricted role (reuse the Task 1 pattern, or create one ad hoc with `psql`), confirm it starts cleanly and serves `/health/ready` as `200`. Capture both real log transcripts for the delivery report.

- [x] **Step 3: Live-demonstrate the migration fix end to end** — run `go run ./cmd/migrate -db <isolated-or-fresh-test-db> up` (or reuse the Task 2 test's own isolated-schema mechanism manually) and capture the real count of migration files discovered, migrations applied, and the final table list, matching what Task 2's test already asserts programmatically.

- [x] **Step 4: Update `docs/audit/TECHNICAL_DEBT.md`'s P0-1 and P0-2 entries** with their real, independently-verified status (not "code written" — only mark resolved what Steps 1-3 actually proved), citing the new test names and the live-demonstration evidence from Steps 2-3.

- [x] **Step 5: Update `docs/audit/MVP_ROADMAP.md`'s Phase 0 section** to reflect what shipped, only where Steps 1-4's evidence justifies a status change — leave Phases 1-3 untouched.

- [x] **Step 6: Assemble the delivery report** in the chat response per the user's required 8 sections (implementation summary; files changed; security verification evidence; migration verification evidence; exact test commands and real results; remaining issues — including the stale `tests/integration/db_test.go` build-tag incompatibility and the `platform/tenant` org_unit/branch non-finding from Task 2 — anything requiring an architectural decision; the updated technical debt register; final `git status`).

- [x] **Step 7: Run a final `git status` and confirm every change across all four tasks is present and uncommitted** — nothing staged, nothing committed, nothing pushed. This is the final state the operator reviews before deciding whether to commit it themselves.

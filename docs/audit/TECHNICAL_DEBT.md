# Awo Framework — Technical Debt Register

Severity follows the audit's classification: **P0** (critical, prevents safe MVP operation), **P1** (must fix before MVP release), **P2** (important, can follow MVP), **P3** (future enhancement). Every item below was verified against source and, where noted, against live command/test/query output — none are inferred from documentation alone.

---

## P0 — Critical, prevents safe MVP operation

### P0-1. No operational safeguard against RLS-bypassing database roles
**Status: RESOLVED in Phase 0 (2026-12-08; ownership half completed 2026-12-14) — verified against live PostgreSQL 18.7, uncommitted pending operator review.**

**Correction (2026-12-14).** The 2026-12-08 entry below claimed this item closed on the strength of an attribute-only check. That was incomplete: this entry's own "Where/What" section names "superuser **or table owner**" as the threat, and `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md` §B.8 says the same — but nothing in the code examined table ownership. A serving role could therefore hold no unsafe attribute, pass the gate, and still own every RLS-protected table, from which one `ALTER TABLE ... DISABLE ROW LEVEL SECURITY` removes tenant isolation entirely. The earlier note that "all 14 RLS-enabled tables are owned by `admin` *and* carry `relforcerowsecurity = true`, so table ownership is not an independent bypass vector" was the specific error: `FORCE ROW LEVEL SECURITY` binds an owner's *ordinary queries*, not its DDL. The gate now covers both halves.
- `bootstrap.validateServingRole` (`bootstrap/bootstrap.go`) runs immediately after `initPostgres` in `bootstrap.Run` and fails closed — closing the pool and returning a wrapped error listing **every** problem found, not just the first. It checks two independent classes:
  1. **Role attributes** — `pg_roles` filtered by `pg_has_role(current_user, r.oid, 'MEMBER')` for `rolsuper`/`rolbypassrls`/`rolcreaterole`.
  2. **Ownership of RLS-protected tables** — `pg_class` filtered by `relrowsecurity` and `pg_has_role(current_user, c.relowner, 'MEMBER')`, in every non-system schema. Tables are identified from the catalog, never a hardcoded name list, so any table a future migration adds is covered automatically. Ownership by a *separate* migration role is deliberately not flagged: the predicate asks only whether this connection could act as the owner, so the prescribed two-role setup passes.
- Both classes are evaluated for the connecting role **and** for every role it could `SET ROLE` to, and the error distinguishes the two ("the connecting role \"x\" has ..." vs "the connecting role can SET ROLE to \"y\", which ...") so the remediation differs correctly.
- Regression tests: `bootstrap/role_safety_pg_test.go`, **13 tests, all PASS** against live PostgreSQL 18.7 — rejects superuser, rejects `BYPASSRLS`, rejects `BYPASSRLS` reachable only via role *membership* (with `NOINHERIT` on both role and grant), rejects `CREATEROLE`, accepts a restricted role, denies cross-tenant read+write, returns zero rows when no tenant context is set, holds pool-wide across concurrent connections, and (added 2026-12-14) **rejects a restricted role that owns an RLS-protected table**, **rejects a restricted role that can `SET ROLE` to such a table's owner**, **accepts the restricted serving role against 14 migration-role-owned RLS tables** (the positive control proving the gate does not reject the configuration it prescribes), and proves against live PostgreSQL that the restricted role cannot **disable RLS, un-force RLS, drop the tenant policy, add a permissive policy, take ownership**, nor **`SET ROLE` to the owner, grant itself membership in the owner role, grant itself `BYPASSRLS` or `SUPERUSER`, or create a privileged role** — with the RLS state re-read from the owner's own connection afterwards to confirm nothing changed.
- Three assertions in the pre-existing tests were **strengthened**, not weakened: they matched the bare substrings `"superuser"`/`"bypassrls"`/`"createrole"`, and `"superuser"` in particular passed against the remediation text's own word `NOSUPERUSER` — i.e. it would have passed even if detection had been broken. They now assert `"has SUPERUSER"`/`"has BYPASSRLS"`/`"has CREATEROLE"`, plus the escalation phrase `"can SET ROLE to"` for the membership case.
- Live end-to-end demonstration: `cmd/server` with `DATABASE_URL` pointed at the `admin` superuser refuses to boot (`exit status 1`) with the actionable error; pointed at a restricted `NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT` role it boots and serves `GET /health/ready` → `200 {"postgres":"ok","redis":"ok","registry":"ok"}`.
- `docs/18-security/SECURITY_MODEL.md:55`'s false guarantee is replaced with a description of the enforced check; `README.md` now documents the two-role (migration vs. serving) setup.
- Independently verified during Phase 0, beyond the plan's assumptions: `pg_has_role(...,'MEMBER')` returns `true` even for a membership granted `WITH SET FALSE, INHERIT FALSE` (where `'SET'` and `'USAGE'` both return `false`) — confirming `'MEMBER'` is strictly conservative and cannot miss a real `SET ROLE` escalation path; all 14 RLS-enabled tables are owned by `admin` *and* carry `relforcerowsecurity = true`, so table ownership is not an independent bypass vector **[RETRACTED 2026-12-14 — this inference was wrong; see the Correction at the top of this entry. `FORCE ROW LEVEL SECURITY` constrains an owner's ordinary queries, not its DDL, so ownership *is* an independent bypass vector and is now checked.]**; `public` contains exactly one `SECURITY DEFINER` function (`current_tenant_id`, which reads only a GUC and no tables), so there is no privileged-function bypass surface; and membership in `pg_read_all_data` is correctly *not* flagged, because it genuinely does not bypass RLS (tested: another tenant's row stayed hidden).
- **Least-privilege grants corrected (2026-12-14).** `README.md`'s grant block had `GRANT ALL PRIVILEGES ON ALL TABLES`, `GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public`, and `ALTER DEFAULT PRIVILEGES` with no `FOR ROLE`. Measured on a fully migrated database, `public` holds **294 functions, only 4 of them Awo's** — the blanket grant covered 290 extension functions (pgcrypto's `crypt`/`decrypt`/`pgp_sym_decrypt` among them), and the default-privileges form would have auto-granted any *future* `SECURITY DEFINER` function to the serving role. Replaced with: `USAGE` (not `CREATE`) on the schema, `SELECT, INSERT, UPDATE, DELETE` only (no `TRUNCATE`, which no RLS policy can constrain), `USAGE, SELECT` on sequences, `EXECUTE` named one-by-one on exactly the four Awo functions, and `ALTER DEFAULT PRIVILEGES FOR ROLE <migration role>` for tables and sequences with **no** default `EXECUTE` on functions. Awo ships exactly one `SECURITY DEFINER` function, `current_tenant_id()`, which reads one GUC and touches no table. The reduced set was verified live: the server boots on it and a tenant-scoped `INSERT`+`SELECT` through `set_tenant_context` succeeds with RLS enforced.
- **Residual limitation:** empirical verification covers PostgreSQL 18.7 only — the one server available in this environment. The `'MEMBER'` portability claim for PostgreSQL 15–17 rests on documented behaviour and static reasoning, not execution. (Corrected 2026-12-14 from "14–17": the ratified support floor is PostgreSQL **15**, per `docs/00-overview/ARCH_OVERVIEW.md`. `'SET'` first exists in PostgreSQL 16, so `'MEMBER'` remains the only portable predicate across the supported range.) See "Remaining issues" in the Phase 0 delivery report.

**Where:** `bootstrap/bootstrap.go`, `cmd/server/main.go`, `cmd/awo/*`, `contrib/pgx/*`; false guarantee at `docs/18-security/SECURITY_MODEL.md:55`.
**What:** Nothing in the serving path checks whether the configured `DATABASE_URL` role is a Postgres superuser or table owner. `FORCE ROW LEVEL SECURITY` cannot override superuser bypass — this is a Postgres-level guarantee, not a bug in Awo's policies.
**Impact (verified live):** Connected as `admin` (the exact role README.md's own Quick Start instructs you to export), successfully read and updated another tenant's row despite RLS policies being present and forced. With no tenant context set at all, a query returned rows from both tenants. Under a correctly restricted, non-superuser role, the identical test showed 0 leaked rows — the policy design itself is proven correct, which makes this purely an operational-safety gap, not a logic bug.
**Recommended resolution:** At connection/startup time, query `pg_roles.rolsuper`/`rolbypassrls` for the configured role and refuse to start (fail closed, with a clear error) if it can bypass RLS. Correct the false claim in `docs/18-security/SECURITY_MODEL.md`. Consider documenting/enforcing two distinct roles — a migration-owner role and a restricted serving role — as the only supported configuration.
**Note:** This exact gap was already identified in `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md §B.8` prior to this audit and remains open — it is a known, not newly discovered, P0.

### P0-2. Six platform modules have no live database schema
**Status: PARTIALLY RESOLVED (corrected 2026-12-08 after independent review). Five modules' migrations are registered and verified. FOUR compiled entities still have no table at all, so the original "RESOLVED" status overstated the outcome and has been downgraded.**

**UPDATE (MVP Hardening Sprint 1, 2026-12-08): all four are now RESOLVED.** Re-verified: 17 compiled entities, 32 migrated tables, **zero** entities without a table.
- `iam_audit_log` — **de-registered**, carrying out ADR-019's own stated consequence ("The Go `audit.LogDefinition` entity registration is removed"), which had never been done. The definition is retained as the documented historical shape; audit reads go through `platform_audit_log`.
- `platform_attachment`, `platform_mail_record`, `platform_notification` — **deferred explicitly** and de-registered. Each was a definition-only package: no service, no hooks, no repository wiring, no migration, and zero references anywhere. The missing piece was never the table — it was the storage driver, the mail transport, the notification dispatcher. Generating a migration would have produced persistent but still non-functional features and invented schemas for unimplemented capabilities. Definitions are kept as the design to start from; each file now documents how to activate it.
- **Structural guard added:** `cmd/awo/entity_persistence_pg_test.go` diffs the real compiled registry against a fully migrated database. It lives in `cmd/awo` because that is the one binary importing both every entity definition and every migration. Registering an entity without persistence now fails immediately, for any future entity, with no hardcoded list.

**Original finding follows.**

**Four live, route-generating entities had no table after a complete migration run.** Measured directly: 21 compiled entities, 32 tables created, and these four with no table:

| Entity | Why |
|---|---|
| `platform_notification` | The only migration creating `platform_notification` belongs to the dormant plural `platform/notifications` package, whose columns are **incompatible** with the live singular entity (it requires `channel NOT NULL`, `template_id`, `data`, `sent_at`, `channel_ref`; the live entity needs `type`, `action_url`, `source`, `context`, none of which exist). Registering it would create a table satisfying neither. |
| `iam_audit_log` | Its migration (`platform/audit/migrations/20260101000020_*`) is a dormant 14-digit file superseded by `platform_audit_log` (ADR-019). |
| `platform_attachment` | `platform/attachment` has no migration at all. |
| `platform_mail_record` | `platform/mail` has no migration at all. |

Each generates API routes, so each returns 500 "relation does not exist" on first use — the exact impact this entry describes. **Operator-ratified scope decision (2026-12-08): the dormant plural `platform/notifications` module stays unregistered.** The active singular `platform_notification` entity's missing schema is a separate, unresolved issue and is NOT closed by that ratification; the same applies to the other three. Recommended resolution: write a migration matching each live entity definition (ideally generator-produced, see P1-1), or de-register entities that are not intended to be live.

**Resolved part — the five modules:**
- Five modules' migrations were renamed from the dead 14-digit timestamp convention to the 3-digit convention `migration.BuildFS` actually reads, each given a `migrations.go` registering a `migration.Source`, and blank-imported into both `cmd/migrate/main.go` and `cmd/awo/migrate.go`: `settings` (priority 21), `flags` (22), `metadata` (23), `registry` (24), `organization` (26).
- Live verification: `migration.All()` now reports **11 registered modules in correct topological order** and `migration.BuildFS()` yields **46 migration files**. A `go run ./cmd/migrate -db <fresh db> up` against a brand-new database completes and reports `version: 40001, dirty: false`.
- Regression tests: `migration/platform_migration_discovery_test.go` (no DB required, runs in every `go test ./...`) asserts every `platform/*/migrations` directory has a `migrations.go`, that every `*.sql` filename matches the convention the loader reads, and that both migrate binaries blank-import it. `cmd/migrate/completeness_pg_test.go` applies the full real migration set to an isolated throwaway database and asserts every expected table exists, re-running is `ErrNoChange`, the final version equals the highest version the registry produces, and a full `Down()`→`Up()` round trip succeeds (proving up/down pairing survived renumbering).
- **Three further defects were found during Phase 0 verification that the original plan did not anticipate, and are fixed:**
  1. `platform/settings` and `platform/metadata` both index with `gin_trgm_ops` but `pg_trgm` was installed nowhere — either migration would have failed outright on apply. `CREATE EXTENSION IF NOT EXISTS pg_trgm;` added to both (deliberately not dropped in either `down.sql`, since one module's rollback must not remove an extension the other still needs).
  2. `platform_custom_field` created its RLS policy against a `tenant_id` column that a later `ALTER TABLE` added — fixed by declaring `tenant_id` inline in `CREATE TABLE`, matching every sibling module.
  3. `platform/organization/path_compute_hook_pg_test.go` read its migration by the old hardcoded 14-digit filename and broke on the rename — updated to the new filename. (Caught only by the full-suite regression run; it is why that run is not optional.)
- **Two deliberate exclusions, unchanged:**
  - `platform/notifications` (plural) stays unregistered. A separate, simpler `platform/notification` (singular) already registers the live `platform.notification` entity that `cmd/server` serves; the plural package declares an entity with the identical `Name`+`Module` and an incompatible column set and is referenced only by the `//go:build integration`-gated `tests/integration/db_test.go`. Registering it would create a table for an entity no live binary registers.
  - `platform/tenant`'s `org_unit`/`branch` migrations stay unregistered and untouched. `platform_organization` is their live successor (stated in its own migration's trailing comment), and a repo-wide search for `org_unit`/`OrgUnit`/`platform_branch` returns zero Go references. The audit's original problem statement counted `platform/tenant` among the six affected modules; direct inspection shows its real migration (`001_platform_tenant.up.sql`) has always applied correctly, so that was a non-finding.

**Where:** `migration/migration.go` (`parseSQLFilename`), `cmd/migrate/main.go`; affected modules: `platform/organization`, `platform/settings`, `platform/flags`, `platform/metadata`, `platform/registry`, and `platform/tenant`'s own `org_unit`/`branch` tables.
**What:** Two independent bugs stack: (1) these six modules' migrations are never blank-imported into `cmd/migrate/main.go` (self-documented in a code comment there), and (2) even if imported, `migration.BuildFS`'s filename parser only accepts a 3-digit `NNN_` prefix — these six modules' files use a stale 14-digit timestamp prefix and would be silently skipped regardless.
**Impact (verified live):** Querying a freshly, fully migrated test database directly (`\dt`) confirms these tables genuinely do not exist. Yet the corresponding entities ARE registered via `def.Register()` and live in `cmd/server/main.go`'s module list — so their generated API routes exist and will 500 with "relation does not exist" on first use, with no warning at boot or registration time.
**Recommended resolution:** Rename the six modules' migration files to the 3-digit convention, add the missing blank imports, re-run migrations against a clean database, and add a CI check that asserts every `platform/*/migrations/*.sql` file is both imported and actually applied (table exists) after a clean-DB migration run.

### P0-2a. Approved active migration scope, and the notifications decision (ratified 2026-12-14)

**Status: DECIDED AND DOCUMENTED.** This entry exists so the active migration scope is stated once, with evidence, instead of being re-litigated from a module count.

**The approved active migration scope is 12 sources:** `bootstrap` (0), `outbox` (5), `tenant` (10), `iam` (20), `settings` (21), `flags` (22), `metadata` (23), `registry` (24), `audit` (25), `organization` (26), `expense` (40), `backfill` (50). The original audit's "six affected modules" figure is **not** the target: two of those six are not active modules at all (`platform/tenant`'s retired `org_unit`/`branch`, and `platform/notifications`), and one source the audit never mentioned (`backfill`) is now required. Matching a count would mean registering schema the framework does not use.

**Which notification entity is authoritative: neither is live today; the singular package is the design of record.** Measured against the real compiled registry (the exact import set `cmd/server/main.go` uses): **17 entities are registered and not one of them is a notification entity.**

| Package | Registers via `def.Register`? | Imported by a live binary? | Verdict |
|---|---|---|---|
| `platform/notification` (singular) | **No** — `Definition` is deliberately left unregistered, documented in the file itself | Yes, `cmd/server/main.go` (so the import registers nothing) | **Design of record.** Deferred explicitly in MVP Hardening Sprint 1: the package is a definition with no service, no hooks, no repository wiring and no migration. The missing piece is the in-app notification implementation, not the table — its only action, `mark_read`, is a stub returning an empty result. |
| `platform/notifications` (plural) | **Yes** — `module.go`'s `init()` registers both `NotificationDef` and `TemplateDef` | **No live binary.** Sole importer is `tests/integration/db_test.go` | **Historical.** Its migration is the older design's schema. |

**Active consumers of the excluded module: none.** Its only importer, `tests/integration/db_test.go`, is behind `//go:build integration` (so excluded from `go test ./...`) **and does not compile** — `go vet -tags=integration ./tests/integration/` fails with `result.Schema.CasbinPolicies undefined`. It has been dead long enough to break against the compiler.

**Does any registered entity depend on its schema? No.** None of the 17 registered entities is a notification entity, and no non-test Go file references `platform_notification` except the two definition packages themselves and a name in `cmd/awo/cmds_dbschema.go`'s exclusion list.

**Why its migration is incompatible with the authoritative entity.** The plural migration creates `platform_notification` with `channel` (NOT NULL, CHECK-constrained), `template_id`, `data`, `sent_at`, `failed_at`, `error_message`, `channel_ref`, plus a second table `platform_notification_template`. The singular entity's fields are `recipient_id`, `title`, `body`, `read_at`, **`type`, `action_url`, `source`, `context`** — the last four exist nowhere in that migration, and the migration's `channel NOT NULL` has no counterpart in the entity. Registering it would create a table satisfying neither: the design-of-record entity would get a table missing four of its columns, converting "relation does not exist" into "column does not exist" while also creating a table for a second entity (`platform_notification_template`) that nothing registers. (The template table being global/RLS-free is deliberate and documented in the migration — that part is not a defect.)

**Retired, historical, or intended for future use?** The plural **package** is historical and superseded; its **migration files** are retained as the older design's record, not scheduled for application. The singular package is the intended future work. Activation path, unchanged from the singular package's own doc comment: implement the module, generate the migration from the definition, register the entity, and add it to both migrate binaries' blank-import lists. Until then it stays out of the active scope, and `cmd/awo/entity_persistence_pg_test.go` fails the build if the entity is re-registered without a table.

---

### P0-3. Two tenant-isolation defects in the migrations Phase 0 activated
**Status: FOUND AND RESOLVED during Phase 0 verification (2026-12-08) — not in the original audit or the Phase 0 plan. Verified against live PostgreSQL 18.7 with a real restricted `NOSUPERUSER NOBYPASSRLS` role, uncommitted pending operator review.**

Both defects sat in migrations that had never been applied anywhere, so neither was ever exploitable in a running system — but P0-2's fix is precisely what *activates* these two tables for the first time, so landing P0-2 without these fixes would have introduced both defects into every future database.

**(a) `platform_setting` — cross-tenant write path into shared configuration.**
**Where:** `platform/settings/migrations/001_platform_setting.up.sql`.
**What:** The table had a single policy, `USING (scope = 'system' OR scope_ref = current_tenant_id()::text OR scope_ref = '')`. Because a permissive policy's `USING` expression also serves as its `WITH CHECK` when no `WITH CHECK` is given, that granted every tenant *write* access to every `system`-scope row and to any row with a blank `scope_ref`.
**Impact (verified live):** As a restricted role with Tenant A's context set, `UPDATE platform_setting SET value=... WHERE scope='system'` reported `UPDATE 1`, and `INSERT`s with `scope='system'` or `scope_ref=''` both succeeded — each producing a row every other tenant then reads. Since `platform_setting` drives naming-series prefixes, tax rates and working hours, one tenant could alter another tenant's behaviour. Cross-tenant *reads* of another tenant's private rows were correctly denied throughout, so this was specifically a write/escalation hole, not a visibility one.
**Resolution:** Split into two policies that implement what the file's own comment always claimed ("read-only via seeded data"): `tenant_read` (`FOR SELECT USING (scope = 'system' OR scope_ref = current_tenant_id()::text)`) and `tenant_write` (`FOR ALL`, with both `USING` and `WITH CHECK` requiring `scope <> 'system' AND scope_ref = current_tenant_id()::text`). System-scope rows are seeded by migrations, which run as the privileged migration role. The blank-`scope_ref` clause was dropped entirely — it was the mechanism for planting a globally visible row, and `scope = 'system'` already covers the legitimate case.

**(b) `platform_custom_field` — non-tenant-scoped unique constraint.**
**Where:** `platform/metadata/migrations/001_platform_custom_field.up.sql`.
**What:** `UNIQUE (entity_name, field_name)` omitted `tenant_id`, and `tenant_id` itself was nullable — both departures from the framework's own contract, since `CustomFieldDefinition` declares no `Scope` and therefore defaults to `ScopeTenant` (`def/scope.go`), for which `generator/generator.go` emits `tenant_id UUID NOT NULL REFERENCES platform_tenant(id)`. Every sibling module already uses a tenant-scoped unique key (`platform_organization_code_tenant_unique`, `platform_tenant_module_unique`, `platform_org_type_name_tenant_unique`, `platform_flag_tenant_override_uniq`).
**Impact (verified live):** Tenant A defining custom field `cf_x` on `expense` made Tenant B's identical definition fail with `duplicate key value violates unique constraint "platform_custom_field_unique"`. That breaks the core tenant-extensibility feature outright and leaks the existence of another tenant's field definitions through the constraint-violation error.
**Resolution:** `tenant_id uuid NOT NULL REFERENCES platform_tenant (id)` and `UNIQUE (tenant_id, entity_name, field_name)`. Re-verified live: both tenants can now define `cf_x` on `expense`, a within-tenant duplicate is still rejected, and each tenant sees only its own definitions.

**Regression tests:** `cmd/migrate/completeness_pg_test.go` → `TestTenantIsolation_SettingAndCustomField_PG`, 7 subtests (read scope, cross-tenant update denied, system scope read-only, three planting attempts rejected, own-tenant write still allowed, per-tenant uniqueness, within-tenant uniqueness) — all PASS against live PostgreSQL with a real restricted role.

### P0-A. Cross-tenant audit-history disclosure (RESOLVED 2026-12-08)
**Status: RESOLVED — verified with real PostgreSQL and real HTTP requests. Uncommitted pending operator review.**

**Where:** `audit/queryer.go` (`Queryer`, `PoolQueryer.History`, `queryHistory`), `api/handler/history.go` (`HistoryHandler.Handle`, `historyTenantID`), `api/router/router.go:195-203`.

**Root cause:** `platform_audit_log` is a global, RLS-free table by deliberate decision — **ADR-018 (Frozen)** and `docs/12-audit/AUDIT_STORAGE.md` §5 ("Do NOT add RLS policies to platform_audit_log") — and that decision explicitly assigns tenant scoping for reads to the application layer: *"Tenant scoping for reads is applied at the application layer by the audit query handler."* **That mandated application-layer filter was never implemented.** `queryHistory` filtered on `(entity_name, record_id)` only, while its own doc comment claimed "RLS on the connection already restricts results to the current tenant" — RLS that migration 001 line 112 explicitly DISABLEs. `HistoryHandler.Handle` additionally performed no record-ownership check: it validated only that the *entity type* allows auditing. The live route `GET /api/v1/{module}/{resource}/:id/history` was gated solely on entity-type `read` permission.

**Impact (proven, not inferred):** a restricted `NOSUPERUSER NOBYPASSRLS` serving role — exactly the role Phase 0 mandates — retrieved another tenant's `before_data`/`after_data` **full row snapshots** given only a record UUID. The sole barrier was UUID unguessability.

**Fix:** implement the filter ADR-018 already required, rather than enable RLS (which would have silently overturned a Frozen ADR, broken the no-transaction audit write path used by login/logout auditing, and broken `audit_retention_role`). Specifically: `Queryer.History` now takes a mandatory `tenantID`; `queryHistory` adds `tenant_id = $1` and returns `audit.ErrTenantRequired` for `uuid.Nil` rather than widening the query; the handler derives the tenant from the **authenticated session viewer**, not the client-supplied `X-Tenant-ID` header, and refuses (401) when no viewer is present. No database object changed.

**Regression tests:** `audit/queryer_tenant_pg_test.go` (`TestPoolQueryer_History_TenantIsolation_PG`, 6 subtests; `TestAuditRetentionRole_PrivilegesUnchanged_PG`) and `api/handler/history_tenant_security_test.go` (5 HTTP tests + `TestHistoryHandler_CrossTenantDenied_EndToEnd_PG`, 5 subtests, real handler + real `PoolQueryer` + real migration). The tests were confirmed to FAIL against a simulated pre-fix query and PASS after.

**Cross-tenant compliance reads:** ADR-018 anticipates platform-admin queries spanning tenants. `Queryer` deliberately does not serve them and fails closed; such access must arrive as a separate, explicitly-named and separately-authorized method. No caller exists today, so none was added. Platform-admin is tenant-scoped on this route (`TestHistoryHandler_PlatformAdminIsStillTenantScopedHere`).

### P0-B. `awo serve` failed open on authentication and authorization (RESOLVED 2026-12-08)
**Status: RESOLVED — verified by driving the real `startServer` path. Uncommitted pending operator review.**

**Where:** `cmd/awo/serve_impl.go` (permission-loading block and the pre-registration gate), new `cmd/awo/serve_mode.go`.

**Root cause:** any error from `iam.AuthService.LoadRolePermissions` — a missing table, a permission-denied on `iam_role_permissions`, a statement timeout, a transient blip — caused `awo serve` to set `iamAuth = nil` (so `RequireAuth` was never installed), leave `evaluator = nil` (so `api/router` registers every route with **no permission check**, `router.go:203`), skip `TenantResolver`, and inject a **platform-admin** viewer into every request. `bootstrap.validateServingRole` offered no protection because the database role itself was valid. `cmd/server/main.go` already failed closed (`os.Exit(1)`); only this entrypoint degraded — and Phase 0's README directs operators to `awo serve`, while the new restricted serving role makes a permission error on `iam_role_permissions` *more* likely than the old superuser configuration did.

**Fix — fail closed, with an explicit and unreachable-by-accident dev mode:** a security-initialization failure now aborts startup with an actionable error. Insecure operation requires **two** deliberate signals, `AWO_ENV=development` **and** `AWO_DEV_INSECURE_NO_AUTH=true`; either alone is refused; requesting it from a production posture is a **hard startup error** rather than a silent ignore, so a stray flag in a deployment stops the server loudly. An unrecognised boolean value is an error, not a guess. A final gate before `router.Register` re-checks that auth middleware, the RBAC evaluator and the tenant repository are all present, so a future edit cannot quietly reintroduce an open server. The development convenience is preserved, not deleted.

**Regression tests:** `cmd/awo/serve_mode_test.go` (7 tests incl. a full policy matrix) and `cmd/awo/serve_startup_pg_test.go` — which drives the real `startServer`: permission-denied, missing IAM tables, unreachable database, unsafe superuser role, insecure-in-production, insecure-without-declaration (all must refuse to start *and* leave nothing listening on the port), plus the positive secure path and an explicit dev-mode path.

### P1-C. `awo serve` never started the outbox relay or workflow-trigger subscriber (RESOLVED 2026-12-08)
**Status: RESOLVED — verified by real event delivery through the running server. Uncommitted pending operator review.**

**Where:** `cmd/awo/serve_impl.go`.

**Root cause:** the relay was commented out behind `// FIX: outbox relay disabled until events_outbox migration is applied`. That dependency is satisfied — the outbox module registers its migration (priority 5) and both migrate binaries blank-import it. The Temporal client was also dialled and then never used, so no `workflow.WorkflowExecutor` existed and no `WorkflowTriggerSubscriber` was ever subscribed. `awo serve` therefore accumulated outbox rows and never dispatched a workflow trigger, while `cmd/server` did both — and README recommends `awo serve`.

**Fix:** mirror `cmd/server`'s wiring — build `workflow.NoopExecutor` or `workflow.NewTemporalExecutor`, construct exactly one relay, subscribe `NewWorkflowTriggerSubscriber`, and start it on the signal-cancelled context so SIGTERM stops it before `bootstrap.Shutdown` closes the pool.

**Regression tests:** `TestStartServer_SecureStartup_ServesAndRunsRelay_PG` proves, against a running server, that a real outbox row is delivered, that a `workflow.trigger_fired` event reaches the subscriber and is retried rather than delivered while the executor is unavailable (observed error: `outbox.WorkflowTriggerSubscriber: start workflow "test-wf-1": workflow: executor not configured (degraded mode)`), and that SIGTERM shuts down cleanly. Relay delivery, retry, dead-letter, concurrency and per-event tenant behaviour already had 20 PostgreSQL tests in `events/outbox/relay_pg_test.go`; the gap was purely the wiring in this entrypoint.

### P0-E. Audit was disabled by default, and enabling it exposed a bug that broke every audited UPDATE
**Status: RESOLVED in MVP Hardening Sprint 1 (2026-12-08). Uncommitted pending operator review.**

**Two compounding defects.**

1. **Audit recorded nothing on a fresh install.** `platform/audit/migrations/002_audit_support_tables.up.sql` seeds `feature.unified_audit.enabled = 'false'`, documented as "the legacy audit path remains active". ADR-019 had already *deleted* that legacy path — `iam_audit_log` has no table — so "off" meant no audit anywhere, by any component. An independent review proved it: a full cross-tenant create/update/delete sequence produced **zero** rows in `platform_audit_log`. Fixed by `003_enable_unified_audit.up.sql`, which completes ADR-019 Phase 3 for both fresh and existing databases, and by upgrading the disabled-path log from WARN to **ERROR** with text stating that nothing is being recorded and there is no fallback. `TransactionalWriter.IsEnabled` makes the condition observable to health and diagnostic surfaces instead of discoverable only by noticing an empty table.

2. **`TransactionalWriter` JSON-encoded `changed_fields` into a `text[]` column.** `platform_audit_log.changed_fields` is `text[]`; the writer used `marshalNullable` (JSON), producing the literal `["label"]`, which PostgreSQL rejects: `malformed array literal ... "[" must introduce explicitly-specified array dimensions`. Because the audit write joins the mutation's transaction, the failure aborted it and the originating request returned **500 "commit unexpectedly resulted in rollback"**. Every audited UPDATE would have failed. Creates and deletes were unaffected (no changed fields), and the whole thing was invisible while the flag was off. `PostgresWriter` had always used the correct `changedFieldsArray` helper for this column; both writers now encode it identically.

**This is exactly why the sprint instruction "do not enable a feature flag blindly without verifying that the audit pipeline actually works" mattered** — flipping the flag without end-to-end verification would have turned a silent no-op into a visible outage.

**Audit now uses the authenticated tenant.** `AuditRecord.TenantID` comes from the persisted row's `tenant_id`, which the repository sets from the request tenant — now provably the session's tenant via `RequireTenantMatch`.

**Tests:** `api/router/tenant_identity_pg_test.go` → `TestAudit_PG_MutationsAreRecordedWithTheAuthenticatedTenant` (create/update/delete each produce exactly one record, correct tenant, correct before/after snapshots), `TestAudit_PG_RefusedCrossTenantRequestsRecordNoSuccess` (a refused cross-tenant request produces no record at all — a successful-looking one would misattribute an attack as legitimate activity), `TestAudit_PG_HistoryRemainsTenantScoped`. Retention privileges re-verified unchanged by `audit/queryer_tenant_pg_test.go`.

**Mutation paths not yet audited — reported, not fixed:** entity mutations, logins and logouts are audited. `platform_audit_log` itself has `AllowAudit` semantics per entity, so an entity declaring `AllowAudit: false` is deliberately unaudited (`platform_notification` does this for volume reasons, and is now de-registered anyway). Report reads and SDUI reads are not audited, which is consistent with audit being a mutation trail rather than an access log; if read auditing is wanted for compliance it is a separate, explicit capability.

---

## P1 — Must fix before MVP release

### P1-1. Schema is hand-written SQL, not generated from the metadata that is supposed to drive it
**Where:** `generator/generator.go`, `cmd/awo/cmds_schema.go:407-460` (the generator and its CLI command) vs. `examples/expense/migrations/001_create_business_expense.up.sql` (the one real, non-synthetic entity's hand-written schema).
**What:** The generator builds, passes its own synthetic unit tests, and is exposed via `awo generate migrations`, but the only real worked example in the repository does not use it — and its hand-written SQL already diverges from what the generator would produce (missing audit trigger, different constraint names, no soft-delete column). Nothing in CI compares the two.
**Impact:** "Define an entity once and get database persistence and schema management" — the framework's own stated philosophy — is not actually demonstrated anywhere in the repository today. A new adopter following the one real example will hand-write and hand-maintain SQL, same as without the framework.
**Recommended resolution:** Either regenerate `examples/expense`'s migration from the real generator and keep them in sync via a CI diff check, or scope back the "define once" messaging in README/DEMO.md to explicitly exclude persistence until this is proven.

### P1-2. Silent RBAC-off footgun in the reusable router API
**Status: RESOLVED in MVP Hardening Sprint 1 (2026-12-08). Uncommitted pending operator review.**
`router.Register` now returns an error and enforces `RegisterOptions.Validate()`: `IAM`, `Tenants` and `Authz` are all required, and the error names every missing one at once. Running without them requires setting `InsecureDisableSecurity` explicitly — serving entrypoints pass it only from their own two-signal development mode, so it is unreachable from a production configuration. Previously a nil `Authz` silently registered all six CRUD routes per entity with no permission check and a nil `IAM` silently dropped authentication, with no startup error. Authentication and authorization are now distinct requirements: supplying one does not satisfy the other. Public routes (health, metrics, OpenAPI) are mounted by entrypoints *above* the `/api/v1` group — that separation is the declaration. Tests: `api/router/security_contract_test.go` (5 suites), plus `TestRegister_ReturnsErrorAndMountsNothingOnInvalidOptions` proving a refused Register mounts nothing.

**Original finding follows.**

**Where:** `api/router/router.go:51` (`RegisterOptions.Authz`).
**What:** If a downstream application constructs `RegisterOptions{}` without setting `Authz`, RBAC is silently disabled entirely — the only safeguard is a code comment ("Authz nil = RBAC disabled (dev/test)"). The shipped `cmd/server` binary itself always wires a real evaluator correctly, so this is not a shipped vulnerability in this repo's own binary — but it is a real risk in the framework's intended consumption model (an application built as a library consumer of Awo).
**Impact:** A one-line omission in a consuming application's wiring code is a silent, total, undetectable authorization bypass.
**Recommended resolution:** Make `Authz` a required constructor parameter, or have `Register()` fail loudly (panic or return an error) when it is nil in anything other than an explicitly-named test/dev mode.

### P1-3. Relation and polymorphic-link fields render as plain text in generated UI
**Where:** `sdui/generator/generator.go:1358-1404` (`fieldTypeToNodeKind`).
**What:** `link_list` and `dynamic_link` field types have no case in the mapping and fall through to `default: NodeText`, even though the data-fetching side (`DataSource`/`FieldLookups`) is correctly wired for them.
**Impact:** A real ERP entity with a one-to-many relation or polymorphic link renders a plain text input instead of a relation picker in the generated form — a functional UI bug, not cosmetic.
**Recommended resolution:** Add explicit `NodeKind` cases for `link_list` and `dynamic_link` (and `naming_series`, lower priority) consistent with the existing `link` handling.

### P1-4. No real end-to-end test exists despite a directory named for it
**Where:** `tests/e2e/api_test.go`.
**What:** The file is explicitly stub-based: hand-written inline Fiber handlers backed by `testing/fakestore`, with a stale header comment claiming the real pgx driver "requires v1.1" and doesn't exist yet — it demonstrably does exist and is tested elsewhere. No test anywhere in the repository sends a real HTTP request through the actual router → middleware → handler → service → Postgres chain and asserts on the persisted result.
**Impact:** False confidence from the directory name; a regression in route wiring, middleware ordering, or request/response serialization that doesn't surface in service-layer unit tests could ship undetected.
**Recommended resolution:** Point the existing harness at the real pgx-backed handler stack now that it exists, or write one new real HTTP→DB test; don't add a third test location.

### P1-5. Four table families carry a tenant_id column with no RLS — two are dead tables, one was a P0
**Status: CORRECTED 2026-12-08 after independent review. The original entry asserted "None is a bug." That assertion was wrong and has been removed.** Each family was re-examined against the implementation rather than against its migration's comments, which is what the review required and what the original entry failed to do.

**Where:** `events_outbox` (`events/outbox/migrations`), `casbin_rule` (`platform/iam/migrations/007_casbin_policy.up.sql`), `awo_naming_series` (`migration/bootstrap/002_utilities.up.sql`), `platform_audit_log` + its partitions (`platform/audit/migrations/001_platform_audit_log.up.sql`).

**Found:** Phase 0 verification, by `assertEveryTenantScopedTableHasRLS` in `cmd/migrate/completeness_pg_test.go` — a non-circular check that flags any table carrying a `tenant_id` column on which RLS was never enabled.

**Per-family findings after re-examination:**

| Family | Verdict | Evidence |
|---|---|---|
| `platform_audit_log` | **Was a real P0** — see P0-A below. Fixed. | ADR-018 assigns tenant scoping for reads to the application layer; that filter was never implemented. Cross-tenant disclosure proven with a restricted role. |
| `events_outbox` | **Conditionally safe** | Not a registered entity, so no CRUD or report route reaches it. `TenantID` is set server-side only (`runtime/pipeline.go:207,351`, `runtime_action_context.go:205,259`), never from client input. The relay reads cross-tenant by necessity, then calls `set_tenant_context` per event (`relay.go:490-501`), which also validates the tenant exists and is ACTIVE. **Condition:** `DomainEvent.TenantID` must always be derived from authenticated server-side state. True at all current call sites; not guarded by a test. |
| `casbin_rule` | **Dead table** | No Go code reads or writes it. The live policy source is `iam_role_permissions` via `iam.AuthService.LoadRolePermissions` (`platform/iam/service.go:706`); row count on a fresh database is 0. The original justification — "the Casbin adapter filters by `tenant_id` at query time" — **described an adapter that does not exist.** Exposure is zero because the table holds nothing, not because a mechanism protects it. |
| `awo_naming_series` | **Dead table** | `next_naming_series()` has no Go caller. Live allocation is Redis-backed: `naming/service.go:88` builds `naming:counter:{tenantID}:...`, so the tenant is part of the key and cross-tenant collision is impossible. The original justification — "the naming package writes counters from a platform-level connection" — **also described code that does not exist.** |

**Lesson recorded deliberately:** two of the four exemptions were justified by citing mechanisms that had never been built. Both justifications were copied from migration comments. Migration comments are not evidence of enforcement.

**Recommended resolution:** (1) delete or formally retire `casbin_rule` and `awo_naming_series` rather than leaving tables whose only defence is that nothing uses them — tracked with P2-3's dead-migration cleanup; (2) for `events_outbox`, add a test pinning that an event's `TenantID` cannot originate from request input; (3) consider an RLS policy plus a dedicated relay role, replacing "RLS off" with "RLS on, named exemption". The exemption list in `assertEveryTenantScopedTableHasRLS` has been updated to state these verdicts, so removing an entry is the natural way to re-open each decision.

### P1-7 / P0-D. Cross-tenant authorization bypass via the X-Tenant-ID header
**Status: RESOLVED in MVP Hardening Sprint 1 (2026-12-08). Confirmed exploitable first, then fixed centrally and pinned by real-HTTP + real-PostgreSQL regression tests. Uncommitted pending operator review.**

**Severity was P0, not P1.** The independent review confirmed it empirically: a user belonging only to tenant A, holding an ordinary `role:tenant.admin` (not platform-admin), set `X-Tenant-ID: <tenant B>` and performed LIST, GET, POST, PATCH and DELETE against tenant B — verified in the database rows, including tenant B's confidential record being **deleted**. No audit trail was produced, because audit was flag-disabled at the time (see the audit entry below).

**Root cause.** Two tenant identities reached every handler and nothing compared them:
- `auth.ViewerContext.TenantID()` — set by `AuthService.Login`, which establishes tenant context from the login request, looks the user up *under that tenant's RLS* and verifies their password. Passing login **proves membership**. A client cannot choose it.
- `tenant.TenantContext.TenantID` — set by `TenantResolver` from the client-supplied `X-Tenant-ID` header or subdomain, verified only to exist and be ACTIVE.

The entire data path (`contrib/pgx/repo.go:316, 769, 857`) used the **header** value for both `tenant_id` column values and the `set_tenant_context` RLS GUC. Authorization was evaluated against A's roles while PostgreSQL faithfully enforced the attacker's chosen tenant. `repo.go` stated the false premise outright, calling `TenantContext` "the same authenticated context source" — corrected in the same change.

**Fix.** One central middleware, `api/middleware.RequireTenantMatch`, mounted in the shared `/api/v1` chain after both `TenantResolver` and `RequireAuth` (that order is forced: `AuthService.recoverSessionFromDB` reads the RLS-protected `iam_session` table and needs a tenant context to already exist, so `TenantResolver` cannot move after auth). It refuses any request whose resolved tenant differs from the authenticated session's (403, logged with both ids and a non-disclosing body), and re-asserts the session's tenant as the effective one so the invariant holds by construction. A per-handler fix was explicitly rejected: 106 generated routes plus SDUI, reports and link resolution, and any future route would have to remember.

**Platform admins are not exempt** — a role assigned in ordinary IAM data must not be a tenant-identity escape hatch. Cross-tenant administrative access needs an explicit, separately authorized tenant-switching mechanism backed by verified membership; Awo has no membership model today (`iam_user` is one row *per tenant*, `iam_user_role` is tenant-scoped, a session carries exactly one tenant), so none is inferred from a header.

**Regression tests:** `api/router/tenant_identity_pg_test.go` — 6 suites through the real router against real PostgreSQL with RLS enforced under `awo_app`, asserting **database contents** after every attempt (a 403 that still wrote would fail). Proven meaningful: with the middleware disabled, all six cross-tenant subtests fail with the original exploit evidence (`TENANT-B-CONFIDENTIAL` leaked, row `HACKED-BY-TENANT-A`, row deleted, row planted).

**Historical detail — the original P1-7 entry follows.**
**Status: (superseded) OPEN — found 2026-12-08 during P0-A remediation. NOT fixed: the fix touches the shared middleware chain for every route and is a separate authorized decision. Reported here because it is the broader form of the defect P0-A closed locally.**

**Where:** `api/middleware/tenant.go` (`TenantResolver`, `resolveTenantID:94-96`), `api/middleware/auth.go` (`RequireAuth:54-110`), `contrib/pgx/repo.go:769` (`WithTx` reads `tenant.TryFromContext`), `platform/iam/service.go:461` (`ValidateToken` takes no tenant argument).

**What:** two tenant identities reach a handler and nothing compares them. `auth.ViewerContext.TenantID()` comes from the server-side session `RequireAuth` validated — a caller cannot choose it. `tenant.TenantContext.TenantID` comes from `TenantResolver`, which reads the client-supplied `X-Tenant-ID` header; it is verified to exist and be ACTIVE, but **not** verified to be the tenant the caller authenticated to. A repository-wide search for a reconciliation check (`viewer.TenantID()` compared against `tc.TenantID`) returns nothing. The repository then establishes the RLS context from the **header-derived** value.

**Impact:** on the face of the code, a user authenticated to tenant A who sends `X-Tenant-ID: <tenant B>` would have RLS set to B while authorization is evaluated against A's roles. Authorization is entity-type-level, so a user with ordinary read permission in A could plausibly read B's rows. **This has NOT been empirically confirmed end-to-end** (it needs a live session, seeded users and two tenants) and is reported as a code-level finding pending that confirmation — it is stated here precisely so it is not mistaken for a proven exploit.

**Why P0-A is nonetheless safe:** the audit-history fix deliberately derives its tenant from the authenticated session, and additionally refuses (403) when a resolved tenant context disagrees with it (`api/handler/history.go` `historyTenantID`, pinned by `TestHistoryHandler_HeaderTenantDifferentFromSessionTenantIsRefused`). That fix therefore does not depend on this issue being resolved.

**Recommended resolution:** reconcile once, centrally — have `RequireAuth` (which runs after `TenantResolver`) reject any request whose validated session tenant differs from the resolved tenant context, and make the session tenant authoritative for `set_tenant_context`. Then add an HTTP-level regression test for the mismatch. Confirm the exploit empirically first so the fix is driven by evidence.

### P1-6. Field protections were presentation-only
**Status: RESOLVED in MVP Hardening Sprint 1 (2026-12-08). Uncommitted pending operator review.**

Three distinct problems, fixed within the existing metadata model rather than by adding a parallel field-permission system:

1. **`ReadOnly` is now enforced server-side.** It meant only "render read-only in SDUI edit views"; any direct HTTP caller could write the field. It now means "cannot be set through the API", enforced by `runtime.rejectReadOnlyWrites` in the **pipeline** — not a handler — so generated CRUD, batch and action paths are all covered. Policy is **reject with 422 naming the field**, following the existing `ImmutableFields` precedent, rather than silently dropping the value: silent stripping is how `ReadOnly` came to look enforced while doing nothing. Framework writes (defaults, naming series, hooks, actions) are unaffected because the check inspects the caller's input.
2. **`Sensitive` is now actually withheld from API responses.** `def.FieldDef.Sensitive` documented itself as excluding the field from "standard API" responses, and `platform/iam/migrations/001_iam_user.up.sql` claimed `password_hash` was "Hidden from API responses (Sensitive=true)". **Neither was true** — `Sensitive` was honoured by the audit sanitizer and the OpenAPI generator, but `recordToMap` copied `rec.Data` wholesale into every response. The compiled schema had carried `SensitiveFields` all along and nothing consumed it on the response path. Stripping now happens in `EntityHandler.recordToResponse`, the single serialization point shared by List/Get/Create/Update.
3. **`Hidden` is documented as presentation-only.** It is deliberately *not* repurposed as a security control — a server-driven UI makes "hidden" very easy to mistake for "withheld", and the honest fix is to say so and point at `Sensitive`/`ReadOnly`/`Immutable`, each of which is enforced. `def/field.go` now states what `Hidden` does *not* do.

New compiled-schema field: `EntitySchema.ReadOnlyFields`.

**Tests:** `api/router/field_permissions_pg_test.go` — 5 suites that deliberately **bypass the generated UI** and submit protected fields directly over HTTP, asserting database state: `ReadOnly` rejected on create and update with the stored value intact, `Sensitive` absent from every response shape (list/get/create/update) while genuinely persisted, `Immutable` still 422, `Hidden` pinned as presentation-only, and a client-supplied `tenant_id` unable to place a row in another tenant.

**Original finding follows.**

**Where:** `def/field.go` (`Hidden`, `ReadOnly`, `HiddenOn`), consumed by `sdui/generator`.
**Found:** 2026-12-08, during the Frappe capability assessment (`docs/audit/FRAPPE_CAPABILITY_ASSESSMENT.md` §5.3). **Documented, not fixed — outside Phase 0's scope, and it does not block Phase 0.**
**What:** `Hidden` "removes this field from SDUI list and form views while keeping it" available; `ReadOnly` "renders the field as read-only in SDUI edit views". Neither strips the field from an API response nor rejects a write to it. There is no field-level capability mechanism anywhere in `def`.
**Impact:** In a server-driven UI framework it is very natural to assume the server decides what the client may see and change. For these two fields that assumption is false. A developer marking a salary, cost-price or bank-detail field `Hidden` would reasonably believe they had protected it; the value is still in the API payload and still writable. This is the same class of defect as P0-3's `platform_setting` finding — a control that reads as enforced but is not — which is why it is filed as P1 rather than a documentation nit.
**Recommended resolution (two parts, the first nearly free):** (1) Re-document `Hidden`/`ReadOnly` in `def/field.go` as explicitly presentation-only, naming what they do *not* do, so the distinction is unmistakable. (2) Add real field-level enforcement — a `FieldDef.ReadCapability`/`WriteCapability` pair using the same capability identifiers as `PermissionSet`, enforced once in the response-serialization and mutation paths (not per route), with the SDUI generator deriving its rendering from the same metadata. Part (1) should not wait for part (2).

---

## P2 — Important, can follow MVP

### P2-1. A fully built, tested abstraction with zero production callers
**Where:** `module/registry.go` (241 lines, Kahn's-algorithm dependency resolver with version constraints).
**What:** No callers exist outside the `module` package itself (confirmed via repo-wide search). Actual module loading in `cmd/server/main.go` is a hand-ordered blank-import list.
**Impact:** Misleading to a new contributor who assumes this is how modules are actually wired; dead weight to maintain.
**Recommended resolution:** Either wire `cmd/server`'s module loading through it, or remove/clearly flag it as unused/experimental.

### P2-2. Declared observability (tracing) that is never instrumented
**Where:** `observability/tracing`, `observability/logging`, `observability/events` packages; OTel SDK + OTLP exporters in `go.mod`.
**What:** No span is created anywhere on a request or entity-operation path (confirmed via repo-wide search for `otel.*`/`StartSpan` outside the tracing package itself). Only `observability/metrics` and `observability/health` are actually wired into `cmd/server/main.go`.
**Impact:** Documentation (tech-stack table in `docs/00-overview/ARCH_OVERVIEW.md`) overstates observability maturity; debugging production issues without tracing will be harder than the docs imply.
**Recommended resolution:** Either instrument the request/entity-operation path with real spans, or remove the unused dependencies and correct the documentation.

### P2-3. Three dead/duplicate migration file trees
**Where:** top-level `migrations/` (never referenced by any Go code), `db/migrations/000452_platform_audit_log.*.sql` (stale duplicate of the live `platform/audit/migrations/001_*.sql`), and two further orphaned historical schema files embedded via `//go:embed` inside `platform/audit/migrations/` alongside the live ones.
**Impact:** Confuses future contributors about which schema is authoritative; bloats the embedded binary with inert SQL.
**Recommended resolution:** Delete all three; keep only the live, referenced migration files.

### P2-4. Case-duplicated SDUI documentation directories
**Where:** `docs/10-SDUI/` (45 files, vision/roadmap-scoped, materially overstates current implementation) vs `docs/10-sdui/` (6 files, smaller and more code-accurate).
**Impact:** Fragile on case-insensitive filesystems; confusing for anyone trying to find the authoritative spec; risks overestimating SDUI maturity if the capitalized directory is read without the "vision, not current state" framing.
**Recommended resolution:** Consolidate into one directory; explicitly label roadmap/vision content as such versus current-state documentation.

### P2-5. Structural/wiring packages with zero test coverage
**Where:** `api/router`, `sdui/renderer`, `sdui/dashboard`, `sdui/sduictx`, `platform/registry` (one of the seven documented core platform modules).
**Impact:** These are route-table-assembly and module-registration surfaces, not peripheral code — a regression here wouldn't be caught by the otherwise strong test suite one layer down.
**Recommended resolution:** Add smoke-level tests: route table assembly from a compiled schema (`api/router`), module registration round-trip (`platform/registry`).

### P2-6. No example entity demonstrates the entity→workflow trigger path
**Where:** `examples/expense/definition.go` declares no `WorkflowTrigger`.
**Impact:** The one real reference application a new developer would copy never shows this declarative integration point, even though it's well-engineered and tested internally.
**Recommended resolution:** Add a `WorkflowTrigger` to the expense example (or a new minimal example) and a corresponding test.

### P2-7. Overlapping, confusable naming between related-but-distinct packages
**Where:** `audit/` (generic primitive) vs `platform/audit/` (the module); `module/` (unused dependency resolver) vs `platform/registry` (module-introspection entity, different concept).
**Impact:** Slows down new contributors trying to find "the" audit or registry logic; not a functional bug.
**Recommended resolution:** Consider renaming `audit/` → something like `auditkit/`, and clarify in a top-level doc which "registry" is which.

### P2-8. Inconsistent tenant-resolution convention between login and all other routes
**Where:** `/api/v1/auth/login` requires `tenant_id` in the JSON body; every other route resolves tenant via `X-Tenant-ID` header/subdomain (`api/middleware/tenant.go`).
**Impact:** Two different conventions in the same API is a developer-experience/consistency issue, not a security hole (verified: both paths fail closed on missing/invalid tenant).
**Recommended resolution:** Standardize on one tenant-resolution mechanism across all routes including login.

### P2-9. `CREATE EXTENSION` in migrations is `search_path`-dependent, which poisons the isolated-schema test pattern
**Where:** `migration/bootstrap/001_extensions.up.sql` (`uuid-ossp`, `pgcrypto`, `btree_gist`), and now `platform/settings`/`platform/metadata`'s `pg_trgm`.
**Found:** Phase 0 verification (2026-12-08). The newly-registered `pg_trgm` dependency is what exposed it.
**What:** `CREATE EXTENSION IF NOT EXISTS x` installs into the *head of `search_path`*, and extensions are database-global objects living in exactly one schema. Under the `search_path=test_<uuid>,public` isolated-schema pattern `testutil/db` uses, the extension is installed *inside the ephemeral test schema*. Observed on the live test database: all four extensions were found installed in a leftover `test_migrate_<uuid>` schema rather than `public`. Once that happens, a later run's `IF NOT EXISTS` sees the extension as already present and silently skips it, leaving its operator classes unreachable from the new schema's `search_path` — producing `operator class "gin_trgm_ops" does not exist for access method "gin"` on a migration that is itself perfectly correct. Separately, `001_extensions.down.sql`'s `DROP EXTENSION` drops extensions database-wide, so a down→up round trip inside an "isolated" schema reaches outside it.
**Impact:** Confusing, non-local migration failures whose cause is in a *different* test's residue. It cost real time to diagnose in Phase 0.
**Resolution so far:** The live test database was repaired non-destructively with `ALTER EXTENSION <name> SET SCHEMA public` for all four extensions (relocation, not drop/recreate — no dependent object was touched). `cmd/migrate/completeness_pg_test.go` was changed to provision a throwaway *database* rather than a schema, which is both hermetic and faithful to production, where migrations run against `public` with no `search_path` games.
**Remaining, deliberately not done in Phase 0:** `migration/bootstrap/001_extensions.up.sql` is unchanged, because it has already been applied in every existing environment and Phase 0's constraints forbid retroactively editing applied migrations. It is therefore still possible for a *fresh* database migrated under a non-`public` `search_path` to install extensions into the wrong schema. Recommended fix when this is next opened: add `WITH SCHEMA public` to each `CREATE EXTENSION` (a no-op wherever it has already applied, since extensions are already in `public` there), and consider dropping the `DROP EXTENSION` statements from `001_extensions.down.sql` entirely — rolling back a shared, database-global extension is almost never what a caller wants.

---

## P3 — Future enhancement

### P3-1. No typed struct codegen for entity records
**Where:** `driver/repository.go:18-19` (self-documented as "a future phase").
**What:** All entity records are `*def.EntityRecord` (a `map[string]any`-backed type) rather than generated typed Go structs.
**Impact:** Workable today, but loses compile-time field-name safety for module authors; a larger ergonomics investment, correctly deferred.

### P3-2. Single SDUI renderer implementation
**Where:** `sdui/renderer` interface, `sdui/amis.DefaultRenderer` as the only implementation.
**Impact:** The claimed "swap renderers without touching the engine" benefit is architecturally plausible but empirically unproven — fine to leave until a second renderer is actually needed.

### P3-3. `naming_series` field type also falls through to plain-text rendering in SDUI
**Where:** `sdui/generator/generator.go:1358-1404`, same mapping as P1-3.
**Impact:** Lower severity than the P1 relation-field issue since naming-series fields are typically read-only/auto-generated, but worth closing alongside P1-3.

### P3-4. `api/showcase` registered unauthenticated on the production server binary
**Where:** `cmd/server/main.go:348-350` — comment says "expose only in non-production," with no actual environment gate in code.
**Impact:** Low in isolation (demo/showcase surface), but a documentation-only guard is the same class of problem as the P0 RLS gap at smaller scale — worth closing as part of a general "doc warnings aren't enforcement" sweep.

### P3-5. Real Temporal-cluster dispatch unverified in this environment
**Where:** `workflow/executor.go` (`TemporalExecutor`).
**What:** No Temporal server was available to this audit; only the dispatch call and degraded-mode (no-Temporal) paths were verified against real code and tests.
**Impact:** Not a known defect — flagged as an audit scope limitation to close with a real Temporal integration test when infrastructure allows, not a confirmed problem.

### P3-6. SDUI golden-file tests may not cover the FieldTypeLink display-label regression class
**Where:** `sdui/engine/golden_test.go`, `sdui/engine/fuzz_test.go`.
**What:** Real and substantial golden/fuzz coverage exists, but it is likely scoped to engine-resolved shape rather than downstream data-resolution correctness — unconfirmed either way whether it would have caught the class of bug fixed in commit `0d06b49` ("Resolve FieldTypeLink ids to real display labels end-to-end").
**Impact:** Possible blind spot for a bug class that has shipped before; add a targeted golden case rather than assuming coverage.

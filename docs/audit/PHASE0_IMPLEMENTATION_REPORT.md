# Phase 0 Implementation Report — PostgreSQL RLS Role Safety + Platform Migration Completeness

**Executed:** 2026-12-14
**Branch:** `main` — **baseline commit:** `3e0745c` ("MVP Sprints 2 and 3: SDUI completeness and generator-authoritative schema")
**Environment:** PostgreSQL 18.7 (aarch64-unknown-linux-android), Redis 6379, Go 1.27.5
**Git state:** **nothing committed, nothing pushed, no history rewritten.** All changes are uncommitted in the working tree for operator review.

---

## 1. Executive summary

Phase 0 was **already largely implemented in the working tree** when this session began, by prior sessions recorded in `TECHNICAL_DEBT.md`. This session's job was therefore verification first, implementation second. Verification found the migration half (P0-2) genuinely complete and the role-safety half (P0-1) **incomplete in a way the register itself had papered over**.

Three substantive outcomes:

1. **The serving-role gate was missing its table-ownership half.** `validateServingRole` checked role *attributes* (`rolsuper`, `rolbypassrls`, `rolcreaterole`) and nothing else. P0-1's own problem statement names "superuser **or table owner**" as the threat, and `TECHNICAL_FINDINGS §B.8` says the same — yet a serving role could hold no unsafe attribute, pass the gate, own every RLS-protected table, and remove tenant isolation with one `ALTER TABLE`. The register had explicitly reasoned this away ("so table ownership is not an independent bypass vector"), on the false premise that `FORCE ROW LEVEL SECURITY` protects against an owner. It protects an owner's *ordinary queries*; it does not touch its DDL. **Implemented and verified.** That retracted claim is now annotated in place.

2. **The documented grant set was not least-privilege.** `README.md` prescribed `GRANT ALL PRIVILEGES ON ALL TABLES`, `GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public`, and `ALTER DEFAULT PRIVILEGES` with no `FOR ROLE`. Measured: `public` holds **294 functions, 4 of them Awo's**. Replaced with a named least-privilege set, **verified live** by booting the real server on it.

3. **A material limitation nobody had recorded: the migration fix does not reach already-migrated databases.** The five newly registered modules produce versions 21001–26002, below the pre-Phase-0 high-water mark of 40002. golang-migrate applies only versions *above* the stored watermark, so on an existing database `migrate up` reports "up complete" and creates **none** of the five modules' tables. The `awo` dev database in this very environment is in exactly that state right now. Phase 0 is correct for new databases and a silent no-op for existing ones. See §17.

**Status:** P0-1 and P0-2 are both closed, with the §17 caveat attached to P0-2. No Phase 1 work was started.

---

## 2. Initial repository state and baseline results

`git status` at start showed pre-existing uncommitted work from the user's Sprint-3 schema effort, **all of which was preserved untouched**: `dbschema/{build,diff,build_test,diff_test}.go`, `def/{field,types}.go`, `registry/registry.go`, `platform/{flags,metadata,organization}/definition.go`, `cmd/migrate/schema_parity_pg_test.go`, plus untracked `cmd/migrate/populated_migration_pg_test.go` and `registry/int_width_test.go`.

| Baseline check | Result |
|---|---|
| `gofmt -l .` | clean |
| `go vet ./...` | clean |
| `go build ./...` | clean |
| `go test ./... -count=1` | **71 packages ok, 1 FAIL** (`cmd/migrate`, 3 tests) |

**Baseline test-database correctness mattered.** The README's example DSN points at `awo`, the operational dev database. That was not used. A disposable `awo_phase0_test` was created and migrated from clean instead. Against an *unmigrated* database, 13 packages failed; against a properly migrated isolated one, only `cmd/migrate` failed. Redis also had to be started (it was down, on TCP rather than a socket). Neither failure class was a code defect — this is why the brief's warning not to assume the example credentials are safe was load-bearing.

**The 3 baseline failures are pre-existing and out of scope.** `TestPopulatedMigration_{AddNullableField,WidenVarchar,SchemaParityAndCRUDAfterApply}_PG` live in `cmd/migrate/populated_migration_pg_test.go`, which is **untracked** — new, in-progress user work. Confirmed by checking out `3e0745c` into a separate `git worktree` (the user's tree was never disturbed): the file does not exist there, so the tests cannot have regressed. They concern `dbschema` trigger diffing, unrelated to RLS or migration registration. **They fail identically before and after this session's changes.**

---

## 3. Actual root cause of the RLS safety defect

Two distinct root causes, one historical and one found this session.

**Historical (already fixed before this session):** nothing in `bootstrap/`, `cmd/server` or `cmd/awo` inspected the connecting role at all. PostgreSQL superusers and `BYPASSRLS` roles bypass RLS unconditionally, `FORCE ROW LEVEL SECURITY` included — a PostgreSQL guarantee, not an Awo bug. The README's own Quick Start told operators to export a superuser DSN, so the documented happy path produced the unsafe configuration.

**Found this session — the ownership half was never implemented.** The root cause is a specific incorrect inference, recorded verbatim in `TECHNICAL_DEBT.md` P0-1:

> "all 14 RLS-enabled tables are owned by `admin` *and* carry `relforcerowsecurity = true`, so table ownership is not an independent bypass vector"

`FORCE ROW LEVEL SECURITY` does subject a table's owner to its policies **during ordinary queries**, which is exactly what makes ownership look safe. It places no constraint on the owner's DDL. An owner can issue `ALTER TABLE ... DISABLE ROW LEVEL SECURITY`, `ALTER TABLE ... NO FORCE ROW LEVEL SECURITY`, `DROP POLICY`, or `CREATE POLICY ... USING (true)` and then read every tenant's rows. Ownership is a latent one-statement bypass, and the gate did not look at it.

---

## 4. Implemented serving-role validation and its exact guarantees

`bootstrap.validateServingRole` (`bootstrap/bootstrap.go`) runs inside `bootstrap.Run` **immediately after `initPostgres`** — before Redis, before `registry.Build()`, before any route registration. On failure it closes the pool and returns a wrapped error, matching the existing cleanup pattern; the process exits non-zero having never listened. No new configuration field was added: the two-role split is expressed entirely through `DATABASE_URL` per invocation.

It reports **every** problem found, not just the first, split across two helpers:

- `unsafeRoleAttributes` — `pg_roles` where `pg_has_role(current_user, r.oid, 'MEMBER')` and (`rolsuper` ∨ `rolbypassrls` ∨ `rolcreaterole`).
- `unsafeTableOwnership` — `pg_class` where `relkind IN ('r','p')` ∧ `relrowsecurity` ∧ `pg_has_role(current_user, c.relowner, 'MEMBER')`, excluding `information_schema` and `pg_%` schemas.

**Exact guarantees.** The server will not serve traffic if the connecting role, **or any role it could `SET ROLE` to**:

1. is a PostgreSQL `SUPERUSER`;
2. has `BYPASSRLS`;
3. has `CREATEROLE` (least-privilege defense-in-depth — a role that can alter roles can grant itself more);
4. owns any table with RLS enabled, in any non-system schema.

Items 1–4 are each evaluated for the login role itself *and* transitively, and the message distinguishes the two cases (`the connecting role "x" has …` vs `the connecting role can SET ROLE to "y", which …`) because the remediation differs — revoke an attribute versus revoke a membership.

**What it deliberately does not guarantee.** It does not make every table RLS-protected; a table with RLS switched off needs no bypass. Four table families carry `tenant_id` with no RLS by deliberate decision (`events_outbox`, `casbin_rule`, `awo_naming_series`, `platform_audit_log` — the last by ADR-018, Frozen), where application code is the boundary. That is tracked separately as P1-5 and is unchanged by this work.

**Catalog-driven, not name-driven.** RLS-protected tables are discovered via `relrowsecurity`, never a hardcoded list, so any table a future migration adds is covered automatically and a rename cannot slip through.

---

## 5. PostgreSQL role and ownership assumptions

**The supported configuration is two roles:**

| Role | Used by | Owns the schema | Privileges |
|---|---|---|---|
| Migration role (e.g. `admin`) | `cmd/migrate`, `awo migrate` | **Yes** — every application object | DDL; may be superuser or database owner |
| Serving role (e.g. `awo_serve`) | `cmd/server`, `awo serve` | **No** — owns nothing | `SELECT/INSERT/UPDATE/DELETE` + named `EXECUTE` only |

**Legitimate migration-role ownership is explicitly not flagged.** The ownership predicate asks only whether *this connection* could act as the owner. A restricted serving role holding DML grants on migration-role-owned tables returns zero rows and passes. This is asserted as a positive control, not assumed — `TestValidateServingRole_AcceptsServingRoleWhenMigrationRoleOwnsTables` first confirms the migration role really does own RLS tables (14 in the test database) and then requires the gate to accept.

**`'MEMBER'` is used rather than PostgreSQL 16's `'SET'`, deliberately.** `'SET'` would most precisely answer "can this role actually assume that one", but it does not exist before PostgreSQL 16, and this project's **ratified floor is PostgreSQL 15** (`docs/00-overview/ARCH_OVERVIEW.md:77`) — querying `'SET'` would make the gate itself error on a supported server. (The brief described the target as PostgreSQL 16; the repository ratified 15 on 2026-12-08, so the implementation follows the repository. The pre-existing code comment claiming "14+" was also stale and is corrected.)

`'MEMBER'` is a **strict superset** of `'SET'`, verified empirically rather than assumed:

```
GRANT p0_bypass TO p0_login WITH SET FALSE, INHERIT FALSE;
 member | usage | set_priv
--------+-------+----------
 t      | f     | f
```

and behaviourally, from a real session as that role:

```
psql -U p0_login -c "SET ROLE p0_bypass;"
ERROR:  permission denied to set role "p0_bypass"
-- after re-granting WITH SET TRUE:
SET ROLE p0_bypass; SELECT current_user;  →  p0_bypass
```

So `'MEMBER'` cannot miss a real `SET ROLE` escalation path on any supported version. **The documented cost:** it is strictly stricter than necessary and will also reject a deliberately locked-down `WITH SET FALSE` membership that posed no real risk. For a fail-closed startup gate guarding tenant isolation, that is the correct direction to err in; the operator drops the unused membership and starts.

---

## 6. Test cases and actual outcomes

`bootstrap/role_safety_pg_test.go` — **13/13 PASS** against live PostgreSQL 18.7. Skips cleanly when `TEST_DATABASE_URL` is unset. Mapping to the brief's required cases:

| # | Required case | Test | Result |
|---|---|---|---|
| 1 | Direct superuser rejected | `RejectsSuperuserRole` | PASS |
| 2 | Direct `BYPASSRLS` rejected | `RejectsBypassRLSRole` | PASS |
| 3 | Can `SET ROLE` to bypass-capable role rejected | `RejectsRoleThatCanAssumeBypassViaMembership` | PASS |
| 4 | **Owns an RLS-protected table rejected** | `RejectsRoleOwningRLSProtectedTable` | **PASS (new)** |
| 5 | **Can assume a protected table's owner rejected** | `RejectsRoleThatCanAssumeTableOwner` | **PASS (new)** |
| 6 | Properly restricted role accepted | `AcceptsRestrictedRole` + `AcceptsServingRoleWhenMigrationRoleOwnsTables` | PASS (second is new) |
| 7 | Missing tenant context returns no rows | `MissingTenantContextSeesNothing` | PASS |
| 8 | Cross-tenant read/update denied | `CrossTenantAccessDenied` | PASS |
| 9 | **Cannot disable RLS or modify policies** | `RestrictedRoleCannotAlterRLSConfiguration` | **PASS (new)** |
| 10 | **Cannot take ownership** | same test, 5th attack | **PASS (new)** |
| 11 | **Cannot escape ownership separation** | `RestrictedRoleCannotEscapeOwnershipSeparation` | **PASS (new)** |
| — | `CREATEROLE` rejected | `RejectsRoleWithCreaterole` | PASS |
| — | Gate holds across pooled connections | `ConnectionPoolAppliesRoleToAllConnections` | PASS |

**Actual PostgreSQL responses captured for cases 9–11** (logged by the tests, not asserted from documentation):

```
disable RLS               → ERROR: must be owner of table ... (42501)
un-force RLS              → ERROR: must be owner of table ... (42501)
drop the tenant policy    → ERROR: must be owner of relation ... (42501)
add a permissive policy   → ERROR: must be owner of table ... (42501)
take ownership            → ERROR: must be owner of table ... (42501)
SET ROLE to table owner   → ERROR: permission denied to set role "admin" (42501)
grant self owner member.  → ERROR: permission denied to grant role "admin" (42501)
grant self BYPASSRLS      → ERROR: permission denied to alter role (42501)
grant self SUPERUSER      → ERROR: permission denied to alter role (42501)
create privileged role    → ERROR: permission denied to create role (42501)
```

After the attacks, RLS state is re-read **from the owner's own connection** (not the attacker's view) and asserted still `relrowsecurity = true`, `relforcerowsecurity = true`, exactly 1 policy, owner unchanged; then the gate is re-run against the same live pool and must still pass.

**Connection-pool correctness.** `set_tenant_context` sets its GUC with `is_local = true`, so it reverts at transaction end — empirically confirmed. Every tenant-context test therefore runs the context-setting call and its dependent queries inside **one explicit transaction** via the `withTenantContext` helper, never across two `pool.Exec` calls. The concurrency test acquires a distinct connection per goroutine and establishes its own context, so a pass cannot be an artifact of everything landing on one pooled connection.

**Three pre-existing assertions were strengthened, not weakened.** They matched bare substrings `"superuser"`/`"bypassrls"`/`"createrole"`; `"superuser"` in particular matched the remediation text's own word **`NOSUPERUSER`**, so that assertion would have passed even with detection entirely broken. They now assert `"has SUPERUSER"`/`"has BYPASSRLS"`/`"has CREATEROLE"`, plus `"can SET ROLE to"` for the membership case.

---

## 7. Migration discovery defects and corrections

Verified against the repository rather than taken from the plan. The two defects the audit described were **real and already fixed** before this session:

1. **Missing blank imports.** The five active modules are now blank-imported in **both** `cmd/migrate/main.go` and `cmd/awo/migrate.go`, and both lists are identical and cross-referenced.
2. **Unreadable filenames.** `migration.BuildFS`'s parser accepts only a 3-digit `NNN_` prefix. The five modules' files carried a stale 14-digit timestamp prefix and were silently skipped. All are now on the 3-digit convention.

**Renumbering safety re-verified.** Changing a migration's identity is only safe if it was never applied. The 14-digit prefix was never parseable by `BuildFS`, so those files could not have been applied through this pipeline in any environment — the rename changed no previously-applied migration's identity. (The separate, genuine consequence for existing databases is §17.)

**Confirmed NOT a defect:** `platform/tenant`. Its live `001_platform_tenant.up.sql` has always applied correctly; the audit's inclusion of it among "six affected modules" was a non-finding.

**B4 — the custom-field ordering defect was already corrected; verified, no change needed.** `platform/metadata/migrations/001_platform_custom_field.up.sql` now declares `tenant_id uuid NOT NULL REFERENCES platform_tenant (id)` **inline in `CREATE TABLE`**, then enables RLS, then forces RLS, then creates the policy. The original defect — a policy referencing `tenant_id` before a later `ALTER TABLE` added it — is gone, the tenant policy is intact (not removed to make it pass), and the tenant-scoped unique key `(tenant_id, entity_name, field_name)` is in place.

**New this session — three structural gaps the existing tests did not cover** (B7 required them): up/down pairing, up/down version agreement, and duplicate-version detection. All three are now asserted; see §13.

---

## 8. Final active migration inventory

`migration.All()` → **11 registered sources**, topologically ordered; `migration.BuildFS()` → **62 files = 31 up + 31 down**.

| # | Module | Priority | DependsOn | Migrations |
|---|---|---|---|---|
| 1 | bootstrap | 0 | — | 3 |
| 2 | outbox | 5 | bootstrap | 1 |
| 3 | tenant | 10 | bootstrap | 1 |
| 4 | iam | 20 | bootstrap, tenant | 12 |
| 5 | **settings** | 21 | bootstrap | 1 |
| 6 | **flags** | 22 | bootstrap, tenant | 2 |
| 7 | **metadata** | 23 | bootstrap, tenant | 2 |
| 8 | **registry** | 24 | bootstrap, tenant | 2 |
| 9 | audit | 25 | bootstrap | 3 |
| 10 | **organization** | 26 | bootstrap, tenant, iam | 2 |
| 11 | expense | 40 | bootstrap, tenant, iam | 2 |

Bold = registered by Phase 0. Priorities match the brief's proposed baseline exactly, except **notifications (27), which is deliberately not registered** — see §12.

---

## 9. Migration dependency ordering and rationale

Declared `DependsOn` was validated against the **actual SQL**, not accepted from the plan:

| Module | Real references found in its `*.up.sql` | Declared | Verdict |
|---|---|---|---|
| settings | none (RLS policy calls `current_tenant_id()`) | bootstrap | correct — no FK, needs only bootstrap utilities |
| flags | `REFERENCES platform_tenant`, self | bootstrap, tenant | correct |
| metadata | `REFERENCES platform_tenant` | bootstrap, tenant | correct |
| registry | `REFERENCES platform_tenant` | bootstrap, tenant | correct |
| organization | `REFERENCES platform_tenant`, `REFERENCES iam_user`, self | bootstrap, tenant, iam | correct |

Every declared dependency is justified by a real foreign key or a real function dependency, and no module omits one it needs. **No change to the proposed graph was required.**

Ordering is enforced in two independent ways rather than assumed from priority numbers: `TestMigrationRegistry_DependenciesAreRegisteredAndOrdered` asserts every `DependsOn` names a registered module and appears *earlier* in `migration.All()`; and the clean-database run proves it empirically — a migration executing before a table it references would fail outright on the foreign key.

---

## 10. Custom-field migration correction

Already corrected before this session; **verified, not re-done**. The current file satisfies every ordering requirement in the brief, in this order: table and all columns (with `tenant_id` inline) → tenant column and constraints → `ENABLE ROW LEVEL SECURITY` → `FORCE ROW LEVEL SECURITY` → `CREATE POLICY tenant_isolation`. Indexes last. `CREATE EXTENSION IF NOT EXISTS pg_trgm` is declared in this migration (not retrofitted into the already-applied bootstrap migration) because the `gin_trgm_ops` index below it requires it.

Pinned by `TestTenantIsolation_SettingAndCustomField_PG` — 7 subtests, all PASS, including per-tenant uniqueness and within-tenant duplicate rejection.

---

## 11. Two-role database setup and least-privilege grants

`README.md` §"Database roles: migration vs. serving" now documents role creation, which commands use which role, how the startup gate enforces the split, and a table mapping each startup-error line to its fix.

**The prescribed grants were reduced from the previous blanket set, on evidence:**

| Previous | Problem | Replacement |
|---|---|---|
| `GRANT ALL PRIVILEGES ON ALL TABLES` | also grants `TRUNCATE` (bulk deletion **no RLS policy can constrain**), `REFERENCES`, `TRIGGER` | `GRANT SELECT, INSERT, UPDATE, DELETE` |
| `GRANT ALL PRIVILEGES ON ALL SEQUENCES` | grants `UPDATE` → `setval` | `GRANT USAGE, SELECT` |
| `GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public` | `public` holds **294 functions; only 4 are Awo's**. The rest are extension functions (pgcrypto `crypt`/`decrypt`/`pgp_sym_decrypt`, uuid-ossp, pg_trgm, btree_gist) | four explicit `GRANT EXECUTE ON FUNCTION` statements |
| `ALTER DEFAULT PRIVILEGES … GRANT EXECUTE ON FUNCTIONS` | would auto-grant any **future `SECURITY DEFINER`** function to the serving role | removed entirely; new functions granted explicitly after review |
| `ALTER DEFAULT PRIVILEGES IN SCHEMA public …` | no `FOR ROLE`: applies only to objects created by whoever ran it, so it silently covers nothing if migrations run as a different role | `ALTER DEFAULT PRIVILEGES FOR ROLE <migration role> …` |
| *(absent)* | serving role could create objects in `public` and thus come to own one | `GRANT USAGE` + `REVOKE CREATE ON SCHEMA public FROM PUBLIC` and from the serving role |

**`SECURITY DEFINER` audit:** exactly one in `public` — `current_tenant_id()`, which reads a single GUC and touches no table. Granting it is required and safe. `set_tenant_context(uuid)` is `SECURITY INVOKER` and consequently needs `SELECT` on `platform_tenant` to validate the tenant.

**Verified live, not just written.** The role was created exactly as documented and the real server booted on it (§15), then a tenant-scoped `INSERT` + `SELECT` through `set_tenant_context` succeeded with RLS enforced (1 visible row, its own tenant's). No new configuration field was introduced: `DATABASE_URL` is simply set per invocation.

---

## 12. Obsolete migration findings and successor-model explanation

**`platform/tenant`'s `org_unit` / `branch` — retirement independently re-verified.**

- A repository-wide search for `org_unit`, `OrgUnit`, `platform_branch` returns **zero functional Go references**. Every hit is a comment, a deliberate exclusion list in a test, or a tooling skip-list.
- `platform/organization/migrations/001_platform_organization.up.sql` states the mapping in its own trailing comment: `platform_org_unit → platform_organization (type preserved)`, `platform_branch → platform_organization (type = 'branch')`.
- The successor tables exist and are RLS-protected: `platform_organization`, `platform_org_type`, `platform_org_assignment`.

**Conclusion:** the finding holds. The retired migrations were **not resurrected**, **no migrations were added for retired tables**, and **the old files were not deleted** as unrelated cleanup. The roadmap's Phase 0 acceptance criterion had already been corrected to name the successor model; verified intact.

**`platform/notifications` (plural) — remains unregistered. This is a verified deviation from the brief's B2 table, which proposed registering it at priority 27.** Established independently this session:

1. **Duplicate identity.** `platform/notifications/definition.go` and `platform/notification/definition.go` both declare `Name: "notification"`, `Module: "platform"`.
2. **Only the singular is live.** `cmd/server/main.go` imports the **singular**. The **plural** is imported by exactly one file: `tests/integration/db_test.go`.
3. **That sole importer is doubly dead.** It is behind `//go:build integration` (excluded from `go test ./...`) **and it does not compile**: `go vet -tags=integration ./tests/integration/` fails with `result.Schema.CasbinPolicies undefined`.
4. **The schemas are incompatible.** The plural migration creates `channel` (NOT NULL), `template_id`, `data`, `sent_at`, `channel_ref`, `failed_at`, `error_message`, `subject_template`, `body_template`. The live singular entity requires `type`, `action_url`, `source`, `context` — **none of which that migration creates**.

Registering it would create a `platform_notification` table satisfying **neither** entity: the live entity would get a table missing four of its columns, turning "relation does not exist" into "column does not exist". That is not a fix. The exclusion is correct and is left in place, consistent with the operator-ratified decision already recorded in `TECHNICAL_DEBT.md`.

---

## 13. Files changed and why

**Code**

| File | Change |
|---|---|
| `bootstrap/bootstrap.go` | `validateServingRole` rewritten: added `unsafeTableOwnership` (ownership half, catalog-driven), split attribute logic into `unsafeRoleAttributes`, now reports all problems at once; error message rewritten for actionability; `SET ROLE` phrasing fixed (previously produced the ungrammatical `…is a member of role "r1" has BYPASSRLS`); stale "PostgreSQL 14+" rationale corrected to the ratified 15 floor; README cross-reference corrected to the section that actually exists. |
| `bootstrap/role_safety_pg_test.go` | +5 tests (ownership rejection, assumable-owner rejection, two-role positive control, RLS-configuration immutability, ownership-separation escape attempts); `createRLSTableOwnedBy` helper; 3 existing assertions strengthened. |
| `cmd/migrate/registry_structure_test.go` | **New.** 4 database-free structural tests over the real registry: no duplicate versions, up/down pairing at matching versions, every registered module contributes ≥1 migration, dependencies registered and topologically ordered. |
| `migration/platform_migration_discovery_test.go` | +`TestPlatformMigrationDiscovery_EveryUpHasAMatchingDown` — filesystem-level up/down pairing. |

**Documentation**

| File | Change |
|---|---|
| `README.md` | Serving-role requirements extended to ownership; grant block replaced with the least-privilege set; new "Diagnosing an unsafe-role startup error" section. |
| `docs/18-security/SECURITY_MODEL.md` | New §3.1 (what the gate checks, `MEMBER` vs `SET` rationale) and §3.2 (what RLS protects against; what superusers, `BYPASSRLS` and **owners** bypass; why ownership must stay separate; where setup lives). Corrected the GUC name from `app.current_tenant_id` to the real `awo.tenant_id` and documented its transaction-local lifetime. |
| `docs/audit/TECHNICAL_DEBT.md` | P0-1 correction notice; the false ownership inference annotated **[RETRACTED]** in place rather than deleted; test count 8→13; least-privilege grant findings; "14–17" → "15–17". |
| `docs/audit/MVP_ROADMAP.md` | Phase 0 status updated; ownership added to feature 1 and three new acceptance criteria. |
| `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md` | §B.8 extended with the ownership half. |
| `docs/audit/ARCHITECTURE_REVIEW.md` | Three historical findings marked **[RESOLVED]** inline, evidence preserved per instruction. |
| `docs/audit/PHASE0_IMPLEMENTATION_REPORT.md` | **New** — this report. |

**Deliberately unchanged:** every pre-existing user modification, `router.RegisterOptions.Authz`, `migration/migration.go`, all SDUI, all `examples/expense` schema generation, `tests/integration/db_test.go` (broken, but unrelated — see §17).

---

## 14. Commands executed, with actual results

| Command | Result |
|---|---|
| `gofmt -l .` | **PASS** — no output |
| `go vet ./...` | **PASS** — no output |
| `go build ./...` | **PASS** |
| `go test ./... -count=1` (full suite, live PG + Redis) | **71 packages ok; 1 FAIL** — `cmd/migrate`, 3 pre-existing failures only (§2) |
| `go test ./bootstrap/ -count=1 -v` | **PASS — 13/13** |
| `go test ./migration/ -run TestPlatformMigrationDiscovery` | **PASS** |
| `go test ./cmd/migrate/ -run TestMigrationRegistry` | **PASS — 4/4** |
| `go test ./cmd/migrate/ -run TestCompleteness` | **PASS** |
| `go test ./cmd/migrate/ -run TestTenantIsolation` | **PASS — 7/7 subtests** |
| `go vet -tags=integration ./tests/integration/` | **FAIL (pre-existing)** — does not compile |

Environment: `TEST_DATABASE_URL=postgres://admin@127.0.0.1:5432/awo_phase0_test?sslmode=disable`, `REDIS_URL=redis://127.0.0.1:6379`. **`awo_phase0_test`, `awo_phase0_clean`, `awo_phase0_watermark*` were created for this work and are disposable; the operational `awo` database was only ever read, never migrated or written.**

---

## 15. Live server startup demonstration

**Case 1 — unsafe role** (`DATABASE_URL` → superuser `admin`), real `cmd/server` binary:

- **Exit code 1.** Nothing listened. Pool closed; Redis never initialised.
- All four problem classes reported in one error, including the **new ownership detection**:

```
bootstrap: postgres role safety: the configured serving role can defeat tenant isolation:
  - the connecting role "admin" has SUPERUSER + CREATEROLE
  - the connecting role can SET ROLE to "p0_bypass", which has BYPASSRLS
  - the connecting role can SET ROLE to "u0_a339", which has SUPERUSER + BYPASSRLS + CREATEROLE
  - the connecting role "admin" owns 14 RLS-protected table(s) (public.business_expense,
    public.iam_api_token, public.iam_login_audit, and 11 more) — an owner can disable RLS
    or rewrite its policies
Why this is unsafe: … FORCE ROW LEVEL SECURITY cannot help: it does not apply to a superuser
or a BYPASSRLS role at all, and against a table owner it only constrains ordinary queries
while leaving that owner free to DISABLE ROW LEVEL SECURITY, DROP POLICY or add a permissive
policy of its own.
How to fix: … restricted serving role … NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE …
separate privileged migration role that owns the schema …
See README.md ("Database roles: migration vs. serving") and docs/18-security/SECURITY_MODEL.md.
```

No credentials appear in the message. (`p0_bypass` was a scratch role created for the `MEMBER`/`SET` experiment and has since been dropped; its appearance is correct behaviour — `admin`, being superuser, can assume every role.)

**Case 2 — restricted role** (`DATABASE_URL` → `awo_serve_demo`, created with exactly the README's documented least-privilege grants):

- Startup **succeeded**: `postgres connected` → `redis connected` → `entity registry built entities=17` → `schema compiled entities=17 routes=85 capability_grants=65` → `outbox relay started` → `server starting port=18080`.
- `GET /health/ready` → **HTTP 200** `{"checks":{"postgres":"ok","redis":"ok","registry":"ok"},"status":"ok"}`; `GET /health/live` → **200**.
- **Runtime grants proven sufficient**, distinguishing a grant problem from a gate problem: a tenant-scoped `INSERT` into `platform_custom_field` plus `SELECT` through `set_tenant_context` succeeded as the serving role, returning exactly 1 visible row (its own tenant's) — so DML, sequence and function grants are adequate *and* RLS is enforced. Successful boot additionally proves `SELECT` on `iam_role_permissions` worked, since `cmd/server` fails closed on RBAC-loading errors.
- `SIGTERM` → `outbox relay stopped`, `shutdown signal received`, port released.
- The `awo_serve_demo` role was **dropped after the demonstration** so no credentialed login role lingers in the cluster. Recreate it from the README's grant block to reproduce this case.

One pre-existing, non-fatal warning was observed and is **not** a grant problem: `audit: sensitive entity table not available … relation "audit_sensitive_entities" does not exist`. No migration anywhere creates that table; the server degrades gracefully to default rules. Recorded in §17, not fixed (out of scope).

---

## 16. Clean-database migration demonstration

Against a brand-new, disposable `awo_phase0_clean`, using the **real** `cmd/migrate` binary:

| Step | Result |
|---|---|
| Registered migration sources discovered | **11** |
| Migration files assembled by `BuildFS` | **62** (31 up + 31 down) |
| `migrate up` | `up complete` |
| `migrate version` | `version: 40002, dirty: false` |
| Tables created in `public` | **31** |
| RLS-enabled / forced | **14 / 14** (every RLS table forced) |
| Policies | **15** (`platform_setting` carries 2: split read/write) |
| Second `migrate up` | no-op; version unchanged, still clean |
| `migrate down 4` | `version: 25003, dirty: false`; tables 31 → **27** |
| `migrate up` (reapply) | `version: 40002`; tables back to **31**; RLS/forced/policies back to **14/14/15** |

All five newly registered modules' tables exist and are correctly protected: `platform_setting`, `platform_feature_flag` + `platform_flag_tenant_override`, `platform_custom_field`, `platform_module` + `platform_tenant_module`, `platform_organization` + `platform_org_type` + `platform_org_assignment`. `platform_feature_flag` and `platform_module` are intentionally global (no `tenant_id`); their tenant-scoped companions carry the RLS.

---

## 17. Remaining failures, limitations and unresolved risks

**Verified and passing:** everything in §6, §14, §15, §16.

**Unresolved risk — the migration fix does not reach already-migrated databases.** *(Found this session; previously unrecorded.)*

golang-migrate tracks a single linear version. The five newly registered modules produce versions **21001–26002**, all **below** the pre-Phase-0 high-water mark of **40002**. `migrate up` applies only versions *above* the stored watermark. Demonstrated in a throwaway database forced to version 40002:

```
migrate up      → "up complete"      (no error, no warning)
migrate version → version: 40002, dirty: false
platform_setting / platform_feature_flag / platform_custom_field /
platform_module / platform_organization  → all absent
```

**This is not hypothetical:** the `awo` dev database in this environment is at `version=40001, dirty=false` and `platform_setting` does not exist. Phase 0 is correct for new databases and a **silent no-op** for existing ones.

This is **not** grounds for renumbering — the 14-digit files were never loadable, so no applied migration's identity changed — and fixing it generically would mean replacing the migration framework, which the brief forbids. Documented remediation instead:

- *Disposable databases:* recreate and migrate from clean (what the completeness test does).
- *Databases that must be preserved:* apply the five modules' `*.up.sql` out-of-band as the **migration role**. Verified safe: all **9** `CREATE TABLE` statements across the five modules use `IF NOT EXISTS`, and none depends on a later migration. The watermark is already past them, so nothing further is needed afterwards.

**Known pre-existing failures (not caused by, and not fixed by, this work):**

1. `cmd/migrate/populated_migration_pg_test.go` — 3 failures. Untracked, in-progress user work on `dbschema` trigger diffing. Proven absent at `3e0745c`. Deliberately not touched.
2. `tests/integration/db_test.go` — **does not compile** under its own `//go:build integration` tag (`result.Schema.CasbinPolicies undefined`). **Reported explicitly as the brief requires:** it is excluded from `go test ./...`, so this never surfaces in normal runs. It is also the only caller of `bootstrap.Run` with an operator-supplied DSN that would likely be a superuser — i.e. the one place the new gate could break an existing test. **The gate was not weakened for it.** If revived, it must point at a restricted role. Not edited: it is unrelated to Phase 0 and fixing it would be silent scope expansion.
3. `audit_sensitive_entities` is created by no migration; the server logs a warning and uses default risk rules.

**Limitations of verification:**

- **Single PostgreSQL version.** All empirical evidence is from PostgreSQL **18.7**, the only server available here. The `'MEMBER'` ⊇ `'SET'` portability claim across 15–17 rests on documented behaviour and static reasoning, **not execution**. The claim is low-risk (`'MEMBER'` is the broader predicate, so any error is toward over-rejection) but it is unexecuted.
- `platform_feature_flag` and `platform_module` being RLS-free is asserted correct from the generator's scope contract, not independently re-derived from each entity definition.
- **Documentation drift left untouched (deliberate, to respect scope):** `app.current_tenant_id` still appears in `docs/00-overview/GLOSSARY.md`, `docs/04-multitenancy/RLS_SPEC.md`, `docs/12-audit/AUDIT_ARCH.md`, `docs/12-audit/AUDIT_STORAGE.md`, and two `docs/12-audit` report files. The real GUC is `awo.tenant_id`. Only the copy inside the Phase 0 paragraph of `SECURITY_MODEL.md` was corrected. Low risk (`set_tenant_context` is the only supported path and is correct), but it should be cleaned up.

**Deliberately deferred / out of scope:** Phase 1 and Phase 2 work; SDUI relation rendering; `examples/expense` schema generation; the HTTP→PostgreSQL E2E test; `platform/notifications` registration (§12); the live singular `platform_notification` entity's own missing schema; P1-5; P2-9.

---

## 18. Updated P0 status

**P0-1 — RLS-bypassing database roles: CLOSED.** Not closed merely because a check exists. Closed because unsafe roles are *proven* rejected and a restricted role *proven* accepted: 13/13 integration tests against live PostgreSQL covering all 11 required cases, plus live `cmd/server` demonstrations in both directions, plus live proof that a restricted role cannot alter RLS, take ownership, or escape the separation. The ownership half — absent until this session despite the item having been marked resolved — is implemented and verified, and the incorrect reasoning that dismissed it is annotated in place.

**P0-2 — platform migration completeness: CLOSED, with the §17 caveat.** Not closed merely because imports and filenames changed. Closed because a clean-database run through the real migration runner creates all 31 tables including every one of the five modules', with 14/14 RLS tables forced and 15 policies present, idempotent on re-run and surviving a `down 4` → `up` round trip. The caveat: this holds for **new** databases; existing databases past the version watermark need the out-of-band remediation in §17.

**Not marked complete:** Phase 1, Phase 2, and every unrelated technical-debt item.

---

## 19. Git state

**No commit, no push, no amend, no reset, no history rewriting was performed at any point.** All changes — code, tests and documentation — remain uncommitted in the working tree for operator review. Every pre-existing uncommitted user change was preserved untouched; the one `git worktree` used for baseline comparison was created detached at `3e0745c`, used read-only, and removed.

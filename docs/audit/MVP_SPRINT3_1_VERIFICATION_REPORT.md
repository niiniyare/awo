# Sprint 3.1 Verification Report — Populated-Migration Trigger and Tenant-Isolation Failures

**Executed:** 2026-12-14
**Branch:** `main` — **HEAD:** `3e0745c` ("MVP Sprints 2 and 3: SDUI completeness and generator-authoritative schema")
**Environment:** PostgreSQL 18.7, Redis 6379, Go 1.27.5
**Git state:** nothing committed, pushed, reset, stashed or discarded. All pre-existing user changes preserved.

---

## 1. Summary

Three failures were reported in `cmd/migrate/populated_migration_pg_test.go`. **All three were test defects. No product defect was found.** Most importantly, **tenant isolation was never broken** — the evidence for that claim is in §4, and it is direct PostgreSQL evidence, not merely a now-passing test.

| # | Failure | Verdict | Root cause |
|---|---|---|---|
| 1 | `AddNullableField_PG` — expected 1 additive op, got `add_column` + `add_trigger` | **Test defect** | Fixture DDL omitted the contractually required `trg_set_updated_at` trigger; the planner was right to report it |
| 2 | `WidenVarchar_PG` — parity still reports missing `trg_set_updated_at` | **Test defect** | Same missing trigger; the test applies only a hand-written `ALTER COLUMN TYPE` and never applies the trigger repair the plan contains |
| 3 | `SchemaParityAndCRUDAfterApply_PG/normal_API_CRUD…` — Tenant A sees 4 rows, expected 3 | **Test defect** | The repository was built on the fixture's **owner/superuser** pool, for which RLS never engages. The "fourth record" is Tenant B's own seeded row `B-001` |

**Full test suite is now green: 0 failures.** The three reported failures were the only outstanding ones in the repository.

---

## 2. Baseline

`git status` confirmed the working tree carried pre-existing Sprint-3 work (`dbschema/`, `def/`, `registry/`, `platform/*/definition.go`, `cmd/migrate/schema_parity_pg_test.go`, untracked `cmd/migrate/populated_migration_pg_test.go`, `registry/int_width_test.go`) plus the Phase 0 changes. **None of it was reverted, stashed or overwritten.**

**Test database isolation — positively identified (stop condition 6 cleared).** `setupIsolatedDatabase` (`cmd/migrate/completeness_pg_test.go:72`) creates a per-test database named `awo_migtest_<uuid>` from the `TEST_DATABASE_URL` host and drops it with `WITH (FORCE)` on cleanup. `migrateFresh` (`cmd/migrate/schema_parity_pg_test.go:147`) builds every fixture on one of those. No test touches a shared or operational database. Diagnostics in §4 ran in a dedicated throwaway, `awo_s31_repro`, created and dropped by hand. Synthetic data only; no production data was used.

---

## 3. Issue 1 and 2 — the missing `updated_at` trigger

### 3.1 Which of the three possibilities applies

The brief asked whether the trigger was (1) genuinely absent, (2) present but misdetected, or (3) outside the schema contract. **It is (1): genuinely absent, and squarely inside the contract.**

**The contract, with references:**

- `dbschema/model.go:70-73` defines `TriggerSetUpdatedAt = "trg_set_updated_at"` and `FuncSetUpdatedAt = "set_updated_at"`.
- `dbschema/build.go:146-161` — `BuildTable` appends that trigger for **every** entity where `es.HasUpdatedAt`, unconditionally, alongside the column itself.
- `def/entity.go:244` — `NoUpdatedAt`'s doc comment states the migration "must omit the column **and its `trg_set_updated_at` trigger**", treating them as one unit.

**The contract is live, not aspirational.** Every `updated_at`-bearing table the real migration set produces carries the trigger — 11 of them, read from `pg_trigger` on a freshly migrated database:

```
business_expense, iam_service_account, iam_user, platform_audit_config,
platform_custom_field, platform_flag_tenant_override, platform_org_assignment,
platform_org_type, platform_organization, platform_tenant, platform_tenant_module
```

**The fixture was the outlier.** `popEntityDDL` in `cmd/migrate/populated_migration_pg_test.go` creates `updated_at timestamptz NOT NULL DEFAULT NOW()` and carefully reproduces every other contract element — `ENABLE`/`FORCE ROW LEVEL SECURITY`, the tenant policy, the unique constraint, both check constraints, three indexes, the `awo_app` grant — but never creates the trigger. Its own comment says the table models "what an existing installation is"; an existing installation produced by Awo's migrations would have it.

**So `dbschema.Compare` was correct and introspection was correct.** The planner emitted a true, correctly-classified additive repair:

```
[add_trigger] business_popcheck.trg_set_updated_at
    trigger "trg_set_updated_at" is missing — updated_at is not maintained on update
SQL: DROP TRIGGER IF EXISTS "trg_set_updated_at" ON "business_popcheck";
     CREATE TRIGGER "trg_set_updated_at" BEFORE UPDATE ON "business_popcheck"
         FOR EACH ROW EXECUTE FUNCTION "set_updated_at"();
```

No parity check was weakened and no `add_trigger` operation was removed.

### 3.2 Why this mattered beyond the two failures

A `DEFAULT now()` fires only on `INSERT`. Without the trigger the table keeps accepting updates and keeps reporting an `updated_at` — one **frozen at creation time**. Nothing errors. This is measured directly in the new regression test (§3.3): before the repair, an `UPDATE` left `updated_at` unchanged.

### 3.3 Changes made

1. **`popEntityDDL` now creates the trigger**, with a comment citing `dbschema/build.go`, `def.EntityDefinition.NoUpdatedAt` and the 11 real tables. This makes the fixture a faithful "existing installation" and removes the spurious `add_trigger` from every diff in the file.
2. **The repair path is now covered explicitly, not accidentally** — new `TestPopulatedMigration_RestoresMissingUpdatedAtTrigger_PG` (`:1201`). It asserts parity at the start, **drops** the trigger to simulate drift, confirms from `pg_trigger` that it is really gone, asserts the plan contains exactly one `add_trigger` and nothing else, **proves the column is unmaintained** (an `UPDATE` leaves `updated_at` frozen), applies the repair, re-asserts parity, and then **proves the repair works behaviourally** by issuing a real `UPDATE` and watching the timestamp advance.
3. **The assertion now verifies the complete plan**, as the brief required. The old form was `len(plan.Applied) != 1 || plan.Applied[0].Kind != ChangeAddColumn`, which cannot distinguish "the planner did exactly the right thing" from "the planner did the right thing plus something nobody noticed". New helper `assertPlanIs` (`:281`) asserts all three buckets (`Applied`/`Review`/`Refused`) contain exactly the expected `(kind, object)` pairs, order-independent, and renders the full actual plan on mismatch.

### 3.4 Before / after evidence

**Before:**
```
populated_migration_pg_test.go:276: expected exactly one additive add_column, got
  applied=[{Kind:add_column … Object:notes} {Kind:add_trigger … Object:trg_set_updated_at}]
--- FAIL: TestPopulatedMigration_AddNullableField_PG (1.48s)

populated_migration_pg_test.go:450: after widening, metadata and schema must agree:
  1 difference(s): 1 additive, 0 needing review, 0 destructive
  ADDITIVE — safe to apply:
    [add_trigger] business_popcheck.trg_set_updated_at
--- FAIL: TestPopulatedMigration_WidenVarchar_PG (1.12s)
```

**After:**
```
--- PASS: TestPopulatedMigration_AddNullableField_PG (1.39s)
--- PASS: TestPopulatedMigration_WidenVarchar_PG (1.23s)
--- PASS: TestPopulatedMigration_RestoresMissingUpdatedAtTrigger_PG (1.25s)
    populated_migration_pg_test.go:1264: updated_at advanced
      "2026-12-14 23:44:03.872846+03" → "2026-12-14 23:44:04.024521+03"
```

---

## 4. Issue 3 — tenant-scoped CRUD (highest priority)

### 4.1 The fourth record, identified

**It is Tenant B's own seeded row, `B-001`.** Not contamination, not an extra row created by the CRUD sequence, not a counting error.

`setupPopulated` seeds exactly four rows: `A-001`, `A-002`, `A-003` for Tenant A and `B-001` for Tenant B. Ground truth from the owner connection:

```
 code  |              tenant_id               | as_role
-------+--------------------------------------+---------
 A-001 | aaaaaaaa-0000-0000-0000-000000000001 | admin
 A-002 | aaaaaaaa-0000-0000-0000-000000000001 | admin
 A-003 | aaaaaaaa-0000-0000-0000-000000000001 | admin
 B-001 | bbbbbbbb-0000-0000-0000-000000000002 | admin
```

### 4.2 Root cause — the connection role, not the policy

`migrateFresh` (`cmd/migrate/schema_parity_pg_test.go:147`) returns a pool built on `TEST_DATABASE_URL` directly. That role is **both a PostgreSQL superuser and the owner of every table the migration set creates**:

```
 current_user | rolsuper | rolbypassrls | table_owner | owner_is_me | rls | forced
--------------+----------+--------------+-------------+-------------+-----+--------
 admin        | t        | f            | admin       | t           | t   | t
```

The CRUD subtest built `contribpgx.NewRepository(f.pool, …)` on that pool, while its own comment claimed the work ran "under the restricted serving role". RLS does not apply to a superuser, so every tenant's rows were returned under any tenant context.

This is the same class of defect Phase 0 identified, and `testutil/db`'s own doc comment warns about it explicitly. Here it surfaced as a loud failure rather than a false pass, which is the better outcome.

### 4.3 The five required comparisons — direct SQL evidence

All run in the isolated `awo_s31_repro` database against the real migration set, the real `set_tenant_context`, and the real `tenant_isolation` policy. Each tenant-context block runs inside **one transaction**, because `set_tenant_context` sets its GUC with `is_local = true`.

| # | Role | Tenant context | Rows visible | Codes |
|---|---|---|---|---|
| 1 | `admin` (owner, superuser) | none | **4** | all |
| 2 | `admin` | **Tenant A** | **4** | `A-001,A-002,A-003,`**`B-001`** ← *the reported failure* |
| 3 | `admin` | Tenant B | **4** | all |
| 4 | **`awo_app`** (restricted) | **Tenant A** | **3** | `A-001,A-002,A-003` ✓ |
| 5 | **`awo_app`** | **Tenant B** | **1** | `B-001` ✓ |
| 6 | `awo_app` | **none** | **0** | — ✓ fails closed |
| 7 | `awo_app` as Tenant A | — | `UPDATE 0` on `B-001` ✓ denied | — |

Role evidence for the restricted path: `current_user = awo_app`, `rolsuper = f`, `rolbypassrls = f`, `owns_table = f`.
Tenant B's row was re-read from the owner connection after the cross-tenant `UPDATE` attempt and is **unchanged** (`B-001 | Label B-001`).

**Conclusion: the RLS policy, the tenant GUC, the repository's context handling and the fail-closed default are all correct.** The defect was entirely which role the test connected as.

The repository's own read path is also correct, and worth naming because it is what makes the restricted pool work: `withTenantReadTx` (`contrib/pgx/repo.go:932`) opens a transaction, pins a connection, and sets the tenant context on **that same connection** before running the query — so the context cannot be lost to connection churn.

### 4.4 Changes made

1. **New `restrictedPool` helper** (`:334`). Opens a second pool against the same isolated database with `AfterConnect` issuing `SET ROLE awo_app` on **every physical connection** (required, not cosmetic: the repository's read and write paths each open their own transaction and may acquire any connection). It creates the role if the cluster lacks it and grants only what the application path needs — DML on its own table, `SELECT` on `platform_tenant` and `iam_user`, `EXECUTE` on the two tenant-context functions. No DDL, no ownership.
2. **The helper asserts its own premise and fails the test if it does not hold** — it refuses to proceed if the role is a superuser, has `BYPASSRLS`, or owns the table, and logs what it verified. This is what stops the original defect from recurring silently: a tenant-isolation assertion made through a privileged role is meaningless, and now cannot be made at all.
3. **The CRUD subtest uses it**, and additionally asserts Tenant B sees exactly its own one row through the same pool — so the Tenant A read is proven *scoped*, not merely *small*. On failure it now prints the offending codes.
4. **New `TestPopulatedMigration_TenantIsolationThroughRepository_PG`** (`:1307`) — 5 subtests through the real repository under the restricted role: each tenant sees only its own rows (and Tenant A's result is checked not to contain B's row id); Tenant A cannot `Get` B's row by id; cannot `Update` it (re-read from the owner connection to confirm the stored value is unchanged); cannot `Delete` it (re-checked for existence); and a create that supplies a hostile `tenant_id` of Tenant B is stored as **Tenant A's** row.

### 4.5 Why this is not "verified solely because a test passes"

Three independent lines of evidence, as the brief demands:

1. **The direct SQL matrix in §4.3**, run outside the Go test entirely, showing 3/1/0 rows for the restricted role versus 4/4/4 for the owner.
2. **The original failure is itself the negative control.** With the owner pool, the assertion failed with exactly 4 rows. The test is therefore demonstrably non-vacuous: it distinguishes a privileged connection from a restricted one.
3. **A live cross-tenant write was attempted and denied** (`UPDATE 0`), with Tenant B's row re-read afterwards from a connection that bypasses RLS, confirming nothing changed.

---

## 5. Commands and results

All run with `TEST_DATABASE_URL=postgres://admin@127.0.0.1:5432/awo_phase0_test?sslmode=disable` (root DSN; every test creates its own `awo_migtest_<uuid>`) and `REDIS_URL=redis://127.0.0.1:6379`. No output was filtered.

| Command | Result |
|---|---|
| `go test ./cmd/migrate/ -run 'TestPopulatedMigration' -count=1 -v` | **PASS** — 15 tests, all green (13 pre-existing + 2 new) |
| `go test ./dbschema/ ./registry/ -count=1` | **PASS** — `ok dbschema 0.035s`, `ok registry 0.025s` |
| `go test ./cmd/migrate/ -run 'TestSchemaParity' -count=1` | **PASS** — `ok 5.775s` |
| `go test ./... -count=1 -p 2` | **PASS** — exit 0, **zero failures across every package** |
| `go vet ./...` | **PASS** — exit 0, no output |
| `go build ./...` | **PASS** — exit 0 |
| `gofmt -l .` | **PASS** — no output |

**BLOCKED:** none.
**NOT TESTED:** PostgreSQL 15/16 compatibility (only 18.7 is available in this environment) — carried over from the Phase 0 report, unchanged by this work.

### Status of the three reported failures

| Test | Before | After |
|---|---|---|
| `TestPopulatedMigration_AddNullableField_PG` | FAIL | **PASS** |
| `TestPopulatedMigration_WidenVarchar_PG` | FAIL | **PASS** |
| `…SchemaParityAndCRUDAfterApply_PG/normal_API_CRUD_still_works,_tenant-scoped` | FAIL | **PASS** (as `awo_app`, verified non-privileged) |

No regressions. The full suite moved from 1 failing package / 3 failing tests to **0 failing packages**.

---

## 6. Files changed

| File | Change |
|---|---|
| `cmd/migrate/populated_migration_pg_test.go` | `popEntityDDL` now creates `trg_set_updated_at`; `AddNullableField` asserts the complete plan via new `assertPlanIs`; CRUD subtest uses the new `restrictedPool` and also asserts Tenant B's scope; new `restrictedPool`, `assertPlanIs`, `planOp`, `triggerExists` helpers; new `TestPopulatedMigration_RestoresMissingUpdatedAtTrigger_PG` and `TestPopulatedMigration_TenantIsolationThroughRepository_PG`; added `pgxlib "github.com/jackc/pgx/v5"` import |
| `docs/audit/MVP_SPRINT3_1_VERIFICATION_REPORT.md` | **New** — this report |

**No product code was changed.** `dbschema/`, `def/`, `registry/`, `contrib/pgx/` and the migration set are untouched by this work — correctly, since all three failures were test defects. All pre-existing user changes remain exactly as found.

---

## 7. Remaining blockers and limitations

- **No blockers.** Neither stop condition was triggered: tenant isolation is not broken (§4), the trigger contract is unambiguous (§3.1), no destructive migration or data loss was involved, and the test database was positively identified as isolated (§2).
- **PostgreSQL version coverage** — all evidence is from 18.7. Unchanged from Phase 0 and out of this task's scope.
- **Carried over from Phase 0, now closed by work that landed in the tree during this session:** the version-watermark gap (`docs/audit/PHASE0_IMPLEMENTATION_REPORT.md` §17) is addressed by the new `migration/backfill` source, registered at priority 50 so its version (50001) sits above the pre-existing 40002 watermark and is therefore always reached. It is blank-imported by both `cmd/migrate/main.go` and `cmd/awo/migrate.go`. Verified here, not assumed: `TestUpgradePath_ExistingDatabaseConvergesWithFreshInstall` **PASSES** — "pre-Phase-0 database reached version 40002; Phase 0 modules start at 21000 (below it)", then "fresh and upgraded schemas match across 1083 fingerprint entries". That module was authored outside this task and was **not modified** by it; it is reported because the full-suite run below covers it (`ok awo.so/awo/migration/backfill`) and because it supersedes this report's earlier limitation.
- **Not started, as instructed:** document lifecycle work and any further sprint work.

---

## 8. Dynamic Link integrity (authorized follow-up)

New file: `cmd/migrate/dynamic_link_integrity_pg_test.go`. It reuses `setupPopulated` + `restrictedPool`, so every claim about reference *visibility* is made through a role RLS actually applies to (`awo_app`, logged each run as `superuser=false bypassrls=false owns_table=false`). **No product code was changed** — see §8.3 for why, and for the alternatives considered.

### 8.1 What the design actually guarantees

A polymorphic reference cannot carry a foreign key (one column cannot reference several tables), so integrity is split three ways:

| Enforced by | Guarantee | Evidence |
|---|---|---|
| **Database** (`dbschema.appendDynamicLink`) | target *type* ∈ declared set — `CHECK (attached_to_type IN (...))` | live constraint read back: `CHECK ((attached_to_type = ANY (ARRAY['iam_user'::text, 'platform_tenant'::text])))` |
| **Database** | pair is both-or-neither — `CHECK ((f IS NULL) = (f_type IS NULL))` | raw INSERT of an id with no type → `SQLSTATE 23514` |
| **Database** | `(type, id)` index, so "what points at this row" is answerable | used by the orphan-detection query in §8.3 |
| **Application** (`checkDynamicLinkReferences`) | type is a permitted target of *this* field; table name comes from compiled metadata, never the request | case 2 |
| **Application** | target id exists **and is RLS-visible to this tenant** | cases 3, 4 |
| **Nothing** | that the target still exists afterwards | §8.3 |

### 8.2 Case results — all PASS

| # | Case | Result | Evidence |
|---|---|---|---|
| 1 | Valid target creation | **PASS** | pair stored as `(userA, iam_user)` |
| 2 | Invalid target type | **PASS** | field error on `attached_to_type`, naming the permitted set |
| 3 | Missing target record | **PASS** | "does not exist or is not accessible" |
| 4 | Cross-tenant target | **PASS** | refused with the *same* message as a nonexistent target (no existence disclosure); test re-confirms from ground truth that the row really exists, so RLS — not a typo — caused the refusal |
| 5 | Target deletion while referenced | **PASS (characterised)** | see §8.3 |
| 6 | Target deletion when unreferenced | **PASS** | 1 row deleted |
| 7 | Changing permitted types | **PASS** | a removed type is refused for new writes by the runtime, independently of DDL |
| 8 | Narrowing with rows referencing a removed type | **PASS** | review-only, never auto-applied; PostgreSQL then refuses it by hand (`23514`), and the original CHECK survives the failed attempt |
| 9 | Widening permitted types | **PASS** | review-only; applied by hand it succeeds, the new type is then accepted, and parity is restored |
| 10 | Clearing both value and type | **PASS** | both columns NULL |
| 11 | Only value / only type | **PASS** | "must be set together with …", both directions |
| 12 | Concurrent create + target delete | **PASS (characterised)** | see §8.3 |
| 13 | Concurrent reference updates | **PASS** | 8 concurrent writers; final pair coherent (`platform_tenant`), **no torn pair**, zero rows with half a reference |
| 14 | Rollback after failed validation | **PASS** | a valid create + an invalid create in one tx → row count unchanged, *both* rows absent |
| 15 | API/repository consistency | **PASS** | repository refuses first with a 422-shaped field error; raw `23514` never reaches the caller; the DB still backstops a write that bypasses the repository |

**On cases 8 and 9 — a correction to my own first attempt.** I initially asserted the planner would *apply* the CHECK change. It does not, by design: `BuildMigration` classifies a changed CHECK expression as `expression_mismatch` / `warning`, puts it in **Review**, and emits **no SQL** (dumped from a real plan: `APPLIED=[]`, `REVIEW=[expression_mismatch …]`, SQL empty; the generated migration comments it out). The reason is sound and already documented in `TestPopulatedMigration_ChangeDynamicLinkTargets_PG`: a CHECK can only be changed by dropping and recreating it, and the window between the two accepts anything. My assertions were the defect, not the planner; they now assert the real contract via `assertCheckChangeIsReviewOnly`, plus the operator-applied outcome in both directions.

### 8.3 Database concurrency evidence, and the one invariant that does not hold

**Answering the brief's questions directly:**

- **Is referential integrity guaranteed by the database?** No — only the *type domain* and *pair completeness* are. Existence is application-checked at write time only.
- **Are type and id always validated as a pair?** Yes — in the application (case 11) *and* by a database CHECK that backstops a write bypassing it (case 15).
- **Does RLS prevent referencing another tenant's record?** Yes (case 4), and the refusal is indistinguishable from "does not exist", so it leaks nothing.
- **What happens if the target is deleted after validation but before commit?** **An orphan is created.** Proven by deliberate interleaving, not a timing race: the referencing transaction is held open past its validation probe, a genuinely separate connection deletes the target and commits, then the referencing transaction commits. Both succeed. Test log: `a target deleted after validation but before commit DOES leave an orphaned polymorphic reference.` **Cause:** `visibleIDs` (`contrib/pgx/link_references.go:173`) probes with an unlocked `SELECT id …`; a real FK would take a `KEY SHARE` row lock and make the concurrent `DELETE` block.
- **Can concurrent operations leave orphaned references?** Yes, by the same mechanism.
- **Does the design intentionally allow dangling references?** It is an accepted consequence rather than an intent: `checkDynamicLinkReferences`' own doc comment calls the runtime check what "replaces referential integrity", and `Delete` (`contrib/pgx/repo.go:568`) is a bare `DELETE … WHERE id = $1` with no reverse-reference guard. The asymmetry is demonstrated side by side in case 5: deleting a target referenced by the **Link** field `owner` is refused by PostgreSQL (`business_popcheck_owner_fkey`, `23503`); deleting one referenced only by the **DynamicLink** field succeeds, and the referencing row survives, still readable, still pointing at nothing.
- **If dangling references are allowed, how are they detected?** Not automatically — nothing reports them at read time (the row reads back cleanly, which is what makes the condition quiet). They are, however, *cheaply detectable*, which is what the `(type, id)` index exists for. The test asserts the audit query finds exactly the one orphan it created:
  ```sql
  SELECT count(*) FROM business_popcheck b
  WHERE b.attached_to_type = 'iam_user' AND b.attached_to IS NOT NULL
    AND NOT EXISTS (SELECT 1 FROM iam_user u WHERE u.id = b.attached_to);
  ```

**Tenant isolation held throughout.** Both concurrency tests re-assert the boundary against ground truth afterwards (`tenant scope intact: A sees 4/4, B sees 1/1`). **No tenant-isolation regression appeared** — the brief's stop condition was not triggered. Dynamic Link tests were run with `-count=3`: stable, no flakes.

**Why no fix was implemented, and the alternatives.** Closing the window is an architectural change, which the brief reserves for review. The options, with their costs:

1. **`SELECT … FOR KEY SHARE` in `visibleIDs`** — smallest change; makes the probe behave like an FK for the duration of the transaction. Cost: takes row locks on target tables during every Link/DynamicLink validation, so a hot target row (a tenant, a popular user) becomes a contention point, and lock ordering across multiple targets introduces deadlock risk. Also only protects writes, not deletes that happen later.
2. **Reverse-reference guard in `Delete`** — scan each polymorphic referrer before deleting. Cost: `Delete` must know every entity that may point at this one (a reverse index the compiler could build), and it is still racy against a concurrent insert unless combined with (1).
3. **Per-target FK columns instead of one polymorphic pair** — real referential integrity, at the cost of abandoning the polymorphic design.
4. **Accept and detect** — keep write-time validation, add a scheduled orphan audit using the existing `(type, id)` index, and decide a policy (report / null out / block). Cost: eventual rather than immediate consistency.

**Recommendation: (4), with (2) if immediate protection is wanted on the delete path.** It preserves the design, needs no locking, and the index it depends on already exists. This is a release risk to decide on, not a defect to patch silently.

---

## 9. PostgreSQL 15 / 16 — UNVERIFIED (execution), PASS (static review)

**Status: UNVERIFIED by execution.** Not claimed otherwise.

- **CI matrix does cover both.** `.github/workflows/ci.yml` runs `go test ./...` against `postgres:15` and `postgres:16` (`fail-fast: false`), plus a `postgres:16` `-race` job. **Per the brief, a workflow definition is not evidence** — no run of it is cited here, and running it would require pushing, which was a stop condition at the time of the review.
- **Cannot be executed locally.** No container runtime (`docker`, `podman`, `nerdctl`, `lxc`, `proot-distro` — all absent). The Termux `aarch64` repo offers only PostgreSQL **17** (glibc) and **18.7**; neither 15 nor 16 is obtainable. Only 18.7 is installed.
- **Static review — every construct the gate uses, independently checked against the live catalog:** `pg_roles.rolsuper/.rolcreaterole`, `rolbypassrls` (9.5), `pg_has_role(name, oid, 'MEMBER')` (oid overload present — 6 `pg_has_role` procs), `pg_class.relrowsecurity` (9.5), `relkind IN ('r','p')` (10), `pg_get_userbyid()`, `array_agg(… ORDER BY …)` (9.0), array slice `[1:3]`, and `LIKE 'pg\_%'` (verified: `'pg_catalog'` matches, `'pgx_other'` does not; `standard_conforming_strings = on`). **Nothing requires 16.**
- **The one real version trap is guarded by a test.** `pg_has_role(…, 'SET')` arrived in PostgreSQL 16; on 15 it fails with *unrecognized privilege type*, and because the gate runs at startup the result would be a server that cannot boot against a supported database. `TestRoleSafety_AvoidsPostgres16OnlyPrivilegeTypes` fails the build if anyone narrows `'MEMBER'` to `'SET'`/`'USAGE'` without raising the floor — **PASS** (`all 3 pg_has_role references … use the version-portable 'MEMBER' privilege type`).
- `TestRoleSafety_CatalogQueriesRunOnThisServer` executes the gate's two *real* queries (not copies) — **PASS on PostgreSQL 18.7**. On a 15 or 16 server it converts the floor from a documented claim into an executed one with no further work.

**Exact steps to verify:** (a) run the existing CI matrix — requires a push, so it is the operator's call; or (b) locally, `docker run --rm -e POSTGRES_USER=admin -e POSTGRES_PASSWORD=admin -e POSTGRES_DB=awo -p 5432:5432 postgres:15` (then `:16`), then `TEST_DATABASE_URL=postgres://admin:admin@localhost:5432/awo?sslmode=disable REDIS_URL=redis://localhost:6379 go test ./... -count=1` on a host with a container runtime.

---

## 10. Real AMIS browser acceptance — BLOCKED

**Status: BLOCKED. Not verified, and not claimable in this environment.**

No browser can be run here, and this is a hard environmental limit rather than a missing step:

- No browser or driver installed: `chromium`, `chromium-browser`, `google-chrome`, `firefox`, `playwright`, `chromedriver`, `geckodriver` — all absent.
- **None is obtainable:** `apt-cache search chromium|firefox` on this Termux `aarch64` host returns no browser package (only `ffsend`, unrelated).
- No X server and no display (`DISPLAY` unset; no `Xvfb`, no `termux-x11`), and no container runtime to supply one.
- No `playwright`/`puppeteer`/`selenium` in `web/node_modules`. Node v26.15.0 is present, but Node alone is not a browser.

**What exists today is explicitly *not* this gate.** `web/form-navigation.test.cjs` says so in its own header: it unit-tests three pure functions under plain Node with *"no DOM and no real amis SDK"*. Per the brief, that is not proof AMIS renders. A prior session did drive the real amis v6.7.0 SDK inside **jsdom**, but that harness was never committed (it needed a new `jsdom` devDependency) — and jsdom has no layout or paint engine, so even it cannot substantiate *rendering*; at best it substantiates DOM-level interaction.

**Therefore none of the nine required demonstrations** — form/list/detail rendering, link-picker search, search-term substitution, options displayed and selectable, selection persisted through the API, Dynamic Link selection, field-level permissions reflected in the UI — **is verified.**

**Minimum tooling needed** (not installed; needs approval, per the brief): a Chromium build for the target arch plus a driver — practically, Playwright's bundled Chromium (`npm i -D @playwright/test && npx playwright install chromium`, ~300 MB) on an `x86_64`/`aarch64` Linux host with a display or `--headless=new`; plus a test that boots the real server, serves `web/dist`, and drives the real pages. On this device the realistic route is CI or a workstation, not Termux.

---

## 11. Release-gate summary

| Gate | Status |
|---|---|
| Three reported populated-migration failures | **PASS** (§3, §4) |
| Dynamic Link integrity, cases 1–15 | **PASS** (§8.2) |
| Dynamic Link referential integrity over time | **CHARACTERISED — accepted trade-off, decision required** (§8.3) |
| Tenant isolation under concurrency | **PASS** (§8.3) |
| `gofmt` / `go vet` / `go build` | **PASS** (§12) |
| Full Go regression suite | **PASS** (§12) |
| PostgreSQL 15 / 16 | **UNVERIFIED** (§9) |
| Real AMIS browser acceptance | **BLOCKED** (§10) |

**Sprint 3.1 is therefore NOT complete.** Two required gates remain unverified, and the Dynamic Link orphan trade-off needs an explicit decision. Nothing here should be read as release readiness.

---

## 12. Final regression results

| Command | Result |
|---|---|
| `gofmt -l .` | **PASS** — no output |
| `go vet ./...` | **PASS** — exit 0 |
| `go build ./...` | **PASS** — exit 0 |
| `go test ./cmd/migrate/ -run 'TestDynamicLink' -count=3` | **PASS** — `ok awo.so/awo/cmd/migrate 44.669s`, no flakes |
| `go test ./bootstrap/ -run 'TestRoleSafety' -count=1` | **PASS** — 2/2 |
| `go test ./... -count=1 -p 2` | **PASS** — every package `ok`, zero failures (incl. `cmd/migrate 69.572s`, `migration/backfill`, `bootstrap`, `contrib/pgx`, `api/router`, `api/service`) |

**One infrastructure incident, recorded for honesty:** an earlier attempt at the full suite aborted when the PostgreSQL **postmaster was OOM-killed** mid-run (`terminating connection due to unexpected postmaster exit`, SQLSTATE 57P01; the host had ~134 MB free with 3.6 GB swap in use). Every downstream failure in that run was `connection refused`, not a code defect. Postgres was restarted, the test database re-verified intact (31 tables), and the suite re-run to completion — green, as above. This is a device memory limit, not a repository problem.

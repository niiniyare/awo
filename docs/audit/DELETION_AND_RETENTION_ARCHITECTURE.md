# Deletion, Retention and Referential Integrity — Architecture (Validated)

**Status:** Architecture validation and implementation-ready specification. **No implementation.**
**Revision:** 2 — supersedes revision 1 (2026-12-21, investigation).
**Date:** 2026-12-21
**Branch:** `main` — **HEAD:** `dd5b1dd` (== `origin/main`)
**Working tree:** `M docs/audit/MVP_SPRINT3_1_VERIFICATION_REPORT.md`,
`?? dump.sql` (provenance unknown — **not inspected destructively, not modified, not removed**),
`?? docs/audit/DELETION_AND_RETENTION_ARCHITECTURE.md` (this file).
**Scope:** documentation only. No Go, SQL, migration, API, repository, test or dependency change.

## Evidence tags

| Tag | Meaning |
|---|---|
| **[EXISTS]** | Verified in the repository at `dd5b1dd`, cited with `file:line` |
| **[VERIFIED-EXP]** | PostgreSQL behaviour **proven experimentally** in this session, in a disposable database (§4.2) |
| **[TESTED]** | Covered by an existing test in the repository, named |
| **[PROPOSED]** | Design. Not built, not proven |
| **[ASSUMPTION]** | Believed but **not** verified — carries risk |

> **Revision 2 changed the conclusion of revision 1 in one important respect.** Revision 1
> recommended the `FOR SHARE` probe as a one-call-site change. That is **wrong as stated**:
> §4.3 shows the probe runs inside `withReadTx`, which *commits its own transaction and
> releases the lock* whenever the caller is not already inside `WithTx`. The lock protocol is
> only sound if the write path guarantees an enclosing transaction. That prerequisite is now
> the first implementation task (§14).

---

## 1. Executive summary of changes from revision 1

| # | Revision 1 said | Revision 2 says | Why |
|---|---|---|---|
| 1 | `FOR SHARE` closes both races "at one call site" | **Conditionally correct.** Sound only inside `WithTx`; `withReadTx` otherwise commits and drops the lock before the write | §4.3 — `contrib/pgx/repo.go:933` |
| 2 | Lock reasoning derived from PostgreSQL's documented matrix | **Now proven experimentally** — 8 experiments, including the decisive E5 | §4.2 |
| 3 | Unique reuse: recommend `ReuseForbidden`, allow opt-in partial unique indexes | **`ReuseForbidden` only.** Partial unique indexes removed from the design entirely | Ratified **D1** |
| 4 | Break-glass `Active → HardDeleted` for GDPR | **Removed.** Replaced by separately authorised, audited **anonymization** | Ratified **D2** |
| 5 | Soft delete defaults on for tenant-scoped business entities | **Explicit opt-in only.** No scope-derived default | Ratified **D3** |
| 6 | Reverse-reference blocking policy configurable per entity | **`RestrictAlways`, fixed** | Ratified **D4** |
| 7 | Nine read paths; "reflective test" proposed | **Ten** paths (LinkResolver missed), and the reflective test is **rejected** as insufficient | §7 |
| 8 | — | **New:** `BulkUpdate` performs no reference validation at all | §4.4 |
| 9 | — | **New:** anonymization has a working precedent in-tree (`audit_retention_role`) | §6.1 |
| 10 | — | **New:** 12-scenario concurrency test matrix, fully specified | §5 |

**Bottom line.** The architecture is sound and implementable, but **not** in the order revision 1
implied. The first task is not soft delete and not the lock mode — it is making reference
validation and the reference write provably share one transaction. Until that holds, no locking
strategy of any mode can guarantee integrity.

---

## 2. Ratified decisions

| ID | Decision | Status in this document |
|---|---|---|
| **D1** | `ReuseForbidden` — soft-deleted rows keep participating in all unique constraints | §9.3. Partial unique indexes **removed** from the design |
| **D2** | No physical-delete break-glass; exceptional erasure is **anonymization** | §6 — new section |
| **D3** | Soft delete is **explicit opt-in** in metadata; undeclared ⇒ disabled | §3 |
| **D4** | `RestrictAlways` — any reference blocks hard deletion, active or soft-deleted | §8.2 |
| **D5** | Retention defaults to zero = indefinite; no automatic physical deletion | §8 |
| **D6** | `FOR SHARE` preferred but **conditional** on proving the full protocol and contention | §4 — **not** treated as decided |

---

## 3. Metadata contract (D3 — explicit opt-in)

**[PROPOSED]**

```go
// def — PROPOSED. Absent ⇒ soft delete DISABLED. There is no scope-derived default.
type SystemDefinition struct {
    // ...
    SoftDelete *SoftDeletePolicy
    Anonymize  *AnonymizationPolicy // §6
}

type SoftDeletePolicy struct {
    // Enabled must be set true explicitly. A non-nil policy with Enabled
    // false is a compile error, not a silent disable — an operator writing a
    // policy block meant to enable something.
    Enabled bool

    // RetentionDays: 0 (the zero value, and therefore the default) means
    // retain indefinitely. D5.
    RetentionDays int

    // LegalHold blocks hard deletion regardless of elapsed retention.
    LegalHold LegalHold // HoldNone | HoldAccounting | HoldStatutory
}
```

**Default semantics, stated unambiguously:** a `SystemDefinition` with no `SoftDelete` field
gets **no `deleted_at` column**, **no predicate injection**, and its `Delete` stays a physical
`DELETE` exactly as today. Soft delete is additive and opt-in; nothing acquires it by being
tenant-scoped, by being a business entity, or by any other inference.

### 3.1 Compiler validation required **[PROPOSED]**

The compiler must reject, at build time:

| # | Invalid combination | Reason |
|---|---|---|
| 1 | `SoftDelete.Enabled` on an entity with `Scope == ScopeSystem` and no `tenant_id` | Purge and RLS scoping both assume tenant attribution |
| 2 | `SoftDelete` on `platform_audit_log` or any partitioned append-only table | Retention is partition drop (`platform/audit/definition.go:12`) |
| 3 | `RetentionDays > 0` with `LegalHold != HoldNone` | Contradictory — a hold means "never", a retention means "eventually" |
| 4 | `Anonymize` referencing a field the entity does not declare | Typo protection |
| 5 | `Anonymize` on a `Required` field with no replacement value | Would violate `NOT NULL` |
| 6 | A field named `deleted_at`/`deleted_by`/`deletion_reason`/`deletion_request_id` | Must be added to `reservedColumns` (`registry/registry.go:438`) |
| 7 | `SoftDelete.Enabled` on an entity that is the target of a Link from a **non**-soft-delete-aware entity | Warning, not error — §4.6 explains the lock-mode consequence |

**[EXISTS]** The validation hook exists: `registry.validateEntity` already produces exactly this
shape of error (`registry/registry.go:415` and the `reservedColumns` check it performs).

### 3.2 Entities that must NOT opt in

**[EXISTS]** — verified present in the live database and in definitions:

| Entity | Why not |
|---|---|
| `platform_audit_log` (+ monthly partitions) | Append-only; `platform/audit/definition.go:12` — never deleted by the application |
| `events_outbox` | Global, no RLS, has its own terminal states (`delivered_at`, `dead_at`) |
| `iam_session`, `iam_api_token` | Expiry *is* the lifecycle |
| `iam_user_role`, `casbin_rule`, `iam_role_permissions` | **Security.** A soft-deleted grant that still satisfies a query is privilege escalation |
| `schema_migrations`, `platform_audit_migration_log` | Migration bookkeeping |
| `platform_audit_checkpoint`, `platform_audit_config` | Infrastructure |

With D3 (explicit opt-in) these are safe **by construction** — they cannot acquire soft delete
by accident, which is precisely why D3 is the right default.

---

## 4. Locking and concurrency — validation

### 4.1 The ten questions, answered with code references

| # | Question | Answer | Evidence |
|---|---|---|---|
| 1 | Does reference validation execute **inside the same transaction** as the reference write? | **Only when the caller already opened one.** `EntityService.Create` (`api/service/entity.go:143`) and `Update` (`:201`) do wrap in `repo.WithTx`, so the standard API path is safe. `Repository.Create`/`Update` themselves do **not** open a transaction | `contrib/pgx/repo.go:333`, `:426`; validators called at `:343`, `:346`, `:431`, `:434` |
| 2 | Is the target lock **retained until commit**? | **Not guaranteed.** `checkLinkReferences` runs inside `r.withReadTx` (`link_references.go:138`), whose implementation `withTenantReadTx` **commits its own transaction** (`repo.go:971`) when the caller was not already in one — releasing any row lock *before* the INSERT | `contrib/pgx/repo.go:933-975` |
| 3 | Can any write path **bypass** the validator? | **Yes — `BulkUpdate`.** It validates only that a field is writable (`checkWritableField`, `repo.go:513`), never that a reference resolves | `contrib/pgx/repo.go:747` — §4.4 |
| 4 | Do ordinary Link and Dynamic Link use the **same** validation path? | **Partly.** Two separate entry points (`checkLinkReferences:100`, `checkDynamicLinkReferences:304`) that converge on **one** probe, `visibleIDs:173`. They are **separate `withReadTx` calls**, which matters for lock ordering | `link_references.go:141`, `:389` |
| 5 | Target soft-deleted concurrently? | Today: impossible (no soft delete). Under the proposal **with `FOR KEY SHARE`: not prevented**; **with `FOR SHARE`: prevented** | **[VERIFIED-EXP]** E1, E2 |
| 6 | Target hard-deleted concurrently? | Ordinary Link: **prevented** by the FK's implicit `KEY SHARE`. Dynamic Link: **not prevented** — the documented orphan window | **[VERIFIED-EXP]** E4; **[TESTED]** `TestDynamicLink_ConcurrentCreateAndTargetDelete_PG` |
| 7 | Can a target be restored while purge processes it? | **[PROPOSED]** No, if purge takes `FOR UPDATE` first (§4.7); restore then blocks and finds the row gone → must surface as `NotFound`, not a 500 |
| 8 | Are multiple target locks acquired in **deterministic order**? | **Partially, and not globally.** Dynamic Link sorts field names (`link_references.go:321 sort.Strings`); ordinary Link uses declaration order (`:51`); but the two run as **separate passes**, Link always first | §4.5 |
| 9 | Can self-referencing entities deadlock? | **[PROPOSED]** Not from a single statement (`WHERE id = ANY($1)` locks in scan order, consistent for one plan), but **yes across the two passes** | §4.5 |
| 10 | Does the proposal unnecessarily serialize ordinary updates? | **Yes — proven.** `FOR SHARE` blocks *any* update of the target row, not only deletions | **[VERIFIED-EXP]** E8 |

### 4.2 PostgreSQL lock behaviour — verified experimentally **[VERIFIED-EXP]**

Run in this session against **PostgreSQL 18.7**, in a disposable database (`awo_lockexp`,
created and dropped within the session; **no project data touched**). Method: session A holds a
lock inside an open transaction; session B attempts the conflicting operation with
`lock_timeout = '2s'`. "BLOCKED" = B timed out ⇒ the locks conflict.

| # | Holder (session A) | Contender (session B) | Result |
|---|---|---|---|
| **E1** | `SELECT … FOR SHARE` | `UPDATE … SET deleted_at = now()` (**soft delete**) | **BLOCKED** |
| **E2** | `SELECT … FOR KEY SHARE` | `UPDATE … SET deleted_at = now()` (**soft delete**) | **PROCEEDED** |
| **E3** | `SELECT … FOR SHARE` | `DELETE` (**hard delete**) | **BLOCKED** |
| **E4** | `INSERT` of a child row with an **FK** | `DELETE` parent (**hard delete**) | **BLOCKED** |
| **E5** | `INSERT` of a child row with an **FK** | `UPDATE … SET deleted_at` (**soft delete**) | **PROCEEDED** |
| **E6** | `SELECT … FOR SHARE` | `SELECT … FOR SHARE` (second referrer) | **PROCEEDED** |
| **E7** | `SELECT … FOR KEY SHARE` | `DELETE` (**hard delete**) | **BLOCKED** |
| **E8** | `SELECT … FOR SHARE` | `UPDATE … SET val = val+1` (**ordinary edit**) | **BLOCKED** |

**What these establish:**

- **E5 is the decisive result.** *A foreign key does not protect a referenced row against soft
  deletion.* This is the single most important fact in the design: introducing soft delete
  creates a new integrity hole for **ordinary Link** fields that does not exist today, and which
  **no foreign key can close**. Any plan that treats Dynamic Link as "the risky one" ships it.
- **E1 + E2** settle the lock mode: `FOR KEY SHARE` is insufficient; `FOR SHARE` is the weakest
  mode that covers both soft and hard deletion.
- **E6** confirms concurrent referrers to the same target do **not** block each other — the
  common case stays parallel. This materially limits the contention cost.
- **E8** confirms the cost is real: `FOR SHARE` *does* serialize ordinary business edits of a
  referenced row. This is the trade-off requiring approval, and it is now measured, not assumed.

### 4.3 The blocking prerequisite — `withReadTx` releases the lock **[EXISTS]**

`contrib/pgx/repo.go:933`:

```go
func withTenantReadTx(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context) error) error {
	existing := connFromContext(ctx, pool)
	if existing.InTx() {
		return fn(ctx)            // ← joins the caller's tx: lock survives to commit
	}
	tc, ok := tenant.TryFromContext(ctx)
	if !ok {
		return fn(ctx)            // ← NO transaction at all: FOR SHARE would be pointless
	}
	pgxTx, err := pool.BeginTx(ctx, pgxlib.TxOptions{})
	// ...
	if err := fn(txCtx); err != nil { return err }
	if err := pgxTx.Commit(ctx); err != nil { return err }   // ← LOCK RELEASED HERE
	// ...
}
```

Three distinct behaviours, only one of which is lock-safe:

| Caller state | Behaviour | `FOR SHARE` sound? |
|---|---|---|
| Inside `repo.WithTx` | Joins the transaction | **Yes** |
| Has tenant context, no transaction | Opens a tx, validates, **commits** | **No** — lock dropped before the write |
| No tenant context | Runs on the bare pool, no transaction | **No** — no lock at all |

**[EXISTS]** The standard API path is safe today because `EntityService.Create`
(`api/service/entity.go:143`) and `Update` (`:201`) wrap the repository call in
`s.repo.WithTx`, and `BulkCreate` wraps itself (`contrib/pgx/repo.go:595`).

**[PROPOSED] Prerequisite P-1.** Before any lock mode is relied upon, `Repository.Create`,
`Update` and any other reference-writing path must **guarantee** an enclosing transaction —
either by opening one themselves when absent, or by failing closed when absent. The current
"join if present, otherwise open a short-lived one and commit" is correct for a *read* and
unsound for a *lock*. This is the first implementation task (§14).

> **[ASSUMPTION] flagged.** Revision 1 asserted the `FOR SHARE` change was confined to
> `visibleIDs:173`. It is not. It additionally requires P-1, and P-1 touches the transaction
> contract of every write path.

### 4.4 `BulkUpdate` bypasses reference validation entirely **[EXISTS]**

`contrib/pgx/repo.go:747` builds `UPDATE … SET …` directly. It calls `checkWritableField`
(`:513`) — which **explicitly permits** declared Link fields and Dynamic Link type columns — and
never calls `checkLinkReferences` or `checkDynamicLinkReferences`.

**Current exposure: latent, not live.** `BulkUpdate` is not reachable from the HTTP API. Its
only callers are `platform/iam/service.go:340,413` (setting `revoked_at` on sessions) and
`platform/notifications/service.go:112` (marking read) — neither patches a reference field.

**Why it still matters:** for an ordinary Link, the FK would catch a *nonexistent* target but
**not a cross-tenant one** — PostgreSQL evaluates FK checks with RLS bypassed, which
`contrib/pgx/repo.go:340` already documents as the reason application validation exists at all.
For a Dynamic Link, only the type CHECK applies; an arbitrary UUID with a permitted type passes
completely.

**[PROPOSED]** `BulkUpdate` must either validate references or refuse patches touching Link /
DynamicLink / type columns. Refusing is the smaller change and loses nothing its current callers
need.

### 4.5 Lock ordering and deadlock **[EXISTS] + [PROPOSED]**

Current ordering:

| Scope | Order | Deterministic? |
|---|---|---|
| Ids within one Link field | `WHERE id = ANY($1)` — one statement, scan order | Yes, for a given plan |
| Across ordinary Link fields | Field **declaration** order (`link_references.go:51`) | Yes, per entity |
| Across Dynamic Link fields | **Sorted** field name (`link_references.go:321`) | Yes, per entity |
| **Between the two passes** | Link always first (`repo.go:343` then `:346`) | Yes, per entity |
| **Across different entities** | Each entity has its own declaration order | **No** |

The residual deadlock is cross-entity: entity *P* declares `(customer, vendor)`, entity *Q*
declares `(vendor, customer)`; concurrent writes to the same two target rows acquire them in
opposite order.

**[PROPOSED] Requirement L-1.** Unify the two validators into **one** pass that collects every
target `(table_name, id)` — Link, LinkList and DynamicLink alike — sorts globally by
`(table_name, id)`, and locks in that order in a single `withReadTx`. This is a *global* order
independent of entity declaration, and it also fixes question 9 (self-reference) because a
self-referencing entity's targets sort into the same sequence as any other writer's.

### 4.6 Lock mode per target class — do not over-lock

The design must not impose stronger locking than necessary. Derived from §4.2:

| Target class | Hard-delete risk | Soft-delete risk | Required probe | Rationale |
|---|---|---|---|---|
| **Ordinary Link → soft-delete-enabled** | Covered by FK (E4) | **Real** (E5) | **`FOR SHARE`** | Only the explicit probe closes E5 |
| **Dynamic Link → soft-delete-enabled** | Real | **Real** | **`FOR SHARE`** | No FK at all |
| **Ordinary Link → NOT soft-delete-enabled** | Covered by FK (E4) | n/a | **none** | The FK already does it; adding a probe is pure contention |
| **Dynamic Link → NOT soft-delete-enabled** | Real | n/a | **`FOR KEY SHARE`** | Sufficient (E7), and weaker than `FOR SHARE` |

**[PROPOSED]** The lock mode is therefore a **property of the target entity's policy**, resolved
at compile time from the reverse-reference registry (§4.8) — not a global constant. Under D3
(explicit opt-in) most entities will be in the bottom two rows, so the contention surface is
narrow by default. **This is the strongest argument for D3.**

### 4.7 Transaction protocol for hard delete / purge **[PROPOSED]**

```mermaid
sequenceDiagram
    participant W as Purge worker
    participant DB as PostgreSQL
    participant A as Tx creating a reference

    W->>DB: BEGIN; set_tenant_context(t)
    W->>DB: SELECT 1 FROM target WHERE id=$1 FOR UPDATE
    Note over W,DB: FOR UPDATE conflicts with A's FOR SHARE (E3/E8)<br/>exactly one proceeds
    W->>DB: re-check deleted_at IS NOT NULL AND retention elapsed AND no legal hold
    W->>DB: reverse-reference scan (registry-driven, RestrictAlways)
    alt blocked or ineligible
        W->>DB: ROLLBACK (skip; retry next cycle)
    else eligible
        W->>DB: INSERT audit row
        W->>DB: DELETE FROM target WHERE id=$1
        W->>DB: COMMIT
    end
    A->>DB: (unblocks) FOR SHARE returns 0 rows → clean 422
```

Lock **before** scanning is what makes the scan sound: it conflicts with the referencing
transaction's probe, so no reference can commit between the scan and the delete. Scanning first
would reintroduce the race. For ordinary Link the FK remains an independent backstop (E4).

### 4.8 Reverse-reference registry **[PROPOSED]**

Derived at compile time by inverting `EntitySchema.LinkTargets` (`compiler/schema.go:200`) and
`EntitySchema.DynamicLookups` (`:215`) — both **[EXISTS]**.

```go
type ReverseRef struct {
    SourceEntity, SourceTable string
    Field                     string
    Kind                      RefKind // RefLink | RefLinkList | RefDynamicLink
    TypeColumn                string  // DynamicLink only
    Nullable                  bool
    SourceIsSoftDeletable     bool    // D4: irrelevant for blocking, needed for reporting
}
// CompiledSchema.ReverseRefs map[targetEntity][]ReverseRef
```

It answers all six questions the brief asks of it, drives the purge eligibility query, and
supplies the per-target lock mode of §4.6.

### 4.9 Contention — specification, not a claim

**No performance claim is made.** E8 proves conflict exists; it does not quantify impact.

**Hot-target scenarios:** `platform_tenant` (referenced by nearly every entity),
a shared `iam_user` (assignee/owner), a popular customer or product on a high-write entity.

**Expected transaction duration** is the governing variable: the probe holds the lock from
validation to commit, which under `EntityService.Create` includes the INSERT, the audit write
and the outbox publish (`api/service/entity.go:143-170`) — all local, no network. Sub-millisecond
in principle; **unmeasured**.

**[PROPOSED] Benchmark specification** (requires no repository change):

1. Disposable database; one `parent` row; `child` with an FK plus a DynamicLink pair.
2. *N* ∈ {1, 2, 4, 8, 16} concurrent writers inserting children referencing the **same** parent.
3. Measure p50/p95/p99 insert latency and throughput with (a) bare `SELECT`, (b) `FOR KEY SHARE`,
   (c) `FOR SHARE`.
4. Repeat with a concurrent writer performing ordinary `UPDATE`s of the parent at 10/s — this is
   the E8 interaction and the case most likely to hurt.
5. **Gate:** adopt `FOR SHARE` only if p99 degradation under (c) vs (a) at *N*=8 is within an
   agreed budget. **E6 predicts (c) ≈ (a) when no writer updates the parent**, so step 4 is the
   real test.

**Lock timeout and error mapping [PROPOSED]:** set a bounded `lock_timeout` on the probe;
PostgreSQL raises `55P03 lock_not_available`, which `internal/dberr` should map to **HTTP 409
Conflict** with a retryable hint — never a 500, and never a silent success.

**Metrics [PROPOSED]:** probe wait-time histogram per target table; `55P03` counter per entity;
purge skip-reason counter. The existing `observability/` package is the home.

---

## 5. Concurrency test matrix **[PROPOSED]** — specification only

Real PostgreSQL, two or more **separate pooled connections**, deterministic channel
synchronisation (never `time.Sleep`). The in-tree model to follow is **[TESTED]**
`TestDynamicLink_ConcurrentCreateAndTargetDelete_PG`
(`cmd/migrate/dynamic_link_integrity_pg_test.go:544`). Every scenario runs through the
restricted RLS role (`restrictedPool`, `cmd/migrate/populated_migration_pg_test.go:334`).

Shorthand: **T** = target row, **R** = referencing row. "Blocks" = the statement waits.

| # | Scenario | Initial state | Tx A | Tx B | Required lock behaviour | Expected outcome | Final state |
|---|---|---|---|---|---|---|---|
| **C1** | Ordinary Link create vs **soft** delete | T active | BEGIN; validate+insert R→T; hold | soft-delete T | B **blocks** on A's `FOR SHARE` | A commits; B then commits | R→T valid; T soft-deleted. **No reference to a soft-deleted target was created** |
| **C2** | Dynamic Link create vs **soft** delete | T active | as C1, DynamicLink | soft-delete T | B **blocks** | A commits; B commits | as C1 |
| **C3** | Ordinary Link create vs **hard** delete | T active, soft-deleted, retention elapsed | validate+insert R→T; hold | hard-delete T | B **blocks** (FK `KEY SHARE` **and** probe) | A commits; **B fails `23503`** | R→T intact; T present |
| **C4** | Dynamic Link create vs **hard** delete | as C3 | as C3, DynamicLink | hard-delete T | B **blocks** on probe only (no FK) | A commits; B's reverse scan finds R ⇒ **skip** | **No orphan.** This is the Sprint 3.1 regression test |
| **C5** | Two simultaneous references to the same T | T active | validate+insert R1→T | validate+insert R2→T | **Neither blocks** (E6) | **Both commit** | R1, R2 both →T. Guards against over-locking |
| **C6** | Multiple targets, opposite input order | T1, T2 active | reference [T1,T2] | reference [T2,T1] | Global `(table,id)` sort ⇒ same order | **Both commit, no deadlock** | Both references valid. Proves L-1 |
| **C7** | Restore vs purge | T soft-deleted, eligible, unreferenced | restore T | purge T | One takes `FOR UPDATE` first | Whichever is second observes the other's effect | If purge wins: restore ⇒ **`NotFound`, not 500**. If restore wins: purge ⇒ **skip** (no longer soft-deleted) |
| **C8** | Soft delete vs restore | T soft-deleted | restore T | soft-delete T | Both `FOR NO KEY UPDATE` ⇒ serialise | Both commit, serialised | Final state = last committed; **never a half state** |
| **C9** | Reference update A→B vs soft delete of B | T<sub>A</sub>, T<sub>B</sub> active; R→T<sub>A</sub> | repoint R to T<sub>B</sub> | soft-delete T<sub>B</sub> | B **blocks** on A's probe of T<sub>B</sub> | A commits; B commits | R→T<sub>B</sub>; T<sub>B</sub> soft-deleted. No *new* reference to a soft-deleted row |
| **C10** | Self-referencing entity | E references E; rows X, Y | X→Y | Y→X | Global sort ⇒ same order | **Both commit, no deadlock** | Both references valid |
| **C11** | Non-soft-delete target, ordinary Link | T not soft-delete-enabled | insert R→T | ordinary `UPDATE` of T | **Must NOT block** (no probe — §4.6) | Both commit | Proves the design does not over-lock |
| **C12** | Hard delete vs reference created *after* the reverse scan | T soft-deleted, eligible, unreferenced | purge: lock T, scan (clean) | insert R→T | B **blocks** on A's `FOR UPDATE` | A deletes+commits; **B's probe finds nothing ⇒ 422** | **No orphan.** The core TOCTOU test |
| **C13** | Bulk create, mixed valid/invalid refs | T1 active, T2 absent | `BulkCreate` [R1→T1, R2→T2] | — | — | Whole batch rolls back | **[TESTED]** pattern: `TestEntityService_PG_CreateBatch_ValidationFailure_…` |
| **C14** | Tenant isolation under all of the above | T in tenant B | tenant A references T | — | — | **422**, indistinguishable from "not found" | **[TESTED]** pattern: Sprint 3.1 case 4 |

**C4 and C12 are the two that justify the whole design.** C5 and C11 are the guard rails against
over-locking — they must **fail** if someone applies `FOR SHARE` indiscriminately.

---

## 6. Anonymization architecture (D2) — replaces break-glass hard delete

### 6.1 There is already a working precedent in-tree **[EXISTS]**

`platform/audit/migrations/001_platform_audit_log.up.sql:20-37` creates a dedicated role:

```sql
CREATE ROLE audit_retention_role NOLOGIN;
COMMENT ON ROLE audit_retention_role IS
    'Dedicated PostgreSQL role for GDPR anonymization of platform_audit_log rows. '
    'Grants UPDATE (to null PII columns: actor_id, ip_address, before_data, after_data) '
    'and DELETE (for partition archival). NOLOGIN — granted to DBA users explicitly.';
```

Verified present in the live cluster (`\du` lists `audit_retention_role`, *Cannot login*).
**[TESTED]** `TestAuditRetentionRole_PrivilegesUnchanged_PG` guards its grants.

This establishes, already ratified by the project:

1. Anonymization = **nulling/replacing identified columns**, not deleting rows.
2. It is **separately authorised** — by a distinct PostgreSQL role, not an application flag.
3. It is **separate from archival** (UPDATE vs DELETE are different grants).
4. The PII column set is **named explicitly**, per table.

**[PROPOSED]** Generalise this existing pattern to business entities. Do not invent a second
model. This is the strongest available argument that D2 fits Awo rather than being bolted on.

### 6.2 The five concepts, kept distinct

| Concept | Row | Identifying data | Reversible | Authorisation | Purpose |
|---|---|---|---|---|---|
| **Soft deletion** | Present | **Retained** | **Yes** (restore) | `delete` | Normal removal from view |
| **Anonymization** | **Present** | **Destroyed** | **No, by design** | `anonymize` + role | Erasure request, *keeping* business/accounting records |
| **Hard deletion** | **Gone** | Gone | No | `hard_delete` / purge | Retention expiry on worthless data |
| **Legal retention** | Present | Retained | — | — | Statutory minimum keep period |
| **Legal hold** | Present | Retained | — | — | Indefinite block on deletion *and* anonymization (litigation) |

The crucial distinction D2 forces: **anonymization satisfies an erasure request without
destroying the record.** An invoice must keep its amount, dates, tax and links; it need not keep
the customer's name, email or address. Hard-deleting the invoice would break accounting;
soft-deleting it would retain the PII. Only anonymization satisfies both.

### 6.3 Mechanism comparison

| Option | Strength | Weakness | Verdict |
|---|---|---|---|
| **Entity-level policy only** | One decision per entity | Cannot express "null the email, keep the amount" | Insufficient alone |
| **Field-level declarations only** | Precise | Cannot express cross-field invariants or ordering | Insufficient alone |
| **Custom handlers only** | Maximal power | Unauditable, untestable, no static verification; violates principle 5 | Rejected as the primary mechanism |
| **Declarative metadata + optional handler escape hatch** | Statically verifiable default; handler only where genuinely needed | Two mechanisms | **Recommended** |

### 6.4 Proposed metadata **[PROPOSED]**

```go
type AnonymizationPolicy struct {
    Enabled bool
    Fields  []FieldAnonymization
    // Handler runs AFTER declarative field rules, inside the same transaction,
    // for invariants metadata cannot express. Must be deterministic and must
    // not perform I/O.
    Handler func(ctx context.Context, rec *def.EntityRecord) error
    // Verify is run by the framework after the transition and must report any
    // remaining identifying value. §6.7.
    Verify func(rec *def.EntityRecord) []string
}

type FieldAnonymization struct {
    Field    string
    Strategy AnonStrategy // AnonNull | AnonRedact | AnonTokenize | AnonGeneralize | AnonRetain
    Replacement string    // AnonRedact: e.g. "[redacted]"
}
```

**Strategies, and when each is forced:**

| Strategy | Use | Constraint interaction |
|---|---|---|
| `AnonNull` | Nullable, non-unique PII (phone, notes) | Fails on `NOT NULL` — compiler rejects (§3.1 rule 5) |
| `AnonRedact` | `Required` PII (name → `"[redacted]"`) | Satisfies `NOT NULL`. **Collides with `UNIQUE`** — see §6.5 |
| `AnonTokenize` | `Required` **and** `Unique` PII (email, external ref) | Deterministic, non-reversible token, e.g. `anon-<uuid>@invalid` — preserves uniqueness |
| `AnonGeneralize` | Reduce precision rather than destroy (birth date → year; postcode → district) | Keeps analytic value |
| `AnonRetain` | **Explicitly** keep (invoice amount, tax code, FK ids) | Forces the author to state what survives |

### 6.5 Constraint interaction — the hard part

| Constraint | Problem | Resolution |
|---|---|---|
| `NOT NULL` on PII | `AnonNull` violates it | Compiler rejects at build time; author must choose `AnonRedact`/`AnonTokenize` |
| `UNIQUE` (incl. tenant-scoped) | Two anonymized rows both become `"[redacted]"` ⇒ unique violation | **`AnonTokenize` is mandatory for unique fields.** The compiler must enforce this — it is the single most likely implementation bug |
| **D1 interaction** | Under `ReuseForbidden`, a soft-deleted row still holds its unique value; anonymizing it **frees** the original value | **Intended and desirable**: the only sanctioned way to release a reserved unique value. Must be documented as a user-visible behaviour |
| Link / DynamicLink FKs | Nulling a reference breaks business meaning | **Default `AnonRetain`.** Anonymization must never alter references — D4 reasoning applies unchanged |
| `CHECK` (Select options) | A redacted value is outside the option set | Enum fields are almost never PII; if one is, `AnonRetain` or `AnonGeneralize` |
| Required FK to the anonymized entity | Referrers must stay valid | The row **remains**, so every FK stays satisfied. This is anonymization's structural advantage |

### 6.6 Irreversibility

**[PROPOSED] Anonymization is irreversible by design.** Storing a reversal map would recreate
the personal data the operation exists to destroy, defeating its legal purpose. The record must
carry `anonymized_at` and `anonymized_by`; the audit row records *that* it happened and *which
fields* were transformed — **never the prior values**. This requires an explicit carve-out:
`RunAuditRecord` normally stores a before-snapshot
(`api/service/entity.go:254`), and for anonymization that snapshot **must be suppressed or
sanitized**, or the audit log becomes the leak.

**[EXISTS]** The machinery is present: `audit.Sanitizer` (`audit/sanitizer.go:55 Strip`) already
redacts fields drawn from `FieldDef.Sensitive` and `EntityAuditConfig.AdditionalSensitiveFields`.
Anonymization should reuse it with the anonymized field set.

> **Distinction worth stating:** `FieldDef.Sensitive` (`def/field.go:109`) means *"do not
> disclose"*. Anonymization needs *"identifies a person"*. These overlap but differ — a salary is
> sensitive but not identifying; a customer name is identifying but often not withheld. **Do not
> reuse `Sensitive` as the PII marker**; a separate declaration is required, even though the
> sanitizer plumbing is shared.

### 6.7 Proving the identifying data is gone

The brief asks how to prove removal without destroying required records.

| Layer | Mechanism | Strength |
|---|---|---|
| Compile time | Every field is classified; an unclassified field on an anonymizable entity is a **build error** — no silent omission | Strong |
| Transaction time | After the UPDATE, re-read the row in the same tx and run `Verify`; any remaining value ⇒ **rollback** | Strong |
| Audit | Record entity, id, field list, actor, timestamp — not values | Strong |
| **Backups** | **Cannot be proven.** Restoring a pre-anonymization backup resurrects the data | **Must be stated as a limitation** |
| **External systems / search / cache** | Only provable if an outbox event drives a verified downstream erasure | Partial |

**[PROPOSED]** Emit an `EntityAnonymized` lifecycle event through the existing transactional
outbox (`api/service/entity.go:264` publishes `EventDeleted` the same way) so downstream
consumers can act. **Do not claim erasure from backups or external systems.** Backup retention
windows are an operational policy the architecture can document but not enforce.

### 6.8 Entity-specific policies are mandatory, not optional

Anonymizing `iam_user` (name, email, phone — but the id must survive for `deleted_by`,
`actor_id`, audit attribution) is not the same shape as anonymizing a `customer` (name, address,
contact — but tax id may be statutorily retained) or an `invoice` (customer snapshot fields only;
amounts, dates and links all `AnonRetain`). **Each needs its own policy and its own
authorisation decision.** A generic "anonymize everything marked sensitive" would destroy
accounting data.

---

## 7. Repository and query semantics

### 7.1 Every read path — there are ten, not nine **[EXISTS]**

| # | Path | Location | Required behaviour |
|---|---|---|---|
| 1 | `Get` | `contrib/pgx/repo.go:76` | Exclude soft-deleted unless `IncludeDeleted` |
| 2 | `Query` | `:122` | Exclude |
| 3 | `Exists` | `:201` | Exclude |
| 4 | `Count` | `:233` | Exclude |
| 5 | `countLocked` | `:227` | Exclude |
| 6 | `Aggregate` | `:272` | Exclude |
| 7 | `getByIDs` (bulk-create readback) | `:727` | Exclude |
| 8 | `getWithDB` (post-mutation readback) | `:1176` | Exclude |
| 9 | `visibleIDs` (reference validation) | `link_references.go:173` | **Exclude** — new references to soft-deleted targets are rejected |
| 10 | **`LinkResolver.ResolveLinkLabels`** | `link_resolver.go:68` | **INCLUDE** — must resolve labels for soft-deleted targets, or existing references become unreadable |

> **Path 10 was missed in revision 1 and is the most dangerous**, because its requirement is the
> **opposite** of the other nine. A blanket "add the predicate everywhere" sweep would silently
> break every existing reference to a soft-deleted record — the exact outcome D4 and §8 exist to
> prevent.

Plus write-side scoping: `Update` (`:444`) and `Delete` (`:568`) must not act on an
already-soft-deleted row; `BulkUpdate` (`:747`) must exclude them.

### 7.2 Centralisation — and why a reflective test is not enough

**[PROPOSED]** All ten paths build SQL through `sqlbuild.BuildWithAllowlist` plus local string
assembly. The predicate must be injected in **one** place — the clause builder — with
`IncludeDeleted` and the "resolver exemption" as explicit, typed parameters, so that:

- adding a read path without a visibility decision **does not compile**;
- the exemption for path 10 is **declared**, not an omission.

**Revision 1 proposed a reflective test enumerating repository methods. That is rejected.** It
proves a method was *called*, not that the result was *correct*, and it cannot distinguish
"correctly excluded" from "correctly included" for path 10 — the one case most likely to be
wrong. Replace it with:

| Technique | What it proves |
|---|---|
| **Typed visibility parameter** on the shared builder — no default | A new path cannot omit the decision; enforced by the compiler, not a test |
| **Table-driven behavioural test**: for each of the ten paths, seed one active + one soft-deleted row and assert the exact expected rows | Actual behaviour, including path 10's inclusion |
| **SQL-shape assertion** on the generated statement for each path | Catches a predicate dropped by refactor even when data happens to agree |
| **Exhaustiveness guard**: a test enumerating the builder's call sites and failing on any site not in the behavioural table | Keeps the table complete as code evolves — this is the *only* reflective element, and it guards coverage, not behaviour |

### 7.3 Defined behaviour

| Situation | Behaviour **[PROPOSED]** |
|---|---|
| Normal read | Soft-deleted rows absent |
| Authorised include-deleted | `WithIncludeDeleted()` + `view_deleted` permission; **403 if unpermitted**, never a silent downgrade |
| Link label of a deleted target | **Resolved**, plus `__deleted: true` and `__deleted_at` (the latter gated on `view_deleted`) |
| Existing reference to a deleted record | Preserved and readable. **No cascade** |
| New reference to a deleted record | **Rejected, 422** — same message as "not found", so no existence disclosure |
| Restore | Permitted only if still soft-deleted; **D1 guarantees no unique conflict** (§9.3) |
| Bulk operations | Same predicate; `BulkUpdate` additionally must refuse reference-field patches (§4.4) |
| Counts and aggregates | Active only; §10 defines where physical counts come from |

---

## 8. Lifecycle transaction boundaries

### 8.1 The existing gap **[EXISTS]**

`api/service/entity.go:235 Delete`:

```
Get(ctx, id)                     ← OUTSIDE the transaction
RunBeforeDelete(ctx, current)    ← OUTSIDE the transaction
WithTx: Delete → RunAuditRecord → RunAfterDelete → publishLifecycleEvent
```

`Update` (`:183`) has the same shape. So eligibility checked by a `BeforeDelete` hook is
TOCTOU-exposed, and the brief's "re-check eligibility inside the transaction" is **structurally
unmet**.

### 8.2 Uniform protocol **[PROPOSED]**

All four operations adopt one sequence:

```mermaid
flowchart TD
    A["1. BEGIN (repo.WithTx)"] --> B["2. set_tenant_context"]
    B --> C["3. SELECT ... WHERE id=$1 FOR UPDATE<br/>— lock AND reload inside the tx"]
    C --> D{"4. Row visible to this tenant?"}
    D -- no --> X["404 / NotFound — rollback"]
    D -- yes --> E{"5. Lifecycle state valid<br/>for this transition?"}
    E -- no --> Y["409 Conflict — rollback"]
    E -- yes --> F{"6. Eligibility<br/>(retention, legal hold,<br/>reverse refs — hard delete only)"}
    F -- no --> Z["422 / skip — rollback"]
    F -- yes --> G["7. Before-hook, on the reloaded row"]
    G --> H["8. State transition"]
    H --> I["9. Audit row (same tx)"]
    I --> J["10. Lifecycle event → outbox (same tx)"]
    J --> K["11. After-hook"]
    K --> L["12. COMMIT"]
```

Per operation:

| Step | Soft delete | Restore | Hard delete | Anonymize |
|---|---|---|---|---|
| 3 lock | `FOR UPDATE` | `FOR UPDATE` | `FOR UPDATE` | `FOR UPDATE` |
| 5 state | must be active | must be soft-deleted | must be soft-deleted (D2: no break-glass) | any (policy-dependent) |
| 6 eligibility | — | — | retention elapsed, no legal hold, **no reverse refs (D4 RestrictAlways)** | not legally held |
| 8 transition | set `deleted_at`,`deleted_by`,reason,request id | clear all four | `DELETE` | apply field strategies, set `anonymized_at/by` |
| 9 audit | `delete` | `restore` | `hard_delete` | `anonymize` — **before-snapshot suppressed** (§6.6) |
| 10 event | `EntityDeleted` | `EntityRestored` | `EntityPurged` | `EntityAnonymized` |

### 8.3 Moving hooks inside the transaction is **not** automatically safe **[EXISTS] + [ASSUMPTION]**

The brief warns against assuming this, correctly. Examined:

- **[EXISTS]** `RunAfterDelete` and `RunAuditRecord` already run **inside** `WithTx`
  (`api/service/entity.go:254-257`), so transactional hook execution is an established contract,
  not a new one.
- **[EXISTS]** `publishLifecycleEvent` (`:264`) is already transactional via the outbox.
- **[ASSUMPTION — must be audited before implementation]** `RunBeforeDelete` currently runs
  outside. A hook that performs **network I/O**, **sleeps**, or **calls a repository method on
  its own connection** would, once moved inside, hold the row lock for its duration or deadlock
  against its own transaction. The hook registry must be audited for exactly these three
  behaviours, and the contract documented as: *before-hooks run inside the transaction; they may
  read and write through the supplied transactional context only; no external I/O.*

This audit is an explicit prerequisite, not an implementation detail.

---

## 9. Migration and compatibility

### 9.1 Upgrade ordering **[EXISTS] + [PROPOSED]**

`dbschema/build.go:114` states the column set *"is the column contract
`contrib/pgx.Repository.systemColumnsAndScanner` reads"*. Order is therefore forced:

1. **Migration adds the columns** (nullable, no default ⇒ additive, no rewrite;
   **[TESTED]** `TestPopulatedMigration_AddNullableField_PG`).
2. **Then** deploy code reading them (`repo.go:1013` region) and `compiler.EntitySchema.HasDeletedAt`.

Reversed, every query of the entity fails with *column does not exist* — the failure mode
`dbschema/build.go:114` documents from experience with `custom_fields`.

**[EXISTS] Watermark hazard, already solved.** golang-migrate keeps a single version watermark;
a source registered below it is silently skipped. `migration/backfill` (priority 50,
version 50001) exists for this and is proven by **[TESTED]**
`TestUpgradePath_ExistingDatabaseConvergesWithFreshInstall` — *"fresh and upgraded schemas match
across 1083 fingerprint entries"* (independently re-verified 2026-12-21). A soft-delete
migration **must** register above existing watermarks or follow the backfill pattern.

### 9.2 Reserved columns **[EXISTS]**

`registry/registry.go:438 reservedColumns` currently holds `id`, `tenant_id`, `created_at`,
`updated_at`, `custom_fields`, and its comment explicitly explains why `deleted_at` is excluded:
*"no part of the framework emits it today … so reserving the name would forbid an entity from
declaring its own soft-delete column while nothing provides one."* That rationale **expires** the
moment the framework emits it; all four new columns must then be reserved.

### 9.3 Unique constraints under D1 — `ReuseForbidden`

**Policy:** soft-deleted rows continue to participate in every unique constraint. Full
constraints are **preserved unchanged**; **no active-only partial unique indexes are
introduced**; tenant-scoped uniqueness is untouched.

| Consequence | Detail |
|---|---|
| **Migration risk: zero** | No constraint is dropped or recreated. This is D1's decisive advantage — the alternative required a drop+create, which `BuildMigration` classifies **review-only** and during whose window duplicates are accepted |
| **Restore is always safe** | Because the value was never released, restoring cannot collide. **This is the property that makes D1 coherent** — `ReuseAllowed` would permit a new active `CUST-001`, after which restore is impossible and must be refused. D1 eliminates that failure mode entirely |
| **UX cost** | A user who soft-deletes `CUST-001` **cannot** create a new `CUST-001`. The error must say *why* — "a deleted record still holds this value; restore it or anonymize it" — not a bare unique violation |
| **Escape hatch** | Anonymization (§6.5) releases the value via `AnonTokenize`. This is the **only** sanctioned release path and must be documented as such |
| **Retained-record implication** | Unique namespaces grow monotonically until purge or anonymization. For high-churn coded entities this is a real capacity consideration — §10 counter 2 makes it visible |

**[EXISTS]** `dbschema/build.go:316` emits `(tenant_id, field)` uniques for tenant-scoped
entities; `def.FieldDef.Unique`'s own documentation explains a global unique would be a
cross-tenant existence oracle. **Unchanged by this design.**

### 9.4 Foreign-key differ gap **[EXISTS]**

`dbschema/diff.go:409 diffForeignKeys` compares only `RefTable` and `Columns`.
`OnDelete`/`OnUpdate`/`Deferrable` drift is **invisible**, even though the IR models them
(`dbschema/model.go`), `sql.go:107,299` emits them, and `introspect.go:200` reads them back.

**Consequence for this design:** if `ON DELETE RESTRICT` is ever made explicit, existing
databases keep implicit `NO ACTION` and schema parity still reports clean. Since
`NO ACTION` on a non-deferrable constraint already restricts at statement end (**[VERIFIED-EXP]**
E4), making it explicit is **optional** — but the differ gap should be fixed regardless, because
it is a silent-drift hole in a system whose stated principle is deterministic, auditable schema.

### 9.5 Partial indexes **[EXISTS]**

`Index.Where` is modelled, emitted (`sql.go:213`) and **diffed** (`diff.go:485`). So a partial
*performance* index `WHERE deleted_at IS NULL` is fully supported end to end. Only partial
*unique constraints* were problematic, and D1 removes the need for them.

### 9.6 Audit operation CHECK **[EXISTS] — and a drift found**

`platform/audit/migrations/001_platform_audit_log.up.sql:51`:

```sql
CHECK (operation IN ('create','update','delete','action','login','logout','system'))
```

`audit/record.go:14` matches (7 values). But `platform/audit/definition.go:56` declares
`Options: []string{"create","update","delete","action","login","logout"}` — **six, missing
`system`**.

> **Finding D-9 [EXISTS, drift].** The entity definition's Select options and the applied CHECK
> disagree. Pre-existing, unrelated to this design, worth fixing with the same migration.

Adding `restore`, `hard_delete`, `anonymize` requires altering that CHECK. A CHECK change is
**review-only, never auto-applied** (**[TESTED]** `assertCheckChangeIsReviewOnly`,
`TestPopulatedMigration_ChangeDynamicLinkTargets_PG`), so it needs an **operator-applied step**
and cannot be assumed present after an ordinary upgrade.

### 9.7 PostgreSQL 15+ compatibility **[PROPOSED]**

Every construct this design needs predates 15: `FOR SHARE`/`FOR KEY SHARE` (9.3),
`lock_timeout` (9.3), partial indexes (7.x), `SKIP LOCKED` (9.5), advisory locks (8.2),
`pg_total_relation_size` (8.1). **Nothing requires 16+.** Experiments ran on 18.7 only;
15/16 remain **UNVERIFIED by execution** here, as recorded in the Sprint 3.1 report §9 — the CI
matrix covers both.

### 9.8 Changes requiring operator review, not automatic migration

| Change | Why |
|---|---|
| Audit `operation` CHECK extension | CHECK changes are review-only (§9.6) |
| Any FK `ON DELETE` change | Differ cannot see it (§9.4); verify by hand |
| First enabling of a retention policy | Irreversible deletion; dry-run first |
| Anonymization policy activation | Irreversible (§6.6) |

---

## 10. Resource accounting

**[PROPOSED]** — contracts only. No billing, no metering implementation.

| # | Counter | Definition | Used for |
|---|---|---|---|
| 1 | Active business records | `deleted_at IS NULL` | **Business quotas, subscription limits, dashboards, list totals, reports** |
| 2 | Soft-deleted retained | `deleted_at IS NOT NULL` | Admin dashboards; explains "why can't I reuse CUST-001" (§9.3) |
| 3 | Physical records | 1 + 2 | Capacity planning |
| 4 | Purge-eligible | 2 ∧ retention elapsed ∧ no legal hold ∧ no reverse refs | Purge planning; computed **in the purge cycle**, never on demand |
| 5 | Estimated tenant storage | rows × avg width, or `pg_column_size` sampling | **Storage limits** — explicitly an *estimate* |
| 6 | Actual relation storage | `pg_total_relation_size` | Capacity planning, **per relation not per tenant** |
| 7 | Audit/history | `platform_audit_log` partition sizes | Separate retention tier |

> **Stated limitation.** PostgreSQL reports storage per *relation*. In a shared-table
> multi-tenant schema **there is no exact per-tenant byte count.** Counter 5 is an estimate and
> must be labelled as such wherever surfaced. Promising exact per-tenant storage would promise
> something the database cannot deliver.

**Snapshot contract [PROPOSED]** — counting live per request does not scale:

```
platform_tenant_usage
  tenant_id, entity_name, measured_at,
  active_count, soft_deleted_count, physical_count,
  purge_eligible_count, estimated_bytes
```

- **Generated** by the same scheduled worker that runs purge (§11), reusing its tenant iteration.
- **Refreshed** per cycle; `measured_at` makes staleness explicit to every consumer.
- **Reconciled** by recomputing counters 1–3 exactly (cheap with the partial index) and
  re-estimating 5; a drift beyond a threshold is an alert, not a silent correction.

**The single rule:** *business* counts use counter 1; *infrastructure* counts use 3 and 6. The
most damaging failure would be a tenant hitting a record quota because of rows they believe they
deleted — which is why the quota counter and the repository's default predicate (§7.2) must come
from the same definition.

---

## 11. Purge and retention

**[EXISTS]** `events/outbox/relay.go` already provides: `FOR UPDATE SKIP LOCKED` batch claim,
durable lease via `next_attempt_at`, exponential backoff, `MaxAttempts` → `dead_at`, per-event
tenant-context restoration, and bounded batch size. **[EXISTS]** `scheduler/scheduler.go` is
in-memory `robfig/cron` — no persistence, no leader election.

**[PROPOSED] Design — reuse both, add neither.**

| Requirement | Mechanism |
|---|---|
| **Trigger** | `scheduler` cron tick. It fires on every replica — that is acceptable given the next row |
| **Replica coordination** | `pg_try_advisory_lock(<purge key>)`. Exactly one replica proceeds; the rest exit immediately. **No new schema** |
| **Advisory lock ownership & connection lifetime** | A session-level advisory lock is bound to the **connection**, so it must be taken on a **dedicated connection held for the whole cycle** and released explicitly — *not* acquired from the pool per statement, or it may be released early by connection reuse. A transaction-level lock (`pg_advisory_xact_lock`) is wrong here: the cycle spans many transactions |
| **Selecting eligible records** | Registry-driven query per soft-delete-enabled entity: `deleted_at < now() - interval`, no legal hold, claimed with `LIMIT n FOR UPDATE SKIP LOCKED` |
| **Tenant context** | `set_tenant_context()` per tenant batch, exactly as the relay restores it per event |
| **Per-record transaction** | **One row per transaction** (§4.7). A batch-wide transaction would hold `FOR UPDATE` on every target for the batch duration — the opposite of "batched to avoid locking large portions" |
| **Reference checks** | Inside that transaction, after the lock, D4 `RestrictAlways` |
| **Legal holds** | Checked in the same transactional re-check |
| **Retry** | Implicit: an ineligible or failed row is simply not deleted and is reconsidered next cycle. **No dead-letter state** — unlike dispatch there is no external system to fail against |
| **Observability** | Per-cycle counters: examined / purged / skipped-by-reason (referenced, held, not elapsed, lock timeout) |
| **Dry run** | Same path, same locks, same checks, `ROLLBACK` instead of `COMMIT`; emits the report without deleting. **Must be the default for a newly configured policy** |

> **Explicitly rejected, per the brief:** storing artificial "purge events" in `events_outbox`.
> The outbox is for *domain events that must reach consumers*. Purge eligibility is a **query
> over existing state**, not an event. Writing synthetic rows would couple an infrastructure
> sweep to a delivery guarantee it does not need and pollute a table whose semantics are
> documented as domain events (`events/outbox/migrations/…up.sql` header).
>
> A **real** `EntityPurged` domain event *should* be published through the outbox when a purge
> commits — that is a genuine domain event with genuine consumers. The distinction is between
> driving the work (no) and announcing the result (yes).

---

## 12. Validated facts, assumptions and risks

| # | Statement | Tag | Evidence / risk |
|---|---|---|---|
| 1 | No soft delete exists anywhere | **[EXISTS]** | 0 columns in any migration or the live DB |
| 2 | Allowlists admit `deleted_at`, which no table has ⇒ 500 on filter/sort | **[EXISTS]** defect | `sqlbuild/allowlist.go:61,84`; `api/handler/list_query.go:40` |
| 3 | `FOR SHARE` blocks soft delete; `FOR KEY SHARE` does not | **[VERIFIED-EXP]** | E1, E2 |
| 4 | **An FK does not protect against soft delete** | **[VERIFIED-EXP]** | **E5** — the design's keystone |
| 5 | An FK does protect against hard delete | **[VERIFIED-EXP]** | E4 |
| 6 | Concurrent referrers do not block each other | **[VERIFIED-EXP]** | E6 — limits contention |
| 7 | `FOR SHARE` serializes ordinary edits of the target | **[VERIFIED-EXP]** | E8 — the cost, now measured as existing |
| 8 | `withReadTx` commits and releases locks outside `WithTx` | **[EXISTS]** | `repo.go:933-975` — **blocks the lock design** |
| 9 | Service `Create`/`Update` do wrap in `WithTx` | **[EXISTS]** | `api/service/entity.go:143,201` |
| 10 | `BulkUpdate` performs no reference validation | **[EXISTS]** | `repo.go:747` — latent, not reachable via HTTP |
| 11 | `RunBeforeDelete` runs outside the transaction | **[EXISTS]** | `api/service/entity.go:246` |
| 12 | Ten read paths, one with the **opposite** requirement | **[EXISTS]** | §7.1 |
| 13 | An anonymization role and pattern already exist | **[EXISTS]** | `platform/audit/migrations/001…up.sql:20-37` |
| 14 | Audit CHECK and entity Options disagree (`system`) | **[EXISTS]** drift | §9.6 |
| 15 | FK differ ignores `OnDelete` | **[EXISTS]** gap | `diff.go:409` |
| 16 | Outbox relay is a sufficient purge substrate | **[EXISTS]** | `events/outbox/relay.go` |
| 17 | Scheduler is in-memory, no leader election | **[EXISTS]** | `scheduler/scheduler.go:60` |
| 18 | `FOR SHARE` contention is acceptable in production | **[ASSUMPTION]** | **Unmeasured.** §4.9 benchmark required |
| 19 | Before-hooks are safe to move inside the transaction | **[ASSUMPTION]** | **Unaudited.** §8.3 — I/O or self-connection hooks would deadlock |
| 20 | Single-statement `= ANY($1)` locking order is stable | **[ASSUMPTION]** | Believed (same plan ⇒ same scan order); **not proven**. L-1's global sort removes the dependency |
| 21 | PostgreSQL 15/16 behave as 18.7 for these locks | **[ASSUMPTION]** | Semantics unchanged since 9.3; unverified by execution here |
| 22 | `dump.sql` is unrelated to this work | **[ASSUMPTION]** | Provenance never established; **left untouched** |

---

## 13. Remaining decisions requiring approval

| # | Decision | Options | Recommendation |
|---|---|---|---|
| **A1** | Adopt `FOR SHARE` after the §4.9 benchmark? | Adopt / `FOR KEY SHARE` + accept soft-delete races / accept-and-detect | **Adopt, conditional on the benchmark gate.** D6 keeps this open |
| **A2** | How should P-1 enforce the enclosing transaction? | (a) `Create`/`Update` open one when absent; (b) fail closed when absent | **(a)** — (b) breaks existing direct-repository callers |
| **A3** | Per-target lock-mode derivation (§4.6) now, or uniform `FOR SHARE` first? | Derive now / uniform then optimise | **Derive now** — uniform would lock every FK target needlessly, and C11 would fail |
| **A4** | `BulkUpdate`: validate references, or refuse reference-field patches? | Validate / refuse | **Refuse** — smaller, loses nothing current callers need |
| **A5** | Does anonymization require soft deletion first? | Yes / no (independent operation) | **No** — an active customer may request erasure while their invoices stay active |
| **A6** | Who may anonymize — application permission, PostgreSQL role, or both? | app / role / both | **Both**, mirroring `audit_retention_role` (§6.1) |
| **A7** | Fix D-9 (audit Options/CHECK drift) in the same migration? | Yes / separately | **Yes** — same CHECK, one operator-reviewed step |
| **A8** | Make `ON DELETE RESTRICT` explicit? | Yes / leave implicit | **Leave implicit** (E4 shows it already restricts); **fix the differ regardless** |
| **A9** | Anonymization irreversible, with no reversal map? | Irreversible / reversible | **Irreversible** (§6.6) |

---

## 14. Implementation phases and dependency graph

```mermaid
flowchart TD
    P0["P0 — Correctness prerequisites<br/>D-1 allowlist, D-2 FK differ, D-9 audit drift,<br/>stale notification doc<br/>(independent of everything)"]
    P1["P1 — TRANSACTION GUARANTEE (P-1)<br/>reference validation + write share one tx<br/>api/service, contrib/pgx"]
    P2["P2 — Reverse-reference registry<br/>compiler derivation, no runtime change"]
    P3["P3 — Unified ordered probe (L-1)<br/>one pass, global (table,id) sort"]
    P4["P4 — Benchmark (§4.9)<br/>gate for A1"]
    P5["P5 — Lock mode adoption<br/>per-target FOR SHARE / FOR KEY SHARE / none"]
    P6["P6 — Soft delete: metadata, columns,<br/>compiler flag, partial indexes"]
    P7["P7 — Soft delete: centralised read predicate<br/>(10 paths, typed parameter)"]
    P8["P8 — Soft delete: write path<br/>Delete→UPDATE, Restore, audit ops"]
    P9["P9 — Lifecycle tx protocol<br/>+ before-hook audit (§8.3)"]
    P10["P10 — Hard delete operation"]
    P11["P11 — Retention + purge worker"]
    P12["P12 — Anonymization"]
    P13["P13 — SDUI"]
    P14["P14 — Resource accounting"]

    P0 --> P1
    P1 --> P3
    P2 --> P3
    P3 --> P4
    P4 --> P5
    P2 --> P6
    P6 --> P7
    P7 --> P8
    P5 --> P8
    P8 --> P9
    P9 --> P10
    P2 --> P10
    P10 --> P11
    P8 --> P12
    P2 --> P12
    P8 --> P13
    P6 --> P14
    P11 --> P14
```

**Critical path:** `P0 → P1 → P3 → P4 → P5 → P8 → P9 → P10 → P11`.

**P1 is the true gate.** It is a prerequisite for every locking guarantee and is *independent
of soft delete entirely* — it is a correctness fix to the existing reference validator, which
today can validate in a committed transaction and write in another. **P2 is parallelisable**
(pure compile-time derivation). **P0 fixes three defects that exist today** and should ship
whether or not this architecture proceeds.

---

## 15. Recommended first implementation task

> **P1 — guarantee that reference validation and the reference write occur in one transaction.**
> Scope: `contrib/pgx/repo.go` `Create` (`:333`) and `Update` (`:426`), the `withReadTx` contract
> (`:933`), and a decision on A2.
>
> **Why first:** it is a correctness fix to behaviour that exists today, not a feature. Without
> it, **no lock mode of any strength guarantees integrity** — the probe's lock can be released
> before the write commits. With it, Awo's existing orphan window narrows immediately, before any
> metadata, schema, API or SDUI change.
>
> **Done when:** a real two-connection test proves that a reference validated inside
> `Repository.Create` still holds its row lock at INSERT time, on **both** the
> service-wrapped path and a direct repository call; and `TestDynamicLink_ConcurrentCreateAndTargetDelete_PG`
> can be upgraded from characterising the orphan to **asserting** its absence (scenario **C12**).
>
> It touches no metadata, no schema, no migration, no API surface, and no SDUI — the smallest
> change with the largest integrity return.

**Do not begin P1, or any other phase, without explicit approval.**

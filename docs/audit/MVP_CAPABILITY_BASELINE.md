# Awo — MVP Capability Baseline

**Status:** Baseline and sequencing only. **Nothing here is implemented by this sprint** beyond what Packages 1 and 2 delivered (security closure and framework completeness). It converts [`FRAPPE_CAPABILITY_ASSESSMENT.md`](FRAPPE_CAPABILITY_ASSESSMENT.md)'s capability-by-capability analysis into a decision-ready, dependency-ordered plan with acceptance criteria.

**Written:** 2026-12-08, at the end of MVP Hardening Sprint 1. **Updated 2026-12-14** at the end of MVP Sprint 2 (SDUI completeness) — §3.2 closed, rows 9 and 17 revised — and again at the end of MVP Sprint 3 (generator-authoritative schema) — §3.3 closed, row 11 revised. Every "current status" below was verified against the source tree and a live migrated database at that time, not inferred from documentation.

**Framing:** Frappe is the product and developer-experience reference; Awo's architecture is its own. Feature-count parity is not the goal. The question each row answers is: *can a competent developer build a serious multi-tenant business application on Awo, and debug it when it misbehaves?*

---

## 1. What this sprint changed about the baseline

Four facts moved:

1. **Tenant isolation is now actually enforced.** A client-settable header was a full cross-tenant read/write bypass; it is closed centrally and pinned by real-HTTP tests. This was the single hard blocker on any MVP claim.
2. **Audit works and is on by default.** It was feature-flag-disabled, deferring to a legacy path ADR-019 had deleted — and enabling it exposed a latent bug that made *every* audited UPDATE fail. Both fixed.
3. **The framework no longer ships broken routes.** Four registered entities had no table; all four are resolved, and a guard test makes the class structurally impossible to reintroduce.
4. **Field protections are real where they claim to be.** `ReadOnly` and `Sensitive` are enforced server-side; `Hidden` is documented as presentation-only rather than quietly assumed secure.

What did **not** move: document lifecycle, workspaces, reports, dashboards and module installation are all still unbuilt. That is the honest state of the product gap.

---

## 2. Baseline table

Status legend: **Present** = implemented and tested · **Partial** = usable but incomplete · **Absent** = not implemented.

| # | Capability | Status | MVP necessity | Depends on | Order |
|---|---|---|---|---|---|
| 1 | Declarative entity definitions | Present | **Essential** | — | done |
| 2 | Declarative fields, validation, relationships | Present | **Essential** | 1 | done |
| 3 | Generated API + routing + OpenAPI | Present | **Essential** | 1, 2 | done |
| 4 | Tenant isolation (RLS + identity reconciliation) | Present | **Essential** | 3 | done (this sprint) |
| 5 | Authentication, RBAC, explicit router contract | Present | **Essential** | 4 | done (this sprint) |
| 6 | Audit, enabled by default | Present | **Essential** | 4 | done (this sprint) |
| 7 | Server-side field permissions | Present | **Essential** | 2, 5 | done (this sprint) |
| 8 | Transactional outbox + workflow dispatch | Present | **Essential** | 1 | done |
| 9 | Generated list / detail / form views (SDUI) | Present | **Essential** | 3 | done (Sprint 2) |
| 10 | **Document lifecycle: draft / submit / cancel** | **Absent** | **Essential** | 1, 6, 8 | **2nd** |
| 11 | Generator-authoritative schema | Present | **Essential** | 1 | done (Sprint 3) |
| 12 | Record-level permissions (declarative) | Partial | Enhancement | 5 | 4th |
| 13 | Reports and operational views | Partial | Enhancement | 3, 12 | 5th |
| 14 | Integrated Desk, workspaces, navigation | Partial | Enhancement | 9, 13 | 6th |
| 15 | Approval / rejection state machine | Absent | Enhancement | 10 | 7th |
| 16 | Dashboards | Absent | Enhancement | 13 | 8th |
| 17 | Link fields and relationships in UI | Present | Enhancement | 9 | Link/LinkList done (Sprint 2); DynamicLink done (Sprint 3) |
| 18 | Background jobs (declarative inventory) | Partial | Enhancement | 8 | 10th |
| 19 | Notifications | Absent | Enhancement | 8, 10 | 11th |
| 20 | CLI and scaffolding | Present | **Essential** | — | done |
| 21 | Customization (custom fields) | Present | **Essential** | 1 | done |
| 22 | Fixtures and portable configuration | Absent | Enhancement | 21 | 12th |
| 23 | Amend (corrective re-issue) | Absent | Post-MVP | 10 | later |
| 24 | Module / application installation | Partial | Post-MVP | 21 | later |
| 25 | Integrations and webhooks | Absent | Post-MVP | 8 | later |
| 26 | Reusable business components (CoA, parties) | Absent | **Excluded** | — | never |
| 27 | Runtime DocType creation by end users | Absent | **Excluded** | — | never |
| 28 | Server Scripts / user-authored runtime code | Absent | **Excluded** | — | never |
| 29 | Database-per-tenant | Absent | **Excluded** | — | never |

**Count:** 12 essential capabilities present (8 of them verified by this sprint's tests), 3 essential with real gaps, 11 enhancements, 3 post-MVP, 4 deliberately excluded.

---

## 3. The three remaining MVP-essential gaps

### 3.1 Document lifecycle — the largest product gap

**Problem it solves.** In any real ERP a document is editable as a draft, becomes immutable and financially effective on submit, and can be reversed but never silently edited afterwards. That immutability is the foundation of auditability, period closing and reconciliation. Without it, "ERP framework" is not an accurate description.

**What Frappe does well.** `docstatus` is a first-class field with exactly three values (draft/submitted/cancelled), `is_submittable` marks which DocTypes use it, and the framework enforces that a submitted document's fields cannot change unless explicitly marked `allow_on_submit`. Every downstream module can rely on that contract.

**What Awo has.** Only the vocabulary: `def/types.go` defines `EventOnSubmit`, `EventOnCancel` and `EventOnApprove`, and `def.WorkflowTrigger` can bind them to Temporal workflows. A repository-wide search for `docstatus`/`DocStatus` returns **zero matches**. There is no submittable marker, no state column, no immutability enforcement and no transition guard. Each application would invent its own convention, inconsistently.

**Recommended Awo design.**
- `Submittable bool` on the entity definition.
- A framework-owned `doc_status` column emitted by `generator/generator.go` for submittable entities, with a `CHECK` constraint restricting it to the three legal values — so the database, not only Go, enforces the domain.
- `submit` and `cancel` as framework-provided actions with their own capability identifiers (`{module}.{entity}.submit`), authorized exactly like any other action.
- Immutability enforced in the runtime pipeline — **where `ReadOnly` enforcement now lives**, which is the precedent to copy — with a per-field `AllowOnSubmit bool` escape hatch, plus a database-level backstop (trigger or `WITH CHECK`) so the guarantee does not depend solely on application code.
- Keep lifecycle state (`doc_status`) strictly separate from approval state (§3.3 below). A document can be approved and not yet submitted, or submitted and pending approval.

**Dependencies.** Entity definitions (1), audit (6 — transitions must be audited), outbox (8). Should follow generator-authoritative work (11), because it adds a framework-owned column and hand-written migrations have already drifted from the generator contract three times.

**Acceptance criteria.** Real-PostgreSQL and real-HTTP tests proving: a draft is editable; submit flips `doc_status` and writes an audit record **in the same transaction** (assert a forced rollback leaves neither); a protected-field update on a submitted row is rejected both by the pipeline and, with the pipeline bypassed, by the database; `AllowOnSubmit` fields stay editable; cancel is legal only from submitted; every illegal transition is rejected; the generated SDUI form for a submitted record renders read-only.

### 3.2 Generated list / detail / form views — **CLOSED by MVP Sprint 2 (2026-12-14)**

**Status.** Forms, lists and detail views are generated from compiled metadata
and verified end to end through the real router, API, RLS, RBAC and audit
pipeline by `TestSDUIAcceptance_EndToEnd_PG`. Link and LinkList fields render
searchable pickers that search the real, tenant-scoped API; the selected value
is validated server-side against the caller's own tenant scope.

**What the sprint found that this section did not predict.** The generator was
largely right; the *contract underneath it* was not:

- `?q=` free-text search did not exist. Every generated Link picker pointed at
  `…?q=${keywords}&tenant_id=${tenant_id}`, and the list handler ignored both
  parameters — so typing in a picker filtered nothing and it only ever offered
  its first unfiltered page. `?q=` is now a real, metadata-driven contract
  (`EntitySchema.SearchFields`), and the bogus client-supplied `tenant_id`
  template is gone.
- A Link value was never validated against the caller's tenant. The foreign key
  cannot do it: PostgreSQL evaluates FK checks with RLS bypassed. A tenant-A
  caller could store a reference to a tenant-B record. Now checked in the
  repository, inside the write's own transaction
  (`contrib/pgx/link_references.go`).
- `MaxLen` and `Select` option sets were enforced only by the generated DDL, so
  invalid input returned 500 / a constraint name rather than a 422 naming the
  field. Now enforced from the same metadata in the runtime pipeline.
- An unknown filter or sort field reached PostgreSQL and returned a generic
  500 while logging the column name. Now a 400 naming the field, with
  `sqlbuild.BuildWithAllowlist` (previously tested but never called from the
  repository) as the structural backstop.

**Still absent.** `FieldTypeDynamicLink` — see `def.FieldTypeDynamicLink`'s own
doc comment. It needs permitted-target metadata on `FieldDef` **and** the
companion `{name}_type` column the DDL generator does not emit. Until then the
generator renders it as non-input display text rather than an editable
identifier box, and the sprint reports it as BLOCKED rather than simulating it.

### 3.3 Generator-authoritative schema — **CLOSED by MVP Sprint 3 (2026-12-14)**

**Status.** Closed. One mapping from compiled metadata to PostgreSQL
(`awo/dbschema`), database introspection into the same model, structural drift
detection, and reviewable migration generation — with a clean install, an
upgrade, and generated DDL applied on its own all verified against real
PostgreSQL. See [`MVP_SPRINT3_SCHEMA_REPORT.md`](MVP_SPRINT3_SCHEMA_REPORT.md).

**What the sprint found that this section underestimated.** "The two have
diverged" was true and far too mild. The generator's output could not be
applied at all: it omitted the `custom_fields` column every read of every
system entity selects, emitted a global `UNIQUE (col)` where the applied schema
has `UNIQUE (tenant_id, col)` (both a multi-tenancy break and a cross-tenant
existence oracle), and attached an audit trigger to a stub function four
releases after ADR-019 removed that path. Measuring it also surfaced defects
that had nothing to do with generation: eight registered entities could not be
read through the framework's own repository, two could not be written, six
tables never maintain `updated_at`, and `pg_trgm` was unavailable to any module
below priority 21.

**Original status text, for the record.** The generator exists, is tested, and
is exposed as `awo generate migrations` — but the one real worked example
(`examples/expense`) uses hand-written SQL, and the two have diverged.

**Why it matters more than it looks.** This sprint and the preceding phase found **three** hand-written migrations drifted from the generator contract, and one of those drifts was a cross-tenant write hole. That makes this a security property, not only a "define once" credibility claim.

**Acceptance criteria.** A CI check diffing each hand-written migration against generator output, failing on any divergence not covered by an explicit, justified allowlist; generated DDL applied to a throwaway database asserting the same RLS/constraint invariants the migration-completeness test already checks.

---

## 4. Deliberately excluded, with reasons

| Capability | Why excluded |
|---|---|
| Runtime DocType creation by end users | Incompatible with centralized metadata compilation and Go's type system, and would mean user-triggered DDL in a multi-tenant database. Custom **fields** (present) cover the large majority of the real need. |
| Server Scripts / user-authored runtime code | Arbitrary user code in-process sits behind every RLS and capability check. Compiled hooks, declarative actions and Temporal workflows cover the need with review, versioning and tests. |
| Database-per-tenant | Awo's RLS shared-schema isolation is a core asset, now with a startup-enforced restricted serving role and a verified identity boundary. |
| Reusable business components (chart of accounts, parties, …) | Belongs in a separate `awo-erp`-style repository built *on* Awo. Shipping domain modules inside the framework would drag domain opinions into framework decisions and compete with adopters. |

---

## 5. Dependency-aware roadmap

```
DONE (verified this sprint and the two before it)
  entity definitions -> generated API -> tenant isolation -> auth/RBAC
                     -> audit -> field permissions -> outbox/workflow dispatch

DONE (MVP Sprint 2, 2026-12-14)
  1. SDUI completeness: generated forms/lists/details, Link + LinkList
     pickers over a real ?q= search contract, tenant-scoped reference
     validation, metadata-driven server-side validation

DONE (MVP Sprint 3, 2026-12-14)
  3. Generator-authoritative schema: one metadata->PostgreSQL mapping
     (awo/dbschema), introspection, structural drift detection, reviewable
     migration generation, five real-PostgreSQL parity tests, and
     DynamicLink implemented end to end

NEXT (MVP-essential)
  2. Document lifecycle (draft/submit/cancel)           [largest product gap]

THEN (MVP enhancements, dependency order)
  4. Declarative record scope  ->  5. Reports  ->  6. Workspaces/Desk
  7. Approval flows (needs 2)  ->  8. Dashboards (needs 5)
  9. Link fields in UI  -> 10. Declarative job inventory -> 11. Notifications
 12. Fixtures

POST-MVP
  amend · module installation · webhooks · packaging

NEVER
  runtime DocTypes · server scripts · database-per-tenant · domain modules
```

---

## 6. Open risks carried into the next package

These are recorded in `TECHNICAL_DEBT.md` and are **not** closed by this sprint:

- **P1-5** — four table families (`events_outbox`, `casbin_rule`, `awo_naming_series`, `platform_audit_log`) carry a `tenant_id` with no RLS. Two are dead tables; `platform_audit_log` is RLS-free by ADR-018 with the application-layer filter now implemented; `events_outbox` is conditionally safe and that condition is untested.
- **P2-9** — `CREATE EXTENSION` is `search_path`-dependent in the already-applied bootstrap migration.
- **PgBouncer** — `SECURITY_MODEL.md` mandates transaction mode; the serving-role check reads `current_user` through whatever pooler fronts it. Untested.
- **PostgreSQL 15/16** — ratified as the supported floor with a CI matrix added, but CI has not run because nothing is committed. Only 18.7 is empirically verified.

---

## 7. Related documents

- [`FRAPPE_CAPABILITY_ASSESSMENT.md`](FRAPPE_CAPABILITY_ASSESSMENT.md) — the full per-capability analysis this baseline prioritizes.
- [`TECHNICAL_DEBT.md`](TECHNICAL_DEBT.md) — findings register, P0–P3.
- [`MVP_ROADMAP.md`](MVP_ROADMAP.md) — phase status and sequencing.
- [`MVP_ACCEPTANCE_SCENARIO.md`](MVP_ACCEPTANCE_SCENARIO.md) — the end-to-end acceptance scenario and what of it exists today.

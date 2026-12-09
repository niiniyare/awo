# Awo — MVP Capability Baseline

**Status:** Baseline and sequencing only. **Nothing here is implemented by this sprint** beyond what Packages 1 and 2 delivered (security closure and framework completeness). It converts [`FRAPPE_CAPABILITY_ASSESSMENT.md`](FRAPPE_CAPABILITY_ASSESSMENT.md)'s capability-by-capability analysis into a decision-ready, dependency-ordered plan with acceptance criteria.

**Written:** 2026-12-08, at the end of MVP Hardening Sprint 1. Every "current status" below was verified against the source tree and a live migrated database at that time, not inferred from documentation.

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
| 9 | Generated list / detail / form views (SDUI) | Partial | **Essential** | 3 | **1st** |
| 10 | **Document lifecycle: draft / submit / cancel** | **Absent** | **Essential** | 1, 6, 8 | **2nd** |
| 11 | Generator-authoritative schema | Partial | **Essential** | 1 | **3rd** |
| 12 | Record-level permissions (declarative) | Partial | Enhancement | 5 | 4th |
| 13 | Reports and operational views | Partial | Enhancement | 3, 12 | 5th |
| 14 | Integrated Desk, workspaces, navigation | Partial | Enhancement | 9, 13 | 6th |
| 15 | Approval / rejection state machine | Absent | Enhancement | 10 | 7th |
| 16 | Dashboards | Absent | Enhancement | 13 | 8th |
| 17 | Link fields and relationships in UI | Partial | Enhancement | 9 | 9th |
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

### 3.2 Generated list / detail / form views

**Status.** Present and working, but relation/polymorphic-link rendering is incomplete (`TECHNICAL_DEBT.md` P1-3) and only one renderer exists (a deliberate choice, not a gap).

**Why first in order.** It is the last mile of every other capability: an entity with a correct API and no usable view is not a usable application. It is also the cheapest of the three — the machinery exists.

**Acceptance criteria.** Golden-schema conformance tests per field type, including link and polymorphic fields; a generated form that round-trips create → read → update for the reference entity without hand-written UI.

### 3.3 Generator-authoritative schema

**Status.** The generator exists, is tested, and is exposed as `awo generate migrations` — but the one real worked example (`examples/expense`) uses hand-written SQL, and the two have diverged.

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

NEXT (MVP-essential, in order)
  1. SDUI completeness (link/relation rendering)        [smallest, unblocks everything visible]
  2. Document lifecycle (draft/submit/cancel)           [largest product gap]
  3. Generator-authoritative schema + CI diff           [security property, not just hygiene]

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

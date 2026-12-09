# Awo vs. Frappe — Product Capability Assessment

**Status:** Assessment only. **Nothing in this document is implemented, scheduled, or approved for implementation.** It exists to make the operator's long-term product direction (stated 2026-12-08) a durable, reviewable part of Awo's strategy, and to give every future architecture review, feature proposal and roadmap decision a common frame of reference.

**Written:** 2026-12-08, immediately after Phase 0 verification. All "what Awo already supports" claims below were checked against the source tree in this repository at that time, not against documentation.

---

## 0. The standing direction

Frappe is treated as a **product-capability and developer-experience reference**, not an architectural blueprint. Awo is architecturally different and those differences are deliberate assets.

Three rules govern how this document is used:

1. **Frappe tells us *what* problems a business-application framework must solve.** Its feature surface is evidence of real demand, accumulated over a decade of ERP deployments. When Frappe has a capability Awo lacks, the default assumption is that the *problem* is real.
2. **Frappe does not tell us *how* Awo should solve it.** Awo's answer must be explicit, typed, testable and predictable, even where Frappe's is implicit, dynamic or convention-driven.
3. **Feature-count parity with Frappe is never a success metric.** The metric is: can a competent developer build a serious, correct, multi-tenant business application on Awo, and can they debug it when it misbehaves?

### What must be preserved — non-negotiable

These are Awo's architectural identity and no Frappe-inspired capability may be adopted in a way that erodes them:

- Go runtime, its performance and concurrency characteristics.
- Centralized metadata compilation (`compiler/`) — metadata is resolved once, up front, not interpreted per request.
- Explicit framework boundaries and modular package structure.
- PostgreSQL as the transactional persistence foundation.
- PostgreSQL Row Level Security for tenant isolation — **now with a startup-enforced restricted serving role** (Phase 0, `bootstrap.validateServingRole`).
- Explicit authorization enforcement (`PermissionSet` → compiled `CapabilityGrant`, no implicit grants).
- Transactional integrity and the outbox pattern (`events/outbox`).
- Declarative entity and module registration (`def.Register`, blank-import modules).
- Server-driven UI architecture (`sdui/`).
- Extensible drivers and adapters (`driver/`, `contrib/`).
- Clear dependency management.
- Testable, observable, predictable runtime behaviour.

### Where Frappe's approach must be deliberately rejected or re-designed

Risks to investigate rather than inherit. These are areas to be careful in, not blanket claims about any Frappe deployment:

- **Implicit framework behaviour that makes debugging hard.** Awo's answer: every extension point is a typed interface with a documented transaction boundary (`def/hook.go` already states, per hook, whether it runs inside the transaction and what an error does).
- **Coupling between framework internals and applications.** Awo's answer: applications depend on `def`, `driver` and service interfaces, never on framework internals.
- **ORM limitations and inefficient database access.** Awo's answer: generated parameterized SQL (`report/`, `filter/`, `contrib/pgx`), no lazy-loading object graph.
- **Customization/migration conflicts.** Awo's answer: custom fields live in a `custom_fields JSONB` column and a `platform_custom_field` metadata table — they never alter a table's DDL, so they cannot collide with a framework migration.
- **Complex permission behaviour.** Awo's answer: two orthogonal layers — RLS for tenant boundaries, explicit capability grants for operations — and a documented rule never to conflate them (see `platform/organization`'s migration header, which states this for org visibility).
- **Unreliable background job execution.** Awo's answer: the outbox pattern plus Temporal for durable workflows, not a best-effort queue.
- **Upgrade and backward-compatibility problems.** Awo's answer: compiled metadata means a breaking metadata change fails at compile/boot, not at first request.
- **Performance and resource overhead.** Awo's answer: Go, compiled schema, Redis-cached page schemas.
- **Hidden dependencies and hard-to-follow execution paths.** Awo's answer: explicit registration and no runtime code generation.

---

## 1. Classification summary

| # | Capability | Classification |
|---|---|---|
| 1.1 | Declarative entity definitions (DocType equivalent) | **MVP essential — substantially present** |
| 1.2 | Declarative fields, validation, relationships | **MVP essential — substantially present** |
| 1.3 | Behaviour generated from definitions (routes, SQL, UI) | **MVP essential — present, one proof gap** |
| 2.1 | Generated list / detail / form views | **MVP essential — present** |
| 2.2 | Unified Desk shell, workspaces, navigation | **MVP enhancement** |
| 2.3 | Configurable forms and record actions | **MVP essential — present** |
| 2.4 | Consistent interaction patterns across modules | **MVP essential — present** |
| 3.1 | Document lifecycle: draft / submit / cancel | **MVP essential — NOT present** |
| 3.2 | Amend (corrective re-issue of a cancelled document) | **Post-MVP** |
| 3.3 | Approval / rejection workflow with state machine | **MVP enhancement** |
| 3.4 | Transactional integrity around lifecycle transitions | **MVP essential — present** |
| 4.1 | Role-based permissions | **MVP essential — present** |
| 4.2 | Record-level permissions | **MVP essential — partially present** |
| 4.3 | Field-level permissions | **MVP enhancement — UI-only today, a real gap** |
| 4.4 | Consistent enforcement across API, UI, reports, background jobs | **MVP essential — partially present** |
| 5.1 | Hooks and extension points | **MVP essential — present** |
| 5.2 | Custom fields | **MVP essential — present, now schema-correct** |
| 5.3 | Installable applications / modules | **Post-MVP** |
| 5.4 | Customization without modifying framework internals | **MVP essential — present** |
| 6.1 | Reports and operational views | **MVP enhancement — SQL layer only** |
| 6.2 | Dashboards | **MVP enhancement** |
| 6.3 | Background jobs and scheduled tasks | **MVP essential — present** |
| 6.4 | Notifications | **MVP enhancement — definitions only** |
| 6.5 | Integrations / webhooks | **Post-MVP** |
| 6.6 | Reusable business components (chart of accounts, parties, etc.) | **Deliberately excluded from the framework** |
| 7.1 | CLI and scaffolding | **MVP essential — present** |
| 7.2 | Application packaging and distribution | **Post-MVP** |
| 7.3 | Fixtures and portable configuration | **MVP enhancement** |
| 7.4 | Development conventions | **MVP essential — present** |
| 7.5 | Debugging and testing tools | **MVP essential — present** |
| 7.6 | Entity definition → working application, end to end | **MVP essential — one unproven link** |
| — | Dynamic runtime DocType creation by end users | **Deliberately excluded** |
| — | Server Scripts / user-authored code at runtime | **Deliberately excluded** |
| — | Frappe's single-database-per-site model | **Deliberately excluded** |

Counts: 13 MVP-essential capabilities substantially present, 4 MVP-essential with real gaps, 9 MVP enhancements, 5 post-MVP, 4 deliberately excluded.

---

## 2. Metadata-driven application development

### 2.1 Declarative entity definitions — *MVP essential, substantially present*

**Problem it solves.** Business applications have dozens to hundreds of entity types. Hand-writing a model, a table, an API, a form and a permission check for each is where most of the cost and most of the inconsistency comes from.

**What Frappe does well.** The DocType is one definition that yields a table, a REST API, a list view, a form, permissions, naming, and lifecycle. One concept, one place, everything downstream.

**What Awo already supports.** `def.SystemDefinition` and `def.CustomDefinition` (`def/entity.go`) carry `Name`, `Module`, labels, `Fields`, `Permissions`, `Hooks`, `Actions`, `Edges`, `Layout`, `PageBuilders`, `Naming`, `Scope` and `WorkflowTrigger`. `def.Register` collects them; `registry.Build()` and `compiler.Compile()` resolve them once at boot. Observed live during Phase 0 verification: 21 entities compiled into 106 routes and 74 capability grants in a single boot step.

**What is missing or incomplete.** Nothing structural. The definition surface is comparable in coverage to a DocType and better in two respects: it is statically typed, and the compile step fails loudly at boot rather than at first request.

**Recommended Awo design.** Keep as is. Resist the temptation to add a runtime-mutable definition store (see §8).

**Dependencies and architectural implications.** None new.

**Belongs in MVP?** Yes — it already does.

**How to test and verify.** Already covered by `def/register_test.go`, `registry`, `compiler` tests, and `sdui/conformance`.

### 2.2 Declarative fields, validation and relationships — *MVP essential, substantially present*

**Problem it solves.** Field semantics must be declared once and then honoured identically by the database, the API, the validator, the filter DSL and the UI.

**What Frappe does well.** A rich field-type vocabulary, `reqd`/`unique`/`read_only`/`depends_on`, and Link fields that make relationships first-class and automatically navigable.

**What Awo already supports.** `def/field.go` provides the field types (`FieldTypeData`, `SmallText`, `LongText`, `Int`, `Float`, `Currency`, `Bool`, `Date`, `Datetime`, `Time`, `Select`, `JSON`, `Link`, …) plus `Required`, `Immutable`, `MaxLen`, `Options`, `Default`, `Hidden`, `ReadOnly`, `HiddenOn`. `def/edge.go` models relationships explicitly. `FieldTypeLink` values now resolve to real display labels end-to-end (commit `0d06b49`). `filter/` gives a typed filter DSL over the same metadata.

**What is missing or incomplete.** `Required`/`Immutable` are enforced in the pipeline; `Hidden`/`ReadOnly` are **UI hints only** and are not enforced server-side — see §5.3, where this becomes a security finding rather than a cosmetic one.

**Recommended Awo design.** Keep the vocabulary. Close the `Hidden`/`ReadOnly` enforcement gap as described in §5.3.

**Belongs in MVP?** Yes.

**How to test and verify.** A table-driven test per field type asserting that the generator, validator, filter DSL and SDUI generator all agree on the same metadata — `sdui/conformance` is the natural home.

### 2.3 Behaviour generated from definitions — *MVP essential, present with one proof gap*

**Problem it solves.** "Define once" is only true if every downstream artefact is actually derived from the definition, not hand-maintained alongside it.

**What Frappe does well.** Essentially everything is derived from the DocType at runtime, so drift is structurally impossible.

**What Awo already supports.** Routes and capability grants are compiled from metadata. SDUI pages are generated from metadata. `generator/generator.go` generates entity DDL from metadata, including `tenant_id UUID NOT NULL REFERENCES platform_tenant(id)` and `tenant_isolation` RLS policies for `ScopeTenant` entities.

**What is missing or incomplete.** The one real worked example, `examples/expense`, uses **hand-written** SQL rather than generator output, and the two have already diverged (`TECHNICAL_DEBT.md` P1-1). Phase 0 found the same class of drift twice more: `platform_custom_field` and `platform_setting` were hand-written migrations that had drifted from the `ScopeTenant` contract the generator enforces, and in `platform_setting`'s case the drift was a cross-tenant write hole (`TECHNICAL_DEBT.md` P0-3). **This is the single strongest evidence in the repository that hand-written schema alongside a generator is a security risk, not just a maintenance one.**

**Recommended Awo design.** Make generator output authoritative for every `ScopeTenant` entity, and add a CI check that diffs each hand-written migration against what the generator would emit — failing on any divergence not covered by an explicit, justified allowlist entry. This is the Phase 1 item already on the roadmap; Phase 0's findings raise its priority.

**Belongs in MVP?** Yes. Without it, "define once" is not demonstrably true.

**How to test and verify.** A generator-vs-migration diff test, plus applying generated DDL to a throwaway database and asserting the same RLS/constraint invariants `cmd/migrate/completeness_pg_test.go` already asserts.

---

## 3. Integrated application experience

### 3.1 Generated list, detail and form views — *MVP essential, present*

**Problem it solves.** Every entity needs a usable UI immediately, or the framework's productivity claim collapses at the last mile.

**What Frappe does well.** The Desk form and list views are usable without any front-end work, and the same views honour permissions and field metadata automatically.

**What Awo already supports.** `sdui/` generates AMIS list, create, edit and detail page schemas from compiled metadata, cached in Redis and invalidated on permission or feature-flag change. `def.PageBuilderSet` allows per-view overrides without abandoning generation. Recent work fixed detail-view rendering, selection handling, bulk delete, dark theme and mobile layout (commits `2d43b92`, `609c40d`, `cafd524`, `0fb9878`).

**What is missing or incomplete.** Relation and polymorphic-link fields in generated UI are tracked as `P1-3`; label resolution has since landed. Only one renderer (AMIS) exists, which is a deliberate scope decision, not a gap.

**Belongs in MVP?** Yes — present.

**How to test and verify.** `sdui/conformance` golden-schema tests, extended per field type.

### 3.2 Unified Desk shell, workspaces, navigation — *MVP enhancement*

**Problem it solves.** Users need one coherent application, not a set of disconnected generated pages. Navigation that is derived from modules and permissions is what makes a framework feel like a product.

**What Frappe does well.** The Desk is a single shell; Workspaces group shortcuts, lists, charts and links per role; navigation reflects installed apps and the user's permissions automatically.

**What Awo already supports.** A nav endpoint in `api/sdui` (`Handler.nav`) — note `sdui/nav.go` is now an intentionally empty placeholder pointing there. `web/` provides the shell. `sdui/dashboard` and `sdui/widget` exist.

**What is missing or incomplete.** There is no declarative workspace concept: no `def.Workspace` grouping entities, reports, charts and shortcuts per module and role. Navigation is not yet derived from module registration plus capability grants.

**Recommended Awo design.** A `def.WorkspaceDef` registered by a module, compiled alongside entities, containing typed references to entities, reports and dashboards — each filtered at render time by the viewer's capability grants (the same grants the API uses, never a parallel permission list). Server-driven, consistent with `sdui/`.

**Dependencies.** Capability grants (present), reports (§7.1), dashboards (§7.2). Should follow those, not precede them.

**Belongs in MVP?** No — an enhancement. A credible framework can ship with generated per-entity pages and a flat module nav. But it is the highest-leverage enhancement for "feels like a product".

**How to test and verify.** Golden workspace-schema tests per role, plus a test asserting a workspace never surfaces an entity the viewer lacks read capability for.

### 3.3 Configurable forms and record actions — *MVP essential, present*

**What Awo already supports.** `def/layout.go` for form layout, `def/action.go` + `def/action_runtime.go` for declarative record actions, `def/batch.go` for batch operations, and `PermissionSet.Actions` mapping each action to the capability required to invoke it — so an action cannot be exposed in the UI without being enforced in the API.

**What is missing.** Nothing blocking.

**Belongs in MVP?** Yes — present.

### 3.4 Consistent interaction patterns across modules — *MVP essential, present*

**What Awo already supports.** Because every page is generated from the same compiled metadata by the same generator, consistency is structural rather than a matter of developer discipline. ADR-026 and the canonical SDUI architecture doc ratify this (commit `73b7989`).

**One real inconsistency to fix:** `/api/v1/auth/login` takes `tenant_id` in the body while every other route resolves tenant from the `X-Tenant-ID` header or subdomain (`TECHNICAL_DEBT.md` P2-8). Not a security hole — both paths fail closed — but it is exactly the kind of inconsistency this principle exists to prevent.

---

## 4. Document lifecycle

This is the **largest genuine capability gap** between Awo and Frappe, and the area where Awo is furthest from being a credible ERP framework.

### 4.1 Draft / submit / cancel — *MVP essential, NOT present*

**Problem it solves.** In any real ERP, a document (invoice, journal entry, stock movement, payroll run) is editable while a draft, becomes immutable and financially effective on submit, and can be reversed but never silently edited after that. This immutability is the foundation of auditability, period closing and reconciliation. Without it, "ERP framework" is not an accurate description.

**What Frappe does well.** `docstatus` is a first-class field with exactly three values (0 draft, 1 submitted, 2 cancelled), `is_submittable` marks which DocTypes use it, and the framework enforces that a submitted document's fields cannot change unless explicitly marked `allow_on_submit`. `on_submit` and `on_cancel` hooks fire at precisely defined points. Every downstream module can rely on this contract.

**What Awo already supports.** Only the *vocabulary*: `def/types.go` defines `EventOnSubmit`, `EventOnCancel` and `EventOnApprove` as `EventType` values, and `def.WorkflowTrigger` can bind them to Temporal workflows. But these fire only when "a custom `submit` action is invoked" — the comment in `def/types.go` says so explicitly. **There is no `docstatus` concept, no submittable-entity marker, no immutability enforcement, and no state machine.** A repository-wide search for `docstatus`/`DocStatus` returns zero matches. Each application would have to invent and enforce its own convention, inconsistently.

**Recommended Awo design.**
- A `Submittable bool` (or a `Lifecycle` struct) on `SystemDefinition`/`CustomDefinition`.
- A framework-owned `doc_status` column emitted by `generator/generator.go` for submittable entities, with a `CHECK` constraint restricting it to the three legal values — so the database, not just Go code, enforces the domain.
- Transitions exposed as framework-provided actions (`submit`, `cancel`) with their own capability identifiers (`{module}.{entity}.submit`), so they are authorized exactly like any other action rather than through a parallel mechanism.
- Immutability enforced in the mutation pipeline (`runtime/`), with a per-field `AllowOnSubmit bool` escape hatch mirroring Frappe's — and **additionally** a database-level backstop: a trigger, or an RLS `WITH CHECK` on `UPDATE`, rejecting changes to a submitted row's protected fields. Awo's architectural identity is "the database enforces what the database can enforce"; Phase 0's `platform_setting` finding is a reminder of what happens when a policy is assumed rather than checked.
- `EventOnSubmit`/`EventOnCancel` keep their current meaning and now have a real, framework-defined firing point, so existing `WorkflowTrigger` wiring gains correctness rather than changing shape.
- Keep lifecycle **state** (`doc_status`) strictly separate from **approval state** (§4.3). Conflating them is a known source of confusion; a document can be approved and not yet submitted, or submitted and pending approval, depending on the business process.

**Dependencies and architectural implications.** Touches `def`, `generator`, `runtime` (mutation pipeline), `audit` (transitions must be audited), and the SDUI generator (a submitted record's form must render read-only). It should come *after* §2.3's generator-authoritative work, because it adds a framework-owned column — and Phase 0 demonstrated what hand-written migrations do to framework-owned columns.

**Belongs in MVP?** **Yes — this is the top-priority MVP-essential gap in this document.** Everything else in §4 can wait; this cannot, because applications built before it exists will each invent an incompatible substitute.

**How to test and verify.** Live PostgreSQL tests: a draft is editable; submit flips `doc_status` and is audited in the same transaction; a protected field update on a submitted row is rejected *both* by the pipeline and, with the pipeline bypassed, by the database; `allow_on_submit` fields remain editable; cancel is permitted only from submitted; every illegal transition is rejected; the SDUI form for a submitted record renders read-only. Transition and audit record must be in one transaction — assert that a forced rollback leaves neither.

### 4.2 Amend — *Post-MVP*

**Problem it solves.** A cancelled document often needs a corrected successor with a traceable link to the original, rather than an edit that destroys the audit trail.

**What Frappe does well.** `amended_from` links the new document to the cancelled one, and the amended copy starts as a fresh draft.

**What Awo supports.** Nothing specific. `def/edge.go` could express the link.

**Recommended Awo design.** An `amended_from uuid REFERENCES <same table>(id)` column for submittable entities plus a framework `amend` action that clones the cancelled record as a new draft. Thin once §4.1 exists.

**Belongs in MVP?** No. It is a small, well-understood addition on top of §4.1, and nothing else depends on it.

**How to test and verify.** Amend is legal only from cancelled; the new record is a draft; the link is set; the original stays cancelled and immutable.

### 4.3 Approval / rejection with controlled transitions — *MVP enhancement*

**Problem it solves.** Most business documents need multi-step human approval with per-state permissions and a clear audit trail.

**What Frappe does well.** A user-configurable Workflow with states, transitions, the role allowed to make each transition, and per-state editability.

**What Awo already supports.** `workflow/` provides a Temporal-backed durable execution layer (`executor.go`, `saga.go`, `activity.go`, `signal.go`, `worker.go`) — genuinely stronger than Frappe's for long-running, multi-service processes. `def.WorkflowTrigger` publishes a durable workflow-start intent through the same transaction as the mutation, dispatched after commit by the outbox relay (at-least-once). `EventOnApprove` exists.

**What is missing.** No *declarative* approval state machine over an entity: no states, no per-transition capability requirement, no per-state field editability. Today each application would hand-build this on Temporal — powerful but a lot of work for the common case, and inconsistent between modules.

**Recommended Awo design.** A declarative `def.ApprovalFlow` (states, transitions, required capability per transition, per-state read-only field sets) that compiles into capability grants and SDUI affordances, and whose transition execution uses the existing Temporal machinery for anything long-running. Explicitly separate from `doc_status`. Declarative in metadata, durable in Temporal — this is the shape that preserves both Awo's explicitness and its reliability advantage.

**Dependencies.** §4.1 (lifecycle) and §5.1/§5.4 (capability model). Must not precede §4.1.

**Belongs in MVP?** No — an enhancement. A framework can ship credibly with `doc_status` plus hand-built Temporal workflows for approval. But this is the second-highest-leverage enhancement after workspaces.

**How to test and verify.** Transition matrix tests (every legal transition succeeds with the right capability, every illegal one and every unauthorized one is rejected); per-state editability enforced server-side; a crash mid-transition leaves a recoverable state.

### 4.4 Transactional integrity around lifecycle transitions — *MVP essential, present*

**What Awo already supports.** This is an area where Awo is **ahead** of Frappe and should stay there. `def/hook.go` documents, per hook, whether it runs inside the transaction and that an error causes rollback. `events/outbox` guarantees that a workflow-start intent is committed in the same transaction as the mutation and its audit record, then dispatched after commit — so a rolled-back mutation cannot leave a dangling side effect, and a committed one cannot lose its intent. `tx/` and `lock/` support this.

**Recommended design.** Preserve exactly. When §4.1 lands, the `doc_status` transition, its audit record and any outbox event must share one transaction, and that must be asserted by a test that forces a rollback.

---

## 5. Security and permissions

### 5.1 Role-based permissions — *MVP essential, present*

**What Awo already supports.** `def.PermissionSet` declares capability identifiers (`{module}.{entity}.{operation}`) per operation and per action, never role names — a deliberate decoupling (ADR-001, ADR-011) that is cleaner than embedding roles in the definition. The compiler turns these into `CapabilityGrant` records; Casbin (`casbin_rule`) stores the role→permission mapping, seeded in `iam_role_permissions`; `platform-admin` short-circuits ahead of grant evaluation.

**What is missing.** `router.RegisterOptions.Authz` can be omitted by a downstream application, silently disabling RBAC (`TECHNICAL_DEBT.md` P1-2). That is a Phase 1 item and a genuine footgun of exactly the kind this document's rule 2 warns about — an implicit default where an explicit requirement belongs.

**Belongs in MVP?** Yes — present, with P1-2 to close.

### 5.2 Record-level permissions — *MVP essential, partially present*

**Problem it solves.** Users need to see their own records, their team's records, or their branch's records — not every record their role can technically read.

**What Frappe does well.** User Permissions restrict a user to records matching specific link-field values, applied automatically to lists, reports and the API.

**What Awo already supports.** Two mechanisms: PostgreSQL RLS for the tenant boundary (now with a startup-enforced restricted serving role), and `PermissionSet.Policy` — a `PolicyFunc` returning a row-level `filter.Filter` applied to all reads, which can narrow by the viewer's attributes. `platform/organization` adds `OrganizationService.ResolveScope()` returning organization IDs the application passes as an explicit `IN` predicate, with its migration header stating emphatically that org visibility is an application-layer concern and must never be conflated with RLS.

**What is missing or incomplete.** `Policy` is imperative Go per entity, not declarative, so it is not introspectable, not reflected automatically in SDUI, and easy to forget. There is no declarative "restrict to records whose `<link field>` is in the viewer's permitted set". And the finding recorded as `P1-5` is directly relevant: four table families (`events_outbox`, `casbin_rule`, `awo_naming_series`, `platform_audit_log`) rely entirely on application code for isolation, with no database backstop. **Corrected 2026-12-08:** that entry originally asserted none of the four was a bug. One was — `platform_audit_log`'s read path had no tenant filter at all (`P0-A`, now fixed) — and two of the four (`casbin_rule`, `awo_naming_series`) turned out to be dead tables whose stated protections described code that does not exist. This is the strongest evidence in the repository for §5.4's argument that application-layer isolation needs automated, non-circular verification.

**Recommended Awo design.** A declarative `def.RecordScope` — naming a link field and a resolver for the viewer's permitted values — that compiles into the same `filter.Filter` the imperative `Policy` produces today, so it is introspectable and automatically honoured by lists, reports and the SDUI generator. Keep `Policy` as the escape hatch for genuinely complex cases. Separately, resolve each `P1-5` exemption on its merits.

**Belongs in MVP?** Yes, in the sense that *some* working record-level mechanism is essential and one exists. The declarative form is the enhancement.

**How to test and verify.** Live PostgreSQL tests proving a viewer sees exactly their permitted records through the API, through a report, and through a background job — the same assertion repeated at all three surfaces, because §5.4 is where this kind of control usually fails.

### 5.3 Field-level permissions — *MVP enhancement, and a real gap today*

**Problem it solves.** Salary, cost price and bank details must be hidden from users who may legitimately read the rest of the record.

**What Frappe does well.** `permlevel` on a field plus per-level role permissions, enforced server-side on both read and write.

**What Awo already supports.** `def/field.go` has `Hidden`, `ReadOnly` and `HiddenOn`. **These are SDUI rendering hints only.** `Hidden` "removes this field from SDUI list and form views while keeping it" available; `ReadOnly` "renders the field as read-only in SDUI edit views". Nothing strips a hidden field from an API response or rejects a write to a read-only field.

**Why this is a security gap, not a cosmetic one.** A server-driven UI makes it very natural to assume the server decides what the client sees. For `Hidden`/`ReadOnly` that assumption is false: the field is still in the API payload and still writable. A developer marking a salary field `Hidden` would reasonably believe they had protected it. **This should be recorded in the debt register as a P1 item** — it is the same class of error as Phase 0's `platform_setting` finding (a control that looks enforced but is not).

**Recommended Awo design.** A `FieldDef.ReadCapability`/`WriteCapability` pair (capability identifiers, consistent with `PermissionSet`), enforced in one place in the response-serialization and mutation paths so it cannot be bypassed per route, with the SDUI generator deriving its rendering from the same metadata. Rename or clearly re-document `Hidden`/`ReadOnly` as presentation-only so the distinction is unmistakable.

**Dependencies.** Capability model (present). Touches `runtime/`, `api/`, `sdui/generator`.

**Belongs in MVP?** The *enforcement* mechanism is an enhancement. **Correcting the documentation so nobody mistakes `Hidden` for a security control is MVP-essential and nearly free.**

**How to test and verify.** For an entity with a capability-protected field: an unauthorized reader's API response omits it entirely (assert on raw JSON, not a struct); an unauthorized writer's attempt to set it is rejected; the generated SDUI schema omits it; an authorized actor sees and writes it.

### 5.4 Consistent enforcement across API, UI, reports and background operations — *MVP essential, partially present*

**Problem it solves.** Permission systems fail at their edges. A control enforced in the API and forgotten in the report engine or the background job is not a control.

**What Frappe does well.** Permissions are applied centrally in the ORM layer, so every surface inherits them.

**What Awo already supports.** API and UI share the compiled capability grants, which is the single most important consistency property and it is correct by construction. RLS applies to every connection in the serving pool regardless of surface — now proven pool-wide by `TestValidateServingRole_ConnectionPoolAppliesRoleToAllConnections`.

**What is missing or incomplete.** Three edges are not demonstrably covered:
- **Reports.** `report/` generates SQL from a `ReportDefinition`. RLS still applies, but there is no evidence that `PermissionSet.Policy`/record-level narrowing is applied to report queries.
- **Background operations.** The outbox relay and scheduled jobs run without a tenant context by design. That is correct for their purpose, and it is exactly why `P1-5`'s four tables have RLS off — but it means a bug in those paths has no database backstop. `P0-A` was precisely that bug, in the audit read path, and it went unnoticed because the exemption had been recorded as deliberate rather than verified.
- **No real end-to-end test** exercises HTTP → middleware → service → PostgreSQL and asserts the persisted result (`TECHNICAL_DEBT.md` P1-4), so cross-surface consistency is currently argued rather than demonstrated.

**Recommended Awo design.** Route report execution through the same capability check and record-scope filter as entity reads. For background operations, give each a dedicated PostgreSQL role and an RLS policy that admits that role explicitly, replacing "RLS off" with "RLS on, with a named exemption" — which keeps the database backstop while preserving the cross-tenant access those jobs genuinely need. Then prove all of it with the Phase 1 e2e test.

**Belongs in MVP?** Yes. This is the capability that determines whether the security model is real.

**How to test and verify.** One assertion repeated at every surface, as described in §5.2. Closing `P1-4` is a prerequisite.

---

## 6. Extensibility

### 6.1 Hooks and extension points — *MVP essential, present*

**What Awo already supports.** `def.HookSet` provides seven typed hooks (`BeforeValidate`, `BeforeCreate`, `AfterCreate`, `BeforeUpdate`, `AfterUpdate`, `BeforeDelete`, `AfterDelete`), each documenting whether it runs inside the transaction and what an error does. This is **better than Frappe's** for the stated goal of avoiding implicit behaviour: the transaction boundary is part of the contract, not folklore.

**What is missing.** No `on_submit`/`on_cancel` hooks, because there is no submit/cancel — see §4.1. They should be added as part of that work.

**Belongs in MVP?** Yes — present.

### 6.2 Custom fields — *MVP essential, present and now schema-correct*

**Problem it solves.** Tenants need to extend entities without a migration, a deployment, or a fork.

**What Frappe does well.** Custom Fields and Property Setters let a site extend any DocType, surviving upgrades.

**What Awo already supports.** `platform/metadata` defines `platform_custom_field`; values live in a `custom_fields JSONB` column on each system entity table; the metadata service merges definitions into the resolved entity schema at request time, and the API, SDUI page generation and the Filter DSL treat custom fields identically to system fields. `platform/metadata/hooks.go` validates the `cf_` naming convention. **Architecturally this is stronger than Frappe's approach**: because custom fields never alter table DDL, a tenant customization cannot conflict with a framework migration — one of the specific risks this document was asked to be deliberate about.

**Phase 0 relevance.** This feature's table was one of the five that had never been applied anywhere. Phase 0 registered it and, in doing so, found that its unique constraint omitted `tenant_id` — meaning the first tenant to define a field name would have locked out every other tenant, breaking precisely this capability. Fixed and pinned by a regression test (`TECHNICAL_DEBT.md` P0-3). **Custom fields are, as of Phase 0, backed by a real table for the first time.**

**What is missing.** No equivalent of Property Setters (overriding a *system* field's label, default or requiredness per tenant). No JSONB GIN index strategy is documented for querying custom fields at scale.

**Recommended Awo design.** Add a tenant-scoped property-override table resolved in the same request-time merge. Benchmark and document custom-field filtering, adding GIN indexes on `custom_fields` where the generator can justify them (`platform_organization` already does this).

**Belongs in MVP?** Yes — present.

**How to test and verify.** Live tests: two tenants independently define same-named fields (now covered); a custom field is filterable, sortable and renderable; a framework migration adding a system field does not disturb existing custom fields.

### 6.3 Installable applications and modules — *Post-MVP*

**What Awo already supports.** Modules register declaratively via `def.Register` and blank imports; `platform/registry` models `platform_module` and per-tenant `platform_tenant_module` activation state with status transitions (`installing`/`active`/`suspended`/`uninstalling`). `module/` holds an unused dependency resolver.

**What is missing.** There is no actual install *mechanism* — module registration is compile-time (blank imports), so "installing an app" means rebuilding the binary. `platform_registry` tracks state for a process that does not exist yet. Note that `platform_registry` was itself one of the five modules whose table did not exist before Phase 0, and it remains one of the packages with zero test coverage (`P2-5`).

**Recommended Awo design.** Keep compile-time module registration — it is a core architectural asset (no runtime code loading, no hidden dependencies, everything verifiable at boot). Define "installable" as *per-tenant activation of a compiled-in module*, using the `platform_tenant_module` state machine to gate routes, navigation and migrations. A Go plugin or out-of-process extension model should be rejected unless a compelling need appears: it would reintroduce exactly the hidden-dependency and upgrade-fragility risks this document is meant to guard against.

**Belongs in MVP?** No. Per-tenant activation is an enhancement; third-party distributable apps are post-MVP at best.

**How to test and verify.** Activating a module for one tenant exposes its routes and nav for that tenant only; suspending removes them; nothing leaks across tenants. (Would also finally give `platform/registry` test coverage.)

### 6.4 Customization without modifying framework internals — *MVP essential, present*

**What Awo already supports.** Hooks, `PageBuilderSet` overrides, `PolicyFunc`, custom fields, driver/adapter interfaces (`driver/`, `contrib/`), and `def.Register`. An application depends on `def`, `driver` and service interfaces — not on framework internals.

**Belongs in MVP?** Yes — present. Protect it: every capability proposed above must land as metadata plus a typed interface, never as a framework internal an application is expected to patch.

---

## 7. Business application capabilities

### 7.1 Reports and operational views — *MVP enhancement*

**Problem it solves.** Business users need filtered, grouped, aggregated views they can define and run without a developer.

**What Frappe does well.** Report View over any DocType, plus Query Report and Script Report, all permission-aware, all exportable, all usable without front-end work.

**What Awo already supports.** `report/report.go` — a `ReportDefinition` DSL (entity, fields, raw expressions with aliases, edge joins, `filter.Filter` predicates, `GroupBy`, `OrderBy`) compiled into a single parameterized PostgreSQL query. The SQL layer is solid and parameterized, which is the part that is easy to get dangerously wrong.

**What is missing.** No UI surface, no saved/shareable report definitions, no export, and — the important one — no demonstrated permission integration (§5.4).

**Recommended Awo design.** A `def.ReportDef` registered like an entity, compiled into a capability grant and an SDUI page, executed through the same capability check and record-scope filter as entity reads. Saved tenant-defined reports become rows in a tenant-scoped, RLS-protected table (which Phase 0's `assertEveryTenantScopedTableHasRLS` will now enforce automatically).

**Dependencies.** §5.2/§5.4 for permission correctness; §3.2 for surfacing in workspaces.

**Belongs in MVP?** No — an enhancement. But a business-application framework with no report surface will feel incomplete, so it is the natural next enhancement after workspaces and approvals.

**How to test and verify.** Golden SQL tests (present); live tests that a report returns only rows the viewer may read, including cross-tenant negative cases.

### 7.2 Dashboards — *MVP enhancement*

**What Awo already supports.** `sdui/dashboard/dashboard.go` and `sdui/widget`.

**What is missing.** No declarative dashboard definition tied to modules and capabilities; no number/chart card derived from a `ReportDefinition`.

**Recommended Awo design.** Dashboards as compositions of `ReportDef`s — never a parallel query path. One query layer, one permission path.

**Belongs in MVP?** No. Depends on §7.1.

### 7.3 Background jobs and scheduled tasks — *MVP essential, present*

**What Awo already supports.** `scheduler/` (cron-based, cancellable by `JobID`, documented thread-safe), `events/outbox` with a relay, and Temporal via `workflow/` for durable multi-step execution. **Corrected 2026-12-08:** this section originally cited `outbox relay started` as live evidence of a working relay. That observation came from `cmd/server` only — `awo serve`, the entrypoint README recommends, had the relay commented out and never subscribed the workflow-trigger subscriber, so it silently accumulated outbox rows and dispatched no workflow triggers (`TECHNICAL_DEBT.md` P1-C). Both entrypoints now start exactly one relay with the subscriber wired, verified by real event delivery through a running server. The outbox pattern means a job intent is committed with its causing transaction — **materially more reliable than a best-effort queue**, and the direct answer to the "unreliable background job execution" risk.

**What is missing.** Jobs are registered in Go, not declaratively per module, so they are not introspectable. Degraded mode when `TEMPORAL_HOST` is unset is logged clearly, which is good, but there is no declarative job inventory.

**Recommended Awo design.** A `def.ScheduledJob` on the module definition (cron spec, handler, capability context) compiled into an inventory, so jobs are listable, testable and observable per module. Keep the existing execution machinery.

**Belongs in MVP?** Yes — present, and reliable on both serving entrypoints as of the P1-C fix. The declarative inventory is a small enhancement.

**How to test and verify.** `scheduler_test.go` covers the mechanism; add a test that a rolled-back transaction leaves no outbox row and a committed one is dispatched exactly once per delivery attempt (at-least-once semantics asserted explicitly, since that is the real contract).

### 7.4 Notifications — *MVP enhancement*

**What Awo already supports.** Very little. `platform/notification/definition.go` and `platform/mail/definition.go` are entity definitions with **no migrations at all**. `platform/notifications` (plural) has a migration, a driver, hooks and a service — but is dormant, conflicts with the singular package on `Name`+`Module`, and is deliberately left unregistered by Phase 0 (`TECHNICAL_DEBT.md` P0-2). **This is the least mature area surveyed, and it has an unresolved structural conflict.**

**What Frappe does well.** Notification documents with conditions on document events, email/system/Slack channels, and templates — all configurable without code.

**Recommended Awo design.** Resolve the singular/plural duplication first — that is a prerequisite, not a detail; two packages claiming the same entity name is a latent `def.Register` panic. Then define one notification module with a template entity, a channel driver interface (`driver/`-style, so email/SMS/push are adapters), and delivery dispatched via the **outbox** so a notification is never sent for a rolled-back transaction and never lost for a committed one. Conditions expressed as `filter.Filter` over the entity, bound to lifecycle events — which makes §4.1 a soft dependency.

**Belongs in MVP?** No — an enhancement. But the duplication cleanup should be scheduled regardless of when notifications are built, because it is a correctness hazard sitting in the tree today.

**How to test and verify.** A rolled-back transaction sends nothing; a committed one enqueues exactly one notification per matching condition; channel drivers are swappable in tests via a fake.

### 7.5 Integrations and webhooks — *Post-MVP*

**What Awo already supports.** `events/` + `events/outbox` give a reliable internal event substrate — the hard half of outbound integration. `ioport/` provides import (`importer.go`) with live PostgreSQL tests.

**What is missing.** No outbound webhook subscription model, no inbound integration endpoints, no OAuth client support.

**Recommended Awo design.** Outbound webhooks as another outbox subscriber alongside `WorkflowTriggerSubscriber` — reusing the existing durable dispatch rather than adding a second delivery mechanism. Subscriptions as a tenant-scoped, RLS-protected entity.

**Belongs in MVP?** No.

### 7.6 Reusable business components — *Deliberately excluded from the framework*

**What Frappe/ERPNext does.** ERPNext ships accounting, inventory, HR, CRM and manufacturing as a vast application library on top of Frappe.

**Recommendation.** Keep this **out of the framework**, deliberately and permanently. Awo's value proposition is the framework; shipping domain modules would multiply maintenance surface, drag domain opinions into framework decisions, and compete with the adopters Awo is meant to serve. Note the distinction from Frappe, where the framework and ERPNext are separate projects — Awo should preserve that separation from the start.

**What belongs in the framework instead** (and partly exists): naming series (`runtime/naming`, `awo_naming_series`), organization hierarchy (`platform/organization`), audit (`platform/audit`), settings (`platform/settings` — live as of Phase 0), feature flags (`platform/flags` — live as of Phase 0), custom fields (`platform/metadata` — live as of Phase 0). Domain content belongs in a separate `awo-erp`-style repository, built *on* Awo, which would also serve as the credibility proof that Awo is a usable framework.

**Belongs in MVP?** No — excluded by design. One strong reference application (`examples/expense`, once §2.3 is closed) is the right amount of domain content.

---

## 8. Deliberately excluded

Rejected on architectural grounds, not postponed. Each would erode something in §0's preserved list.

### 8.1 Runtime DocType creation by end users

**What Frappe does.** Users create entirely new DocTypes through the UI at runtime; tables are created on the fly.

**Why excluded.** It is fundamentally incompatible with centralized metadata compilation, Go's type system, and the compile/boot-time verification that is Awo's main defence against the implicit-behaviour and upgrade-fragility risks this assessment was asked to be deliberate about. It would also mean user-triggered DDL in a multi-tenant database — a serious security and operational surface.

**What Awo offers instead.** `def.CustomDefinition` for developer-defined custom entities, and custom *fields* (§6.2) for runtime extension without DDL. This covers the large majority of the real need — extending existing entities — without the cost.

### 8.2 Server Scripts / user-authored runtime code

**What Frappe does.** Users write Python that runs server-side, stored as data.

**Why excluded.** Arbitrary user code executing in the server process is incompatible with Go's compilation model and would defeat the explicitness, debuggability and auditability Awo is built around. It is also a tenant-isolation hazard of the first order: user code in-process sits behind every RLS and capability check.

**What Awo offers instead.** Compiled hooks (§6.1), declarative actions, and Temporal workflows for complex logic — all reviewed, versioned and tested like any other code.

### 8.3 Frappe's site/database-per-tenant model

**What Frappe does.** Each site is typically its own database.

**Why excluded.** Awo's RLS-based shared-schema isolation is a core architectural asset, now with a startup-enforced restricted serving role. Switching models would discard that and multiply migration and connection-pool overhead per tenant.

**Caveat, stated honestly.** Shared-schema isolation concentrates risk: one missing RLS policy exposes all tenants. Phase 0 found exactly that class of defect twice (`P0-3`), the follow-up review found a third in the audit read path (`P0-A`), and four tables rely on application code alone (`P1-5`). The correct response is not to change isolation models but to keep investing in automated, non-circular verification — `assertEveryTenantScopedTableHasRLS` is the pattern, and it should be extended, not retired.

### 8.4 A second UI renderer, or a client-side-rendered Desk

**Why excluded for now.** One server-driven renderer (AMIS) is what makes cross-module consistency structural rather than a matter of discipline. A second renderer doubles the conformance surface. ADR-026 ratified the canonical SDUI architecture; revisit only with a specific, evidenced need.

---

## 9. Recommended sequencing

Not a commitment — input to the operator's own roadmap decisions. Each item assumes its predecessors.

**Already done:** Phase 0 — RLS serving-role safety and platform migration completeness.

**Highest priority, MVP-essential gaps (roughly the existing Phase 1, re-prioritized by Phase 0's findings):**
1. **Generator-authoritative schema** (§2.3) — Phase 0 found three hand-written migrations drifted from the generator contract, one of them a cross-tenant write hole. This is now evidenced as a security concern, not only a "define once" credibility concern.
2. **Correct the `Hidden`/`ReadOnly` documentation** (§5.3) — nearly free, and prevents a developer mistaking a rendering hint for a security control. Should be filed as a new P1 debt item.
3. **Authz-required in the router** (§5.1, existing `P1-2`).
4. **A real HTTP→PostgreSQL end-to-end test** (§5.4, existing `P1-4`) — without it, cross-surface permission consistency is argued, not demonstrated.
5. **Document lifecycle: draft / submit / cancel** (§4.1) — the largest genuine capability gap, and the one that gets more expensive the longer applications are built without it.

**Then, MVP enhancements in dependency order:**
6. Field-level permission *enforcement* (§5.3).
7. Declarative record scope (§5.2) and report permission integration (§5.4).
8. Reports as first-class definitions (§7.1).
9. Workspaces and navigation (§3.2).
10. Declarative approval flows (§4.3).
11. Dashboards (§7.2); notifications after the singular/plural cleanup (§7.4).

**Post-MVP:** amend (§4.2), per-tenant module activation (§6.3), webhooks and integrations (§7.5), application packaging (§7.2 of the capability table), fixtures (§7.3 of the capability table).

**Never:** §8 in full.

---

## 10. Related documents

- `docs/audit/MVP_ASSESSMENT.md` — current-state MVP assessment.
- `docs/audit/ARCHITECTURE_REVIEW.md` — architecture review.
- `docs/audit/TECHNICAL_DEBT.md` — the debt register; `P0-1`/`P0-3` resolved in Phase 0, `P0-A`/`P0-B`/`P1-C` resolved in the security remediation phase, `P0-2` downgraded to partially resolved, and `P1-5`/`P1-6`/`P1-7`/`P2-9` open.
- `docs/audit/MVP_ROADMAP.md` — phased roadmap; Phase 0 status recorded there.
- `docs/superpowers/plans/2026-12-08-phase0-security-migrations.md` — the Phase 0 plan and its execution log.
- `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md` — the original investigation that identified both P0s.

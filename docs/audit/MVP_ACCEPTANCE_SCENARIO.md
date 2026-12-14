# Awo — MVP End-to-End Acceptance Scenario

**Purpose.** One complete business-application workflow, exercised through the real stack, that becomes the MVP regression test. Isolated test environment and synthetic data only — never production data.

**Status: partially implemented.** MVP Hardening Sprint 1 built most of it while proving the security fixes, because proving them honestly required the real chain end to end. This document states exactly which steps run today, where, and which remain proposals.

**Written:** 2026-12-08. **Updated 2026-12-14** (MVP Sprint 2 — SDUI completeness): steps 8 and 10 closed, §3.1, §3.2 and §3.5 closed. Every "exists today" claim names the test that proves it and was executed.

---

## 1. Why this exists

A collection of green unit tests does not demonstrate a framework. The question is whether a developer can define an entity and get a working, secure, multi-tenant business application out of it. That is one scenario, not fifteen assertions, and it should fail loudly if any layer regresses.

The scenario deliberately uses a **real registered entity** through the **real router** — `router.Register` with the production middleware chain — against **real PostgreSQL with RLS enforced under a non-superuser role**. Where a step is stubbed, it is named.

---

## 2. Coverage today

The harness lives in `api/router/tenant_identity_pg_test.go` (`setupIdentityHarnessFor`) and is shared by the tenant-identity, audit and field-permission suites. It builds: a real entity definition → `registry.BuildFrom` → `compiler.Compile` → real migration-applied tables → a real Fiber app with `router.Register` → real `contrib/pgx` repository → real Casbin evaluator.

| # | Step | Status | Evidence |
|---|---|---|---|
| 1 | Entity definition and registration | **Covered** | `tenantCheckDef`, `fieldPermsDef` → `registry.BuildFrom` |
| 2 | Metadata compilation | **Covered** | `compiler.Compile`; `require.NotNil(schema.ByName[...])` |
| 3 | Database migration | **Covered** | real `platform_tenant` + `platform_audit_log` migrations applied; full set in `cmd/migrate/completeness_pg_test.go` and `cmd/awo/entity_persistence_pg_test.go` |
| 4 | Tenant-scoped persistence | **Covered** | RLS enforced under `awo_app`; `TestTenantIdentity_PG_CrossTenantCRUDIsBlocked` asserts database rows, not status codes |
| 5 | Authentication | **Covered (session lookup stubbed)** | real `RequireAuth` + real `auth.Session`; `TestTenantIdentity_PG_UnauthenticatedRequestsExposeNothing` |
| 6 | Role and permission enforcement | **Covered** | real `auth.NewCasbinEvaluator` with real role→permission bindings |
| 7 | Generated API | **Covered** | all six CRUD routes plus `/:id/history` exercised over HTTP |
| 8 | Server-driven UI | **Covered** | `TestSDUIAcceptance_EndToEnd_PG` (Sprint 2) drives list / create / detail / edit screens and executes the URLs they declare; `TestSDUI_PG_*` pins the security chain |
| 9 | CRUD where allowed | **Covered** | create/read/update/delete, positive and negative |
| 10 | Server-side validation | **Covered** | `TestSDUIAcceptance_EndToEnd_PG/08_server_side_validation_is_authoritative`: Required, MaxLen, Select option and numeric Min each → 422 naming the field, with the row not written |
| 11 | Field-level security | **Covered** | `TestFieldPermissions_PG_*`: `ReadOnly` rejected, `Sensitive` withheld, `Hidden` pinned as presentation-only, `tenant_id` not client-settable |
| 12 | Audit recording | **Covered** | `TestAudit_PG_MutationsAreRecordedWithTheAuthenticatedTenant`: create/update/delete, correct tenant, before/after snapshots |
| 13 | Document lifecycle | **Not covered — not implemented** | no `docstatus` exists; see `MVP_CAPABILITY_BASELINE.md` §3.1 |
| 14 | Events / outbox behaviour | **Covered elsewhere** | `cmd/awo/serve_startup_pg_test.go` proves the relay delivers and dispatches a real workflow through a running server; 20 further tests in `events/outbox/relay_pg_test.go` |
| 15 | Reports or operational views | **Not covered** | `report/` has golden SQL tests but no permission-integrated surface |

**Score (after MVP Sprint 2): 13 of 15 steps covered, 2 absent** — document lifecycle (13) and reports (15). Each absence maps to a capability the baseline already classifies as a gap, not to a testing oversight.

**Score as first written (2026-12-08): 11 covered, 1 partial, 3 absent.**

---

## 3. Proposed completion

### 3.1 Add SDUI to the scenario — **DONE (MVP Sprint 2)**

A real `sdui_engine.Engine` is wired into the harness (`withSDUI`) and into the
Sprint 2 suite. Generated list, create, detail and edit schemas are asserted
against the compiled metadata, and — more than originally proposed — the data
URLs those schemas declare are then *executed* through the real API rather than
read as documentation.

**Closed by:** `api/router/sdui_integration_pg_test.go`,
`api/router/sdui_acceptance_pg_test.go`.

### 3.2 Add validation breadth — **DONE (MVP Sprint 2)**

The original note that "the pipeline implements these" was wrong, and
measuring it is what found that out. `Required` was enforced; `MaxLen` and the
`Select` option set were enforced **only by the generated DDL**, so an
over-length value returned HTTP 500 `internal_error` (SQLSTATE 22001) and an
invalid option returned HTTP 400 naming a constraint
(`business_expense_category_check`) rather than a field.

Both are now checked in `runtime.validateDeclaredConstraints` from the same
metadata the DDL is generated from, alongside numeric `Min`/`Max`. The database
constraints remain as the backstop.

**Closed by:** `api/router/sdui_acceptance_pg_test.go` step 08,
`runtime/pipeline_declared_constraints_test.go`.

### 3.3 Add lifecycle once implemented (blocked on §3.1 of the baseline)

Extend the scenario entity with `Submittable: true` and assert the full path: draft → edit → submit → immutable → cancel, with an audit record per transition in the same transaction, and the SDUI form read-only after submit.

**Acceptance:** as specified in `MVP_CAPABILITY_BASELINE.md` §3.1.

### 3.4 Add a report step (blocked on report permission integration)

Define a `ReportDefinition` over the scenario entity and assert it returns only the caller's tenant's rows — the same assertion as step 4, repeated at the report surface, because that is where cross-surface enforcement usually fails.

**Acceptance:** a report run by tenant A returns zero of tenant B's rows, proven against seeded data in both tenants.

### 3.5 Promote to a single named scenario test — **DONE (MVP Sprint 2)**

`TestSDUIAcceptance_EndToEnd_PG` runs the whole generated-UI workflow in order
as one named scenario with numbered subtests, so a single failure name tells a
reviewer which step of the workflow broke. The pre-existing security suites are
kept as-is: they assert properties (tenant identity, audit, field permissions)
that must hold independently of any one workflow.

---

## 4. Deliberate stubs, stated plainly

| Stub | Why it is acceptable |
|---|---|
| Session lookup (`stubSessions`) | `RequireAuth` depends on the `middleware.SessionValidator` interface; the subject under test is the request pipeline, not Redis. The stub returns a genuine `auth.Session`, so the viewer is the production type built the production way. Real Redis sessions are exercised separately. |
| `LinkResolver: nil` (tenant-identity and field-permission suites only) | Link-label resolution has its own RLS test (`contrib/pgx/link_resolver_rls_test.go`). The Sprint 2 and expense suites wire the **real** `contrib.NewLinkResolver`, so label resolution is exercised end to end there. Note that label resolution is a display concern: tenant-scoped validation of a link *value* on write is enforced in the repository regardless of whether a resolver is wired (`contrib/pgx/link_references.go`). |
| Temporal executor | `NoopExecutor` in most tests; a **real** Temporal dispatch is verified in `cmd/awo/serve_startup_pg_test.go` when `TEMPORAL_HOST` is set. |

Nothing security-relevant is mocked: tenant isolation, authorization, field permissions and audit all run against real code and a real database.

---

## 5. How to run what exists

```bash
export TEST_DATABASE_URL="postgres://<migration-role>@localhost:5432/awo?sslmode=disable"
export REDIS_URL="redis://localhost:6379"

# The SDUI completeness scenario (MVP Sprint 2)
go test ./api/router/ -run TestSDUIAcceptance_EndToEnd_PG -v -count=1

# The scenario coverage that exists today
go test ./api/router/ -v -count=1

# Supporting proofs
go test ./cmd/awo/   -run 'TestStartServer|TestEntityPersistence' -v -count=1
go test ./cmd/migrate/ -run TestCompleteness -v -count=1
go test ./audit/     -run 'TestPoolQueryer_History_TenantIsolation' -v -count=1
```

Each creates and drops its own isolated database or schema. No step touches a shared `public` schema's data, and no step uses production data.

---

## 6. Related documents

- [`MVP_CAPABILITY_BASELINE.md`](MVP_CAPABILITY_BASELINE.md) — what is essential, in what order, with acceptance criteria.
- [`TECHNICAL_DEBT.md`](TECHNICAL_DEBT.md) — findings register.
- [`FRAPPE_CAPABILITY_ASSESSMENT.md`](FRAPPE_CAPABILITY_ASSESSMENT.md) — the product-direction reference.

# Awo — MVP End-to-End Acceptance Scenario

**Purpose.** One complete business-application workflow, exercised through the real stack, that becomes the MVP regression test. Isolated test environment and synthetic data only — never production data.

**Status: partially implemented.** MVP Hardening Sprint 1 built most of it while proving the security fixes, because proving them honestly required the real chain end to end. This document states exactly which steps run today, where, and which remain proposals.

**Written:** 2026-12-08. Every "exists today" claim names the test that proves it and was executed.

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
| 8 | Server-driven UI | **Not covered** | `SDUIEngine` is nil in the harness — see §3.1 |
| 9 | CRUD where allowed | **Covered** | create/read/update/delete, positive and negative |
| 10 | Server-side validation | **Partially covered** | `Immutable` → 422 proven; `Required`/`MaxLen` not asserted in this scenario |
| 11 | Field-level security | **Covered** | `TestFieldPermissions_PG_*`: `ReadOnly` rejected, `Sensitive` withheld, `Hidden` pinned as presentation-only, `tenant_id` not client-settable |
| 12 | Audit recording | **Covered** | `TestAudit_PG_MutationsAreRecordedWithTheAuthenticatedTenant`: create/update/delete, correct tenant, before/after snapshots |
| 13 | Document lifecycle | **Not covered — not implemented** | no `docstatus` exists; see `MVP_CAPABILITY_BASELINE.md` §3.1 |
| 14 | Events / outbox behaviour | **Covered elsewhere** | `cmd/awo/serve_startup_pg_test.go` proves the relay delivers and dispatches a real workflow through a running server; 20 further tests in `events/outbox/relay_pg_test.go` |
| 15 | Reports or operational views | **Not covered** | `report/` has golden SQL tests but no permission-integrated surface |

**Score: 11 of 15 steps covered, 1 partial, 3 absent** — and each absence maps to a capability the baseline already classifies as a gap, not to a testing oversight.

---

## 3. Proposed completion

### 3.1 Add SDUI to the scenario (small, do first)

Pass a real `sdui_engine.Engine` into the existing harness and assert that `GET /api/v1/ui/{module}/{resource}/list` returns a schema whose fields match the compiled metadata — specifically that a `Sensitive` field is absent and a `ReadOnly` field is marked read-only. That closes step 8 and gives field-level security a second, UI-facing assertion.

**Acceptance:** generated list and form schemas for the scenario entity contain exactly the expected fields, with no `Sensitive` field present.

### 3.2 Add validation breadth (small)

Assert `Required` rejection, `MaxLen` rejection and `Select` option rejection over HTTP. The pipeline implements these; the scenario simply does not assert them yet.

**Acceptance:** each invalid input returns 422 naming the field; the row is not written.

### 3.3 Add lifecycle once implemented (blocked on §3.1 of the baseline)

Extend the scenario entity with `Submittable: true` and assert the full path: draft → edit → submit → immutable → cancel, with an audit record per transition in the same transaction, and the SDUI form read-only after submit.

**Acceptance:** as specified in `MVP_CAPABILITY_BASELINE.md` §3.1.

### 3.4 Add a report step (blocked on report permission integration)

Define a `ReportDefinition` over the scenario entity and assert it returns only the caller's tenant's rows — the same assertion as step 4, repeated at the report surface, because that is where cross-surface enforcement usually fails.

**Acceptance:** a report run by tenant A returns zero of tenant B's rows, proven against seeded data in both tenants.

### 3.5 Promote to a single named scenario test

The steps currently live across three suites because each grew from a security fix. Once §3.1–3.2 land, consolidate into one `TestMVPAcceptance_EndToEnd_PG` that runs the whole workflow in order, so a single failure name tells a reviewer "the MVP workflow is broken" rather than "one of nineteen tests failed".

---

## 4. Deliberate stubs, stated plainly

| Stub | Why it is acceptable |
|---|---|
| Session lookup (`stubSessions`) | `RequireAuth` depends on the `middleware.SessionValidator` interface; the subject under test is the request pipeline, not Redis. The stub returns a genuine `auth.Session`, so the viewer is the production type built the production way. Real Redis sessions are exercised separately. |
| `LinkResolver: nil` | Link-label resolution has its own RLS test (`contrib/pgx/link_resolver_rls_test.go`). |
| Temporal executor | `NoopExecutor` in most tests; a **real** Temporal dispatch is verified in `cmd/awo/serve_startup_pg_test.go` when `TEMPORAL_HOST` is set. |

Nothing security-relevant is mocked: tenant isolation, authorization, field permissions and audit all run against real code and a real database.

---

## 5. How to run what exists

```bash
export TEST_DATABASE_URL="postgres://<migration-role>@localhost:5432/awo?sslmode=disable"
export REDIS_URL="redis://localhost:6379"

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

# Awo Framework — MVP Roadmap

This roadmap is dependency-aware: phases are ordered so that nothing in a later phase depends on something an earlier phase hasn't delivered. It assumes no rewrite and no new technology — every recommendation builds on architecture this audit found to be sound (see `ARCHITECTURE_REVIEW.md` §3).

---

> **Long-term product direction (operator, 2026-12-08):** Frappe Framework is Awo's standing **product-capability and developer-experience reference** — not an architectural blueprint. The full capability-by-capability assessment, with each capability classified MVP-essential / MVP-enhancement / post-MVP / deliberately-excluded, lives in [`docs/audit/FRAPPE_CAPABILITY_ASSESSMENT.md`](FRAPPE_CAPABILITY_ASSESSMENT.md). It is assessment only — nothing in it is implemented or approved for implementation. Future architecture reviews, feature proposals and roadmap revisions should be checked against it.

## MVP Scope Recommendation

### MVP Core — essential capabilities required for a working framework
- Metadata-driven entity registration, validation, compilation (already real — preserve as-is)
- Generic CRUD engine driven by compiled schema (already real — preserve as-is)
- Generated, metadata-driven routing and OpenAPI (already real — preserve as-is)
- Transactional outbox for events and workflow triggers (already real — preserve as-is)
- Audit logging with same-transaction atomicity (already real — preserve as-is)
- **Schema generation that is actually proven against a real entity** (currently a gap — Phase 1)
- **Enforced tenant isolation that doesn't depend on an operator discovering the right DB role by accident** (currently a gap — Phase 0)

### MVP Supporting Infrastructure — required for reliability and security
- Migration completeness across all platform modules (currently broken for 6 of ~13 — Phase 0)
- RBAC that cannot be silently disabled by omission in downstream applications (Phase 1)
- A real end-to-end test proving the full HTTP→DB chain works (Phase 1)
- CI checks that catch the specific classes of drift found in this audit (generator vs. hand-written schema, migration completeness) (Phases 0–1)

### Post-MVP — should not delay initial release
- Typed struct codegen for entity records (P3-1)
- A second SDUI renderer implementation (P3-2)
- Full Temporal-cluster integration testing (P3-5)
- `module.ModuleRegistry` wiring or removal, OTel tracing instrumentation, dead migration cleanup, doc consolidation, naming cleanup (all P2 items)
- Any new business/domain modules beyond the existing reference (`examples/expense`)

**Explicitly out of scope for MVP, by the user's own instruction and this audit's judgment:** turning Awo into a feature-rich ERP product, adding new renderers, adding new infrastructure dependencies, or rewriting the kernel. The kernel's compile/route/authz/audit/outbox pipeline does not need architectural change — it needs its two P0 gaps and the persistence-generation gap closed.

---

## Phase 0 — Close the two P0 safety gaps

> **STATUS: IMPLEMENTED AND VERIFIED 2026-12-08 — awaiting operator review. All changes are uncommitted in the working tree; nothing has been committed or pushed.**
>
> Delivered against `docs/superpowers/plans/2026-12-08-phase0-security-migrations.md`. Verification summary:
> - `gofmt -l .`, `go vet ./...`, `go build ./...` — all clean.
> - `go test ./... -count=1` with live PostgreSQL 18.7 + Redis — **no failures**.
> - Role safety: `bootstrap/role_safety_pg_test.go`, **13/13 tests PASS** against live PostgreSQL. Live `cmd/server` boot refused with the superuser role (exit 1, actionable error) and succeeded with a restricted role (`/health/ready` → 200).
> - **Ownership gate added 2026-12-14 (correction, not new scope).** The 2026-12-08 check inspected role *attributes* only, leaving the "or table owner" half of P0-1's own problem statement unenforced — a serving role with no unsafe attribute could still own every RLS-protected table and remove isolation with one `ALTER TABLE`. `validateServingRole` now also rejects a connection that owns, or can `SET ROLE` to the owner of, any `relrowsecurity` table, and `README.md`'s grant block was reduced from `GRANT ALL`/`EXECUTE ON ALL FUNCTIONS` to a named least-privilege set. See `docs/audit/PHASE0_IMPLEMENTATION_REPORT.md`.
> - Migration completeness: 11 modules registered in correct topological order, 46 migration files, `go run ./cmd/migrate up` against a brand-new database reaches `version: 40001, dirty: false`; `cmd/migrate/completeness_pg_test.go` PASSES including exhaustive RLS checks over all 14 RLS-enabled tables, idempotent re-apply, registry-derived version assertion, and a full down→up round trip.
>
> **Three deviations from the original Phase 0 plan, all corrections rather than scope expansion** (detail in `TECHNICAL_DEBT.md` P0-2, P0-3, P2-9):
> 1. The plan recorded Task 2 as passing; on independent re-run it did **not** — the migration set failed to apply because `CREATE EXTENSION` is `search_path`-dependent and had leaked all four extensions into a leftover ephemeral test schema. Repaired non-destructively, and the completeness test now provisions a throwaway database rather than a schema.
> 2. Two genuine tenant-isolation defects were found in the two migrations this phase activates — a cross-tenant **write** path into `platform_setting`'s shared system-scope rows, and a non-tenant-scoped unique constraint on `platform_custom_field`. Both fixed and pinned by regression tests. Landing the migration fix without these would have introduced both defects into every future database.
> 3. One pre-existing test (`platform/organization/path_compute_hook_pg_test.go`) read its migration by the old hardcoded filename and broke on the rename; fixed.
>
> **SECURITY REMEDIATION PHASE (2026-12-08, after independent review of Phase 0):** the review did not accept Phase 0 and identified two P0 vulnerabilities and one P1 production-correctness issue, all pre-existing but adjacent to Phase 0's claims. All three are now remediated and verified, uncommitted pending operator review:
> - **P0-A** cross-tenant audit-history disclosure — `audit/queryer.go` had no tenant predicate and relied on RLS that ADR-018 deliberately disables, and the handler performed no ownership check. Fixed by implementing the application-layer filter ADR-018 already mandated (no ADR overturned, no database object changed), with the tenant taken from the authenticated session rather than the `X-Tenant-ID` header.
> - **P0-B** `awo serve` failed **open** — any `LoadRolePermissions` error disabled authentication, RBAC and tenant resolution and injected a platform-admin viewer. Now fails closed, with an explicit two-signal development mode that cannot be activated from a production configuration.
> - **P1-C** `awo serve` never started the outbox relay or workflow-trigger subscriber. Both entrypoints are now consistent, verified by real event delivery through a running server.
>
> Also corrected in this phase: Phase 0's own P1-5 claim that "none of the RLS exemptions is a bug" (false — one was P0-A, and two of the four are dead tables whose stated protections described code that does not exist); P0-2's status, downgraded to **partially resolved** because four compiled entities still have no table; and the PostgreSQL support floor, now ratified at **15+** with CI testing 15 and 16. The dormant plural `platform/notifications` exclusion is **operator-ratified**; the live singular `platform_notification` entity's missing schema remains open.
>
> **MVP HARDENING SPRINT 1 (2026-12-08):** authorized after the acceptance review returned NOT READY. All of Packages 1 and 2 are implemented and verified; nothing is committed.
> - **P0-D / P1-7 cross-tenant bypass CLOSED.** Confirmed exploitable first (a tenant-A user with an ordinary role performed full CRUD on tenant B via `X-Tenant-ID`, verified in database rows, including deleting tenant B's record), then fixed centrally by `api/middleware.RequireTenantMatch`. Platform-admin is not exempt. Proven meaningful: disabling the middleware makes all six cross-tenant subtests fail with the original exploit evidence.
> - **P0-E audit CLOSED.** Audit was flag-disabled by default, deferring to a legacy path ADR-019 had deleted — so a fresh install recorded nothing. Migration `003_enable_unified_audit` completes ADR-019 Phase 3. Enabling it exposed a second, latent bug: `TransactionalWriter` JSON-encoded `changed_fields` into a `text[]` column, which would have made **every audited UPDATE return 500**. Both fixed and tested.
> - **P1-2 router footgun CLOSED.** `router.Register` returns an error and requires `IAM`, `Tenants` and `Authz`; running unprotected needs an explicit `InsecureDisableSecurity`.
> - **P0-2 entity completeness CLOSED.** All four table-less entities resolved (`iam_audit_log` de-registered per ADR-019's own consequence; the other three deferred explicitly), plus a structural guard test so the class cannot return. 17 entities, 32 tables, zero missing.
> - **P1-6 field permissions CLOSED.** `ReadOnly` enforced in the pipeline (422), `Sensitive` actually withheld from responses (it never was, despite its own documentation and IAM's migration comment), `Hidden` documented as presentation-only.
> - **Baseline documented:** `docs/audit/MVP_CAPABILITY_BASELINE.md` and `docs/audit/MVP_ACCEPTANCE_SCENARIO.md`. The three remaining MVP-essential gaps are SDUI completeness, **document lifecycle** (still zero `docstatus` matches), and generator-authoritative schema.
>
> **Scope held:** `platform/notifications` (plural) and `platform/tenant`'s `org_unit`/`branch` remain deliberately unregistered and untouched. Phases 1–3 below are untouched. Two new open items were recorded rather than fixed: `P1-5` (four table families rely on application code, not RLS, for isolation) and `P2-9` (the `CREATE EXTENSION`/`search_path` hazard in the already-applied bootstrap migration). Neither blocked Phase 0.

**Objective:** Make the framework safe to run multi-tenant, and make every documented platform module actually functional against a freshly migrated database. Nothing else in this roadmap should ship before this phase, since both gaps are silent (no error surfaces today) and security-relevant.

**Features / components:**
1. A startup-time check that queries `pg_roles.rolsuper`/`rolbypassrls` for the configured `DATABASE_URL` role and refuses to serve traffic if that role can bypass RLS. **Extended 2026-12-14:** the check must also reject a role that owns (or can `SET ROLE` to the owner of) an RLS-protected table, since `FORCE ROW LEVEL SECURITY` does not stop an owner from disabling RLS or rewriting its policies.
2. Fix `migration.BuildFS`'s filename parser (or rename the affected files) so the 6 orphaned platform modules' migrations are actually loaded; add the missing blank imports to `cmd/migrate/main.go`.
3. Correct the false guarantee in `docs/18-security/SECURITY_MODEL.md:55`.
4. A documented, supported two-role setup (migration-owner role vs. restricted serving role) replacing the current single-superuser Quick Start.

**Exact packages/files affected:** `bootstrap/bootstrap.go`, `contrib/pgx/*` (connection setup), `migration/migration.go` (`parseSQLFilename`), `cmd/migrate/main.go`, `platform/{organization,settings,flags,metadata,registry}/migrations/*.sql`, `platform/tenant/migrations/*.sql` (the `org_unit`/`branch` files), `docs/18-security/SECURITY_MODEL.md`, `README.md` (Quick Start).

**Dependencies:** None — this is the foundational phase.

**Expected deliverables:** Server refuses to start against a superuser/bypass-capable role with a clear error; all platform modules' tables exist on a clean, fully migrated database **and on an existing database upgraded in place**.

**Approved active migration scope (ratified 2026-12-14): 12 sources** — `bootstrap` (0), `outbox` (5), `tenant` (10), `iam` (20), `settings` (21), `flags` (22), `metadata` (23), `registry` (24), `audit` (25), `organization` (26), `expense` (40), `backfill` (50). The audit's original "six modules" figure is explicitly **not** the target: two of those six are not active modules (`platform/tenant`'s retired `org_unit`/`branch`, and `platform/notifications`), and `backfill` — which the audit never anticipated — is required. See `TECHNICAL_DEBT.md` P0-2a for the evidence behind each inclusion and exclusion.

**`platform/notifications` (plural) stays unregistered — decision ratified, not deferred.** Measured against the real compiled registry, **17 entities are registered and none is a notification entity**: the singular `platform/notification` is the design of record but is deliberately unregistered pending implementation, and the plural package is historical. The plural module has no live consumer (its only importer is build-tagged *and* does not compile) and its migration is column-incompatible with the design of record. Registering it would create a table satisfying neither entity.

**Acceptance criteria:**
- Re-running this audit's exact empirical test (connect as the configured role, attempt cross-tenant read/write) against a corrected setup either fails to connect (safeguard triggered) or correctly denies cross-tenant access.
- **(Added 2026-12-14)** The startup gate rejects a serving role that owns an RLS-protected table, and one that can `SET ROLE` to such a table's owner — and *accepts* a restricted serving role holding only DML grants on tables owned by the migration role, so the gate does not reject the two-role setup it prescribes.
- **(Added 2026-12-14)** A restricted serving role is proven, against real PostgreSQL, unable to disable RLS, un-force RLS, drop or add policies, take ownership, `SET ROLE` to the owner, or grant itself `BYPASSRLS`/`SUPERUSER`.
- **(Added 2026-12-14)** A database already at the pre-Phase-0 watermark (40002) that is missing the five modules' schemas is repaired by the ordinary `migrate up` command, reaches the same version as a fresh install, preserves its existing rows and migration history, and converges to a byte-identical schema — verified by a full fingerprint comparison of columns, types, nullability, defaults, constraints, indexes, RLS flags, policy expressions, triggers and grants.
- **(Added 2026-12-14)** The documented serving-role grants are least-privilege: no `GRANT ALL`, no blanket `EXECUTE ON ALL FUNCTIONS` (the schema holds ~294 functions, only 4 of them Awo's), and `ALTER DEFAULT PRIVILEGES` pinned `FOR ROLE <migration role>` with no default `EXECUTE` on functions.
- `\dt` on a freshly migrated test database shows `platform_organization`, `platform_setting`, `platform_custom_field` (or equivalent), `platform_tenant_module`, `platform_flag_tenant_override`, `platform_module`, `platform_org_type`, `platform_org_assignment`, and any other currently-missing tables for the affected modules. **Corrected 2026-12-08:** this criterion originally also listed `platform_org_unit` and `platform_branch`. Those are retired — `platform_organization` is their documented successor and the repository contains zero Go references to either — so they are deliberately *not* expected to exist, and resurrecting them would reintroduce a dead data model. `cmd/migrate/completeness_pg_test.go` asserts the corrected list.

**Tests required:** A new unit/integration test asserting the startup role-safety check fires correctly for both a superuser and a restricted role; a CI step that migrates a clean database and asserts every `platform/*/migrations/*.sql` file's target table exists afterward (this single check would have caught P0-2 immediately).

**Risks and blockers:** Changing the default serving-role expectation may break existing local dev setups that rely on a single superuser Postgres role — mitigate with a clearly documented restricted-role creation script/migration step, not just prose.

**Definition of done:** Both P0 items in `TECHNICAL_DEBT.md` marked closed, re-verified by live query/test (not just code review), README and security docs updated to match actual enforced behavior.

---

## Phase 1 — Close the "define once" persistence gap, the RBAC footgun, and the e2e test gap

**Objective:** Make the framework's central claim true for the one layer where it currently isn't (persistence), remove the one silent total-authorization-bypass path available to downstream consumers, and add the one test the suite is missing that could have caught a real routing/wiring regression.

**Features / components:**
1. Regenerate `examples/expense`'s migration from `generator.Generate()` (or write a new example entity using only the generator path) and add a CI check that fails if a module's hand-written migration diverges from what the generator would currently produce for the same entity.
2. Make `router.RegisterOptions.Authz` required — either a constructor parameter that cannot be omitted, or a loud, documented failure (not a silent no-op) when `Register()` is called with a nil evaluator outside an explicitly named test/dev mode.
3. Add one real end-to-end test: HTTP request → real Fiber router/middleware (including auth) → real handler → real `api/service` → real pgx driver → real Postgres, asserting the persisted row matches the response body — replacing or pointing the existing `tests/e2e/api_test.go` harness at the real stack rather than its current fake store.

**Exact packages/files affected:** `generator/generator.go`, `examples/expense/migrations/*`, `cmd/awo/cmds_schema.go`, `api/router/router.go` (`RegisterOptions`), `tests/e2e/api_test.go`.

**Dependencies:** Phase 0 (a working, complete migration pipeline is a precondition for proving schema generation and for a real e2e test to have a real database to hit).

**Expected deliverables:** At least one real, non-synthetic entity whose schema is provably generator-produced and CI-verified to stay that way; a `RegisterOptions` API that cannot silently ship with RBAC off; a passing e2e test exercising the full real stack.

**Acceptance criteria:** CI fails if the generator's output for `business_expense` (or its replacement) diverges from the committed migration; constructing `RegisterOptions{}` without `Authz` either fails to compile/construct or panics with a clear message in non-test builds; the new e2e test passes against live Postgres and fails if, e.g., a route is unregistered or middleware ordering breaks.

**Tests required:** The CI generator-diff check itself; a unit test for the `Authz`-required enforcement; the new e2e test described above.

**Risks and blockers:** Regenerating schema for an existing example may require a data migration step if any dev/staging data already exists under the old hand-written schema — treat as a breaking change and document it. Making `Authz` required is a breaking API change for any existing downstream consumer that relies on the current nil-disables-RBAC behavior for local dev — provide an explicit, clearly-named `AllowInsecureNoAuthz()`-style opt-in instead of silently changing default behavior for everyone.

**Definition of done:** The three P1 items above closed in `TECHNICAL_DEBT.md`, each re-verified by a passing, named test added in this phase (not just by manual inspection).

---

## Phase 2 — SDUI relation-field rendering fix

**Objective:** Close the remaining concrete, scoped P1 bug in the UI-generation layer.

**Features / components:** Add `NodeKind` cases for `link_list` and `dynamic_link` (and `naming_series`, lower priority) in `fieldTypeToNodeKind`, consistent with the existing `link` handling; extend the SDUI conformance test so this class of gap can't silently reopen.

**Exact packages/files affected:** `sdui/generator/generator.go:1358-1404`, `sdui/conformance/*`.

**Dependencies:** None on Phase 0/1 — can run in parallel with Phase 1 if resourcing allows.

**Expected deliverables:** Relation and polymorphic-link fields render as pickers (or an equivalent appropriate widget) instead of plain text in generated forms.

**Acceptance criteria:** A generated form for an entity with a `link_list` or `dynamic_link` field produces a non-`NodeText` AMIS component referencing the correct data source; the conformance test's exhaustiveness check covers these field types explicitly (not just by not-erroring).

**Tests required:** Extend existing conformance/golden tests with at least one real entity exercising both field types.

**Risks and blockers:** Low — this is a scoped, well-understood gap with a clear existing pattern (`link`) to follow.

**Definition of done:** P1-3 in `TECHNICAL_DEBT.md` closed and covered by a named test.

---

## Phase 3 — P2 cleanup: dead code, test gaps, documentation drift

**Objective:** Reduce technical debt and documentation drift that slows future development, without touching the core architecture.

**Features / components:**
- Wire `module.ModuleRegistry` into `cmd/server`'s actual module loading, or explicitly remove/flag it as unused.
- Instrument the request/entity-operation path with real OTel spans, or remove the unused dependency and correct the tech-stack documentation.
- Delete the three dead/duplicate migration file trees.
- Consolidate `docs/10-SDUI/` and `docs/10-sdui/` into one directory with clear "vision/roadmap" vs. "current state" labeling.
- Add smoke tests for `api/router` (route table assembly from a compiled schema) and `platform/registry` (module registration round-trip).
- Add a `WorkflowTrigger` to `examples/expense` (or a new minimal example) with a corresponding test.
- Standardize tenant-resolution convention between `/api/v1/auth/login` and all other routes.
- Resolve the `audit/` vs `platform/audit/` and `module/` vs `platform/registry` naming overlaps (rename or document clearly).

**Exact packages/files affected:** `module/registry.go`, `cmd/server/main.go`, `observability/tracing`, `docs/00-overview/ARCH_OVERVIEW.md`, the three dead migration trees identified in `TECHNICAL_DEBT.md` P2-3, `docs/10-SDUI/` + `docs/10-sdui/`, `api/router/*`, `platform/registry/*`, `examples/expense/definition.go`, `api/middleware/tenant.go`, `auth/*` login handler.

**Dependencies:** Phases 0–1 complete (cleanup shouldn't precede safety and correctness fixes, since some cleanup — e.g. migration tree deletion — touches the same files Phase 0 is fixing).

**Expected deliverables:** Each P2 item in `TECHNICAL_DEBT.md` closed or explicitly deferred with a documented rationale.

**Acceptance criteria:** Per-item, as described in `TECHNICAL_DEBT.md`'s P2 section.

**Tests required:** New smoke tests for `api/router` and `platform/registry`; a new workflow-trigger test on the expense example.

**Risks and blockers:** Low individually; the main risk is scope creep — treat this phase as a fixed-size cleanup pass, not an open-ended refactor.

**Definition of done:** All P2 items in `TECHNICAL_DEBT.md` marked closed or explicitly deferred with rationale recorded.

---

## Phase 4 (Post-MVP) — Deferred enhancements

Typed struct codegen for entity records (P3-1), a second SDUI renderer to actually prove the decoupling claim (P3-2), full Temporal-cluster integration testing once infrastructure allows (P3-5), production gating for `api/showcase` (P3-4), SDUI golden-test coverage specifically for the FieldTypeLink regression class (P3-6). None of these block a safe, honest MVP release and should not be pulled forward at the expense of Phases 0–3.

---

## Sequencing Summary

```
Phase 0 (P0 safety: RLS role check + migration fixes)
   │
   ├──> Phase 1 (schema-generation proof + Authz-required + real e2e test)
   │        │
   │        └──> Phase 3 (P2 cleanup, depends on Phase 0/1 touching same files)
   │
   └──> Phase 2 (SDUI relation-field fix — independent, can run in parallel with Phase 1)

Phase 4 (post-MVP) — no dependency gate, pick up opportunistically after MVP ships
```

**MVP release gate:** Phases 0–2 complete and each acceptance criterion independently re-verified (live query/test, not code review alone) is the minimum bar this audit recommends before calling Awo MVP-ready. Phase 3 improves maintainability but does not block a safe, honest release if deferred — provided its items are tracked, not forgotten.

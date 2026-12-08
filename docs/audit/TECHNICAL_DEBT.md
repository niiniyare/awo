# Awo Framework — Technical Debt Register

Severity follows the audit's classification: **P0** (critical, prevents safe MVP operation), **P1** (must fix before MVP release), **P2** (important, can follow MVP), **P3** (future enhancement). Every item below was verified against source and, where noted, against live command/test/query output — none are inferred from documentation alone.

---

## P0 — Critical, prevents safe MVP operation

### P0-1. No operational safeguard against RLS-bypassing database roles
**Where:** `bootstrap/bootstrap.go`, `cmd/server/main.go`, `cmd/awo/*`, `contrib/pgx/*`; false guarantee at `docs/18-security/SECURITY_MODEL.md:55`.
**What:** Nothing in the serving path checks whether the configured `DATABASE_URL` role is a Postgres superuser or table owner. `FORCE ROW LEVEL SECURITY` cannot override superuser bypass — this is a Postgres-level guarantee, not a bug in Awo's policies.
**Impact (verified live):** Connected as `admin` (the exact role README.md's own Quick Start instructs you to export), successfully read and updated another tenant's row despite RLS policies being present and forced. With no tenant context set at all, a query returned rows from both tenants. Under a correctly restricted, non-superuser role, the identical test showed 0 leaked rows — the policy design itself is proven correct, which makes this purely an operational-safety gap, not a logic bug.
**Recommended resolution:** At connection/startup time, query `pg_roles.rolsuper`/`rolbypassrls` for the configured role and refuse to start (fail closed, with a clear error) if it can bypass RLS. Correct the false claim in `docs/18-security/SECURITY_MODEL.md`. Consider documenting/enforcing two distinct roles — a migration-owner role and a restricted serving role — as the only supported configuration.
**Note:** This exact gap was already identified in `docs/00-overview/TECHNICAL_FINDINGS_AND_FUTURE_IMPROVEMENTS.md §B.8` prior to this audit and remains open — it is a known, not newly discovered, P0.

### P0-2. Six platform modules have no live database schema
**Where:** `migration/migration.go` (`parseSQLFilename`), `cmd/migrate/main.go`; affected modules: `platform/organization`, `platform/settings`, `platform/flags`, `platform/metadata`, `platform/registry`, and `platform/tenant`'s own `org_unit`/`branch` tables.
**What:** Two independent bugs stack: (1) these six modules' migrations are never blank-imported into `cmd/migrate/main.go` (self-documented in a code comment there), and (2) even if imported, `migration.BuildFS`'s filename parser only accepts a 3-digit `NNN_` prefix — these six modules' files use a stale 14-digit timestamp prefix and would be silently skipped regardless.
**Impact (verified live):** Querying a freshly, fully migrated test database directly (`\dt`) confirms these tables genuinely do not exist. Yet the corresponding entities ARE registered via `def.Register()` and live in `cmd/server/main.go`'s module list — so their generated API routes exist and will 500 with "relation does not exist" on first use, with no warning at boot or registration time.
**Recommended resolution:** Rename the six modules' migration files to the 3-digit convention, add the missing blank imports, re-run migrations against a clean database, and add a CI check that asserts every `platform/*/migrations/*.sql` file is both imported and actually applied (table exists) after a clean-DB migration run.

---

## P1 — Must fix before MVP release

### P1-1. Schema is hand-written SQL, not generated from the metadata that is supposed to drive it
**Where:** `generator/generator.go`, `cmd/awo/cmds_schema.go:407-460` (the generator and its CLI command) vs. `examples/expense/migrations/001_create_business_expense.up.sql` (the one real, non-synthetic entity's hand-written schema).
**What:** The generator builds, passes its own synthetic unit tests, and is exposed via `awo generate migrations`, but the only real worked example in the repository does not use it — and its hand-written SQL already diverges from what the generator would produce (missing audit trigger, different constraint names, no soft-delete column). Nothing in CI compares the two.
**Impact:** "Define an entity once and get database persistence and schema management" — the framework's own stated philosophy — is not actually demonstrated anywhere in the repository today. A new adopter following the one real example will hand-write and hand-maintain SQL, same as without the framework.
**Recommended resolution:** Either regenerate `examples/expense`'s migration from the real generator and keep them in sync via a CI diff check, or scope back the "define once" messaging in README/DEMO.md to explicitly exclude persistence until this is proven.

### P1-2. Silent RBAC-off footgun in the reusable router API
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

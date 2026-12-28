# Awo CLI MVP — Architecture

**Status:** proposal, awaiting review. No code has been written against it.
**Written:** 2026-12-28. **Base commit:** `29458bb` (branch `main`, with K1 working-tree changes uncommitted).
**Companion:** [`MVP_IMPLEMENTATION_PLAN.md`](MVP_IMPLEMENTATION_PLAN.md).

This document reconciles `docs/awo-cli-design.md` with the code as it exists
today, and specifies the smallest architecture that lets an external Go
application scaffold itself, register modules and entities, migrate, provision
a tenant and an administrator, and serve HTTP — without importing Awo's
internal packages or editing the Awo repository.

Every "exists today" claim below was established by reading the file named, not
by reading documentation. Where the two design documents disagree with the
code, the code is reported and the disagreement is called out.

---

## 1. Source documents and scope

| Document | Status |
|---|---|
| `docs/awo-cli-design.md` | **Exists.** 844 lines. Long-term CLI architecture. Read in full. |
| `docs/awo-framework-mvp.md` | **Exists — added to the working tree while this review was in progress.** 1020 lines, written 29 December 2026 against commit `f9ef7d5`. Read in full. |

The MVP document was absent when this investigation began and appeared before it
finished. It is authoritative, and it **supersedes several conclusions** this
document reached in its absence. Every superseded point is marked **[revised]**
below.

### 1.1 This document covers one stage of that MVP

`docs/awo-framework-mvp.md` scopes the whole framework MVP as twenty exam checks
across six stages:

```
F0 Correct ──> F1 Documents ──┬──> F3 Shell ──┬──> F5 Release
     │                        │               │
     └──────> F2 Screens ─────┘               │
              F1 ──> F4 Reports ──────────────┘
```

**The CLI is stage F3 (“Shell”), plus four CLI-shaped defects from other
stages.** That is the scope of this document and its plan:

| From | Item | Exam check |
|---|---|---|
| **F3** | `def.Module`, `app.Main`, `platform.Core` | 4 |
| **F3** | Templates that compile (C16) | 1 |
| **F3** | Tenant and user commands (C17) | 14 |
| **F3** | The server cannot start from another repository (C18) | 1, 4 |
| **F3** | Diagnostics do not name the entity (C19) | — |
| F0 | CI tests an empty database (C7) | — |
| F0 | `schema check` fails on a clean database (C8) | — |
| F1 | Generated migrations are alphabetical, not dependency-ordered (C10) | — |
| F4 | `awo new report` scaffold | 20 (partly) |

**F3 depends on F1 and F2.** This plan therefore does not make the MVP
deliverable on its own — checks 5, 6, 9, 10, 11, 16, 18, 19 and 20 belong to
F0/F1/F2/F4 and are outside it. Where that dependency bites a specific task it
is named.

### 1.2 Where the two design documents disagree with each other

| Question | `awo-cli-design.md` | `awo-framework-mvp.md` | Taken here |
|---|---|---|---|
| Does the installed `awo` build and run the project's binary? | Yes — delegation §4.3, "what makes *just type `awo`* true" | **No** — §11.2: "Finding the project and building automatically, as in your CLI design, **can wait**". §12.2 types `go run . db generate` | **MVP doc.** Delegation is **out**. **[revised]** |
| How many programs? | One, `awo`, delegating | **Two**: `awo` creates projects, `books` runs one (§11.2) | MVP doc |
| Entity declaration API | `sdk.System(...)` in the current scaffold | **"Keep `def` and remove `sdk`"** (§13.3, decision 3) | MVP doc. Templates emit `def`. **[revised]** |
| What is public? | `cli` must be importable | `def`, `app`, `awotest`, `filter`, `platform`, error types public; **compiler, registry, router, handlers, SDUI, drivers, generators internal** (§13.3) | MVP doc. Constrains `app`'s surface. **[revised]** |
| Module commands (`def.Module.Commands`) | §5.5 designs them | Not mentioned; "modules joining each other's actions" is Later (§1.4) | Deferred, as already proposed |

### 1.3 Reconciling the brief's command list with §11.2

The brief's Phase 3 list and the MVP document's §11.2 table agree on every
command. §11.2 adds state labels from a live run, which this document adopts as
the authority over its own reading where the two differ — with two exceptions,
both noted in the inventory (§5): `doctor` and `new entity`.

## 2. What exists today

### 2.1 Binaries and command dispatch

| Path | Lines | What it is |
|---|---|---|
| `cmd/awo/main.go` | 256 | Hand-written `switch` over `os.Args[1]`; usage text printed from a string literal. |
| `cmd/awo/serve_impl.go` | 511 | Full server wiring: bootstrap, audit, IAM, RBAC, outbox relay, SDUI, router, web assets. |
| `cmd/awo/cmds_schema.go` | 644 | `schema`, `entity`, `generate`, `docgen`. Carries the broadest entity-module import list. |
| `cmd/awo/cmds_dbschema.go` | 428 | `schema sql|diff|check`, `migrate generate`. |
| `cmd/awo/scaffold.go` | 337 | `new module|entity|workflow` templates. |
| `cmd/awo/migrate.go` | 150 | `migrate up|down|version|status` via `migration.FS()`. |
| `cmd/awo/doctor.go` | 190 | Eight environment checks. |
| `cmd/server/main.go` | 428 | **A second, divergent copy of server startup.** |
| `cmd/migrate/main.go` | 177 | **A second migration entrypoint**, with `-mode=file` and `force`. |

`go build ./...` is clean. `cmd/awo` has real PostgreSQL tests
(`serve_startup_pg_test.go`, 634 lines; `entity_persistence_pg_test.go`).

**Works.** `serve`, `migrate up|down|version|status`, `schema
compile|validate|graph|inspect|fingerprint|sql|diff|check`, `entity
list|inspect`, `generate migrations|docs|openapi`, `docgen`, `new
module|entity|workflow`, `doctor`, `version`.

**Placeholders that the brief forbids shipping.** `module list` prints a `curl`
command and returns nil (`main.go:216`). `validate <file>` prints "static file
validation not yet implemented" and returns nil (`main.go:243`).

**Incomplete.** No per-subcommand flag parsing. `parseServeFlags`
(`serve_impl.go:65`) is a manual `for` loop recognising exactly `--port/-p`,
`--db`, `--redis`, `--log-level`, `--app-name`, `--open`; anything else is
**silently ignored**. The `Makefile`'s `start` and `dev` targets pass
`--host 127.0.0.1`, which is therefore dropped on the floor — `app.Listen(":"+port)`
binds every interface regardless. `parseGlobalFlags` recognises only `--json`,
`--dry-run`, `--quiet` and is applied inconsistently. There is no `--help` for
any subcommand and no shell completion.

### 2.2 Module composition — the central problem

Entity registration is a **global registry populated from `init()`**:
`def.Register` (`def/register.go:33`) appends to a package-level registry that
`def.Seal()` freezes; `registry.Build()` (`registry/registry.go:93`) reads the
global and panics if it is empty; `compiler.Compile(reg)`
(`compiler/schema.go:479`) turns it into a `*CompiledSchema` with no database.
`registry.BuildFrom(defs)` (`registry/registry.go:138`) accepts an explicit
slice and is used only by tests.

Which entities a binary sees is therefore decided by **blank imports**, and
there are **four hand-maintained lists**:

| # | List | Contents |
|---|---|---|
| 1 | `cmd/server/main.go` | attachment, audit, flags, mail, metadata, iam*, organization*, registry, settings, tenant, examples/expense (+ its migrations) |
| 2 | `cmd/awo/cmds_schema.go` | the same eleven |
| 3 | `cmd/awo/serve_impl.go` | audit, flags, metadata, registry, settings, tenant, iam* — **four short** |
| 4 | `cmd/awo/migrate.go` ≡ `cmd/migrate/main.go` | sixteen **migration** sources (a different axis entirely) |

`*` = imported for its API, which also triggers its `init()`.

**Two of those imports register nothing at all.** `platform/attachment` and
`platform/mail` declare `Definition` / `RecordDefinition` but **never call
`def.Register`** — their own doc comments record the de-registration
(`platform/attachment/definition.go:125`, `platform/mail/definition.go:142`).
`platform/audit` likewise leaves `LogDefinition` unregistered and is imported
only for its service. So `_ "awo.so/awo/platform/attachment"` and
`_ "awo.so/awo/platform/mail"` in both list 1 and list 2 are no-ops carried for
years. Counting the real call sites: 19 `def.Register` calls outside tests, of
which `platform/notifications`' two are dormant (see below) — **17 registered
entities**, which matches the figure `MVP_ROADMAP.md` ratified.

**`platform/notifications` is a loaded gun, not a disabled one.**
`cmd/migrate/main.go`'s comment says the plural package "is deliberately NOT
registered here" — true of its *migration*, false of its *entities*.
`platform/notifications/module.go:23-24` calls `def.Register` for two entities,
with **no build tag**. It is dormant only because no binary imports the
package. One blank import anywhere would add two entities with no tables —
exactly the class `TECHNICAL_DEBT.md` P0-2 reports as closed.

Three further findings follow.

1. **Go's per-package import union hides list 3's deficit.** `cmds_schema.go`
   and `serve_impl.go` are both `package main` in `cmd/awo`, so the binary
   links the union and `awo serve` does in fact see all eleven. The short list
   is latent, not active — it becomes active the moment `serve_impl.go` moves
   to a package of its own, which is exactly what this plan proposes.

2. **One divergence is active today.**
   `organization.WireRepository(...)` is called **only** at
   `cmd/server/main.go:196`. `awo serve` never calls it, so
   `organization.PathComputeHook` returns
   `"repository not wired — call organization.WireRepository at bootstrap"`
   (`platform/organization/hooks.go:136`) on the first attempt to create an
   organization. Two entrypoints, two behaviours, one of them broken.

3. **Lists 1–3 and list 4 are different axes that nothing cross-checks.** A
   module can have its entity registered and its migration unregistered (its
   table never exists) or the reverse (a table nothing serves). `cmd/migrate`
   carries ~40 lines of comment explaining which modules are deliberately in
   each state. `cmd/migrate/schema_parity_pg_test.go` re-declares list 1 by
   hand *again* "matching the set `cmd/awo/cmds_schema.go` carries, for exactly
   the same reason" — a fifth copy, in a test.

**Duplicated.** `cmd/server/main.go` (428) and `cmd/awo/serve_impl.go` (511)
wire the same stack and have already drifted apart:

| Capability | `cmd/server` | `awo serve` |
|---|---|---|
| Fail-closed RBAC (`LoadRolePermissions` error aborts) | no — `os.Exit(1)` on error, but no two-signal dev mode | **yes** |
| `InsecureDisableSecurity` / `resolveServeSecurityMode` | no | **yes** |
| Embedded web assets (`mountWebAssets`) | no — `app.Static` on a cwd-relative path | **yes** |
| `router.RegisterMeta` (`/api/v1/meta`) | **yes** | no |
| `organization.WireRepository` | **yes** | no |
| Outbox relay + workflow trigger subscriber | yes | yes |

Neither is a superset. `docs/awo-cli-design.md` §2 records "Server start-up is
written twice"; it understates it — the two copies have different security
postures.

### 2.3 What the long-term design assumes but the code does not have

| `docs/awo-cli-design.md` says | Reality |
|---|---|
| `cli.Main(platform.Standard(), finance.Module, ...)` | No `cli` package. No top-level `platform` package at all — `platform/` contains only subdirectories, zero `.go` files. `grep` for `platform.Core` / `type Core` returns nothing. |
| `def.Module` with `Entities` and `Commands` | Does not exist. `type Module struct` appears only at `module/lifecycle.go:34` (an unrelated manifest type) and `platform/iam/module.go:74` (the IAM service handle). K1-1 landed profiles and field roles, not modules. |
| `cli.Factory` with lazy `DB(ctx, DBRole)` | Does not exist. Every entrypoint calls `bootstrap.Run` eagerly. |
| `config/` wired in | **`config/` has zero importers.** `grep -rl "awo.so/awo/config" --include="*.go"` returns nothing. Every setting is read by a bare `os.Getenv` in the entrypoint. |
| `DATABASE_MIGRATE_URL` | Does not exist. `awo migrate` and `awo serve` both read `DATABASE_URL`, despite `bootstrap.validateServingRole` enforcing a two-role model and `README.md` documenting one. |
| `tenant`/`user`/`token` commands | Correctly described as new, and correctly described as blocked on real services. |

### 2.4 Services the MVP commands would call

| Service | State |
|---|---|
| `platform/tenant.TenantService` | **Stub.** All seven methods `return nil, fmt.Errorf("not implemented: ...")`. |
| `platform/organization.OrganizationService` | **Stub.** All eighteen methods. |
| `platform/registry.Service` | **Real.** `RegisterModule`, `Activate`, `Disable`, `ListActive`. Called by nothing. |
| `platform/attachment`, `platform/mail` | Entity definitions that are **not registered**; blank-importing them is a no-op (§2.2). |
| `platform/iam.AuthService` | **Real but narrow.** `Login`, `Logout`, `RevokeUserSessions`, `ValidateToken`, `ValidateAPIToken`, `LoadRolePermissions`. **No** user create, password reset, or role grant. |
| `api/service.Executor` | **Real and current.** `Execute(ctx, Command)` with authorization, idempotency, row-version, lifecycle, field-role and approval checks (`api/service/executor.go:198`). This is the K1-3 "unified document executor". |
| `crypto.HashPassword` / `VerifyPassword` | **Real.** bcrypt cost 12. |
| `platform/iam/hooks.go` | **Real.** Hashes `password` → `password_hash` on `BeforeCreate` **and** `BeforeUpdate` of `iam_user`. |
| `report.GenerateSQL` | **Real and tested.** No HTTP surface, no permission integration (`MVP_ACCEPTANCE_SCENARIO.md` step 15: "Not covered"). |

**This is the key reuse finding.** `platform_tenant`, `iam_user` and
`iam_user_role` are *registered entities with migrated tables*. Provisioning
them through `api/service.Executor` gets authorization, mandatory audit, row
versioning, tenant context and password hashing for free. The stub
`TenantService` is not the service to reuse — the executor is. `platform_tenant`
carries **no RLS** by design (`platform/tenant/migrations/001_platform_tenant.up.sql`:
"PLATFORM-LEVEL table … NOT subject to RLS by tenant_id"), so the restricted
serving role can insert it without weakening the isolation model.

### 2.5 Scaffolding

`cmd/awo/scaffold.go` generates into **`internal/<module>/`**:

- `new module <name>` → `definition.go`, `hooks.go`, `policy.go`, `service.go`,
  `module.go`. **No migration**, despite `main.go`'s usage text promising
  "definition, hooks, service, migration".
- `new entity <module> <name>` → one file whose registration call is
  **commented out**:

  ```go
  func init() {
      // TODO: register this entity in the module's init() or module.go.
      // def.Register(&AccountDef)
  }
  ```

  A generated entity compiles, produces an empty `init()`, and is **invisible
  to the registry, the compiler, migrations and the router**. This is precisely
  the property the brief's Phase 5 test must prove, and today it fails.
- `new app` and `new report` do not exist.

`scaffold_test.go` asserts the templates are non-empty and parse; it does not
compile them, and it does not assert registration.

### 2.6 Diagnostics, build and CI

- `awo doctor` checks Go version, `DATABASE_URL`, `REDIS_URL`, `TEMPORAL_HOST`,
  TCP reachability of each, and **the existence of `db/migration/`**. Migrations
  are embedded, so that last check fails in any repository that does not keep a
  file-mode directory — including this one. `doctor` returns a non-zero exit on
  a correctly configured project.
- `Makefile` builds `./cmd/awo`, and its `start`/`dev`/`restart` targets pass
  the unparsed `--host`.
- `.github/workflows/ci.yml`: gofmt, `go vet`, `go build`, `go mod tidy`
  integrity, `go test ./...` against PostgreSQL 15 and 16 with Redis, and a
  `-race` job. **No CLI end-to-end job and no external-application job.**

### 2.7 Dead migration files

`migration.BuildFS` → `readSteps` → `parseSQLFilename` reads only
`NNN_description.up.sql` (three digits) and **silently skips everything else**
(`migration/migration.go:255`: "Files not matching the naming convention are
silently skipped"). Fourteen files using the old 14-digit convention are still
on disk and are never applied:

```
platform/tenant/migrations/20260101000000_create_platform_tenant.{up,down}.sql
platform/tenant/migrations/20260101000001_create_platform_tenant.{up,down}.sql
platform/tenant/migrations/20260101000002_create_platform_org_unit.{up,down}.sql
platform/tenant/migrations/20260101000003_create_platform_branch.{up,down}.sql
platform/audit/migrations/20260101000020_create_iam_audit_log.{up,down}.sql
platform/audit/migrations/20260103000000_create_audit_log.{up,down}.sql
platform/notifications/migrations/20260101000070_create_platform_notification.{up,down}.sql
```

`migration/scanner.go:16` holds a *second* parser whose regex matches the
14-digit form; it serves directory scanning, not `BuildFS`. Two filename
conventions and two parsers in one package is a trap for `awo db generate`,
which writes new files into a directory.

### 2.8 The module path does not resolve

`go.mod` declares `module awo.so/awo`. `README.md` calls this "the sole,
exclusive convention". The git remote is `github.com/niiniyare/awo`.

```
$ curl -s -o /dev/null -w '%{http_code}' 'https://awo.so/awo?go-get=1'
404
```

The domain resolves and serves an unrelated product ("Agentic Workflow
Orchestrator") with **no `go-import` meta tag**. `go get awo.so/awo` cannot
work. **No external application can import this framework by its declared
module path today.** This is a release blocker for the brief's core objective,
not a detail — see [§7](#7-open-questions) Q2.

---

## 3. The architecture

### 3.1 Shape

Four new packages, one moved package, two deleted binaries. Nothing in the
kernel changes.

```
awo.so/awo/def          Module (new type)         leaf: the composition contract
awo.so/awo/platform     Core() []def.Module       the framework module set
awo.so/awo/server       Build(...) (*fiber.App)   the ONE server wiring
awo.so/awo/cli          the Cobra command tree    imports platform, server, api
awo.so/awo/app          App, Main                 the public application API
```

Import direction, which is what keeps it acyclic:

```
app ──> cli ──> server ──> api/router, bootstrap, platform/iam, ...
 │       │
 └───────┴──> platform ──> platform/{iam,tenant,audit,...} ──┐
         │                                                    │
         └──────────────> def (Module, Register, Profile) <───┘
```

`def` is a leaf and imports nothing of ours, so every layer may depend on it
and no platform module needs to know that `app` or `cli` exist.

### 3.2 `def.Module` — the composition contract

```go
// awo.so/awo/def
type Module struct {
    Name       string               // "ledger"; unique within an App
    Entities   []EntityDefinition    // explicit, not init()-registered
    Migrations *migration.Source     // optional; nil for a module with no tables
    DependsOn  []string              // module names
    Modules    []Module              // composed children, flattened depth-first
}
```

**[revised]** `Modules []Module` is new in this revision. `docs/awo-framework-mvp.md`
§11.1 writes `Modules: []def.Module{platform.Core, ledger.Module}` — so
`platform.Core` is a **single `def.Module` value**, not a function returning a
slice. A composite module needs children to keep the platform's internal
dependency order, so `Module` nests. Flattening is depth-first and the result is
checked for duplicate module names and duplicate entity names.

`migration.Source` already exists and already carries `Priority` and
`DependsOn` (`migration/migration.go:50`).

This is additive. `def.Register` and the global registry **keep working
unchanged**, so every existing platform module, test and `init()` continues to
function while modules are converted one at a time. The brief forbids a second
registration mechanism; this is not one — it is a *declaration* that the single
existing mechanism is fed from.

> Reconciliation with the kernel. `docs/design/kernel-composition.md` lists
> `def.Module with explicit entities and capabilities` as K1 work and marks K1
> "not approved". This proposal takes only the `Entities`/`Migrations` half and
> leaves `Capabilities` out entirely — the CLI MVP has no use for capability
> dispositions, and the brief forbids speculative abstractions. When K1 adds
> `Capabilities`, it adds a field to this struct. **This needs operator
> ratification before implementation** (§7, Q3).

### 3.3 `app.App` and `app.Main` — the public application API

```go
// awo.so/awo/app
type App struct {
    Name    string        // "books" — logs, metrics, default DB application_name
    Modules []def.Module  // framework + application, in one list
}

func Main(a App)                 // parse argv, run, os.Exit
func (a App) Validate() error    // duplicate module and entity names
```

**[revised] That is the entire public surface.** The earlier revision exposed
`App.Registry()`, `App.MigrationFS()` and `App.Schema()`. `docs/awo-framework-mvp.md`
§13.3 makes `compiler`, `registry` and the generators **internal**, so returning
`*registry.Registry` or `*compiler.CompiledSchema` from a public package would
publish exactly the types that decision withdraws, and "once people do, it
cannot change".

The composition functions still exist, as unexported methods of `App` used by
`cli` and `server` inside the framework:

```go
func (a App) modules() []def.Module                      // flattened, ordered
func (a App) registry() (*registry.Registry, error)      // registry.BuildFrom
func (a App) schema() (*compiler.CompiledSchema, error)  // compiler.Compile
func (a App) migrationFS() (fs.FS, error)                // migration.BuildFSFrom
```

An application that genuinely needs the compiled schema gets it over
`GET /api/v1/meta` or from `awotest`, not from `app`.

An application's entire entry point:

```go
// books/main.go   — the repository root, so `go run .` works (§12.2)
package main

import (
    "awo.so/awo/app"
    "awo.so/awo/def"
    "awo.so/awo/platform"

    "example.com/books/ledger"
)

func main() {
    app.Main(app.App{
        Name:    "books",
        Modules: []def.Module{platform.Core, ledger.Module},
    })
}
```

**[revised]** Verbatim from `docs/awo-framework-mvp.md` §11.1. Two things changed
from the earlier revision: the file is `main.go` at the **repository root**, not
`cmd/awo/main.go`, because §12.2 drives the application with `go run . db
generate` and `go run . serve`; and `platform.Core` is used as a value.

`Main` does three things and nothing else: validate the `App`, build the Cobra
root from `cli`, and exit with the resulting code. It is the only place that
calls `os.Exit`.

### 3.4 `platform.Core` — how the framework module set is constructed

**[revised]** `platform.Core` is a **`def.Module` value**, per
`docs/awo-framework-mvp.md` §11.1. A new file `platform/core.go` (the first
`.go` file at that level) declares it, replacing **all four** blank-import
lists:

```go
// awo.so/awo/platform
var Core = def.Module{
    Name: "platform",
    Modules: []def.Module{
        {Name: "tenant",       Entities: tenant.Entities(),       Migrations: &tenant.Migrations},
        {Name: "iam",          Entities: iam.Entities(),          Migrations: &iam.Migrations,          DependsOn: []string{"tenant"}},
        {Name: "audit",        Entities: nil,                     Migrations: &audit.Migrations,        DependsOn: []string{"iam"}},
        {Name: "settings",     Entities: settings.Entities(),     Migrations: &settings.Migrations},
        {Name: "flags",        Entities: flags.Entities(),        Migrations: &flags.Migrations},
        {Name: "metadata",     Entities: metadata.Entities(),     Migrations: &metadata.Migrations},
        {Name: "registry",     Entities: registry.Entities(),     Migrations: &registry.Migrations},
        {Name: "organization", Entities: organization.Entities(), Migrations: &organization.Migrations},
        // + the cross-cutting SQL-only sources: bootstrap, outbox, backfill,
        //   rowversion, idempotency, approval.
        //
        // attachment, mail and notifications are deliberately ABSENT —
        // see below and §2.2.
    },
}
```

Each platform package gains one exported `Entities() []def.EntityDefinition`
returning its existing `Definition` vars, and exports its existing
`migration.Source`. No entity definition is edited. Each package keeps its
`init()` call to `def.Register` at first, so nothing breaks on day one;
`init()` registration is removed per module only once `Core` is proven to carry
the set.

**The exclusions are now a ratified decision, not a judgement call.**
`docs/awo-framework-mvp.md` decision 4 — "Take unfinished platform modules out
of the default app?" / "Yes" — settles what §2.2 found by reading:

| Package | Why it is out of `Core` |
|---|---|
| `platform/attachment` | Declares `Definition`; **never calls `def.Register`**; no migration. Its blank import is a no-op. |
| `platform/mail` | Declares `RecordDefinition`; **never calls `def.Register`**; no migration. Its blank import is a no-op. |
| `platform/notifications` | **Does** call `def.Register` for two entities with **no migration and no table**, dormant only because nothing imports it (§2.2). Including it would create two entities with no tables. |
| `platform/audit` | Contributes **migrations only**. `LogDefinition` is deliberately unregistered; the package is imported for its service. |
| `platform/tenant`'s `org_unit` / `branch` | Retired; `platform_organization` is the successor. |
| `examples/expense` | A business module. Belongs to whichever `App` wants it — this repository's own, never an external application's. |

The 40-line comment in `cmd/migrate/main.go` that explained each of these
becomes one test (Task 3).

### 3.5 How the application obtains one unified registry

One path, used by every command and every process:

```
App.modules() ──> flatten Entities ──> registry.BuildFrom(defs) ──> compiler.Compile ──> *CompiledSchema
              └─> flatten Migrations ──> migration.BuildFSFrom(sources) ──> golang-migrate iofs
```

`registry.BuildFrom` and `migration.BuildFSFrom` **already exist** and already
take explicit slices. The MVP does not add a registry; it stops using the
global one from binaries.

Two guarantees, each enforced by a test rather than a comment:

- **Registered exactly once.** `App.Validate()` fails if two modules declare the
  same entity qualified name, or if one module appears twice by name — after
  depth-first flattening, so a module nested inside `platform.Core` and declared
  again at the top level is caught. `registry.BuildFrom` already rejects
  duplicate entity names; module-level duplication is new.
- **One composition everywhere.** `db generate`, `db migrate`, `schema
  validate`, `serve` and the provisioning commands all read the *same*
  `App.Modules`. A test asserts that the entity set behind the HTTP routes, the
  compiled schema and the migration FS derive from one value.
- **Dependency order, not alphabetical order.** `migration.BuildFSFrom` already
  topologically sorts *sources*; defect **C10** in `docs/awo-framework-mvp.md`
  is that `db generate` emits files in **alphabetical** order, so a child whose
  table name sorts before its parent's produces an unappliable migration.
  Flattening must preserve `DependsOn`, and `db generate` must order its output
  by the module graph (Task 14).

`bootstrap.Run` gains an explicit registry parameter so it stops calling
`registry.Build()` (the global) itself:

```go
bootstrap.Run(ctx, bootstrap.Config{..., Registry: reg})
```

With `Registry` nil it falls back to `registry.Build()`, so existing callers and
tests are unaffected. That is the only change to `bootstrap`.

### 3.6 One server wiring, shared by every process

`cmd/awo/serve_impl.go` moves to `awo.so/awo/server` as:

```go
// awo.so/awo/server
type Deps struct {
    App       app.App
    Schema    *compiler.CompiledSchema
    Pool      *pgxpool.Pool
    Redis     *goredis.Client
    Config    *config.Config
    Security  SecurityMode   // from resolveServeSecurityMode
}

func Build(ctx context.Context, d Deps) (*fiber.App, func(), error)
func Run(ctx context.Context, d Deps, addr string) error
```

`Build` is the **union** of the two current copies, keeping every capability
from each: `awo serve`'s fail-closed RBAC gate, two-signal insecure mode and
embedded assets, **plus** `cmd/server`'s `router.RegisterMeta` and
`organization.WireRepository`. `cmd/server/` and `cmd/migrate/` are then
deleted; `awo serve` and `awo db migrate` are the only entrypoints.

Deleting `cmd/migrate` costs `-mode=file` and `force`. `force` returns as
`awo db force <version> --confirm`; `-mode=file` is dropped (no MVP use case —
`migration.BuildFSFrom` covers everything, and `cmd/migrate`'s seven
PostgreSQL test files move to `cli/cmd/db`).

**Worker startup is explicitly out of MVP scope.** The outbox relay and
workflow-trigger subscriber stay inside `server.Build` exactly as they are in
both copies today. A separate `awo worker` is deferred; the brief does not list
it and splitting the relay out is a behaviour change with no MVP use case.

### 3.7 Command architecture: Cobra

**Adopt Cobra.** The hand-written switch cannot meet the MVP contract: the
contract has 17 commands across 6 groups with three levels of nesting
(`awo db generate --dir … --name …`), and the brief requires that help never
lie. Today there is no per-command flag parsing at all, no `--help`, no
completion, and `--host` is silently discarded.

| Option | Verdict |
|---|---|
| **Cobra v1.10.x** | **Use.** Nested groups, per-command flags, generated help and completion. `spf13/pflag` and `spf13/viper` are already in the module graph, so the new direct dependency adds one package, not a tree. |
| Keep the `switch`, add a small parser | Rejected. Writing flag parsing, help and completion by hand for 17 commands is more code than Cobra, and is the status quo that produced the `--host` bug. |
| urfave/cli v3 / Kong | Rejected. No advantage here, and `docs/awo-cli-design.md` already selected Cobra. |

Discipline, enforced in review and by one structural test:

- No package-level command variables; no `init()` registration. Every command
  is built by a `newXCmd(f *cli.Factory) *cobra.Command` constructor.
- `RunE` only. `os.Exit` only in `app.Main`.
- Each command is an options struct + a flag-binding constructor + a `run`
  function tests call directly without Cobra.
- **Application modules never import Cobra.** `def.Module` has no `Commands`
  field in MVP; module-contributed commands are deferred (§7, Q4).

Factory, trimmed to what the MVP commands actually need:

```go
// awo.so/awo/cli
type Factory struct {
    App     app.App
    IO      *iostreams.Streams                       // in, out, err, isTerminal
    Config  func() (*config.Config, error)
    Schema  func() (*compiler.CompiledSchema, error) // no database
    DB      func(context.Context, DBRole) (*pgxpool.Pool, error)
    Redis   func(context.Context) (*goredis.Client, error)
}
```

Everything is lazy, so `awo --help`, `awo new …` and `awo version` never open a
connection. No `Client` field — remote commands are out of scope.

### 3.8 Configuration

Wire the existing `config/` package (Viper, currently importerless). Precedence,
highest first: **flags → environment → `awo.<env>.yaml` → `awo.yaml` →
defaults**.

MVP reads exactly the keys the MVP commands need, and no more. **[revised] The
file is optional**: with delegation out of scope there is nothing to discover, so
`awo.yaml` is a convenience for `app.port` and the two database URLs, not a
project marker.

```yaml
# awo.yaml — optional; env and flags alone are sufficient (D-7)
version: 1
app:
  name: books
  port: 8080
database:
  url:         ${AWO_DATABASE_URL}          # serving role
  migrate_url: ${AWO_DATABASE_MIGRATE_URL}  # schema owner
redis:
  url: ${AWO_REDIS_URL}
migration:
  dir: db/migration
```

`${VAR}` expansion is included because the file is committed and must not hold
secrets. Unknown-key rejection, `awo.<env>.yaml`, per-module typed sections and
the whole `awo config` command group are **deferred** — no MVP use case.

Environment variables keep today's short names as aliases, with `AWO_`
preferred and winning when both are set:

| Canonical | Alias | New? |
|---|---|---|
| `AWO_DATABASE_URL` | `DATABASE_URL` | alias only |
| `AWO_DATABASE_MIGRATE_URL` | `DATABASE_MIGRATE_URL` | **new** |
| `AWO_REDIS_URL` | `REDIS_URL` | alias only |
| `AWO_APP_PORT` | `PORT` | alias only |
| `AWO_APP_NAME` | `APP_NAME` | alias only |
| `AWO_ENV`, `AWO_DEV_INSECURE_NO_AUTH` | — | **unchanged — read from the environment only, never from a flag or file** |

That last row is a security boundary that already exists
(`cmd/awo/serve_mode.go`) and this plan does not touch it.

### 3.9 Serving and migrating roles

```go
type DBRole int
const (
    RoleServing  DBRole = iota // restricted; RLS applies; validateServingRole runs
    RoleMigrator                // owns the schema; no RLS gate
)
```

| Commands | Role | Source |
|---|---|---|
| `db generate`, `db migrate`, `db status`, `db force` | **Migrator** | `database.migrate_url` |
| `serve`, `tenant *`, `user *` | **Serving** | `database.url` |
| `schema validate`, `schema inspect`, `new *`, `doctor`, `version` | none | — |

`bootstrap.validateServingRole` runs on every `RoleServing` pool and never on
`RoleMigrator`. Connecting with the wrong role is the failure the gate already
catches.

If `database.migrate_url` is unset, `db *` **fails naming the variable** — with
one exception: under `AWO_ENV=development` it falls back to `database.url` and
warns, so existing single-role development setups keep working. That exception
is development-only and is not reachable from a production configuration.

`tenant create` and `user create` run as the **serving** role deliberately.
`platform_tenant` carries no RLS (§2.4), so the restricted role can insert it;
`iam_user` is RLS-protected and the executor sets tenant context, so isolation
and audit apply to CLI writes exactly as to HTTP writes.

### 3.10 Tenant and user provisioning — reuse, not reimplementation

Both go through `api/service.Executor` over entities that already exist, are
already migrated, and already have hooks:

| Command | Entity | Operation | What it reuses |
|---|---|---|---|
| `tenant create <slug>` | `platform_tenant` | Create | slug `UNIQUE`, status `CHECK`, declared-constraint validation, mandatory audit |
| `tenant list` | `platform_tenant` | List | the generic read path |
| `user create` | `iam_user` | Create | `platform/iam/hooks.go` bcrypt-hashes `password` on `BeforeCreate` |
| `user reset-password` | `iam_user` | Update | the same hook on `BeforeUpdate`; row-version check |
| `user grant` | `iam_user_role` | Create | tenant context + RLS + audit |

**The stub `platform/tenant.TenantService` is not used and should be deleted**
(along with the stub `OrganizationService`) rather than implemented. Writing a
real one would be the "duplicate application services inside CLI commands" the
brief forbids, and would bypass the executor's authorization, audit, row-version
and idempotency guarantees. The brief says not to invent operations where no
service exists; the service that exists is the executor, and these are its
ordinary Create/Update/List operations on registered entities.

Actor and attribution. The CLI builds a context with
`auth.NewSystemViewer(tenantID)` — a real `ViewerContext` returning
`role:platform-admin`, already used by `awo serve`'s dev mode
(`auth/viewer.go:176`). Every CLI write is therefore audited.

**One honest gap.** `def.Actor` (`def/record.go:133`) has `UserID`,
`ServiceAccountID`, `TenantID`, `Roles` — and no field that can express
`cli:<os-user>`. `docs/awo-cli-design.md` §13 requires "every local write is
audited with the operating-system user"; today a CLI write is indistinguishable
in the audit log from any other platform-admin write.
`docs/design/kernel-composition.md` lists `def.Actor` as a frozen contract but
explicitly permits extension "through optional interfaces and new struct
fields", so the fix is a single optional field. It is still a kernel change and
needs ratification (§7, Q5). The MVP ships without it and the limitation is
stated in `awo tenant create --help`.

`tenant create` creates the tenant and, when `--admin-email` is given, the first
administrator and its role grant **in one transaction** so a half-provisioned
tenant cannot exist. `platform/registry.Service.Activate` is available for
per-tenant module activation but `awo module install` is **not** in the MVP
contract, so it is not wired.

### 3.11 How an external application imports Awo

```
books/
├── go.mod                  require awo.so/awo v…
├── main.go                 app.Main(app.App{...})  — ~15 lines, at the ROOT
├── ledger/
│   ├── module.go           var Module = def.Module{...}
│   ├── account.go          def.SystemDefinition
│   ├── journal_entry.go
│   ├── journal_line.go
│   ├── hooks.go            the balancing rule — "this is the business"
│   └── migrations/
│       ├── 001_create_ledger_account.up.sql
│       └── migrations.go   migration.Register(Source{...})
└── db/migration/           db generate output
```

**[revised]** `main.go` is at the root (§12.2's `go run .`), the module lives at
`ledger/` as §11.1's import `example.com/books/ledger` shows, and there is no
`.awo/` because there is no delegation.

It imports exactly four public packages: `awo.so/awo/app`, `awo.so/awo/def`,
`awo.so/awo/platform` and `awo.so/awo/filter` — the set
`docs/awo-framework-mvp.md` §13.3 declares public, plus `awotest` for its tests.
**Not `sdk`:** decision 3 removes `sdk` and keeps `def`, so the current
scaffold's `sdk.System(...)` templates are retargeted (§5). No `internal/`
package is reachable; Go enforces that, and the only one (`internal/dberr`) is
framework-only.

**[revised] Two programs, no delegation.** The earlier revision proposed
delegation — the installed `awo` finding `awo.yaml` and building the project's
binary. `docs/awo-framework-mvp.md` §11.2 rules it out for this MVP:

> Two programs, one codebase: **`awo`** creates projects, and **`books`** runs
> one. Finding the project and building automatically, as in your CLI design,
> can wait.

and §12.2 drives the application with `go run .`:

```bash
awo new app books && cd books
awo new entity ledger account --profile master --field "code:data,required,unique" ...
go run . db generate --name ledger
go run . db migrate
go run . tenant create demo --admin-email me@example.com
go run . serve
```

So the command tree is split by **who can answer it**, not by a delegation rule:

| Program | Commands | Why |
|---|---|---|
| `awo` (installed, framework modules only) | `new app`, `new module`, `new entity`, `new report`, `doctor`, `version` | File generation and diagnostics. Needs no application code. |
| `books` (the application's own binary) | `serve`, `db *`, `schema *`, `tenant *`, `user *` | Needs the application's compiled modules. |

Both come from the same `cli` package and the same command constructors;
`app.Main` builds the full tree and `cmd/awo` builds it with only
`platform.Core`. A command that needs compiled modules, invoked from the
installed `awo` inside a project, prints exactly what to run instead:

```
Error: `db migrate` needs this application's modules, which the installed awo
       cannot see.
  try: go run . db migrate
```

That is the honest version of the delegation message, costs ~20 lines instead of
~150, and leaves the `awo.yaml`-discovery and trust machinery for later. This
also means **`awo.yaml` is not required for the MVP** — the application's own
binary knows its modules by compilation, and configuration comes from the
environment and flags. A project file is kept in the inventory only as the place
`app.port` and the two database URLs may live.

---

## 4. Architecture diagram

```
                     ┌──────────────────────── books (external repo) ────────────────────────┐
                     │                                                                        │
                     │   main.go  (repo root)            ledger/module.go                     │
                     │   ┌──────────────────────┐        ┌──────────────────────────┐         │
                     │   │ app.Main(app.App{    │        │ var Module = def.Module{ │         │
                     │   │   Name: "books",     │◀───────│   Name:     "ledger",    │         │
                     │   │   Modules: []def.    │        │   Entities: {Account,    │         │
                     │   │     Module{platform. │        │              JournalEntry,        │
                     │   │       Core,          │        │              JournalLine},        │
                     │   │       ledger.Module}})│       │   Migrations: &Migrations│         │
                     │   └────────┬─────────────┘        │ }                        │         │
                     └────────────┼───────────────────────────────────────────────────────────┘
                                  │  awo.so/awo
   ┌──────────────────────────────▼───────────────────────────────────────────────────────┐
   │ app        App{Name, Modules []def.Module} · Main() · Registry() · MigrationFS()      │
   └──────────────────────────────┬───────────────────────────────────────────────────────┘
                                  │
   ┌──────────────────────────────▼───────────────────────────────────────────────────────┐
   │ cli        Cobra root · Factory{IO, Config, Schema, DB(role), Redis}                  │
   │            cmd/{new,db,schema,tenant,user,serve,doctor}                                │
   │            `awo` builds the tree with platform.Core only; `books` with its own modules │
   └───────┬──────────────────────┬──────────────────────┬────────────────────┬───────────┘
           │                      │                      │                    │
           │ (no database)        │ Migrator             │ Serving            │ Serving
           ▼                      ▼                      ▼                    ▼
   ┌───────────────┐   ┌──────────────────────┐  ┌────────────────┐  ┌──────────────────┐
   │ scaffold      │   │ migration            │  │ api/service    │  │ server           │
   │ new app/      │   │ BuildFSFrom(sources) │  │ Executor       │  │ Build() → fiber  │
   │ module/entity │   │ golang-migrate       │  │ (tenant, user) │  │ (the ONE wiring) │
   └───────────────┘   └──────────┬───────────┘  └───────┬────────┘  └────────┬─────────┘
                                  │                      │                    │
   ┌──────────────────────────────┴──────────────────────┴────────────────────┴──────────┐
   │ ONE COMPOSITION                                                                      │
   │   App.Modules ─┬─ Entities   ─> registry.BuildFrom ─> compiler.Compile ─> Schema ─────┼─> routes
   │                └─ Migrations ─> migration.BuildFSFrom ────────────────> iofs ─────────┼─> tables
   └──────────────────────────────────────────────────────────────────────────────────────┘
                                  │
   ┌──────────────────────────────▼───────────────────────────────────────────────────────┐
   │ kernel (unchanged)   def · registry · compiler · runtime · driver · filter · audit    │
   │ platform             var Core def.Module ──> platform/{tenant,iam,audit,settings,…}   │
   └──────────────────────────────┬───────────────────────────────────────────────────────┘
                                  ▼
                    PostgreSQL (serving role: RLS ·  migrator role: DDL) · Redis · Temporal
```

Deleted by this plan: `cmd/server/` and `cmd/migrate/` (both boxes above
collapse into `cli` + `server`). `cmd/awo/` shrinks to a `main.go` that calls
`app.Main(app.App{Name: "awo", Modules: []def.Module{platform.Core}})` — the
same three lines an application writes, which is the point.

---

## 5. Command inventory

Legend — **Have**: works today. **Move**: works under another name.
**Fix**: exists and is broken or dishonest. **New**: does not exist.

### 5.1 The MVP contract

Legend — **Have**: works today. **Move**: works under another name.
**Fix**: exists and is broken or dishonest. **New**: does not exist.
The "§11.2" column is `docs/awo-framework-mvp.md`'s own verdict from a live run;
where this review's reading differs, both are shown and the difference is
explained.

| Command | Today | §11.2 says | State | Backing | Verdict |
|---|---|---|---|---|---|
| `awo new app <name>` | — | missing | **New** | templates | In. Emits **root `main.go`**, `go.mod`, `ledger/`-style module dir, `db/migration/`, `.gitignore`, `README`. Exam check 1. |
| `awo new module <name>` | `internal/<n>/` | **broken** | **Fix** | templates | In. **C16: does not compile, in both commits tested.** Retarget to `<name>/`, emit `def.Module` + a `migrations/` package, append to root `main.go`. |
| `awo new entity <mod> <name>` | partial | missing/partial | **Fix** | templates | In. **`def.Register` is commented out** (`scaffold.go:228`), so a generated entity is invisible. Must append to the module's `Entities`. Needs `--profile`, `--field`, **`--lines`** (§12.2). |
| `awo new report <mod> <name>` | — | missing | **New** | `report.GenerateSQL` ✅ | In **as a scaffold only.** F4 owns the runner, route and screen; until then the definition is consumable only from Go. Help and file header must say so. |
| `awo db generate` | `migrate generate` | **works, except the order** | **Fix** | `dbschema.Diff` ✅ | In. **C10: output is alphabetical, not dependency-ordered** — a child sorting before its parent is unappliable. Also must emit 3-digit filenames (§2.7). |
| `awo db migrate` | `migrate up` | works | **Move** | `migration.Runner` ✅ | In. Migrator role. |
| `awo db status` | `migrate status` | works | **Move** | `migration.Runner` ✅ | In. Add the pending-version list it lacks. |
| `awo schema validate` | ✅ | works | **Have** | `compiler` ✅ | In, over `App.modules()`. |
| `awo schema inspect` | ✅ | works | **Have** | `compiler` ✅ | In. **C19: diagnostics do not name the entity** — fix here. |
| `awo schema check` | ✅ | **broken on a clean database** | **Fix** | `dbschema` ✅ | **C8.** Not in the brief's list but in scope: it is the CI drift gate, and F0 commit 6 pairs it with "CI migrates first". Must ignore infrastructure tables. |
| `awo tenant create <slug>` | — | **missing** | **New** | `api/service.Executor` ✅ | In via the executor over `platform_tenant`. **Not** the stub `TenantService`. Exam check 14; **C17**. |
| `awo tenant list` | — | missing | **New** | Executor ✅ | In. |
| `awo user create` | — | missing | **New** | Executor + iam bcrypt hook ✅ | In. `--password-stdin`. §11.3: **never print a password; print a one-time link.** |
| `awo user reset-password` | — | missing | **New** | the same hook on update ✅ | In. One-time link, not a printed password. |
| `awo user grant` | — | missing | **New** | Executor over `iam_user_role` ✅ | In. **C17** also requires default roles and permissions to exist on a new database. |
| `awo doctor` | ✅ | **works** | **Fix** | — | In. **Disagreement:** §11.2 says works; `doctor.go:118` returns `ok:false` when `db/migration/` is absent, and migrations are embedded, so it exits non-zero on a correct project. Likely the author's tree had the directory. Make the check advisory. |
| `awo serve` | ✅ | **works** | **Fix** | `server.Build` | In. Works as a command; **C18: cannot be started from another repository** — 500 lines in `package main`. Must gain `RegisterMeta` and `organization.WireRepository`, and real flag parsing (`--host` is dropped today). Exam checks 1, 4. |

### 5.2 Existing commands and what becomes of them

| Today | Verdict |
|---|---|
| `migrate up / down / version / status` | Hidden aliases of `db migrate` / `db rollback` / `db status` for one release. |
| `migrate generate`, `generate migrations` | Hidden aliases of `db generate`. |
| `schema compile` | Folded into `schema validate`. |
| `schema graph`, `schema fingerprint`, `schema sql`, `schema diff`, `schema check` | **Keep, unchanged.** All work; `diff`/`check` move under `db` with aliases. |
| `entity list`, `entity inspect` | Hidden aliases of `schema list` / `schema show`. |
| `generate docs`, `docgen` | Keep as `awo docs`, with aliases. |
| `generate openapi` | Keep as `awo schema openapi`. |
| `new workflow` | **Keep, unchanged.** Works; not in the MVP contract but not broken. Temporal workers are Later (§1.4), so it is not extended. |
| `version` | Keep. **Breaking:** `-v` becomes `--verbose`; `--version` stays. |
| `module list` | **Delete.** Prints a `curl` command (`main.go:216`). Returns as `awo module list` only when per-tenant activation is in scope — not MVP. |
| `validate <file>` | **Delete.** Prints "not yet implemented" (`main.go:243`). `schema validate` is the real thing. |
| `cmd/server` | **Delete.** Superseded by `server.Build` + `awo serve`. §11.1: `cmd/awo`, `cmd/server` and `cmd/migrate` are "over 1,100 lines in their main files alone" and "become one small caller each, or disappear". |
| `cmd/migrate` | **Delete.** `force` returns as `awo db force`; `-mode=file` is dropped; its seven PostgreSQL tests move to `cli/cmd/db`. |

### 5.3 Deliberately not in this MVP

`worker`, `routes`, `build`, `completion`, `explain`, `db create|shell|seed|backup|restore|neutralize`,
`tenant show|activate|suspend|archive|export`, `user list|disable|enable|sessions`, `token *`,
`module install|upgrade|enable|disable`, `data import|export`, `events *`, `timers *`, `workflow *`,
`config *`, and every remote command (`auth`, `context`, `get`, `describe`, `create`, `update`,
`delete`, `action`, `api`). Also `cli.Command` / `def.Module.Commands` for module-contributed
commands, the `resource` abstraction, and the TUI.

**And, newly out by the MVP document:** project discovery (`awo.yaml` lookup),
automatic project building, and the trust gate — all of `docs/awo-cli-design.md`
§4.3. §11.2: "can wait". **[revised]**

---

## 6. Architectural decisions

Decisions marked **[revised]** changed when `docs/awo-framework-mvp.md` arrived.

| # | Decision | Why | Cost |
|---|---|---|---|
| D-0 **[revised]** | `docs/awo-framework-mvp.md` is authoritative; this plan delivers its **stage F3** plus C7, C8, C10 and the F4 scaffold | The document exists and was written against a live run | F3 depends on F1 and F2, so this plan alone does not finish the MVP |
| D-1 **[revised]** | `def.Module{Name, Entities, Migrations, DependsOn, Modules}` in `def` | §11.1 uses `platform.Core` as a value inside `[]def.Module`, so modules must nest to keep platform ordering | Needs K1 ratification (Q3) |
| D-2 **[revised]** | `app.App` + `app.Main` only; composition accessors unexported | §13.3 makes `compiler` and `registry` internal — a public `App.Schema()` would republish them | Applications read metadata over `/api/v1/meta` or `awotest` |
| D-3 **[revised]** | `var Core def.Module` in `platform`, replacing all four blank-import lists | One source of truth; decision 4 ratifies dropping unfinished modules | One `Entities()` per platform package |
| D-4 | `serve_impl.go` → `server.Build`, the **union** of both copies; delete `cmd/server` | Neither copy is a superset; C18 | `-mode=file` dropped with `cmd/migrate` |
| D-5 | **Cobra** | 17 commands, 6 groups, 3 levels; `--host` is silently dropped today; `pflag` already present | One direct dependency |
| D-6 | Application modules never import Cobra; no `Commands` field | Module composition is explicitly Later (§1.4) | Module commands deferred (Q4) |
| D-7 **[revised]** | Wire `config/`; **`awo.yaml` is optional, not a project marker** | With no delegation there is nothing to discover; env + flags suffice | Partial config story |
| D-8 | `DBRole{Serving, Migrator}`; `AWO_DATABASE_MIGRATE_URL`; dev-only fallback | The two-role model is enforced at startup but has no second URL | One new variable |
| D-9 | Tenant/user provisioning through `api/service.Executor`; **delete** the stub services | Reuses authorization, audit, row-version, RLS and the bcrypt hook | CLI writes attributed to platform-admin (Q5) |
| D-10 **[revised]** | **No delegation.** Two programs: `awo` scaffolds, the app's own binary runs. A command needing modules prints `go run . <cmd>` | §11.2: "can wait". §12.2 uses `go run .` | ~20 lines instead of ~150; the brief's literal `awo db generate` inside a project becomes `go run . db generate` |
| D-11 | `awo new report` ships as a scaffold with a stated limitation | The generator is real; the surface is F4 | A documented limitation |
| D-12 | `awo module list` and `awo validate <file>` are **deleted** | They print placeholders | Two commands disappear |
| D-13 | No `awo worker`; the relay stays inside `server.Build` | Temporal workers are Later (§1.4) | Deferred |
| D-14 **[revised]** | Acceptance test uses `go.work` against a local checkout | `awo.so/awo` returns 404 with no `go-import` tag — **this review answers the MVP document's own decision 7** | Does not prove the real `go get` path (Q2) |
| D-15 **new** | Templates emit **`def`**, never `sdk` | §13.3 / decision 3: "Keep `def` and remove `sdk`". The current scaffold emits `sdk.System(...)` | Every template rewritten; `sdk` removal itself is out of this plan's scope |
| D-16 **new** | Generated code is checked by **compiling and migrating it in CI**, not by parsing | §12.3: `new module` "has produced code that does not compile in both commits where I tested it" | Two new CI jobs |
| D-17 **new** | `schema check` (C8) and CI-migrates-first (C7) are pulled into this plan | `schema check` is the drift gate every `db` command relies on, and F0 commit 6 pairs them | Two F0 items land here |

---

## 7. Open questions

Q1 and Q2 are now **answered**. Q3 still blocks implementation.

**Q1 — Where is `docs/awo-framework-mvp.md`? — ANSWERED.** It was added to the
working tree during this review. It is authoritative; D-0 is revised to say so,
and §1.2 lists the five points where it overrides `docs/awo-cli-design.md`.

**Q2 — Does `go get awo.so/awo` work? — ANSWERED: no.** This is the MVP
document's own decision 7 ("Test it. I could not load `awo.so/awo` from here").
Tested:

```
$ curl -s -o /dev/null -w '%{http_code}' 'https://awo.so/awo?go-get=1'
404
```

The domain resolves and serves an unrelated product ("Agentic Workflow
Orchestrator") with **no `go-import` meta tag**, so the Go module proxy cannot
resolve the path. **No external application can import Awo today**, which blocks
exam checks 1 and 4 and the whole of F5. Three options:
(a) serve a `go-import` meta tag at `awo.so/awo` — smallest change, no import
churn; (b) change the module path to `github.com/niiniyare/awo` — mechanical but
touches every file; (c) accept `go.work`/`replace` for CI and leave real
external use blocked. **Recommend (a) now, with (c) for the acceptance test in
the meantime.** This still needs an operator decision because only you control
the domain.

**Q3 — Is `def.Module` acceptable ahead of K1? — STILL OPEN, BLOCKING.**
`docs/design/kernel-composition.md` reserves `def.Module` for K1 and marks K1
unapproved; `docs/awo-framework-mvp.md` §14.1 recommends pausing K1's remaining
work and putting `def.Module` in **F3**, which is this plan. The two documents
therefore agree that `def.Module` should be built now, but the kernel document's
own rule requires an ADR for any decision that supersedes it. **Recommend:
approve `def.Module` with `Entities`/`Migrations`/`Modules` only — no
`Capabilities` — and record it in a new ADR.** *Blocks Task 2 onward.*

**Q4 — Module-contributed commands: confirm deferral?** `docs/awo-cli-design.md`
§5.5 designs `def.Module.Commands`; the MVP document never mentions them and
puts inter-module composition in Later. Deferral looks settled; confirming it
avoids designing around it.

**Q5 — May `def.Actor` gain one optional field for CLI provenance?** Without it,
a CLI write is indistinguishable from any platform-admin HTTP write in the audit
log, contradicting `docs/awo-cli-design.md` §13 ("every local write is audited
with the operating-system user"). `kernel-composition.md` permits extending
frozen contracts with new struct fields, so the change is one field plus one
audit mapping. *Does not block; does affect whether exam check 19 ("history
shows who did what") is honest for CLI writes.*

**Q6 — Delete the 14 dead 14-digit migration files?** They are never applied
(§2.7) and two filename parsers coexist in `migration/`. `db generate` writes
into that directory, and C10 is already about generated-migration ordering, so
the ambiguity is now a CLI concern. **Recommend deleting them in Task 14.**

**Q7 — Does dropping `cmd/migrate`'s `-mode=file` break any deployment?** No
caller in this repository uses it; a script outside it might.

**Q8 — `examples/expense` out of `platform.Core`: confirmed by decision 4?**
Decision 4 ("take unfinished platform modules out of the default app") plainly
covers `attachment`, `mail` and `notifications`. `examples/expense` is a
different case — a *finished* showcase module. Keeping it out of `Core` is this
plan's reading (its own package doc says an application "would provide its own
business modules the same way"), but it means `awo schema inspect` in a fresh app
shows no business entity at all. Confirm.

**Q9 — new — Does `awo new entity --lines` land before F1 delivers lines?**
§12.2's ten-minute script passes `--lines "journal_line: ..."`, but **C9 says
parent and child do not compile** and lines are F1 work. Scaffolding a `--lines`
declaration that the compiler rejects would ship a template that does not
compile — exactly what D-16 exists to prevent. **Recommend: `--lines` is
implemented in F1 alongside `def.LineDef`, and this plan's `new entity` ships
without it**, so every template compiles at every commit. That makes §12.2's
script incomplete until F1 lands. Needs confirmation, because it changes what
"the first ten minutes" looks like at the end of F3.

**Q10 — new — Is `awotest` in scope?** §13.2 proposes `awotest.Start(t,
ledger.Module)` and §13.3 lists `awotest` as public. The external acceptance
test (§8 of the plan) needs something very like it. **Recommend: build the
minimum `awotest.Start` the acceptance test needs, in Task 19, rather than a
general harness** — but it is a new public package, so it needs ratification.

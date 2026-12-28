# Awo CLI MVP — Implementation Plan

**Status:** proposal, awaiting review. No code has been written against it.
**Written:** 2026-12-28. **Base commit:** `29458bb`.
**Companion:** [`MVP_ARCHITECTURE.md`](MVP_ARCHITECTURE.md) — read it first; this
plan assumes its decisions D-0 … D-14 and does not restate them.

---

## 1. Scope and ordering

### 1.1 This plan is stage F3

`docs/awo-framework-mvp.md` — authoritative, added to the tree during this
review — scopes the framework MVP as twenty exam checks across six stages. **The
CLI is stage F3 ("Shell").** This plan delivers F3 plus four CLI-shaped defects
from neighbouring stages:

| Item | Source | Exam check |
|---|---|---|
| `def.Module`, `app.Main`, `platform.Core` | F3 | 4 |
| Templates that compile (C16) | F3 | 1 |
| Tenant and user commands (C17) | F3 | 14 |
| Server startable from another repository (C18) | F3 | 1, 4 |
| Diagnostics name the entity (C19) | F3 | — |
| CI migrates before testing (C7) | F0 | — |
| `schema check` works on a clean database (C8) | F0 | — |
| Generated migrations in dependency order (C10) | F1 | — |
| `awo new report` scaffold | F4 | 20 (partly) |

**F3 depends on F1 and F2** in the MVP document's own graph. This plan therefore
**does not finish the MVP**. Checks 5, 6, 9, 10, 11, 16, 18, 19 and 20 are F0,
F1, F2 and F4 work and stay failing when this plan completes. Three tasks are
explicitly gated on F1 and say so.

**Exam checks this plan moves:** 1, 4, 14 — and it must keep 3, 8, 12, 13 and 17
passing.

### 1.2 What changed when the MVP document arrived

| Earlier revision | Now | Source |
|---|---|---|
| T16 built delegation (`awo.yaml` discovery, `go build`, `exec`, trust gate) | **Deleted.** Two programs: `awo` scaffolds, the app's binary runs. A command needing modules prints `go run . <cmd>` | §11.2 "can wait"; §12.2 `go run .` |
| `new app` emitted `cmd/awo/main.go` | Emits **`main.go` at the repository root** | §12.2 `go run .` |
| `platform.Core()` returned `[]def.Module` | **`var Core def.Module`**, with nested `Modules` | §11.1 `[]def.Module{platform.Core, ...}` |
| Templates emitted `sdk.System(...)` | Emit **`def`**; `sdk` is being removed | §13.3, decision 3 |
| `App.Registry()` / `App.Schema()` public | **Unexported.** `compiler` and `registry` become internal | §13.3 |
| `new entity --lines` in this plan | **Deferred to F1** — C9 says parent and child do not compile, so a `--lines` template would not compile | §2.2, C9, D-16 |
| C8, C10 not in scope | **In scope** — the drift gate and generated-migration order are CLI-owned | Appendix C |

### 1.3 Ordering

Twenty tasks in six stages, each independently verifiable, each leaving `main`
building and green. The order follows the brief's Phase 4 priorities where the
MVP document does not override them:

| Brief's priority | Tasks |
|---|---|
| 1. Public application shell | T2 |
| 2. Unified module composition | T3, T4 |
| 3. Unified runtime and server startup | T5, T6 |
| 4. Command infrastructure | T7, T8, T9 |
| 5. Project scaffolding | T10 |
| 6. Module and entity scaffolding | T11, T12, T13 |
| 7. Database commands | T14, T16 |
| 8. Schema commands | T15 |
| 9. Tenant provisioning | T17 |
| 10. User provisioning | T18 |
| 11. External application verification | T19, T20 |

T8 (config + `DBRole`) is pulled forward into "command infrastructure" because
T14 cannot resolve a migrator URL without it. T16 is **new**: C8 and C10, the
two database defects the MVP document found by running the commands.

### Verification required of every task

Per `docs/design/kernel-composition.md`'s working rules, which this plan adopts
unchanged:

```
gofmt -l .                                   # must print nothing
go vet ./...
go build ./...
go test -p 1 -parallel 1 -count=1 ./...
git diff --check
go mod tidy                                  # must leave go.mod and go.sum unchanged
```

- PostgreSQL tests use `awo_test`, **never** `DATABASE_URL`.
- RLS tests run as a role with neither `SUPERUSER` nor `BYPASSRLS`.
- A skipped test is not a pass. Name every skip in the task's report.
- CI runs PostgreSQL 15 and 16 and `-race`; those cannot be run locally on this
  host and must be reported as not run.

### 1.4 Dependency graph

```
T1 (ratify) ─> T2 (def.Module, app.App)
                 ├─> T3 (platform.Core) ─> T4 (bootstrap.Registry) ─> T5 (server.Build) ─> T6 (retire cmd/server)
                 │                                                                              │
                 └─> T7 (cli skeleton) <────────────────────────────────────────────────────────┘
                        ├─> T8 (config + DBRole)
                        └─> T9 (serve/version/doctor; delete placeholders)
                               │
            ┌──────────────────┼────────────────────┬───────────────────┐
            ▼                  ▼                    ▼                   ▼
      T10 (new app)      T14 (db group,       T15 (schema group,   T16 (C8 schema check,
            │             retire cmd/migrate)   C19 diagnostics)     C10 migration order)
            ├─> T11 (new module)   │                    │                   │
            │      └─> T12 (new entity)                 │                   │
            │            └─> T13 (new report)           │                   │
            │                                           │                   │
            │                 T17 (tenant) ─> T18 (user) │                   │
            │                                      │     │                   │
            └──────────────────────────────────────┴─────┴───────────────────┴─> T19 (external e2e)
                                                                                      │
                                                                                      └─> T20 (CI, incl. C7)
```

Gated on F1, not startable here: `new entity --lines` (C9), the lines half of
`db generate`, and exam checks 2, 6, 7, 10.

## 2. Stage A — Composition

### T1 · Ratify the blocking decisions

**Goal.** Answer Q3 (blocking), Q9 and Q10 from `MVP_ARCHITECTURE.md` §7. Q1 and
Q2 are already answered there; Q2 still needs an operator *choice* because only
you control the `awo.so` domain.
**Depends on.** Nothing.
**Changes.** `docs/cli/MVP_ARCHITECTURE.md` §6–7 only. No code.
**Acceptance.**
- **Q3** — `def.Module` with `Entities`/`Migrations`/`Modules` and no
  `Capabilities` is approved, **and an ADR is opened**, because
  `kernel-composition.md` requires one for any decision superseding it. Both the
  kernel document (which reserves `def.Module` for an unapproved K1) and the MVP
  document (§14.1, which puts it in F3 and recommends pausing K1) must be cited.
- **Q2** — a choice between serving a `go-import` tag at `awo.so/awo`, changing
  the module path, or accepting `go.work` in CI. This also closes the MVP
  document's own **decision 7**.
- **Q9** — confirm `new entity --lines` is deferred to F1, which makes §12.2's
  ten-minute script incomplete until F1 lands.
- **Q10** — confirm whether `awotest` is a new public package in T19.

**Done when.** Q3's ADR number is allocated and Q2, Q9, Q10 have recorded
answers.

> **This is a hard gate.** T2 edits `def`, a package the kernel design freezes.
> Nothing else starts until Q3 is answered.

---

### T2 · `def.Module` and the `app` package

**Goal.** A compiling, tested composition contract and public application API,
used by nothing yet.
**Depends on.** T1.

**Changes.**
- `def/module.go` — `type Module struct { Name string; Entities []EntityDefinition; Migrations *migration.Source; DependsOn []string }`.
  - `def → migration` is safe: **verified** that `migration/migration.go` imports
    only `fmt`, `io`, `io/fs`, `sort`, `strconv`, `strings`, `time`. If a future
    change reverses that, hold `Migrations` as an `fs.FS` + `Priority` pair
    instead and record the deviation.
  Plus `Modules []Module` for composition — `docs/awo-framework-mvp.md` §11.1
  writes `[]def.Module{platform.Core, ledger.Module}`, so `platform.Core` is one
  value and needs children to keep platform ordering.
- `app/app.go` — **public:** `App{Name, Modules}` and `App.Validate()`.
  **Unexported:** `modules()`, `registry()`, `schema()`, `migrationFS()`.
  `docs/awo-framework-mvp.md` §13.3 makes `compiler` and `registry` internal, so
  a public `App.Schema()` would republish types that decision withdraws. **No
  `Main` yet** (it needs `cli`).
- `registry()` calls the existing `registry.BuildFrom`; `migrationFS()` calls the
  existing `migration.BuildFSFrom`. Neither is reimplemented.

**Acceptance tests** (`app/app_test.go`, no database):
1. Two modules with the same `Name` → `Validate` errors naming both, **including
   when one is nested inside another module's `Modules`** (depth-first
   flattening).
2. Two modules declaring the same entity qualified name → `Validate` errors
   naming the entity and both modules. *(Registered exactly once — half of the
   brief's Phase 5 proof, provable here without a database.)*
3. A module with `Migrations: nil` is accepted and contributes no files.
4. `App.Schema()` on a two-module app returns a schema containing exactly the
   entities both modules declare, and no others.
5. `migrationFS()` output ordering matches `migration.TopoSortSources` for the
   same sources, and `modules()` preserves `DependsOn` through nesting —
   the precondition for fixing C10 in T16.
6. `registry()` does **not** call `def.Seal()` — two `App`s can be built in one
   process, which the existing global registry forbids. Assert two independent
   `schema()` calls both succeed.
7. **The public surface is exactly `App`, `App.Validate` and (after T7) `Main`** —
   a reflection test over `package app`'s exported identifiers fails if anything
   else appears, so §13.3's boundary cannot erode by accident.

**Done when.** `go build ./...` passes, the seven tests pass, and no existing
test changed behaviour.

---

### T3 · `platform.Core`

**Goal.** One source of truth for the framework module set, replacing four
hand-maintained blank-import lists.
**Depends on.** T2.

**Changes.**
- One `Entities() []def.EntityDefinition` per platform package
  (`tenant`, `iam`, `audit`, `settings`, `flags`, `metadata`, `registry`,
  `organization`, `attachment`, `mail`), each returning its existing
  `Definition` vars. No definition is edited.
- Each package exports its existing `migration.Source`.
- `platform/core.go` — **`var Core def.Module`** whose `Modules` are the platform
  modules, including the SQL-only cross-cutting sources (`bootstrap`, `outbox`,
  `backfill`, `rowversion`, `idempotency`, `approval`) as children with no
  entities.
- **`attachment`, `mail` and `notifications` are excluded**, and their blank
  imports deleted — ratified by `docs/awo-framework-mvp.md` decision 4 ("take
  unfinished platform modules out of the default app": yes). `attachment` and
  `mail` register nothing today, so removing their imports changes no behaviour;
  `notifications` registers two table-less entities and must stay unimported.
- **`init()` registration stays** in every platform package for now. Removal is
  per-module and happens only after T19 proves `Core()` carries the set.

**Acceptance tests** (`platform/core_test.go`, no database):
1. **Parity with today's four lists.** `Core`'s entity set equals the union of
   the blank imports in `cmd/awo/cmds_schema.go` — asserted against a hardcoded
   list of the 17 currently-registered qualified entity names, so a silent
   narrowing fails rather than passes. *(This replaces `schema_parity_pg_test.go`'s
   fifth hand-copy of the list.)*
2. **Parity with the migration list.** `Core`'s migration sources equal the
   sixteen that `cmd/migrate/main.go` blank-imports, by module name and priority.
3. `registry.BuildFrom(Core entities)` succeeds and compiles to the same
   fingerprint as today's global registry for the same set.
4. **The documented exclusions are asserted, not commented.**
   `platform/notifications` (plural) and `platform/tenant`'s
   `org_unit`/`branch` are absent from `Core`, with the test naming the
   reason. The 40-line comment in `cmd/migrate/main.go` becomes this test.
5. **No module contributes an entity without a table.** For every entity in
   `Core`, some `Core` migration source creates its table. This catches the
   `platform/notifications` hazard (§2.2 of the architecture: two entities
   registered by `init()`, no migration, dormant only because nothing imports
   the package) and the `attachment`/`mail` no-op imports in one assertion.
6. `attachment` and `mail` are absent from `Core`, and the blank imports of
   both are removed from `cmd/server` and `cmds_schema.go` with no change to
   the compiled entity set — asserted by comparing fingerprints before and
   after.
7. `examples/expense` is absent from `Core` (Q8).
8. `Core` flattens to the same dependency order as `migration.TopoSortSources`
   over the same sources — nesting must not reorder `tenant → iam → audit`.

**Done when.** The eight tests pass and the entity and migration sets provably
match what the binaries link today.

---

### T4 · `bootstrap.Run` accepts an explicit registry

**Goal.** Stop the serving path from reading the global registry.
**Depends on.** T3.

**Changes.**
- `bootstrap.Config` gains `Registry *registry.Registry`.
- `bootstrap.Run` uses it when non-nil; falls back to `registry.Build()` when
  nil, so every existing caller and test is unaffected.
- `audit.Seal()` and `compiler.Compile` are unchanged.

**Acceptance tests** (`bootstrap/`, PostgreSQL):
1. `Run` with an explicit two-entity registry compiles a two-entity schema — it
   does **not** pick up the hundreds of globally-registered entities from the
   test binary's imports.
2. `Run` with `Registry: nil` behaves exactly as today (existing
   `role_safety_pg_test.go` and `role_safety_compat_pg_test.go` still pass
   unmodified).
3. `validateServingRole` still runs before Redis and before compilation in both
   modes.

**Done when.** Both modes are tested and the existing bootstrap suite is
untouched.

---

## 3. Stage B — Unified runtime

### T5 · `server.Build` — one wiring

**Goal.** One server wiring, the **union** of `cmd/awo/serve_impl.go` and
`cmd/server/main.go`, losing nothing from either. **This is defect C18** — "the
server cannot be started from another repository", ~500 lines trapped in
`package main`.
**Depends on.** T4.

**Changes.**
- New `server/` package: `Deps`, `Build(ctx, Deps) (*fiber.App, func(), error)`,
  `Run(ctx, Deps, addr) error`.
- Moved from `cmd/awo/serve_impl.go`: bootstrap sequencing, audit writer, IAM
  module, **the fail-closed RBAC gate**, **`resolveServeSecurityMode` /
  `InsecureDisableSecurity`**, outbox relay + workflow-trigger subscriber, SDUI
  engine, `router.Register`, **embedded web assets**, showcase.
- Added from `cmd/server/main.go`: **`router.RegisterMeta(app, schema)`** and
  **`organization.WireRepository(...)`**.
- `cmd/awo/serve_mode.go` moves to `server/` unchanged; its environment-only
  reading of `AWO_ENV` / `AWO_DEV_INSECURE_NO_AUTH` is a security boundary and
  must not grow a flag or a config key.

**Acceptance tests** (`server/`, PostgreSQL; the existing
`cmd/awo/serve_startup_pg_test.go` and `serve_mode_test.go` move here and must
pass unmodified except for the package name):
1. Every assertion in today's `serve_startup_pg_test.go` still holds.
2. **`/api/v1/meta` responds 200** — a route `awo serve` does not register today.
3. **Creating a `platform_organization` succeeds** — it fails today under
   `awo serve` with `"repository not wired"` (`hooks.go:136`). This is the test
   that proves the two entrypoints have actually converged.
4. A `LoadRolePermissions` failure aborts startup outside development mode
   (today's fail-closed behaviour, preserved).
5. Insecure mode requires both environment signals, and is refused when
   `AWO_ENV` is unset or not `development`.
6. The outbox relay delivers and dispatches a workflow trigger (today's
   assertion, preserved).

7. **`server.Build` is callable from a package that is not `main`** — a test in
   `server/` constructing a Fiber app from a two-entity `App`. That is C18's
   acceptance in one line.

**Done when.** The moved suite passes and tests 2, 3 and 7 — each of which would
fail today — pass.

---

### T6 · Retire `cmd/server`

**Goal.** One server entrypoint.
**Depends on.** T5.

**Changes.** Delete `cmd/server/`. `cmd/awo/serve.go` and `serve_impl.go` become
a thin call into `server.Run`. Update `README.md` and `Makefile` references.

**Acceptance tests.**
1. `grep -r "cmd/server"` finds no live reference outside historical documents.
2. `go build ./...` clean; the full suite green.
3. A structural test asserts `server.Build` is the only function that calls
   `router.Register`, so a third copy cannot appear.

**Done when.** `cmd/server/` is gone and nothing lost a capability (T5 tests
prove the union).

---

## 4. Stage C — Command infrastructure

### T7 · `cli` skeleton

**Goal.** Cobra root, factory, streams, exit codes. No command behaviour yet.
**Depends on.** T2 (and T3 for `platform.Core` in the default app).

**Changes.**
- `go get github.com/spf13/cobra` — one new direct dependency.
- `cli/cli.go` — `NewRoot(f *Factory) *cobra.Command`, global flags
  (`-o/--output`, `-q/--quiet`, `-v/--verbose`, `--no-color`, `-y/--yes`,
  `--config`, `-C/--project`, `--tenant`, `--log-level`, `--timeout`).
- `cli/factory.go` — `Factory` with lazy `Config`, `Schema`, `DB(ctx, DBRole)`,
  `Redis`.
- `cli/internal/iostreams`, `cli/internal/output` (table + json),
  `cli/internal/exit` (the design's codes 0–6, 130).
- `app/main.go` — `app.Main(App)`: validate, build the root, run, `os.Exit`. The
  only `os.Exit` in the tree below `main`.

**Acceptance tests** (`cli/`, no database):
1. `awo --help` and `awo <group> --help` exit 0 and touch no connection — a fake
   `Factory` whose `DB` and `Redis` panic proves it.
2. Every registered command has a non-empty `Short` and at least one `Example`
   (tree-walk test).
3. No command name collides with another at the same level.
4. Exit codes: usage error → 2; a failed check → 3; missing confirmation → 5.
5. Output is tab-separated with no colour when stdout is not a terminal, and
   `NO_COLOR` is honoured.
6. A `forbidigo`-style test asserts no `fmt.Print*` or `os.Exit` outside
   `cli/cmd` and `app.Main`.

**Done when.** The root tree builds, the six tests pass, and `go mod tidy`
reports only the Cobra addition.

---

### T8 · Configuration and database roles

**Goal.** One configuration path; serving and migrator connections separated.
**Depends on.** T7.

**Changes.**
- Wire `config/` (its first importer). Precedence flags → env → `awo.<env>.yaml`
  → `awo.yaml` → defaults; `${VAR}` and `${VAR:-default}` expansion.
- Keys: `app.name`, `app.port`, `database.url`, `database.migrate_url`,
  `redis.url`, `migration.dir`. Nothing else.
- `AWO_` canonical names with today's short names as aliases; `AWO_` wins.
- `cli.DBRole`; `Factory.DB` runs `bootstrap.validateServingRole` for
  `RoleServing` and never for `RoleMigrator`.
- `AWO_ENV` and `AWO_DEV_INSECURE_NO_AUTH` stay environment-only.

**Acceptance tests** (`cli/`, `config/`):
1. Precedence: a flag beats `AWO_DATABASE_URL` beats `awo.yaml` beats the default.
2. `${VAR}` expands; an unset `${VAR}` errors **only** when a command needs that
   key — `serve` must not require `database.migrate_url`.
3. A literal password in a committed `awo.yaml` is rejected.
4. `db migrate` with `database.migrate_url` unset and `AWO_ENV=production` fails
   naming the variable.
5. The same case with `AWO_ENV=development` falls back to `database.url` and
   warns on stderr.
6. `--log-level` and `--db` do not accept a password-bearing URL silently —
   `--db` is deprecated with a warning (the design's "no secrets in flags").
7. `AWO_DEV_INSECURE_NO_AUTH` set in `awo.yaml` has **no effect** — a
   regression test for the security boundary.

**Done when.** `config/` has importers, both roles resolve, and test 7 passes.

---

### T9 · Port `serve`, `version`, `doctor`; delete the placeholders

**Goal.** The first real commands on Cobra; help stops lying.
**Depends on.** T6, T8.

**Changes.**
- `cli/cmd/serve` — real flags: `-p/--port`, `--bind` (today's silently-dropped
  `--host`), `--open`. `--db`/`--redis` deprecated-but-working.
- `cli/cmd/version`; `-v` becomes `--verbose` (**breaking**, documented).
- `cli/cmd/doctor` — add Go toolchain and migrator-URL checks; the
  `db/migration` check becomes **advisory**. *Note the disagreement:*
  `docs/awo-framework-mvp.md` §11.2 records `doctor` as working, while
  `doctor.go:118` returns `ok:false` when `db/migration/` is absent and
  migrations are embedded. Reproduce in an empty directory before changing it;
  if it passes there, drop this change and record that §11.2 was right.
  No `awo.yaml` check — it is no longer a required project marker.
- **Delete** `module list` (`main.go:216`) and `validate <file>`
  (`main.go:243`) — both print placeholders.
- `Makefile`: `--host` → `--bind`.

**Acceptance tests.**
1. `awo serve --bind 127.0.0.1 --port 0` binds loopback only — asserted by
   dialling the port on a non-loopback address and expecting refusal. *(Today
   `--host` is ignored and the server binds every interface.)*
2. An unknown flag exits 2 with a usage error, rather than being ignored.
3. `awo doctor` exits 0 in a project with no `db/migration` directory —
   **write this test first and confirm it fails** before touching `doctor.go`.
4. `awo module list` and `awo validate` are not registered — a tree-walk test
   asserts no command's `RunE` returns nil without doing work.
5. Golden help output for the root and each group.

**Done when.** Tests 1 and 4 pass — the two findings this task exists to fix.

---

## 5. Stage D — Scaffolding

> Every template must **compile**, not merely parse. Each scaffolding task's
> acceptance test writes into `t.TempDir()`, runs `go build ./...` there against
> the framework via `go.work`, and fails on any build error. `scaffold_test.go`
> only parses today.

### T10 · `awo new app <name>`

**Goal.** A generated application that builds and runs with no edits.
**Depends on.** T9.

**Changes.** `cli/cmd/new/app.go` + `cli/internal/scaffold/templates/app/`:
`go.mod`, **`main.go` at the repository root** (`app.Main(app.App{Name, Modules:
[]def.Module{platform.Core}})`, ~15 lines — verbatim the shape of
`docs/awo-framework-mvp.md` §11.1), `db/migration/`, `.gitignore`, `README.md`.
Flags: `--module-path`, `--framework-version`, and `--local-framework <path>`
which emits a `go.work` (needed while Q2 is open).

No `cmd/awo/`: §12.2 drives the application with `go run .`, so `main.go` is at
the root. No `awo.yaml` is required; emit one only when `--port` or a database
URL is given.

**Acceptance tests.**
1. `new app books` in a temp dir, then `go build ./...` there, succeeds.
   **Exam check 1.**
2. **`go run . --help`** in the generated project lists the MVP command tree —
   the literal invocation §12.2 uses. **Exam check 4.**
3. `go run . schema validate` inside it succeeds and reports exactly `Core`'s
   entities and **zero** application entities.
4. Running it twice refuses rather than overwriting.
5. The generated tree contains **no reference to `sdk`** — decision 3 removes it
   (D-15).
6. `main.go` is at the root and is under 20 lines.

**Done when.** Test 1 passes, which is the first time any Awo template has been
proven to compile.

---

### T11 · `awo new module <name>`

**Goal.** A module that is registered, has a migration package, and **compiles**.
**This is defect C16** — `awo new module` produced non-compiling code in both
commits the MVP document tested.
**Depends on.** T10.

**Changes.** Retarget from `internal/<name>/` to **`<name>/`** (§11.1 imports
`example.com/books/ledger`, not `.../modules/ledger`). Emit `module.go` declaring
`var Module = def.Module{...}`, `migrations/migrations.go` registering a
`migration.Source` with the next free priority (40+), and `hooks.go`. **Append
the module to the root `main.go`'s `Modules` list**, or print the exact line when
the edit is not safe.

**Templates emit `def`, never `sdk`** (D-15): today `scaffold.go:88` emits
`sdk.System(...)` and `docs/awo-framework-mvp.md` decision 3 removes `sdk`.
Drop the `policy.go` and `service.go` templates — row policies are **C3, never
applied**, so scaffolding one would generate dead code that looks alive.

**Acceptance tests.**
1. `new app books && new module ledger && go build ./...` succeeds.
2. `awo schema validate` reports the module; `awo db status` sees its (empty)
   migration source.
3. The generated root `main.go` is valid Go and lists `ledger` **once** — assert
   by AST, and assert again after running the command twice.
4. The emitted migration priority does not collide with any `platform.Core`
   source (`migration.BuildFSFrom` panics on collision; the test asserts it does
   not).
5. `new module` outside a Go module fails with a clear message naming
   `awo new app`.
6. The generated tree contains no `sdk` import and no `policy.go`.

---

### T12 · `awo new entity <module> <name>`

**Goal.** A generated entity that is actually registered. **This closes the
single worst scaffolding defect** (`scaffold.go:228`: `// def.Register(&XDef)`
is commented out).
**Depends on.** T11.

**Changes.** Emit `<module>/<name>.go` with a `def.SystemDefinition` (**`def`,
never `sdk`** — D-15), and **append the entity to that module's
`def.Module.Entities`** by AST edit. No `init()` in the generated file at all —
registration is the module's declaration, not a side effect.

Flags, matching `docs/awo-framework-mvp.md` §12.2's syntax:
`--profile master|document|…` (the seven `def.Profile` values K1-1 landed),
`--field "code:data,required,unique"`, `--dry-run`.

**`--lines` is NOT implemented here (Q9).** §12.2's script passes
`--lines "journal_line: ..."`, but **C9** says parent and child do not compile
and `def.LineDef` is F1 work. A `--lines` template would emit code the compiler
rejects — exactly what D-16 exists to prevent. The flag is registered as a
clear error until F1 lands:

```
Error: --lines needs document lines, which this build does not have yet.
       Declare the child entity separately for now.
```

**Acceptance tests.**
1. `new entity ledger account && go build ./...` succeeds.
2. **`awo schema inspect` lists `ledger_account`** — it would not today.
3. `module.go` lists the entity **exactly once** after running the command
   twice; the second run refuses.
4. Two entities (`account`, `journal_entry`) both appear, in declaration order.
5. `--profile document` produces an entity the compiler accepts as a Document,
   with its lifecycle states present in the compiled schema.
   `--profile master` likewise. *(Note **C12**: a Master compiles with no action
   to archive it. The template must therefore emit an `archive` action, or
   `awo new entity --profile master` produces the stuck record §2.2 item 5
   describes. Emitting it is the smaller fix and belongs here.)*
6. An invalid `--field` type exits 2 before writing anything.
7. `--dry-run` writes nothing and prints the diff.
8. `--lines` exits 2 with the message above and writes nothing.
9. The generated file imports `def` and not `sdk`.

---

### T13 · `awo new report <module> <name>`

**Goal.** A report scaffold that is honest about its limits (D-11).
**Depends on.** T12.

**Changes.** Emit `<module>/reports/<name>.go` declaring a
`report.ReportDefinition` over an existing entity. The generated file's doc
comment and the command's `--help` both state plainly: **the definition is
consumable from application Go code via `report.GenerateSQL`; there is no runner,
route or screen until stage F4** (`docs/awo-framework-mvp.md` §7 and §14;
`MVP_ACCEPTANCE_SCENARIO.md` step 15). Exam check 20 stays failing after this
task, by design.

**Acceptance tests.**
1. The generated file compiles.
2. `report.GenerateSQL(def, schema)` on the generated definition returns SQL
   with no error.
3. `--help` and the file header both contain the limitation sentence
   (asserted by string match, so it cannot be quietly dropped), and name F4.
4. Referring to an entity that does not exist exits 2 naming it.

---

## 6. Stage E — Database, schema, provisioning

### T14 · `awo db` and the retirement of `cmd/migrate`

**Goal.** One migration entrypoint, migrator role, honest status.
**Depends on.** T9 (needs T8's roles).

**Changes.**
- `cli/cmd/db`: `generate`, `migrate`, `status`, `rollback`, `force`, `diff`,
  `check` — each from the existing `cmd/awo/cmds_dbschema.go` and `migrate.go`
  logic, unchanged in behaviour, now over `App.MigrationFS()` and the
  **migrator** pool.
- `db status` gains the pending-version list it lacks today.
- `db force` requires `--confirm <version>`.
- Hidden aliases: `migrate up|down|version|status`, `migrate generate`,
  `generate migrations`, `schema diff|check`.
- **Delete `cmd/migrate/`.** Its seven PostgreSQL test files move to
  `cli/cmd/db/` and must pass unmodified. `-mode=file` is dropped (Q7).
- `db generate` emits the **3-digit** filename convention and refuses to write a
  14-digit name (§2.7 of the architecture).
- Delete the 14 dead 14-digit migration files (Q6), so one convention and one
  parser remain.

**Acceptance tests.**
1. `completeness_pg_test.go`, `schema_parity_pg_test.go`,
   `upgrade_path_pg_test.go`, `populated_migration_pg_test.go`,
   `reference_tx_safety_pg_test.go`, `dynamic_link_integrity_pg_test.go` and
   `registry_structure_test.go` all pass after the move, with
   `schema_parity_pg_test.go`'s hand-copied import list replaced by
   `platform.Core`.
2. `db migrate` against the **serving** role fails with an actionable privilege
   error rather than a partial migration.
3. `db migrate` against the **migrator** role on a brand-new database reaches
   the same version as `cmd/migrate up` does today — asserted by value, not by
   "no error".
4. `db status` lists pending versions on a database migrated to an earlier
   watermark.
5. `db generate` output filename matches `^[0-9]{3}_[a-z0-9_]+\.(up|down)\.sql$`.
6. `db force` without `--confirm` exits 5 and changes nothing.
7. `validateServingRole` is **not** invoked on the migrator pool — asserted with
   a superuser migrator role, which must be accepted.
8. No 14-digit `.sql` file remains under any `migrations/` directory, and
   `migration.BuildFS()` output is unchanged by their deletion (they were never
   read).

---

### T15 · `awo schema`

**Goal.** Schema commands over `App.modules()` instead of the global registry,
and **defect C19** — diagnostics that do not name the entity.
**Depends on.** T9.

**Changes.** `cli/cmd/schema`: `validate`, `inspect`, `list`, `show`, `graph`,
`fingerprint`, `sql`, `openapi` — the existing `cmds_schema.go` logic, with
`compileRegisteredSchema()` replaced by `f.Schema()`. `schema compile` folds
into `validate`. `entity list|inspect` become hidden aliases of `schema
list|show`.

**Acceptance tests.**
1. `schema validate` exits 0 on `platform.Core` alone, and 3 (check failed) on an app
   with a deliberately invalid entity.
2. `schema inspect -o json` output is byte-identical to today's for the same
   entity set — a regression guard on the move.
3. `schema fingerprint` is stable across runs and changes when a field is added.
4. No schema command opens a database connection (fake-factory test).
5. `entity list` still works and prints a deprecation notice to stderr.
6. **C19:** a deliberately invalid entity produces a message containing the
   entity's qualified name and the offending field name — asserted by substring,
   for three distinct validation failures.

---

### T16 · C8 and C10 — the two database defects found by running the commands

**[revised]** This task replaces the delegation task of the earlier revision,
which `docs/awo-framework-mvp.md` §11.2 removed from MVP scope ("can wait").
What takes its place is the two `db`-owned defects the MVP document found by
running the commands.

**Goal.** `schema check` works on a clean database; generated migrations apply in
dependency order.
**Depends on.** T14, T15.

**Changes.**
- **C8 — `schema check` fails on a clean database.** The drift gate compares
  entity metadata with the live database and currently reports infrastructure
  tables (`schema_migrations`, extension-owned tables, the audit and outbox
  support tables) as drift. Teach the comparison the infrastructure set that
  `cmd/migrate/schema_parity_pg_test.go` already maintains as
  `infrastructureTables`, rather than inventing a second list.
- **C10 — generated migrations are alphabetical.** `db generate` must order its
  output by the module dependency graph that `App.modules()` already preserves
  (T2 test 5), not by table name. A child table whose name sorts before its
  parent's currently produces a migration that cannot apply.
- Add the two-program split's error path: a command needing compiled modules,
  invoked from the installed `awo` inside a Go module that is not Awo, prints
  `try: go run . <command>` and exits 2 (D-10). ~20 lines, no project discovery,
  no building.

**Acceptance tests** (PostgreSQL):
1. **C8:** `schema check` against a freshly migrated database exits 0. *Write it
   first and confirm it fails* — the MVP document ran it and it failed.
2. `schema check` still exits 3 on real drift (drop a column, then run it).
3. `schema check --accept table.col` passes once the difference is listed.
4. **C10:** generate a migration for a parent and a child whose table name sorts
   **before** the parent's; the emitted files apply in order against a clean
   database. *Write it first and confirm it fails.*
5. `db generate` output order equals `App.modules()` order, asserted directly.
6. `awo db migrate` from outside Awo, inside another Go module, exits 2 printing
   `go run . db migrate` and opens no connection.

**Done when.** Tests 1 and 4 pass, each having first been shown to fail.

### T17 · Tenant provisioning

**Goal.** `tenant create` / `tenant list` through the existing executor (D-9).
**Defect C17** — "no permissions, grants or user creation on a new database".
**Exam check 14.**
**Depends on.** T14 (a migrated database), T8 (the serving role).

**Changes.**
- `cli/cmd/tenant`: `create <slug>` (`--name`, `--country`, `--currency`,
  `--timezone`, `--contact-email`, `--admin-email`, `--admin-password-stdin`)
  and `list` (`--status`, `-o`).
- Both build a context with `auth.NewSystemViewer` and call
  `api/service.Executor.Execute` over `platform_tenant`. **No new service.**
- **Delete** the stub `platform/tenant.TenantService` and
  `platform/organization.OrganizationService` — nothing calls either.
- With `--admin-email`, the tenant, the `iam_user` and the `iam_user_role` grant
  are created in **one transaction**.
- **C17 also requires the default roles and permissions to exist.** Migration
  `011_seed_iam_system_roles` seeds system roles; verify against a brand-new
  database that the grant in step 3 resolves to a seeded role, and if it does
  not, seeding the default role set is part of this task — the exam check is
  "first company, administrator **and roles** are created by command".

**Acceptance tests** (PostgreSQL, restricted serving role):
1. `tenant create demo` inserts one `platform_tenant` row with
   `status='PENDING'`, asserted by querying the row, not by the exit code.
2. A duplicate slug fails on the `UNIQUE` constraint with an actionable message
   and leaves one row.
3. An audit record exists for the create, in the same transaction.
4. `--admin-email` with a failure injected after the user insert leaves **no**
   tenant row — the transaction is proven atomic.
5. The command works under a role with neither `SUPERUSER` nor `BYPASSRLS`
   (`platform_tenant` carries no RLS by design, so the restricted role suffices).
6. `tenant list` returns the created tenant; `-o json` field names are asserted
   as a contract.
7. A password never appears in `os.Args` — `--admin-password-stdin` only, and a
   `--admin-password` flag does not exist.
8. On a brand-new database (migrate, then immediately `tenant create demo
   --admin-email …`), the created administrator holds a role that resolves
   through `LoadRolePermissions` — **exam check 14 end to end**.

---

### T18 · User provisioning

**Goal.** `user create`, `user reset-password`, `user grant`.
**Depends on.** T17.

**Changes.** `cli/cmd/user`, all three through the executor over `iam_user` and
`iam_user_role`. `--tenant` is **required**; a missing `--tenant` is an error,
never "all tenants".

**§11.3: "Never print a password; print a one-time link."** `user create` and
`reset-password` therefore accept `--password-stdin` for automation and
otherwise emit a one-time link. A link needs a token store;
`iam_session`/`iam_api_token` exist but no password-reset token does, so the MVP
scope is: `--password-stdin` works now, and the command **refuses** rather than
printing a generated password when no password is supplied, naming the flag.
Issuing a real one-time link is deferred with the rest of F2's screens, and that
limitation is stated in `--help`.

**Acceptance tests** (PostgreSQL, restricted serving role):
1. `user create --tenant demo --email a@b.c --password-stdin` writes an
   `iam_user` row whose `password_hash` is a **bcrypt digest**, not the plaintext
   — asserting the existing `platform/iam/hooks.go` `BeforeCreate` hook ran.
2. The created user can then `POST /api/v1/auth/login` successfully against a
   `server.Build` app — the end-to-end proof that CLI and HTTP agree.
3. `reset-password` changes the hash, the old password stops working, and the
   new one works.
4. `user grant --role role:platform-admin` inserts one `iam_user_role` row and
   the user's `LoadRolePermissions` view reflects it.
5. A user created in tenant A is **not** visible when the context is tenant B —
   RLS applies to CLI writes.
6. Missing `--tenant` exits 2.
8. With no `--password-stdin`, the command exits 2 naming the flag and **prints
   no password** — asserted by scanning stdout and stderr for the created user's
   credential.
7. An audit record exists for each of the three operations.

---

## 7. Stage F — External verification

### T19 · External application acceptance test

**Goal.** Prove the brief's Phase 5 scenario in a repository that is not Awo.
**Depends on.** T16, T18.

**Changes.** A new script and test, `tests/external/` in this repository, that
drives a **temporary directory outside the Awo tree** — never `examples/`. Wired
against the framework with `go.work` while Q2 is open (D-14).

The application it builds is **the ledger from `docs/awo-framework-mvp.md`
Appendix A**, not an invented one. That is the MVP document's own exam subject
and its commit 10 ("copy Appendix A into `examples/ledger` with tests for checks
7 to 13") — so the external test and that commit share one body of code.

If Q10 approves it, a minimal `awotest.Start(t, ledger.Module)` is built here —
only what this test needs, not a general harness.

Full acceptance criteria are in §8.

---

### T20 · CI

**Goal.** The acceptance test runs on every change.
**Depends on.** T19.

**Changes.** Add two jobs to `.github/workflows/ci.yml`:
- `cli-e2e` — PostgreSQL 16 + Redis, both roles created, runs T19.
- `templates-compile` — generates an app, module, two entities and a report, then
  runs `go build ./...`, `db migrate` **and the generated tests** on the result.
  §12.3: "CI must run every template, compile the result, migrate it, and run its
  tests. Otherwise it will break again."
- **C7 — CI tests an empty database.** Today's `test` job sets `DATABASE_URL` and
  `TEST_DATABASE_URL` to a database no step migrates. Add a migrate step before
  `go test`, which the MVP document reports would have caught five package
  failures at `98d80f9`.

Also add the structural guards as ordinary tests: one `platform.Core` parity
test (T3), one "no second `router.Register` caller" test (T6), one "no command
returns nil without work" test (T9).

**Acceptance.** Both jobs pass on PostgreSQL 15 and 16; `cli-e2e` fails when
T12's registration edit is reverted — proving it tests what it claims; and the
existing `test` job runs against a migrated database (C7).

---

## 8. Acceptance criteria for the external application test

The test must execute **exactly** the brief's scenario, in order, in a
directory outside the Awo repository:

```bash
awo new app books
cd books
awo new module ledger
awo new entity ledger account        --profile master   --field "code:data,required,unique" --field "name:data,required"
awo new entity ledger journal_entry  --profile document --field "entry_date:date,required"  --field "memo:data"
go run . db generate --name ledger
go run . db migrate
go run . tenant create demo --admin-email me@example.com
go run . serve
```

**[revised] This is the brief's Phase 5 scenario reconciled with
`docs/awo-framework-mvp.md` §12.2.** Two differences from the brief's literal
text, both forced by the MVP document:

- The application's own commands run as **`go run .`**, not `awo` — §11.2 defers
  project discovery and automatic building ("can wait"), and §12.2 writes them
  this way.
- `--profile` and `--field` are passed, per §12.2. **`--lines` is absent**: C9
  means parent and child do not compile, so `journal_line` is declared as its own
  entity until F1 (Q9).

### Must pass

| # | Criterion | How it is proven |
|---|---|---|
| A1 | The generated application compiles with **no edits** to any file — **exam check 1** | `go build ./...` in `books/` exits 0 |
| A2 | **No Awo source file is modified** | `git -C <awo> status --porcelain` is empty after the run |
| A3 | **No `internal/` package is imported** | `go list -deps ./...` in `books/` contains no `awo.so/awo/internal/...` |
| A4 | Awo is reached through the **public** packages only | `go list -deps` shows `app`, `def`, `platform`, `filter` (and `awotest` in tests) as the only direct Awo imports in `books/` — **and no `sdk`**, per decision 3 |
| A4b | The whole application starts from **a few lines of `main.go`** — **exam check 4** | `main.go` is at the repository root and under 20 lines; `go run . serve` starts it |
| A5 | **Each application module is registered exactly once** | AST assertion that the root `main.go` names `ledger` once; `go run . schema inspect -o json` lists `ledger_account` and `ledger_journal_entry` once each; running each `new` command twice refuses and changes nothing |
| A6 | **Migrations see the application's modules** | After `db migrate`, `ledger_account` and `ledger_journal_entry` tables exist in PostgreSQL, with `tenant_id` and forced RLS |
| A7 | **Schema compilation sees the same composition** | `go run . schema fingerprint` is identical before and after `db migrate`, and the compiled entity set equals `platform.Core` ∪ `ledger` exactly — no extra, none missing |
| A8 | **HTTP routes see the same composition** | `GET /api/v1/meta` on the running server lists exactly the same entity set as A7, and `GET /api/v1/ledger_account` responds (401 unauthenticated, 200 authenticated) |
| A9 | **One composition, asserted as one value** | A single test reads `App.Modules` once and derives the migration FS, the compiled schema and the route table from it, asserting all three agree. A deliberately divergent second list must make the test fail |
| A10 | `tenant create demo` provisions a usable tenant **with roles** — **exam check 14** | The `platform_tenant` row exists with `status='PENDING'`; the administrator created with it can log in over HTTP and holds a role that resolves through `LoadRolePermissions` |
| A11 | `awo serve` starts and serves | `/health/ready` → 200; `/api/v1/meta` → 200; the process exits 0 on SIGTERM |
| A12 | Role separation holds end to end | `db migrate` runs as the migrator role; `serve` runs as a restricted role with neither `SUPERUSER` nor `BYPASSRLS` and owning no RLS table; `validateServingRole` accepts it |
| A13 | Tenant isolation holds for application entities | A `ledger_account` created in tenant A is invisible to tenant B over HTTP **and** by direct query under the serving role |
| A14 | The database is real | PostgreSQL 16 (and 15 in CI). No fake store, no in-memory substitute, anywhere in the chain |
| A15 | Templates compile, migrate **and their tests run** | `go build ./...`, `db migrate` and `go test ./...` after every scaffolding step, including `new report` (§12.3) |
| A16 | The application is the MVP document's **Appendix A ledger**, not an invented one | The entity and action set matches Appendix A; checks 7, 8, 12 and 13 of the exam are exercised by its own tests |

### Must fail (negative controls — the test is worthless without these)

| # | Control |
|---|---|
| N1 | Reverting T12's registration edit (restoring the commented-out `def.Register`) makes A5, A7 and A8 fail |
| N2 | Removing one module from `platform.Core` makes A7 fail naming the missing entity |
| N3 | Pointing `serve` at the migrator role makes A12 fail at startup |
| N4 | Declaring `ledger` twice in the root `main.go` makes A5 fail |
| N5 | Adding an entity to the module's `Entities` without a migration makes A6 fail |
| N6 | Re-adding `platform/notifications` to `platform.Core` makes T3 test 5 fail (two entities, no tables) |
| N7 | Reverting C10's ordering fix makes A6 fail, because the child migration cannot apply |

### Explicitly out of scope for this test

Workers, Temporal (the server runs degraded), SDUI rendering, reports over HTTP
(F4), per-tenant module activation, and remote CLI commands.

**And, by stage dependency, these exam checks stay failing** when this plan
completes — they are F0, F1, F2 and F4 work, not oversights: 2 (an entry
declares it has lines), 5 (amounts read exact), 6 (entry and lines save
together), 9/10/11 (a posted document is protected), 16 (row policies applied),
18 (create/edit/post/reverse in a browser), 19 (history), 20 (trial balance
runs). The external test asserts the checks F3 owns — 1, 4, 14 — and asserts
that 3, 8, 12, 13 and 17 **still pass**.

**The second application gate (§1.3 of the MVP document)** — an equipment loan
register that needs no change to Awo — is F5, not this plan. But T19's harness
should be written so that pointing it at a second module costs a few lines, since
that is how F5 will use it.

---

## 9. Risks

| Risk | Mitigation |
|---|---|
| **`awo.so/awo` does not resolve (§2.8)** — A1–A4 can only be proven through `go.work`, not through a real `go get` | T1/Q2. The test is honest about using `go.work`; the plan records that real external use is blocked until Q2 is answered |
| `def.Module` conflicts with K1's own `def.Module` | T1/Q3 ratification; this plan takes only `Entities`/`Migrations` and leaves `Capabilities` to K1 |
| Removing `init()` registration from platform packages breaks tests that rely on the global registry | `init()` **stays** through T19; removal is a later, per-module change, each guarded by T3's parity test |
| The K1 working tree is uncommitted (`approval/`, `def/approval.go`, `compiler/approval.go`, …) | Start from a committed base. If K1-3 is still in flight, T5's moved tests will move again; sequence T5 after K1 lands or accept one re-move |
| Deleting `cmd/migrate` loses `-mode=file` for an outside deployment script | T1/Q7 |
| Cobra's help output churn breaks golden tests on upgrade | Pin the version; keep golden files narrow (synopsis and flags, not full layout) |
| Delegation runs project code | Trust gate in T16; non-interactive requires an explicit signal |
| Scope creep into the long-term design | The inventory's §5.3 list is the fence. Anything on it needs a new decision, not a judgement call |
| **F3 is being built before F1 and F2, against the MVP document's own graph** | Accepted deliberately: F3's items (C16, C17, C18) are independent of lines and screens, and C18 blocks *any* outside application from running at all. But the ten-minute script in §12.2 stays incomplete until F1 lands `--lines`, and the external test's ledger declares its lines as a separate entity meanwhile (Q9) |
| `platform.Core` as a single nested module hides ordering bugs | T3 test 8 asserts the flattened order equals `migration.TopoSortSources`; T2 test 5 asserts nesting preserves `DependsOn` |
| Removing `sdk` is assumed but not done by this plan | D-15 only retargets the **templates**. Deleting `sdk` itself is separate work; until then two ways to define an entity coexist and the documentation must point at `def` |
| `doctor` may not actually be broken | T9 test 3 is written first and must be seen to fail; if it passes, the change is dropped and §11.2 is recorded as correct |

# Awo Framework CLI: design

**Status:** proposed, not implemented · **Date:** 2026-12-22 · **Code read:** `niiniyare/awo` at `002a149`

## Contents

1. [Summary](#1-summary)
2. [Where the code is today](#2-where-the-code-is-today)
3. [Principles](#3-principles)
4. [One binary called `awo`](#4-one-binary-called-awo)
5. [How the CLI works with the rest of the code](#5-how-the-cli-works-with-the-rest-of-the-code)
6. [Command reference](#6-command-reference)
7. [Global flags, output and exit codes](#7-global-flags-output-and-exit-codes)
8. [Configuration](#8-configuration)
9. [Environment variables](#9-environment-variables)
10. [Folder structure](#10-folder-structure)
11. [Libraries](#11-libraries)
12. [Role models](#12-role-models)
13. [Safety and security](#13-safety-and-security)
14. [Testing](#14-testing)
15. [Migration plan](#15-migration-plan)
16. [Preparing for an interactive UI](#16-preparing-for-an-interactive-ui)
17. [Open decisions](#17-open-decisions)

---

## 1. Summary

- There is **one command, `awo`**. Server, worker, migrations, administration and the remote client are all subcommands.
- The CLI is a **public Go package** (`awo.so/awo/cli`). Each project compiles its own `awo` from it, with its own modules inside.
- An installed `awo` run inside a project **builds and runs the project's `awo`**. You always type `awo`.
- Commands work in one of two ways: **local** (direct to the database, for developers and operators) or **remote** (through the HTTP API, with a login).
- Use **Cobra** for commands, the existing **Viper**-based `config` package for settings, and **Huh** and **Lip Gloss** for prompts and colour.
- Borrow interaction design from `gh`, `kubectl`, `hugo` and `bat`; borrow capabilities from Odoo and Frappe's `bench`.

## 2. Where the code is today

| Area | Today | Consequence |
|---|---|---|
| Binaries | `cmd/awo`, `cmd/server`, `cmd/migrate` | Server start-up is written twice |
| Module lists | Blank imports repeated per binary; `cmd/awo/migrate.go` asks for manual sync with `cmd/migrate` | Binaries can drift apart |
| Command parsing | Hand-written `switch` over `os.Args` | Flags and help are maintained by hand |
| Commands present | `serve`, `new`, `schema`, `entity`, `generate`, `migrate`, `module`, `docgen`, `doctor`, `version`, `validate` | A good base |
| Stubs | `module list` and `validate` print advice only | Help promises more than it does |
| Application code | Only compiled-in modules are visible | A scaffolded module does not appear until something imports it |
| Configuration | `config/` (Viper) has no importers; binaries read environment variables directly | No config file, two sources of truth |
| Tenant administration | `platform/tenant/service.go` is a stub returning "not implemented" | `tenant` commands need real services first |
| Module activation | `platform/registry` has `Activate` and `Disable`; no code calls the package's service | Per-tenant install is not in effect |
| Safety already present | `AWO_ENV` defaults to production; insecure mode needs two signals | Keep exactly this |
| Leftovers | `config/config.go.bk`, `config/config.zip` | Remove |

The code was read, not built or run.

## 3. Principles

1. **One name, one command tree.** No second tool for migrations or workers.
2. **The CLI is a thin adapter.** It parses input, calls a service, prints the result. No business rules and no hand-written SQL in commands.
3. **The same rules as HTTP.** Validation, controls, audit and tenant isolation apply to CLI writes too.
4. **Safe by default.** An unknown environment counts as production.
5. **Human first, script friendly.** Readable tables on a terminal; stable JSON when asked.
6. **Every prompt has a flag.** Nothing requires a person at the keyboard unless it is destructive, and even then `--yes` or `--confirm` covers automation.
7. **One source of truth for modules.** The server, migrations and schema checks use the same list.
8. **Help never lies.** A command that is not implemented is not registered.

## 4. One binary called `awo`

### 4.1 The constraint

Awo entities are compiled Go. A binary knows only the modules compiled into it. A single pre-built `awo` therefore cannot see `finance.Invoice` from your project.

### 4.2 The model

```
awo.so/awo/cli          the command tree, as a library
      │
      ├── awo.so/awo/cmd/awo      installed globally: framework modules only
      └── yourapp/cmd/awo         your project: framework + your modules
```

The project's entry point is the whole list of what the application contains:

```go
// yourapp/cmd/awo/main.go
package main

import (
    "awo.so/awo/cli"
    "awo.so/awo/platform"

    "yourapp/modules/finance"
    "yourapp/modules/fleet"
)

func main() {
    cli.Main(
        platform.Standard(),
        finance.Module,
        fleet.Module,
    )
}
```

### 4.3 Delegation

When the installed `awo` starts inside a project:

1. It looks upwards for `awo.yaml`.
2. If the command needs application code (see 5.3), it runs `go build -o .awo/bin/awo ./cmd/awo`. Go's build cache makes an unchanged build quick.
3. It runs that binary with the same arguments, input, output and exit code.
4. It sets `AWO_DELEGATED=1` so the child does not delegate again.

`awo --verbose` says which binary ran. `awo version` shows the installed version and the project's framework version; the project's version governs behaviour.

**Trust.** Running a project's binary runs that project's code. The first time, `awo` asks before building and records the folder in the user config. In a non-interactive shell it refuses unless `--trust` or `AWO_TRUST_PROJECT=1` is given.

### 4.4 Production

Build the project's binary in CI and copy that one file to the server. No Go toolchain or source is needed there.

```bash
awo build --out dist/awo       # in CI
./awo db migrate               # release step
./awo serve                    # web process
./awo worker                   # background process
```

### 4.5 Alternatives rejected

| Alternative | Why not |
|---|---|
| One pre-built binary for every project | Cannot see application entities |
| Go plugins | Tight version and platform matching, hard to ship |
| CLI reads Go source or YAML itself | A second metadata model that can disagree with the compiler |
| Separate `awo-server`, `awo-migrate` | Contradicts the one-binary goal and duplicates wiring |

## 5. How the CLI works with the rest of the code

### 5.1 Layers

```
  command (cli/cmd/...)      flags, arguments, output
        │
  cli factory                config, streams, lazy connections
        │
  application services       tenant, iam, registry, migration, action executor
        │
  kernel                     def, compiler, runtime, outbox
        │
  PostgreSQL, Redis, Temporal
```

Commands depend on interfaces from the layer below. HTTP handlers call the same services, so a rule written once holds in both.

### 5.2 The factory

Modelled on the GitHub CLI: each command receives one object and takes only what it needs. Connections open on first use, so `awo help` never touches a database.

```go
type Factory struct {
    IO      *iostreams.Streams                        // in, out, err, terminal facts
    Config  func() (*config.Config, error)
    Schema  func() (*compiler.CompiledSchema, error)  // no database needed
    DB      func(context.Context, DBRole) (*pgxpool.Pool, error)
    Redis   func(context.Context) (*redis.Client, error)
    Client  func() (*client.Client, error)            // remote API
    Modules []def.Module
}
```

`DBRole` is either `Serving` (restricted, subject to row-level security) or `Migrator` (owns the schema). Only `db` commands ask for `Migrator`.

### 5.3 What each command needs

| Needs | Commands | Runs where |
|---|---|---|
| Nothing | `new project`, `version`, `completion`, `help` | Installed `awo` |
| Project files | `new module`, `new entity`, `build`, `doctor` | Installed `awo` |
| Compiled modules | `schema`, `explain`, `docs` | Project binary |
| Database | `db`, `serve`, `worker`, `tenant`, `user`, `module`, `events` | Project binary |
| A running server | `auth`, `context`, `get`, `describe`, `action`, `api` | Installed `awo`; no project needed |

### 5.4 Local and remote

| | Local | Remote |
|---|---|---|
| Talks to | PostgreSQL directly | HTTP API |
| Identity | Operator with database credentials; audit actor `cli:<os user>` | The logged-in user or API token |
| Permissions | Operator level, tenant context still set | Exactly the user's |
| Use for | Development, installation, recovery | Daily operation and scripts |

A command is either local or remote. It never switches silently from one to the other.

### 5.5 Commands contributed by modules

A module may add commands. It does so as part of its declaration, not through `init()`.

```go
var Module = def.Module{
    Name:     "forecourt",
    Entities: []def.Entity{Pump, TankDip, ShiftClose},
    Commands: []cli.Command{
        {
            Use:   "reconcile",
            Short: "Reconcile wetstock for a shift",
            Args:  cli.ExactArgs(1),
            Needs: cli.NeedsDatabase | cli.NeedsTenant,
            Run:   runReconcile,
        },
    },
}
```

It appears as `awo forecourt reconcile <shift>`. The module name is the namespace, so two modules cannot collide. Framework names (`serve`, `db`, `tenant` and so on) are reserved and checked at start-up.

`cli.Command` is Awo's own type, converted to Cobra in one place. Business modules never import Cobra, which keeps the library replaceable.

## 6. Command reference

Grammar: `awo <group> <verb> [name] [flags]`. A few daily commands (`serve`, `worker`, `build`, `doctor`) have no group.

**State** column: **Have** exists today, **Move** exists under another name, **New** does not exist.

### 6.1 Project and development

| Command | Purpose | Main flags | State |
|---|---|---|---|
| `awo new project <name>` | Create a project | `--module-path`, `--template` | New |
| `awo new module <name>` | Scaffold a module | `--dir` | Have |
| `awo new entity <module> <name>` | Scaffold an entity | `--profile`, `--field name:type`, `--dry-run` | Have (flags new) |
| `awo new workflow <name>` | Scaffold a Temporal workflow | `--module` | Have |
| `awo new action <module>.<entity> <name>` | Scaffold an action | | New |
| `awo build` | Build the project binary | `--out`, `--set-version`, `--race` | New |
| `awo doctor` | Check tools, config, services | `--fix`, `--output` | Have (flags new) |
| `awo docs` | Generate reference documentation | `--out`, `--title`, `--api-version` | Move (`docgen`, `generate docs`) |
| `awo schema openapi` | Generate the OpenAPI description | `--out` | Move (`generate openapi`) |
| `awo version` | Versions and build details | `--output` | Have |
| `awo completion <shell>` | bash, zsh, fish, powershell | | New |

`awo new entity` updates the module's entity list, and `awo new module` updates `cmd/awo/main.go`. If it cannot edit safely it prints the line to add.

### 6.2 Server and workers

| Command | Purpose | Main flags | State |
|---|---|---|---|
| `awo serve` | HTTP server | `-p/--port`, `--bind`, `--with-worker`, `--open`, `--watch` | Have (`--with-worker`, `--watch` new) |
| `awo worker` | Outbox relay, Temporal worker, timer sweep | `--only events,workflows,timers`, `--concurrency` | New |
| `awo routes` | List routes and their permissions | `--module`, `--output` | New |

Today `serve` also takes `--db`, `--redis`, `--log-level` and `--app-name`. `--log-level` becomes global, and the URL flags are deprecated because URLs carry passwords.

In development `serve` includes the worker. In production they are separate processes. `--watch` rebuilds and restarts on source changes and is refused outside development.

### 6.3 Database

| Command | Purpose | Main flags | State |
|---|---|---|---|
| `awo db create` | Create database and roles | `--serving-role`, `--owner-role` | New |
| `awo db migrate` | Apply pending migrations | `--to <version>`, `--dry-run` | Move (`migrate up`) |
| `awo db rollback` | Revert migrations | `--steps 1`, `--confirm` | Move (`migrate down`) |
| `awo db status` | Version, dirty flag, pending | `--output` | Move (`migrate status`, `version`) |
| `awo db force <version>` | Clear a dirty state | `--confirm` | Move (`cmd/migrate force`) |
| `awo db generate` | Write a migration from the difference | `--dir`, `--name`, `--tables` | Move (`migrate generate`, `generate migrations`) |
| `awo db diff` | Compare metadata with the database | `--output` | Move (`schema diff`) |
| `awo db check` | Fail on drift, for CI | `--allow-additive`, `--accept` | Move (`schema check`) |
| `awo db shell` | Open `psql` | `--tenant <slug>`, `--owner` | New |
| `awo db seed` | Load reference or demo data | `--module`, `--demo`, `--tenant` | New |
| `awo db backup` | Dump the database | `--out`, `--format`, `--encrypt` | New |
| `awo db restore <file>` | Restore a dump | `--confirm`, `--neutralize` | New |
| `awo db neutralize` | Make a copy safe to use | `--confirm` | New |

`neutralize` follows Odoo: it turns off outgoing mail, SMS, webhooks, payment and tax submissions, and scheduled rules on a copy of live data. Each module declares what it must switch off. It refuses to run when the environment is production.

`db shell --tenant` sets the tenant context and uses the serving role, so row-level security applies.

### 6.4 Schema and inspection

| Command | Purpose | Main flags | State |
|---|---|---|---|
| `awo schema list` | Entities | `--module`, `--output` | Move (`schema inspect`, `entity list`) |
| `awo schema show <entity>` | Fields, actions, permissions | `--output` | Move (`entity inspect`) |
| `awo schema validate` | Compile and validate | `--strict` | Have (absorbs `compile`, `validate`) |
| `awo schema graph` | Dependency graph | `--format text,dot,mermaid` | Have |
| `awo schema sql` | Render DDL | `--output-dir`, `--start-seq` | Have |
| `awo schema fingerprint` | Schema hash | | Have |
| `awo explain <entity>` | Capabilities and why | `--tenant` | New |
| `awo schema compose-diff` | How composition changed | `--against <git ref>` | New |

`explain` and `compose-diff` depend on the capability composition design.

### 6.5 Tenants, users and tokens

| Command | Purpose | Main flags |
|---|---|---|
| `awo tenant create <slug>` | New tenant with its admin | `--name`, `--country`, `--currency`, `--timezone`, `--admin-email`, `--modules` |
| `awo tenant list` / `show <slug>` | Inspect | `--status`, `--output` |
| `awo tenant activate` / `suspend` / `archive <slug>` | Lifecycle | `--reason` |
| `awo tenant export <slug>` | Export one tenant's data | `--out`, `--include-files` |
| `awo user create` | Create a user | `--tenant`, `--email`, `--role`, `--password-stdin`, `--invite` |
| `awo user list` / `disable` / `enable` | Manage | `--tenant` |
| `awo user reset-password <email>` | Reset | `--tenant`, `--password-stdin`, `--send-link` |
| `awo user roles add` / `remove` | Roles | `--tenant`, `--role` |
| `awo user sessions revoke <email>` | Sign out everywhere | `--tenant` |
| `awo token create` / `list` / `revoke` | API tokens | `--tenant`, `--name`, `--expires`, `--scope` |

All are **new**, and depend on real tenant and user services.

Awo keeps all tenants in one database, so `db backup` covers everyone. There is no single-tenant restore. `tenant export` moves one tenant's data, and is not a backup.

### 6.6 Modules per tenant

Code is compiled in. "Installing" a module means switching it on for a tenant.

| Command | What it does | Main flags |
|---|---|---|
| `awo module list` | Compiled modules; with `--tenant`, their state | `--tenant`, `--output` |
| `awo module show <name>` | Entities, dependencies, permissions | |
| `awo module install <name>` | Activate, run seed hooks, grant default roles | `--tenant` or `--all-tenants`, `--dry-run` |
| `awo module upgrade <name>` | Run per-tenant data upgrades | `--tenant`, `--all-tenants`, `--dry-run` |
| `awo module disable <name>` | Hide and refuse new writes; data stays | `--tenant` |
| `awo module enable <name>` | Switch back on | `--tenant` |

There is deliberately no `uninstall` that drops tables. Tables are shared by all tenants, and accounting data must survive.

Order of a release: `db migrate` (schema, once), then `module upgrade --all-tenants` (data, per tenant). Both can be re-run safely.

### 6.7 Data, events and jobs

| Command | Purpose | Main flags |
|---|---|---|
| `awo data import <entity> <file>` | CSV or JSON, through actions | `--tenant`, `--dry-run`, `--upsert-on`, `--errors-to` |
| `awo data export <entity>` | Export records | `--tenant`, `--filter`, `--output csv,json` |
| `awo events list` | Recent events and delivery state | `--tenant`, `--status`, `--since` |
| `awo events trace <id>` | One event and everything it caused | |
| `awo events retry <id>` | Retry a failed delivery | `--consumer` |
| `awo events dead-letter list` / `replay` | Stuck deliveries | `--consumer`, `--dry-run` |
| `awo timers list` / `run-due` | Temporal rules | `--tenant`, `--dry-run` |
| `awo workflow list` / `show <id>` | Temporal workflows | `--tenant`, `--status` |

Imports go through actions, so validation, controls and audit apply. A bulk path that skips them is not offered.

### 6.8 Configuration

| Command | Purpose |
|---|---|
| `awo config list` | Effective settings, each with its source; secrets masked |
| `awo config get <key>` | One value |
| `awo config set <key> <value>` | Write to the project file, or `--user` |
| `awo config validate` | Check files and environment |
| `awo config path` | Which files are read |

### 6.9 Remote client

| Command | Purpose | Main flags |
|---|---|---|
| `awo auth login` | Sign in to a server | `--server`, `--tenant`, `--with-token` |
| `awo auth logout` / `status` | Manage the session | |
| `awo context list` / `use` / `add` / `remove` | Named server and tenant pairs | |
| `awo get <entity> [id]` | List or fetch | `--filter`, `--sort`, `--limit`, `--fields` |
| `awo describe <entity> <id>` | Readable detail with history | |
| `awo create <entity>` | Create | `-f file.json`, `--set field=value`, `--dry-run` |
| `awo update <entity> <id>` | Change | `--set`, `--record-version` |
| `awo delete <entity> <id>` | Delete where the profile allows | `--yes` |
| `awo action <entity> <action> <id>` | Submit, cancel and so on | `--set`, `--idempotency-key` |
| `awo api <path>` | Raw authenticated request | `-X`, `-f key=value`, `--input`, `--paginate` |

```bash
awo get accounting.invoice --filter status=submitted -o json
awo action accounting.invoice submit 0198f0c2 --idempotency-key month-end-42
```

Entities and fields come from the server's metadata endpoint (`/api/v1/meta`), so the client needs no application code. Today only `cmd/server` registers that endpoint; `awo serve` does not.

## 7. Global flags, output and exit codes

### 7.1 Global flags

| Flag | Meaning |
|---|---|
| `-h, --help` | Help, with examples |
| `-o, --output` | Format: `table` (default), `json`, `yaml`, `name`, and `csv` for exports. File paths use `--out` |
| `--json <fields>` | JSON with chosen fields |
| `--jq <expr>` | Filter JSON |
| `--template <tpl>` | Go template |
| `-q, --quiet` | Data only |
| `-v, --verbose` | Detail; repeat for more |
| `--no-color` | Plain text |
| `--no-pager` | Do not page |
| `-y, --yes` | Accept ordinary confirmations |
| `--confirm <name>` | Confirm a destructive operation by naming its target |
| `--config <file>` | Another configuration file |
| `-C, --project <dir>` | Run as if started in that folder |
| `-e, --env <name>` | `development`, `staging`, `production` |
| `--context <name>` | Remote server and tenant |
| `--tenant <slug>` | Tenant for the command |
| `--log-level`, `--log-format` | Level; `text` or `json` |
| `--timeout <duration>` | Give up after this long |

`-v` means verbose. Today it prints the version, so this is a breaking change; `--version` stays.

`--dry-run` appears only on commands that can honour it. It performs no write.

### 7.2 Output rules

- Results go to **stdout**. Progress, warnings and errors go to **stderr**.
- On a terminal: aligned tables, colour, a pager for long output.
- When piped: no colour, no pager, no spinners, tab-separated, no truncation.
- JSON field names are a public contract. Add fields freely; renaming one is a breaking change.
- Honour `NO_COLOR`, and never use colour as the only signal.
- Prompt only when input and output are terminals. Otherwise fail and name the flag.

Errors say what happened, why, and what to do:

```
Error: cannot reach PostgreSQL at localhost:5432
  reason: connection refused
  try:    awo doctor
          awo config get database.url
```

### 7.3 Exit codes

| Code | Meaning |
|---|---|
| 0 | Success |
| 1 | Operation failed |
| 2 | Wrong usage |
| 3 | A check failed (drift, validation) |
| 4 | Authentication or permission |
| 5 | Confirmation missing or declined |
| 6 | Partial success (some rows or tenants failed) |
| 130 | Interrupted |

## 8. Configuration

### 8.1 Precedence

Highest first:

1. Command-line flags
2. Environment variables
3. `awo.<env>.yaml`
4. `awo.yaml`
5. User file (personal preferences only)
6. Built-in defaults

The user file cannot override project settings that affect data or security.

### 8.2 Files

| File | Holds | In git |
|---|---|---|
| `awo.yaml` | Project settings | Yes |
| `awo.<env>.yaml` | Differences per environment | Yes, no secrets |
| `.env` | Local secrets, read only in development | No |
| `~/.config/awo/config.yaml` | Preferences, aliases, contexts, trusted projects | No |
| System keyring, or `~/.config/awo/credentials` (mode 0600) | Tokens | No |
| `.awo/` | Built binary and cache | No |

`XDG_CONFIG_HOME` is honoured.

### 8.3 Project file

```yaml
# awo.yaml
version: 1

app:
  name: awoerp
  port: 8080
  base_domain: ""

database:
  url: ${DATABASE_URL}               # serving role, row-level security applies
  migrate_url: ${DATABASE_MIGRATE_URL}  # schema owner, db commands only
  max_connections: 20
  connect_timeout: 10s

redis:
  url: ${REDIS_URL}

temporal:
  host: ${TEMPORAL_HOST:-}           # empty: workflows disabled
  namespace: default
  task_queue: awo

http:
  cors_allowed_origins: []

security:
  audit_signing_secret: ${AUDIT_SIGNING_SECRET}

log:
  level: info
  format: text

migration:
  dir: db/migration

worker:
  concurrency: 8

storage:
  driver: local                      # local | s3
  path: .awo/files

modules:
  forecourt:                         # settings owned by a module
    pump_protocol: pts2
```

Rules: `${VAR}` takes an environment variable; `${VAR:-default}` supplies a fallback. An unset variable is an error only when a command needs that setting and nothing of higher precedence supplies it, so `serve` does not require the migrator URL. A literal secret in a committed file fails `awo config validate`. Unknown keys are errors, so a misspelling is noticed. Each module registers a typed section under `modules`.

`${VAR}` expansion and unknown-key rejection are additions to today's `config` package.

### 8.4 User file

```yaml
# ~/.config/awo/config.yaml
editor: vim
pager: less -R
color: auto
current_context: local
contexts:
  local:
    server: http://localhost:8080
    tenant: demo
  production:
    server: https://erp.example.co.ke
    tenant: acme
    protected: true          # writes ask for --confirm
aliases:
  mg: db migrate
  inv: get accounting.invoice
trusted_projects:
  - /home/you/code/awoerp
```

## 9. Environment variables

General rule: `database.url` becomes `AWO_DATABASE_URL`. The short forms that exist today stay as aliases; if both are set, the `AWO_` form wins.

| Variable | Alias | Purpose | In code today |
|---|---|---|---|
| `AWO_ENV` | | Environment; unset means production | Yes |
| `AWO_DEV_INSECURE_NO_AUTH` | | Development only, needs `AWO_ENV=development` | Yes |
| `AWO_DATABASE_URL` | `DATABASE_URL` | Serving connection | Alias only |
| `AWO_DATABASE_MIGRATE_URL` | `DATABASE_MIGRATE_URL` | Schema owner connection | New |
| `AWO_REDIS_URL` | `REDIS_URL` | Redis | Alias only |
| `AWO_TEMPORAL_HOST` | `TEMPORAL_HOST` | Temporal server | Alias only |
| `AWO_APP_PORT` | `PORT` | HTTP port | Alias only |
| `AWO_APP_NAME` | `APP_NAME` | Name in logs and metrics | Alias only |
| `AWO_APP_BASE_DOMAIN` | `BASE_DOMAIN` | Tenant subdomains | Alias only |
| `AWO_HTTP_CORS_ALLOWED_ORIGINS` | `CORS_ALLOWED_ORIGINS` | Comma separated | Alias only |
| `AWO_SECURITY_AUDIT_SIGNING_SECRET` | `AUDIT_SIGNING_SECRET` | Audit session hashing | Alias only |
| `AWO_LOG_LEVEL` | `LOG_LEVEL` | Log level | Alias only |
| `AWO_MIGRATION_DIR` | | Migration folder | Yes |
| `AWO_CONFIG` | | Configuration file | New |
| `AWO_TOKEN` | | Remote token for CI | New |
| `AWO_CONTEXT` | | Remote context | New |
| `AWO_TENANT` | | Default tenant, never used by destructive commands | New |
| `AWO_TRUST_PROJECT` | | Trust the current project in CI | New |
| `AWO_NO_DELEGATE` | | Do not build the project binary | New |
| `AWO_DELEGATED` | | Set internally to stop loops | New |
| `AWO_NO_PROMPT` | | Never prompt | New |
| `NO_COLOR`, `PAGER`, `EDITOR`, `XDG_CONFIG_HOME` | | Standard conventions | New |
| `AWO_TEST_DATABASE_URL`, `AWO_TEST_REDIS_URL`, `TEST_DATABASE_URL` | | Tests only | Yes |

## 10. Folder structure

### 10.1 Framework repository

```
awo/
├── cmd/
│   └── awo/
│       └── main.go              # about 10 lines: cli.Main(platform.Standard())
├── cli/                         # public: applications import this
│   ├── cli.go                   # Main, root command, global flags
│   ├── command.go               # cli.Command, the module-facing type
│   ├── factory.go
│   ├── resource/                # resources, actions, results; no terminal code
│   ├── tui/                     # later: the interactive UI
│   ├── cmd/
│   │   ├── project/             # new, build, doctor, docs
│   │   ├── serve/               # serve, worker, routes
│   │   ├── db/                  # one file per verb
│   │   ├── schema/              # schema, explain
│   │   ├── tenant/
│   │   ├── user/                # user, token
│   │   ├── module/
│   │   ├── data/
│   │   ├── events/              # events, timers, workflow
│   │   ├── config/
│   │   └── remote/              # auth, context, get, action, api
│   └── internal/
│       ├── delegate/            # find, trust, build, run
│       ├── iostreams/           # streams, terminal, colour, pager
│       ├── output/              # table, json, yaml, jq, template
│       ├── prompt/              # behind an interface, faked in tests
│       ├── scaffold/            # templates via embed
│       └── exit/                # error types and codes
├── client/                      # typed HTTP client used by remote commands
├── config/                      # existing package, extended
└── server/                      # start-up wiring moved out of cmd/
```

`cmd/server` and `cmd/migrate` are removed. `cli` cannot live under `internal/`, because applications must import it.

Each command file has the same shape: an options struct, a constructor that binds flags, and a `run` function that tests call directly.

```go
type migrateOptions struct {
    to     uint
    dryRun bool
}

func newMigrateCmd(f *cli.Factory, run func(context.Context, *cli.Factory, migrateOptions) error) *cobra.Command
```

### 10.2 Application repository

```
awoerp/
├── awo.yaml
├── awo.development.yaml
├── cmd/
│   └── awo/main.go
├── modules/
│   ├── finance/
│   │   ├── module.go            # def.Module
│   │   ├── invoice.go
│   │   ├── migrations/
│   │   └── seed/
│   └── forecourt/
├── db/migration/
└── .awo/                        # ignored by git
```

## 11. Libraries

### 11.1 Command framework

| Option | Strengths | Weaknesses | Verdict |
|---|---|---|---|
| **Cobra** | Nested commands, persistent flags, completion, docs generation; used by kubectl, Hugo and gh | Verbose; easy to build global state | **Use** |
| urfave/cli v3 | Less code, declarative | Smaller ecosystem for a tree this size | Good alternative |
| Kong | Commands as structs, neat | Awkward when modules add commands at run time | No |
| Standard library | No dependency | Today's approach; help and completion by hand | No |

Cobra's latest release in my search was v1.10.2.

Rules that keep it maintainable: no package-level command variables, no `init()` registration, build the tree with constructors, use `RunE`, and let only `main` call `os.Exit`.

### 11.2 Everything else

| Need | Choice | Note |
|---|---|---|
| Configuration | Viper v1.21.0 through `config/` | Already a dependency. koanf is lighter, but switching buys little now |
| Prompts and wizards | Huh (`charm.land/huh/v2`) | Has a separate import path from v1 |
| Colour and layout | Lip Gloss (`charm.land/lipgloss/v2`) | |
| Tables | Standard `text/tabwriter` first | |
| `--jq` | `github.com/itchyny/gojq` | |
| Keyring | `github.com/zalando/go-keyring` | Fall back to a 0600 file on headless servers |
| Logging | Standard `log/slog` | Already used |
| Styled help | Fang (`charm.land/fang/v2`) | Later, if wanted. Check its `pflag` requirement first |
| Full-screen interface | Bubble Tea v2 | Later; see section 16 |

Keep Huh and Lip Gloss inside `cli/internal`, so a new major version touches two folders.

## 12. Role models

### 12.1 Interaction

| Tool | Borrow | Leave |
|---|---|---|
| **gh** | `noun verb` grammar; `--json`, `--jq`, `--template`; prompts that all have flags; the factory pattern; aliases; `api` escape hatch | Third-party extensions, for now |
| **kubectl** | Contexts; `get` and `describe`; `-o` formats; `--dry-run`; consistent verbs | YAML manifests and `apply`; business actions are not desired state |
| **Hugo** | One binary; `new` scaffolding; `server` for development; config by environment with flag and variable overrides | Multiple config formats; YAML alone is enough |
| **bat** | Detects a terminal and becomes plain when piped; pager; `NO_COLOR`; good defaults with few flags; a config file for preferences | Themes and syntax highlighting |

### 12.2 Capability

| Odoo or bench | Awo | Difference |
|---|---|---|
| `bench new-site` | `tenant create` | A tenant is rows in a shared database, not a new database |
| `bench --site x migrate` | `db migrate` then `module upgrade` | Schema once, data per tenant |
| `bench --site x install-app` / `odoo module install` | `module install --tenant x` | Activation; the code is already compiled |
| `uninstall-app` | `module disable` | Data is never dropped |
| `bench backup` / `restore` | `db backup` / `restore` | Whole database only |
| `odoo neutralize` | `db neutralize` | Same idea |
| `bench console` / `odoo shell` | `db shell`, `api`, `get`, `action` | Go has no built-in interactive interpreter; a custom one is not worth it |
| `bench execute` | Module commands (5.5) | Typed and reviewed |
| `odoo scaffold` / `bench new-app` | `new module`, `new project` | |
| `bench set-config` | `config set` | |
| `bench build` | `build` | One binary |
| `bench setup production` | Not included | Leave process managers and proxies to deployment tools |
| `odoo i18n` | `i18n import` / `export`, later | Needs a translation design first |

## 13. Safety and security

**Three risk levels**

| Level | Examples | Outside development |
|---|---|---|
| Read | `get`, `db status` | Runs |
| Change | `db migrate`, `module install` | Shows the plan; asks, or `--yes` |
| Destructive | `db rollback`, `db restore`, `db force`, `tenant archive` | `--confirm <target name>`; `--yes` is not enough |

Rules:

- Production is assumed when the environment is unknown.
- Insecure no-auth mode is read from its two environment variables only, never from a flag or file.
- **No secrets in flags.** Flags show in shell history and process lists. Use prompts, `--password-stdin`, environment variables or the keyring.
- Every local write is audited with the operating-system user. No flag disables audit.
- Tenant commands set tenant context. A missing `--tenant` is an error, not "all tenants". `--all-tenants` must be explicit.
- `db` commands use the schema owner; everything else uses the restricted role, and `serve` keeps refusing a privileged one.
- Backups contain everything. Create them with mode 0600 and offer encryption.
- Delegation asks before building an unfamiliar project (4.3).
- No telemetry.

## 14. Testing

| Test | Checks |
|---|---|
| Command unit tests | Flags map to options; `run` with fake streams and services |
| Golden output | Help text, tables and JSON stay stable |
| Terminal matrix | Terminal, pipe, `NO_COLOR`, no input |
| Configuration | Precedence, expansion, unknown keys, secret masking |
| Safety | Destructive commands refuse without confirmation in production |
| Integration | `db`, `tenant` and `module` against real PostgreSQL with both roles |
| End to end | `new project`, then `build`, `db migrate`, `serve`, one request |
| Tree check | Every command has help and an example; no reserved-name collisions |

## 15. Migration plan

Each phase leaves a working CLI.

| Phase | Work | Done when |
|---|---|---|
| **0. Tidy** | Remove stubs and leftover files; one shared module list | Help shows only real commands |
| **1. Foundation** | `cli` package on Cobra; factory, output, exit codes; `resource` package and linter rules (section 16); move existing commands unchanged in behaviour; completion | Current tests pass; old names work as aliases |
| **2. One binary** | Move server wiring to `server/`; add `db` group and `worker`; delete `cmd/server` and `cmd/migrate`; update the Makefile and deployment | One binary runs web, worker and migrations |
| **3. Configuration** | Wire `config/` in; add `awo.yaml`, `config` commands, migrator URL | No direct `os.Getenv` outside `config`, apart from tests and bootstrap flags |
| **4. Projects** | `cli.Main`, delegation, trust, `new project`, `build` | A second repository builds its own `awo` |
| **5. Administration** | Real tenant and user services; `tenant`, `user`, `token`; audit for CLI writes | A tenant can be set up without SQL |
| **6. Modules and data** | Activation, upgrade hooks, import, export, backup, neutralize, events | A release upgrades several tenants repeatably |
| **7. Remote** | `client/`, `auth`, contexts, `get`, `action`, `api` | Scripts run against a server with a token |

Dependencies on the platform design: `def.Module` (phases 4 and 6), profiles (`new entity --profile`), the action executor (`data import`, `action`), and event delivery (`events`). Phases 0 to 3 need none of them.

Old names kept as hidden aliases for one release, with a notice: `entity list` to `schema list`, `entity inspect` to `schema show`, `generate migrations` to `db generate`, `generate docs` to `docs`, `generate openapi` to `schema openapi`, `migrate up` to `db migrate`, `migrate down` to `db rollback`, `migrate generate` to `db generate`, `schema diff` to `db diff`, `schema check` to `db check`, `docgen` to `docs`.

## 16. Preparing for an interactive UI

A later phase adds `awo ui`, a full-screen terminal interface like k9s: type `:invoice` to open a list, `/` to filter, Enter to open a record, a key to run an action, and switch context without leaving. None of it is built now. The rules below let it be added without rewriting the commands.

### 16.1 One core, two front ends

```
   cli/cmd  (flags, tables, JSON)        cli/tui  (screens, keys), later
              \                             /
               cli/resource   resources, actions, results
                          │
                services (local)  or  client (remote)
```

`cmd` and `tui` both import `resource`. Neither imports the other.

### 16.2 Describe resources as data

`awo get`, `describe` and the list commands render from one registry. The interactive UI later reads the same registry, so a new module appears in both.

```go
type Resource interface {
    Name() string        // "accounting.invoice"
    Aliases() []string   // "invoice", "inv"
    Columns() []Column   // header, width, priority, formatter
    List(ctx context.Context, q Query) (Page, error)
    Get(ctx context.Context, id string) (Record, error)
    Actions(ctx context.Context, r Record) ([]Action, error) // only those allowed now
}

type Action struct {
    Name   string
    Risk   Risk     // read, change, destructive
    Params []Param  // enough to build flags or a form
    Run    func(ctx context.Context, in Input, report Progress) (Result, error)
}
```

Entity resources are built from metadata, so modules write nothing extra. Tenants, events and timers implement the same interface by hand. Columns come from field roles such as title, status, amount and due date.

### 16.3 Rules to follow from phase 1

| Rule | Why |
|---|---|
| Operations return data; only front ends format it | A screen cannot reuse text already printed |
| Operations never prompt | The command asks for `--confirm`; the UI shows a dialog. Both read `Risk` |
| No `fmt.Print` or `os.Exit` below `cli/cmd` | The UI owns the screen |
| Logs go to an injected `slog` handler | A stray log line corrupts a full-screen view |
| Every call takes a `context.Context` | Leaving a view must cancel its request |
| Lists are paged, with a stable sort | Screens load as you scroll |
| Long work reports through `Progress` | A command prints lines; the UI draws a bar |
| No connection or context cached in a global | The user switches server or tenant while running |
| Errors carry a code, reason and hint | Both front ends show the same message |
| Key bindings stay in `cli/tui` | Actions describe meaning, not keys |

Enforce the import and printing rules with linters (`depguard` and `forbidigo` in golangci-lint), so they do not depend on memory.

### 16.4 What the server needs

| Need | Today | Work |
|---|---|---|
| Entity and action metadata | `/api/v1/meta` is registered by `cmd/server` only, not by `awo serve` | Register it in the shared server wiring, phase 2 |
| Actions allowed on one record | Metadata lists actions per entity | Add an endpoint that applies state and permission |
| Live updates | No streaming endpoint | Poll first; later server-sent events fed by the outbox |
| Paging under change | Check the list API's paging | Cursor paging with a stable sort |

### 16.5 Library

Use **Bubble Tea v2** (`charm.land/bubbletea/v2`) with Bubbles, alongside Huh and Lip Gloss. k9s itself is built on `tview`, which is also a sound choice and strong for dense tables. Bubble Tea fits better here because it shares styling with the rest of the CLI and its screen logic is easy to test. Decide finally with a small spike on a 10,000-row list when the phase starts.

### 16.6 Do now, and do later

**Now (phase 1):** the `resource` package, result types, the `Risk` field, injected streams and logging, and the two linter rules.

**Later:** `cli/tui`, key bindings, themes, watching. Add the Bubble Tea dependency only then.

**Done when:** `awo schema list` and one other list command render from `resource` as both a table and JSON, and a test calls the same operations without Cobra or a terminal.

## 17. Open decisions

| Question | Recommendation |
|---|---|
| Delegation, or require `go run ./cmd/awo`? | Delegation: it is what makes "just type `awo`" true |
| Project file name | `awo.yaml` |
| Do third-party developers get plugins? | No. Go modules already extend the binary |
| Remote writes in the first release? | Read-only first, writes after the action executor |
| `get` and `action` at top level, or under `awo remote`? | Top level, as in kubectl |
| Windows support | Build for it; test Linux and macOS first |

## Sources

- [Cobra](https://pkg.go.dev/github.com/spf13/cobra) · [Huh](https://github.com/charmbracelet/huh) · [Lip Gloss](https://github.com/charmbracelet/lipgloss) · [koanf](https://github.com/knadh/koanf)
- [GitHub CLI formatting](https://cli.github.com/manual/gh_help_formatting) · [kubectl reference](https://kubernetes.io/docs/reference/kubectl/) · [Hugo configuration](https://gohugo.io/configuration/introduction/) · [bat](https://github.com/sharkdp/bat)
- [Odoo 19 CLI](https://www.odoo.com/documentation/19.0/developer/reference/cli.html) · [Frappe commands](https://docs.frappe.io/framework/user/en/bench/reference)

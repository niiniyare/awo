# Awo — MVP Sprint 3 Report: Generator-Authoritative Schema

**Date:** 2026-12-14
**Scope:** Making compiled entity metadata the authoritative source for the PostgreSQL schema. No document lifecycle, no workflow redesign, no new ORM, no automatic production schema mutation.
**Baselines read:** [`MVP_CAPABILITY_BASELINE.md`](MVP_CAPABILITY_BASELINE.md) §3.3, [`MVP_ACCEPTANCE_SCENARIO.md`](MVP_ACCEPTANCE_SCENARIO.md), [`MVP_SPRINT2_SDUI_REPORT.md`](MVP_SPRINT2_SDUI_REPORT.md) — and the Sprint 2 working tree, which was inspected directly rather than trusted from its report.
**Verification environment:** PostgreSQL 18.7 (aarch64), Redis 6379, RLS enforced under the non-superuser `awo_app` role. Synthetic data only; every suite creates and drops its own isolated database or schema.

---

## A. Executive summary

The generator existed, was exposed as `awo generate migrations`, and had forty passing tests. **Its output could not be used.** Applied to a clean database it produced tables that every read of every entity fails on, and constraints that contradict the deployed schema's own documented intent. That is the honest starting point, and it was established by running the generator and diffing its output against the applied schema, not by reading it.

What the measurement found, in order of seriousness:

1. **Generated tables omitted `custom_fields`.** `contrib/pgx.Repository.systemColumnsAndScanner` selects that column for every system entity. A table generated without it answers every query with `column … does not exist`.
2. **`Unique: true` generated a GLOBAL `UNIQUE (col)`.** The applied schema uses `UNIQUE (tenant_id, col)` throughout, and `iam_user`'s own migration says why ("the same email can register in multiple tenants"). A global unique both breaks multi-tenancy and is a cross-tenant existence oracle: a constraint violation tells tenant A that some other tenant holds the value.
3. **Generated DDL redefined framework infrastructure** — `current_tenant_id()`, `set_tenant_context()`, the `updated_at` trigger function — under its own names, and attached an `AFTER INSERT OR UPDATE OR DELETE` audit trigger to a stub whose body was a `TODO`, four releases after ADR-019 replaced the trigger path with the Go `TransactionalWriter`.
4. **Eight registered entities could not be read at all.** Proven by driving `Repository.Query` against a freshly migrated database: three declared tenant-scoped with no `tenant_id` column, five declaring `custom_fields` their tables do not have. Every generated route for them returned 500.
5. **`platform_org_assignment` could not be written at all.** It declared `tenant_id` as a field *and* received the framework column, so every INSERT failed with `column "tenant_id" specified more than once`. `platform_notification` had the same defect.
6. **Six tables maintain `updated_at` nowhere.** They have the column and the default, and no `trg_set_updated_at`, so the value is set once at insert and never changes.
7. **`pg_trgm` was created by two mid-priority module migrations**, not by bootstrap, so no module below priority 21 could create a trigram index — which is what happened the moment the generator emitted them for `iam_user`.

All seven are closed. Metadata and the applied schema now agree to within **three documented exceptions**, down from 199 differences at the start, verified by five real-PostgreSQL parity tests covering a clean install, an upgrade from an older version, and generated DDL applied on its own.

**Dynamic Link is implemented**, not deferred. Sprint 2 reported it BLOCKED on two contract gaps; both are closed, and its acceptance scenario now verifies it rather than documenting its absence.

**Not done:** three `integer` vs `bigint` columns are carried as accepted differences rather than rewritten (§F.4); PostgreSQL 15/16 remain unverified here (§I).

---

## B. Original schema architecture

```
EntityDefinition ──► registry.BuildFrom ──► compiler.Compile ──► CompiledSchema
                                                                      │
                            ┌─────────────────────────────────────────┤
                            ▼                                         ▼
                    generator.Generate                        contrib/pgx.Repository
                    (its own mapping,                         (its own column contract:
                     its own infra SQL,                        id, tenant_id?, created_at,
                     its own naming)                           updated_at?, fields,
                            │                                  custom_fields?)
                            ▼                                         │
                    db/migrations/*.sql ◄── never applied             │
                                                                      ▼
   migration/bootstrap  ─┐                                   the schema that
   platform/*/migrations ├─► migration.BuildFS ─► golang-migrate ─► actually exists
   examples/*/migrations ┘      (hand-written SQL)
```

Three independent descriptions of the schema, none reconciled with the others:

- **The generator's** — `generator/generator.go`, 463 lines of string building with its own type mapping, its own constraint naming (`pk_`, `fk_`, `ck_` prefixes where PostgreSQL's own defaults are `_pkey`, `_fkey`, `_check`), and its own copies of the tenant-context functions.
- **The repository's** — `systemColumnsAndScanner`'s column contract, which is what every read and write actually depends on.
- **The applied one** — 23 hand-written migration pairs across 11 registered modules.

Migration discovery works and is sound: each module embeds its SQL and registers a `migration.Source` with a priority and dependency list; `BuildFS` topologically sorts them into one virtual filesystem with versions of `Priority*1000 + LocalStep`. Three directories of SQL (`migrations/`, `db/migrations/`, `platform/notifications/migrations/`) are **not** discovered by it, and 11 timestamp-named files inside registered directories are silently skipped because the filename contract requires a 3-digit prefix. The bootstrap migration's own comments already describe the top-level `migrations/` directory as "orphaned".

Nothing compared any of the three. `cmd/awo/entity_persistence_pg_test.go` checked that every registered entity's **table exists** — which is why finding 4 above survived Sprint 1: all eight tables exist, and none of them matches its entity's column contract.

---

## C. New architecture

```
EntityDefinition
      │  (+ IndexDef, CheckDef, DefaultSQL, UniqueName, CheckName,
      │     LinkTargets, ExternalSchema)
      ▼
registry.BuildFrom ──► validates: framework-column collisions, DynamicLink
      │                target sets, index columns
      ▼
compiler.Compile ────► CompiledSchema (+ Indexes, Checks, DynamicLookups,
      │                 SearchFields, DisplayField, ExternalSchema)
      │
      ├──────────────────────────────┬──────────────────────────────┐
      ▼                              ▼                              ▼
dbschema.Build              contrib/pgx.Repository          sdui/adapt → generator
      │                     (column contract, now                   │
      │                      including "<field>_type")              ▼
      ▼                                                      dependent picker
  dbschema.Schema  ◄──── dbschema.Introspect ◄──── live PostgreSQL
  (the IR)                (pg_catalog)
      │                              │
      └──────────► dbschema.Compare ◄┘
                          │
          ┌───────────────┼───────────────┐
          ▼               ▼               ▼
  dbschema.SchemaSQL  Diff.Summary  dbschema.BuildMigration
  (awo schema sql)    (schema diff,  (awo migrate generate)
                       schema check)         │
                                             ▼
                                   versioned migration pair
                                             │
                                      review, then
                                      awo migrate up
```

### C.1 Why an intermediate representation

Three things need to talk about "the schema", and before this sprint they could only talk about it as SQL text: the generator, introspection, and whatever decides whether the two agree. Comparing SQL strings cannot answer the third question — `varchar(255)` and `character varying(255)` are the same column, `DEFAULT NOW()` and `now()` the same default, `col IN ('a','b')` and `(col)::text = ANY ((ARRAY['a','b'])::text[])` the same constraint. A text diff calls all three drift, which makes drift detection useless exactly when it matters.

So `dbschema` is the single comparable model. Metadata → `Schema` and database → `Schema` are two independent mappings into it, and SQL is **produced from** the model rather than being the model. There is one place that decides what a field type means in PostgreSQL (`dbschema.BuildTable`) and one place that decides whether two schemas agree (`dbschema.Compare`).

`generator.Generate` is now a thin file-layout adapter over `dbschema` — the same public API, the same callers, one mapping underneath. Its first emitted file creates nothing: it *names* the bootstrap objects generated DDL depends on, rather than satisfying them a second time.

### C.2 Normalisation, and the one error it must never make

`CanonicalType`, `CanonicalDefault` and `CanonicalExpr` reduce both sides to a comparable form. Type modifiers are preserved because they are semantic: `varchar(20)` and `varchar(100)` must not compare equal. Expression normalisation strips casts, identifier quotes, and parentheses **that cannot affect grouping** — a paren group containing no top-level `AND`/`OR`. Groups that do contain one are left alone, because `a AND (b OR c)` and `(a AND b) OR c` are different expressions and collapsing them would report a real schema defect as a match. That asymmetry is deliberate: a false drift report costs a human one read; a missed one costs a defect nobody sees.

Expression mismatches are reported as **warnings** and never turned into SQL, for the same reason.

### C.3 Contract changes

All additive. Nothing frozen was altered.

| Contract | Addition | Why |
|---|---|---|
| `def.IndexDef` *(new)* | composite / partial / non-unique indexes | `FieldDef.Unique` was the only index-shaped property declarable. Every real index in the applied schema was invisible to metadata — including the partial unique `idx_platform_org_assignment_primary`, which no table constraint can express. |
| `def.CheckDef` *(new)* | table-level CHECK constraints | `iam_session`'s "exactly one of user_id and service_account_id" spans columns; no field property can state it. |
| `def.FieldDef.DefaultSQL` | a database-level default | `Default` is a Go closure the generator cannot serialise. `business_expense.status` had three sources — the closure, the migration's `DEFAULT 'draft'`, and the generator's nothing — two of which disagreed. |
| `def.FieldDef.UniqueName`, `.CheckName` | name the already-deployed constraint | A constraint name is part of the schema. Renaming a live one costs a migration on every installation to change nothing. |
| `def.FieldDef.LinkTargets` | a polymorphic reference's permitted targets | See §E. |
| `def.SystemDefinition.ExternalSchema` | "this table is hand-maintained" | See §F.3. |
| `compiler.EntitySchema` | `Indexes`, `Checks`, `ExternalSchema`, `DynamicLookups` | Promotion of the above. |
| `registry.BuildFrom` | rejects framework-column collisions, undeclared DynamicLink targets, `LinkTargets` on a non-polymorphic field, index columns that do not exist | Each one was a real defect found this sprint; validation is what stops it recurring. |

**Constraint naming now follows PostgreSQL's own defaults** — `<table>_pkey`, `<table>_<col>_fkey`, `<table>_<col>_check` — wherever a hand-written migration could have produced the object inline, which is everywhere in this repository. That one change removed 51 of the original 199 differences without touching a database.

---

## D. Metadata coverage matrix

Where each declarable property is enforced. "DB" means the generated DDL enforces it in PostgreSQL; "runtime" means the Go pipeline does; both means both, independently.

| Property | Database | Runtime | Notes |
|---|---|---|---|
| `Name`, `Type` | **DB** (column + type) | — | 17 field types, all mapped. An unmapped type is a generation error, never a silent omission. |
| `Required` | **DB** (`NOT NULL`) | **runtime** (422 naming the field) | |
| `DefaultSQL` | **DB** (`DEFAULT`) | — | Protects writes that bypass the repository (backfills, `COPY`). The repository writes every declared column explicitly, so the default does not fire on the normal path — stated plainly in its doc comment. |
| `Default` (Go closure) | — | **runtime** | Not serialisable; deliberately does not become a database default. |
| `MaxLen` | **DB** (`varchar(n)`) | **runtime** (Sprint 2; rune-counted) | |
| `Min` / `Max` | **DB** (`CHECK`) | **runtime** (Sprint 2) | Numeric types only. |
| `Options` (Select) | **DB** (`CHECK … IN`) | **runtime** (Sprint 2) | |
| `Unique` | **DB** (`UNIQUE (tenant_id, col)` tenant-scoped; `(col)` system-scoped) | — | |
| `IndexDef` | **DB** (index or constraint; partial ⇒ always an index) | — | |
| `CheckDef` | **DB** (`CHECK`) | — | |
| `LinkTarget` | **DB** (FK + index) | **runtime** (tenant-scoped visibility — Sprint 2) | The FK is *not* a tenant check: PostgreSQL evaluates it with RLS bypassed. |
| `LinkTargets` (DynamicLink) | **DB** (permitted-set `CHECK`, pair `CHECK`, `(type,id)` index) | **runtime** (target permitted + tenant-scoped + pair complete) | No FK is possible. See §E. |
| `Searchable` | **DB** (GIN trigram index) | **runtime** (`?q=` field set — Sprint 2) | |
| `Scope` | **DB** (`tenant_id` + RLS enabled, FORCEd, policied) | **runtime** (repository column contract) | `ScopeOrganization`, `ScopeOrganizationTree`, `ScopeUser`: **unsupported**, generation refuses. |
| `Sensitive` | — | **runtime** (stripped from responses, audit, `?q=`) | Never a database property. |
| `ReadOnly`, `Immutable` | — | **runtime** (422) | |
| `Hidden` | — | **presentation only** | Documented as not a security control (`def/field.go`). |
| `NoUpdatedAt`, `NoCustomFields` | **DB** (column omitted) | **runtime** (column contract) | |
| `AllowAudit` | — | **runtime** (`TransactionalWriter`) | **No longer a DDL concern.** The generator's audit trigger is removed; ADR-019 made it wrong four releases ago. |
| Grants to the serving role | **DB** (emitted, role-absence tolerant) | — | **Not diffed** — see §G.3. |
| `Validators` (custom) | — | **runtime** | Arbitrary Go; not expressible in DDL. |
| `VisibleOn`, `Placeholder`, `Icon`, `Width`, … | — | **presentation only** | |

**Unsupported, stated as such:** the three narrower scopes above; `deleted_at` (nothing emits or reads it, so the name is deliberately *not* reserved); per-field integer width (§F.4).

---

## E. Dynamic Link decision

### E.1 What Sprint 2 found

`FieldDef` carried one `LinkTarget string`, which a polymorphic reference by definition cannot use; `generator.columnDef` emitted only the value column, never the companion its own comment referred to. Sprint 2 reported the scenario BLOCKED and made the gap fail safe — the SDUI rendered a dynamic link as non-input display text rather than an identifier box that accepts any id for any entity.

### E.2 Storage conventions considered

| Option | Verdict |
|---|---|
| **A. `{field}` (uuid) + `{field}_type` (text)** | **Chosen.** Self-describing rows, indexable as `(type, id)`, no extra table. |
| **B. `{field}_id` + `{field}_type`** | Rejected. Identical in every respect that matters, but every other part of the framework maps a declared field name to a column of the same name — `systemColumnsAndScanner` builds its SELECT list that way — so it would require introducing a field-name→column-name indirection into the repository's column contract for no gain. |
| **C. Normalised type (smallint FK to an entity-type table)** | Rejected. Compact and rename-safe, but it needs a runtime-populated registry table that must stay in sync with the compiled registry — a second schema-derived data source, which is the exact drift class this sprint exists to remove. |
| **D. One composite/encoded column (`"entity:uuid"`)** | Rejected. Not indexable per component without expression indexes, requires string parsing in SQL, cannot be constrained. Worse than A on every axis. |
| **E. One nullable FK column per target + "exactly one non-null" CHECK** | Rejected as the default, noted as the one alternative that gives real referential integrity. Column count grows with the target set, adding a target becomes a schema change, and editing the metadata target list becomes destructive. |

### E.3 The implemented contract

```go
{Name: "attached_to", Type: def.FieldTypeDynamicLink,
 LinkTargets: []string{"iam_user", "platform_tenant"}}
```

- **Metadata** — `LinkTargets` names the permitted entities. `registry.BuildFrom` rejects an empty set, an unregistered name, a duplicate, and a `{field}_type` that collides with another field. A reference whose permitted targets are unknown cannot be validated against anything, and an unvalidatable reference is worse than an absent feature, so it is an error rather than a warning.
- **Compiler** — `CompiledDynamicLookup` keyed by the *same string stored in the type column*, carrying each target's table, label, route and display field.
- **Schema** — value column `uuid`, companion `{field}_type text`, a `CHECK` restricting the type to the declared set (sorted, so identical metadata yields an identical constraint), a `CHECK` that the pair is both-or-neither, and an index on `(type, id)` — which is what makes "find the rows pointing at this record" answerable at all, since there is no FK to follow.
- **Persistence** — the companion column is part of the repository's column contract: selected on read, written on create and update, filterable, and allowlisted. Both columns scan through pgx's typed UUID destination where applicable, so a read returns a UUID string rather than sixteen integers.
- **Runtime** — the submitted type is looked up in compiled metadata and **never** used to build SQL; the table name comes from the schema. The id is then checked for visibility under the caller's own RLS scope, exactly as a Link field is. An id with no type, a type with no id, an undeclared type and a cross-tenant target each return 422 naming the offending half.
- **SDUI** — a dependent pair: a type selector whose options each carry their own API route, `autoFill` copying the chosen route into a hidden field, and a searchable record picker whose source reads it. Until a type is chosen the picker has nothing to offer, which is correct — there is no record list before the kind of record is known.

### E.4 Compatibility

Entirely additive. `LinkTargets` is a new field; no existing definition declares a dynamic link, so no deployed schema changes. The one behavioural change is that a dynamic-link field with no `LinkTargets` is now a **compile error** rather than a silently unusable column — which is the intended effect, and which is what surfaced immediately in the Sprint 2 acceptance entity.

---

## F. Migration safety

### F.1 The workflow, and what is separated from what

Generating desired schema, comparing it with reality, and changing the database are three separate acts, and only the operator performs the third. **Nothing in this sprint applies anything.**

| Command | Needs a database | Writes |
|---|---|---|
| `awo schema sql [--output DIR]` | no | stdout, or files |
| `awo schema diff [--db URL]` | yes | nothing |
| `awo schema check [--db URL] [--allow-additive] [--accept …]` | yes | nothing (exit status) |
| `awo migrate generate --dir D --name N [--tables …]` | yes | one migration pair |
| `awo migrate up` | yes | **the database** (unchanged from before) |

`--tables` exists because a migration's order comes from the module that owns it: versions are `Priority*1000 + LocalStep`, so an `iam` change filed under `examples/expense`'s directory would be ordered by expense's priority and could run after the iam migrations it depends on.

### F.2 What a generated migration contains

Three classes, by construction:

- **Additive** — new table, column, index, constraint, policy, trigger. Emitted as executable SQL.
- **Needs review** — statements correct for an empty table that may fail on a populated one: `SET NOT NULL` where rows may be NULL, a `UNIQUE` where rows may already collide, a `CHECK` where rows may violate it, a `FOREIGN KEY` where rows may reference nothing. **Emitted commented out**, with the reason, for the operator to uncomment after checking the data.
- **Destructive** — drop or rewrite. **No SQL is generated at all**, only a comment naming each one. A migration that drops a column because metadata stopped mentioning a field is a data-loss mechanism, not a migration tool.

Adding a `NOT NULL` column with no default is reported separately and emits nothing: PostgreSQL rejects that statement against any non-empty table, and saying so is the difference between a migration that fails in review and one that fails in production.

`Down` reverses only what `Up` applied, in reverse order (indexes before the columns they cover). Since `Up` never removes or rewrites data, there is nothing a `Down` could fail to restore — that property, not the completeness of the reversal, is what makes it safe.

### F.3 Reconciling what exists

Every one of the 199 initial differences was classified. The four categories the brief asks for, with counts:

| Category | Count | Resolution |
|---|---|---|
| **Metadata under-described the real table** | ~140 | Metadata corrected: `Required`, `DefaultSQL`, `MaxLen`, `UniqueName`, `CheckName`, 30 `IndexDef`s, one `CheckDef`. Zero database changes. |
| **Generator naming differed from PostgreSQL's defaults** | 51 | Generator corrected to emit `_pkey` / `_fkey` / `_check`. Zero database changes. |
| **Real schema defects** | 17 | Migrations generated (§F.5). |
| **Intentional exceptions** | 3 + 3 tables | Registered with reasons (§F.4, below). |

**Infrastructure exceptions** — 18 tables exist by design with no `EntityDefinition`, each listed with its reason in `cmd/migrate/schema_parity_pg_test.go` and `cmd/awo/cmds_dbschema.go`: `schema_migrations`, `awo_naming_series`, `events_outbox`, `casbin_rule`, `custom_entity_records`, the five `platform_audit_*` tables plus its monthly partitions, `audit_sensitive_fields`, the three seeded `iam_role*`/`iam_permissions` catalogues, `platform_branch` and `platform_org_unit` (legacy org-hierarchy tables), `platform_notification`, `platform_setting_definition`, `platform_tenant_setting`. The list is explicit rather than a blanket suppression, so a **new** undeclared table shows up as a finding.

**External-schema exceptions** — three entities whose tables are hand-maintained and excluded from generation:

- `platform_setting` — genuinely tenant-isolated, but by a `(scope, scope_ref)` pair under two bespoke RLS policies that separate read visibility from write authority. The metadata contract has no vocabulary for that isolation model, so claiming authority over the table would mean generating something weaker than what is deployed.
- `platform_feature_flag`, `platform_module` — global catalogues with per-tenant state in separate tables. Both were declared tenant-scoped, which is what made their reads fail.

### F.4 Accepted differences

Three columns, in the register with reasons:

```
platform_custom_field.sort_order    FieldTypeInt → bigint; applied column is integer
platform_org_type.sort_order        FieldTypeInt → bigint; applied column is integer
platform_organization.depth         FieldTypeInt → bigint; applied column is integer
```

Widening `integer` → `bigint` cannot lose data, but it rewrites the table under an `ACCESS EXCLUSIVE` lock. All three are small ordinals (a display sort order, a tree depth) for which `integer` is genuinely adequate and `bigint` is genuinely the right default for a fresh table. Three table rewrites to change nothing observable is the worse trade, so the difference is carried. The metadata contract cannot say "32 bits is enough" today — see §K.

### F.5 Migrations generated this sprint

Produced by `awo migrate generate`, reviewed, and applied in the parity tests:

| File | Contents |
|---|---|
| `migration/bootstrap/003_trigram_extension` | `pg_trgm`, moved to the bootstrap tier (hand-written: a generator cannot know an ordering constraint). |
| `platform/iam/migrations/012_add_missing_indexes_and_session_metadata` | `iam_session.metadata` column (a declared field with no column — every read of the entity failed), 2 trigram indexes, 4 missing FK/tenant indexes. |
| `platform/organization/migrations/002_add_updated_at_triggers_and_name_index` | 3 missing `trg_set_updated_at` triggers, 1 trigram index. |
| `platform/metadata/migrations/002_add_updated_at_trigger` | 1 missing trigger. |
| `platform/flags/migrations/002_add_updated_at_trigger` | 1 missing trigger. |
| `platform/registry/migrations/002_add_updated_at_trigger` | 1 missing trigger. |
| `examples/expense/migrations/002_add_description_trigram_index` | 1 trigram index for the `?q=` search Sprint 2 added. |

No already-applied migration was edited. Every new file takes the next free local step, because an applied version's meaning must never change.

---

## G. Schema parity evidence

```
$ go test ./cmd/migrate/ -run TestSchemaParity -count=1 -v

--- PASS: TestSchemaParity_FreshDatabase_PG (1.68s)
      metadata describes 14 table(s); the migrated database has 32
      schema parity verified across 14 entity tables; 3 accepted difference(s)

--- PASS: TestSchemaParity_ExistingDatabaseUpgrade_PG (1.07s)
      stage 1: database at version 40001 (an installation predating the newest migrations)
      upgrade path verified: an existing database reaches the same schema as a clean install

--- PASS: TestSchemaParity_NoUndeclaredEntityTables_PG (1.09s)
      every one of the 32 migrated tables is either a declared entity or a registered exception

--- PASS: TestSchemaParity_TenantScopedTablesAreRLSProtected_PG (1.07s)
      verified RLS enabled + forced + policied on 13 tenant-scoped entity tables

--- PASS: TestSchemaParity_GeneratedDDLAppliesToACleanDatabase_PG (0.58s)
      not created from generated DDL alone (foreign key into a hand-maintained table):
        platform_flag_tenant_override
      generated DDL for 13 entity tables applied cleanly and matched the metadata it came from
```

### G.1 What each proves

1. **Clean install.** The real `migration.BuildFS()` set applied to a fresh isolated database, introspected, and compared structurally with what metadata describes. Representation-only differences are normalised away before the comparison, so every reported line is real.
2. **Upgrade path.** The same set applied in two stages — to an intermediate version, then the rest — because a migration that creates a column on a new table and one that adds it to an existing table are different code paths, and only the second runs on an upgrade.
3. **No undeclared tables.** Every table is either a declared entity or a registered exception with a stated reason. A table nobody has decided about is how metadata and schema drift apart.
4. **Security, from metadata's side.** `cmd/migrate`'s pre-existing completeness test checks RLS from the *database's* side ("every table with a `tenant_id`"). Checking from metadata's closes the other direction: a tenant-scoped entity whose migration forgot `tenant_id` entirely would satisfy the database-side check vacuously.
5. **The generator against its own output.** Generated DDL applied to an empty database reproduces the schema it was generated from. Without this, "the generator is authoritative" could be true of a generator whose output does not even execute — which is precisely what the previous one's did.

### G.2 The 199 → 3 progression

| Stage | Differences |
|---|---|
| Baseline (generator vs applied schema) | 199 |
| After matching PostgreSQL's default constraint naming | 148 |
| After reconciling `Scope` / `NoCustomFields` (closing the 8 unreadable entities) | 107 |
| After the field-property reconciliation (`Required`, `DefaultSQL`, `MaxLen`, index/constraint names) | 33 |
| After fixing the expression normaliser (`= ANY (ARRAY[…])`, redundant parens) | 20 |
| After suppressing derived indexes already served by a declared composite | 18 |
| After generating the 17 missing-object migrations | **3** (all accepted) |

### G.3 What parity does not compare

**Grants.** The restricted serving role's privileges are provisioned by the operator, outside the migration set — no entity migration in this repository grants anything — so every existing table would report drift against a generated grant. Generated DDL still emits them so a clean install is correct; the differ stays quiet. A documented gap, not an oversight.

**Extra database indexes.** An operator adding an index to fix a slow query breaks nothing. Reporting it as drift would train everyone to ignore the drift report.

**Comments.** Off by default: documentation drift is not schema drift, and mixing them makes the destructive-change report harder to read.

---

## H. Changed files

### New packages and files

| File | Purpose |
|---|---|
| `dbschema/model.go` | The IR: `Schema`, `Table`, `Column`, `Unique`, `Check`, `ForeignKey`, `Index`, `RLS`, `Policy`, `Trigger`, `Grant`. Canonicalisation (`CanonicalType`, `CanonicalDefault`, `CanonicalExpr`), safe identifier/literal quoting, `UnsupportedError`. |
| `dbschema/build.go` | **The single mapping** from compiled metadata to schema objects. Framework column contract, tenant-scoped uniqueness, Select/numeric CHECKs, declared indexes and checks, RLS, triggers, grants, polymorphic storage, scope refusal, `CreateOrder`, `ExternalTables`. |
| `dbschema/sql.go` | Deterministic, idempotent DDL rendering, plus the incremental statements migration generation needs. |
| `dbschema/introspect.go` | Live PostgreSQL → the same IR, read from `pg_catalog` (not `information_schema`, which hides objects the role lacks privileges on and cannot express RLS, FORCE, policies, partial indexes or index methods). |
| `dbschema/diff.go` | `Compare` and the severity classification; `Diff.Summary`. |
| `dbschema/migrate.go` | `BuildMigration`: additive emitted, review commented, destructive refused; best-effort `Down`; `NextLocalStep`. |
| `dbschema/build_test.go`, `dbschema/diff_test.go` | 60 cases: every field type, constraints, indexes, RLS, determinism (25 iterations), canonicalisation in both directions, diff classification, migration generation, rendering. |
| `def/index.go` | `IndexDef`, `CheckDef`. |
| `cmd/awo/cmds_dbschema.go` | `schema sql`, `schema diff`, `schema check`, `migrate generate`. |
| `contrib/pgx/dbschema_querier.go` | pgx → `dbschema.Querier`, so `dbschema` needs no driver dependency. |
| `cmd/migrate/schema_parity_pg_test.go` | The five parity tests, the infrastructure-exception register and the accepted-difference register. |

### Production code changed

| File | Change |
|---|---|
| `generator/generator.go` | Rewritten as a file-layout adapter over `dbschema`. Its own type mapping, constraint naming, infrastructure SQL and audit-trigger stub are gone; the exported `TenantContextSQL`/`OrgContextSQL`/`OrgPathSQL` helpers that test fixtures install verbatim are kept. |
| `def/entity.go` | `Indexes`, `Checks`, `ExternalSchema` on `SystemDefinition`; `EntityIndexes()`, `EntityChecks()`, `HasExternalSchema()` on the interface. |
| `def/field.go` | `DefaultSQL`, `UniqueName`, `CheckName`, `LinkTargets`; `Unique`'s tenant-scoped semantics documented. |
| `def/types.go` | `FieldTypeDynamicLink`'s doc rewritten — it describes a working feature now, not two gaps. |
| `compiler/schema.go` | `Indexes`, `Checks`, `ExternalSchema`, `DynamicLookups`; `CompiledDynamicLookup` + `DynamicLinkTarget` and phase 2.6 that builds them. |
| `registry/registry.go` | Rejects framework-column collisions, undeclared/duplicate/unregistered DynamicLink targets, `LinkTargets` on a non-polymorphic field, and a colliding `{field}_type`. |
| `contrib/pgx/repo.go` | Column contract includes `{field}_type`; it is writable, allowlisted, and scanned as a typed UUID where applicable; dynamic-link reference check wired into `Create`, `Update`, `BulkCreate`. |
| `contrib/pgx/link_references.go` | `checkDynamicLinkReferences`: permitted target, tenant-scoped visibility, complete pair. |
| `contrib/pgx/sqlbuild/allowlist.go` | Allows the companion type column. |
| `api/handler/list_query.go` | Same, for the HTTP-side check. |
| `sdui/widget/node.go` | `DynamicTarget`, `Node.DynamicTargets`, `Node.TypeFieldName`, `NodeDynamicLink`. |
| `sdui/adapt/adapt.go` | Carries `CompiledDynamicLookup` into the generator schema. |
| `sdui/generator/generator.go` | Maps `dynamic_link` to the new node kind when targets are declared; keeps the fail-safe non-input rendering when they are not. |
| `sdui/amis/renderer.go` | `renderDynamicLink` — the dependent type-selector + record-picker pair. |
| `sdui/registry/builtin.go` | Registers the new node kind. |

### Entity definitions reconciled

`platform/tenant`, `platform/iam` (6 entities), `platform/organization` (3), `platform/metadata`, `platform/registry` (2), `platform/flags` (2), `platform/notifications`, `examples/expense` — `Required`, `DefaultSQL`, `MaxLen`, `UniqueName`, `CheckName`, 30 `IndexDef`s, 1 `CheckDef`, 3 `ExternalSchema`, 8 `NoCustomFields`, 3 `Scope` corrections, and 2 removed framework-column collisions. **Every one of these makes metadata describe the table that already exists. None changes a database.**

### Tests and migrations

7 migration pairs (§F.5); `generator/generator_test.go` replaced; `api/router/sdui_acceptance_pg_test.go` step 07 upgraded from BLOCKED to verified; `compiler/schema_test.go`, `sdui/adapt/adapt_test.go` updated.

**No files were reset, stashed or discarded. Nothing was committed or pushed.**

---

## I. Test evidence

```
$ gofmt -l .                     # excluding node_modules, web/dist
(no output)

$ go vet ./...
(no output, exit 0)

$ go build ./...
(no output, exit 0)

$ TEST_DATABASE_URL=… REDIS_URL=… go test ./... -count=1 -p 2
EXIT=0
72 packages ok
38 packages with no test files
0 FAIL
```

```
$ go test ./cmd/migrate/ -run TestSchemaParity -count=1     ok (5 tests, see §G)
$ go test ./dbschema/ -count=1                              ok (60 cases)
$ go test ./generator/ -count=1                             ok
$ go test ./api/router/ -run TestSDUIAcceptance_EndToEnd_PG ok (15 scenarios, 44 subtests)
$ go run ./cmd/awo schema check --db … --accept <register>
  entities inspected: 17
  schema matches entity metadata: no differences
```

**PostgreSQL version — stated plainly.** Everything above ran against **PostgreSQL 18.7 only**. `.github/workflows/ci.yml` already defines a `postgres: ["15", "16"]` matrix running `go test ./...`, so the new parity tests are picked up by it with no workflow change — but **CI has not executed**, because nothing in this working tree is committed. 15 and 16 are therefore **unverified**, exactly as `MVP_CAPABILITY_BASELINE.md` §6 already records. This report does not claim cross-version support.

The one area where a version difference is plausible is introspection: `dbschema/introspect.go` reads `pg_class.relforcerowsecurity`, `pg_policies.permissive`, `pg_get_expr`, `pg_get_indexdef`, `pg_get_constraintdef` and `format_type` — all present since PostgreSQL 9.5 or earlier — but the **rendering** of stored expressions has changed between major versions before, and `CanonicalExpr` is tuned against 18.7's output. If 15 or 16 renders a CHECK differently, the symptom is a warning-level false drift report, not a missed defect.

---

## J. Remaining risks

### J.1 Verified

- A clean installation and an upgraded installation reach the same schema, and both match metadata to within the three registered exceptions.
- Generated DDL executes and reproduces the metadata it came from, for the 13 of 14 generated tables whose dependencies lie inside the generated set.
- Every tenant-scoped entity's table has `tenant_id`, RLS enabled, RLS FORCEd, and a policy — checked from metadata's side, not only the database's.
- Every migrated table is a declared entity or a registered exception.
- Identical metadata produces byte-identical SQL (25 iterations).
- Unsupported metadata stops generation with an error naming what it could not express; nothing is silently omitted.
- Dynamic Link: declared targets only, tenant-scoped, pair-complete, round-trips through the API — each asserted against the database as the table owner.
- The 8 previously unreadable entities read; `platform_org_assignment` writes.

### J.2 Unverified

- **PostgreSQL 15 and 16** (§I). The largest single gap in this report.
- **Expression normalisation against other PostgreSQL versions.** Tuned against 18.7's expression rendering; a difference degrades to a false warning rather than a missed defect, but it is untested.
- **`awo migrate generate` against a populated database.** Every generated migration this sprint was produced against an empty reference database and applied to empty databases. The review/destructive classification is unit-tested, but no migration has been generated against a database with rows in it.
- **Introspection under a restricted role.** All introspection ran as the migration owner. Reading `pg_catalog` as `awo_app` is expected to work (the catalogs are world-readable) but was not exercised; `schema diff` is an operator tool, so this is a usability question rather than a security one.
- **Partial-index predicate equivalence.** Declared predicates are compared through `CanonicalExpr`; a semantically identical predicate written differently would report a warning.

### J.3 Deferred, with reasons

- **The three `integer`/`bigint` columns** (§F.4).
- **`ScopeOrganization`, `ScopeOrganizationTree`, `ScopeUser`.** No schema mapping: they need an isolation column (`def/scope.go` names it `organization_id`, the old generator emitted `org_id`) and a RESTRICTIVE policy that no part of the framework emits or enforces. Generation refuses rather than approximating. No registered entity uses them.
- **The three dead migration directories** (`migrations/`, `db/migrations/`, `platform/notifications/migrations/`) and 11 timestamp-named files inside registered directories that the filename contract silently skips. Harmless but misleading: they look authoritative and are not. Deleting them is a separate, reviewable change.
- **`platform_flag_tenant_override`'s foreign key into a hand-maintained table.** Generated DDL alone cannot stand it up. This is a property of the external-schema design, not a defect — but it means "the generated half" and "the whole schema" are not the same set.

### J.4 Known defects left open

None found and left unfixed within scope. Every defect this sprint surfaced is either fixed or in a register with a stated reason.

### J.5 Security properties, re-checked

- RLS remains enabled **and FORCEd** on every tenant-scoped entity table; FORCE is not optional in the generated DDL, because the migration role owns the tables and would otherwise bypass every policy.
- Tenant-scoped uniqueness now includes `tenant_id` by construction. The previous global form was both a multi-tenancy break and a cross-tenant existence oracle.
- Foreign-key checks are explicitly **not** treated as tenant checks anywhere; the runtime visibility check added in Sprint 2 covers Link and now DynamicLink.
- A polymorphic target type is never interpolated into SQL — it is a key into compiled metadata, and the table name comes from the schema.
- Schema introspection is reachable only from the CLI, never from an HTTP surface.
- Migration execution still requires the migration owner; normal serving still requires no superuser.
- No platform-admin shortcut was introduced; nothing in this sprint consults a role.

---

## K. Next recommendation — not started

**Document lifecycle (draft / submit / cancel)**, as specified in [`MVP_CAPABILITY_BASELINE.md`](MVP_CAPABILITY_BASELINE.md) §3.1. It is now unblocked in the way that matters: it adds a framework-owned `doc_status` column with a `CHECK` constraint and a database-level immutability backstop, and until this sprint there was no trustworthy way to add a framework-owned column — the generator's own output could not be applied. `dbschema.BuildTable` is now the one place that decision gets made, `awo migrate generate` produces the migration, and the parity tests fail if the column and the metadata ever disagree.

Two smaller items worth doing first or alongside, both found by this sprint:

1. **Commit and run CI.** The 15/16 matrix exists and covers the new tests; the only reason cross-version support is unverified is that nothing is committed. This is the cheapest open risk to close.
2. **A declarable integer width.** `FieldTypeInt` maps to `bigint`, which is right for a fresh table and wrong for three deployed ordinal columns. A `FieldDef` property — or deriving the width from a declared `Max` that fits in `int32` — would let metadata describe them instead of carrying them as exceptions. Small, additive, and it removes the only remaining entries from the accepted-difference register.

Explicitly **not** recommended next: deleting the dead migration directories. It is obviously correct and entirely cosmetic, and it would touch files nothing reads, in a sprint that should be about behaviour.

---

*Awaiting review and approval before starting the next sprint.*

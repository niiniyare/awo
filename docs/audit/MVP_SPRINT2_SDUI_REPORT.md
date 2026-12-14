# Awo — MVP Sprint 2 Report: SDUI Completeness

**Date:** 2026-12-14
**Scope:** Server-Driven UI completeness only. No document lifecycle, no generator-authoritative schema, no workflow redesign, no new UI framework.
**Baseline documents:** [`MVP_CAPABILITY_BASELINE.md`](MVP_CAPABILITY_BASELINE.md) §3.2, [`MVP_ACCEPTANCE_SCENARIO.md`](MVP_ACCEPTANCE_SCENARIO.md) §3.1–3.2, §3.5.
**Verification environment:** PostgreSQL 18.7 (aarch64), Redis 6379, RLS enforced under the non-superuser `awo_app` role. Synthetic data only; every suite creates and drops its own isolated schema.

---

## A. Executive summary

The SDUI *generator* was in better shape than the baseline suggested. The **contract underneath it was not**, and that is where the sprint's work went.

Four defects made "generated screens work" untrue in ways no renderer test could catch, because each lived on the server side of the schema the renderer emits:

1. **Link pickers did not search.** Every generated picker pointed at
   `…?q=${keywords}&tenant_id=${tenant_id}`. The list handler parsed neither
   parameter, so typing filtered nothing: the picker offered its first
   unfiltered page of twenty records and no more, forever. The AMIS side was
   equally inert — `"autoComplete": true`, where AMIS expects an API.
2. **A Link value was never checked against the caller's tenant.** The foreign
   key cannot do it: PostgreSQL evaluates FK checks with row-level security
   bypassed, by design. A tenant-A caller could `POST {"owner": "<tenant-B id>"}`
   and the row was accepted.
3. **`MaxLen` and `Select` option sets were enforced only by the generated
   DDL.** An over-length value returned HTTP 500 `internal_error`
   (SQLSTATE 22001); an invalid option returned HTTP 400 naming a constraint
   (`business_expense_category_check`). Neither named the field.
4. **An unknown filter or sort field reached PostgreSQL.** HTTP 500 to the
   client, `column "nosuchfield" does not exist` in the log.
   `sqlbuild.BuildWithAllowlist` existed and was unit-tested — and was called
   from nowhere.

All four are closed and verified end to end. Two further Sensitive-field leaks
found while verifying scenario 11 are also closed (§G).

**Completed:** generated forms, lists and detail views; Link and LinkList
selectors with real server-side search; metadata-driven server-side validation;
tenant-scoped validation of link references; consistent 4xx errors for bad
queries; a 15-step acceptance scenario, all passing.

**Not completed, reported rather than simulated:** `FieldTypeDynamicLink`. It is
blocked by two contract gaps this sprint is explicitly scoped out of changing
(§C.4). The generator renders it as non-input display text so the gap fails
safe, and a test pins that. *(Both gaps were closed by MVP Sprint 3 — see
[`MVP_SPRINT3_SCHEMA_REPORT.md`](MVP_SPRINT3_SCHEMA_REPORT.md) §E. This section
records the state at the end of Sprint 2.)*

---

## B. Capability matrix — before and after

Status was established by execution, not by reading code. The "before" column
records what the running system did on 2026-12-14 before any change.

| Capability | Before | After | Evidence |
|---|---|---|---|
| **Generated forms** | PARTIAL — rendered correctly; `MaxLen`/`Select` not validated server-side (500 / constraint-name 400) | **COMPLETE** | `TestSDUIAcceptance_EndToEnd_PG/04`, `/08`; `runtime/pipeline_declared_constraints_test.go` |
| **Generated lists** | COMPLETE — columns, pagination, sorting, responsive breakpoints, bulk + row actions | **COMPLETE** (unchanged; now also verified by execution) | `TestSDUIAcceptance_EndToEnd_PG/01`, `/02`; `sdui/engine/testdata/invoice_list.golden.json` |
| **Detail views** | COMPLETE | **COMPLETE** | `TestSDUIAcceptance_EndToEnd_PG/03` |
| **Link selectors** | **BROKEN** — rendered as a select, but `?q=` was ignored by the API and `autoComplete` was a boolean; the picker could only ever offer its first page | **COMPLETE** | `TestSDUIAcceptance_EndToEnd_PG/06` (incl. `the_declared_search_url_executes_and_filters`); `sdui/amis/link_picker_test.go` |
| **LinkList selectors** | PARTIAL — a remote multi-select with the same dead search | **COMPLETE** | `/06/a_LinkList_field_is_a_remote_multi_select_not_free_text`; `TestLinkReferences_PG_LinkListIsCheckedElementByElement` |
| **Dynamic links** | MISSING — no registered entity uses one; no metadata for permitted targets; DDL emits no type column | **At the end of Sprint 2: MISSING / BLOCKED** (fails safe: non-input display, not an editable id box). **COMPLETE after Sprint 3**, which closed both contract gaps. | `TestSDUIAcceptance_EndToEnd_PG/07`; `def.FieldTypeDynamicLink` doc comment; [`MVP_SPRINT3_SCHEMA_REPORT.md`](MVP_SPRINT3_SCHEMA_REPORT.md) §E |
| **Validation** | PARTIAL — `Required`, `ReadOnly`, `Immutable` and custom validators enforced; `MaxLen`, `Select` options and `Min`/`Max` were not | **COMPLETE** for the declarative constraints the metadata expresses | `/08` (4 cases); `runtime/pipeline_declared_constraints_test.go` (24 cases) |
| **Search and filtering** | PARTIAL — `filter[f][op]` worked; `?q=` silently ignored; unknown field → 500 | **COMPLETE** | `/02` (7 cases); `api/handler/list_query_test.go` (16 cases) |
| **Responsive layout** | COMPLETE — `footable`, per-column `breakpoint: xs`, `columnsTogglable`, semantic `ColSpan`/`Width` | **COMPLETE** (unchanged) | `sdui/layout/layout_test.go`; golden schemas; `sdui/amis/ux_test.go` |
| **Field permissions** | COMPLETE server-side; UI agreement partly unverified | **COMPLETE**, both halves pinned | `/09` ReadOnly, `/10` Immutable, `/11` Sensitive, `/12` Hidden |
| **Tenant scope of link selection** | **BROKEN** — FK bypasses RLS; a cross-tenant reference was accepted | **COMPLETE** | `/06/a_cross_tenant_link_value_is_refused_server_side`; `contrib/pgx/link_reference_scope_test.go` (6 tests) |

Nothing is marked COMPLETE on the strength of a component existing. Each row
names a test that drives the real router against real PostgreSQL and asserts
either a database row or an executed HTTP response.

---

## C. Architecture — the actual flow, and what changed

### C.1 Metadata → rendering → API

```
EntityDefinition (def.FieldDef: Type, Searchable, Sensitive, ReadOnly, …)
  │
  ▼  registry.BuildFrom → compiler.Compile
CompiledSchema / EntitySchema
  │   ├── SensitiveFields, ReadOnlyFields, ImmutableFields, RequiredFields
  │   ├── DisplayField        ← NEW: the field that names a record to a human
  │   ├── SearchFields        ← NEW: the ordered columns `?q=` matches
  │   └── FieldLookups[field] = CompiledLookup{SearchURL, SearchParam, LabelField, …}
  │
  ├──────────────► api/handler  (the data path)
  │                 List: ?q= → searchFilter over SearchFields
  │                       filter[f][op] + orderBy → validated against real columns
  │                 recordToResponse: strips SensitiveFields
  │
  └──────────────► sdui/adapt.FromCompiled
                     → generator.EntitySchema (DataSource{URL, SearchParam, LabelField})
                     → sdui/generator → widget.Node tree (renderer-independent)
                     → sdui/validation (hard gate) → sdui/layout
                     → sdui/amis.Render → AMIS JSON
                          select + searchable + source + autoComplete{url: …?q=$term}
```

The generated page is **only a schema**. Every data URL it declares resolves to
`/api/v1/{module}/{resource}` — the same routes, behind the same
`TenantResolver → RequireAuth → RequireTenantMatch → RateLimit` chain and the
same per-method `authz.RequirePermission`, that any API client uses. Step 01 and
03 of the acceptance suite assert this structurally (every declared URL starts
`/api/v1/` and none points back at `/api/v1/ui/`), and steps 02 and 06 then
*execute* those URLs.

### C.2 Contract changes

Three additions, no removals. Nothing frozen was changed.

| Contract | Change | Why |
|---|---|---|
| `compiler.EntitySchema` | **+`SearchFields []string`**, **+`DisplayField string`** | `SearchableFields` was compiled and consumed by nothing. `SearchFields` is the metadata-derived, declaration-ordered set `?q=` matches: text-typed, non-Sensitive, either `Searchable` or the display field. Sensitive is excluded because a substring search over a withheld value reads it one character at a time. |
| `compiler.CompiledLookup` | `SearchURL` is now the target's bare list route; **+`SearchParam string`** | The old value was `RoutePrefix + "?q=${keywords}&tenant_id=${tenant_id}"` — a dead search parameter plus a client-supplied tenant parameter, which is the exact shape Sprint 1 closed elsewhere. `SearchParam` is `"q"` only when the target entity can actually serve a search; empty otherwise, so no picker points at a 400. |
| `compiler.SearchQueryParam` | **new constant `"q"`** | One name for the contract, shared by the compiler, the HTTP handler and the SDUI adapter. |
| `audit.AuditRecord` | **+`SensitiveFields []string`** | See §G.1. |
| `widget.DataSource.SearchParam` | existed, was never populated | Now carries the lookup's search parameter to the renderer. |

The public API surface gains one query parameter: `GET {route}?q=<term>`. It is
additive — every existing `filter[…]` query behaves identically, and `?q=` can be
combined with filters (they AND).

### C.3 Where each check lives, and why

Two deliberate pairs of checks, each with the structural half in the layer that
cannot be bypassed and the message half in the layer that owns the HTTP contract:

- **Filter/sort fields.** `api/handler/list_query.go` validates first and
  answers 400 naming the field. `contrib/pgx` now calls
  `sqlbuild.BuildWithAllowlist` on every WHERE clause it builds
  (`Query`, `Exists`, `Count`, `Aggregate`, `BulkUpdate`) so the guarantee holds
  for action handlers, batch paths and any future transport.
- **Link references.** `contrib/pgx/link_references.go` checks inside the
  write's own transaction, under the request's own tenant GUC, so the visibility
  test is literally the RLS predicate a read of the target entity would apply.
  It needs no optional component wired: a check that only runs when some
  resolver was passed in is a check you cannot rely on.

Declarative validation (`MaxLen`, options, `Min`/`Max`) lives in
`runtime.validateDeclaredConstraints`, beside the existing `rejectReadOnlyWrites`
and immutability checks — so it covers generated CRUD, custom actions and batch
import, and reads the same metadata the DDL was generated from. The database
constraints stay in place as the backstop.

### C.4 DynamicLink — the missing contract, stated precisely

Two gaps, both outside this sprint's scope:

1. **No permitted-target metadata.** `def.FieldDef` carries a single
   `LinkTarget string`, which a polymorphic reference by definition cannot use.
   There is nothing to validate a submitted target against and nothing to build
   a picker from. `compiler.Compile` phase 2.5 therefore builds no
   `CompiledLookup` for the type.
2. **No type column.** `generator.columnDef` emits only the value column (a bare
   `uuid`); the companion `{name}_type` column its own comment refers to is
   never generated. The storage layer cannot say which entity a stored id
   belongs to.

Closing it needs: a target-set field on `FieldDef`, a second generated column,
compiler lookup support keyed on the stored type, and tenant-scoped target
validation alongside the Link check. The second item is migration generation,
which §6 of the sprint brief excludes. **Recommendation: fold it into the
generator-authoritative schema phase**, where a new framework-owned column is
already the subject. *(Done — that is exactly what MVP Sprint 3 did.)*

Meanwhile the gap fails safe — `fieldTypeToNodeKind` maps `dynamic_link` to
`NodeStaticText`, so no input is rendered and no value is submitted — and
`TestSDUIAcceptance_EndToEnd_PG/07` asserts it is not an `input-text` and
declares no option source.

---

## D. Changed files

### Production code

| File | Change |
|---|---|
| `compiler/schema.go` | Added `EntitySchema.SearchFields` and `DisplayField` with `deriveSearchFields`/`deriveDisplayField`; `buildLookup` now emits the bare list route plus `SearchParam`, and takes its label from `DisplayField`. Added `SearchQueryParam`. **Also fixed a latent non-determinism**: the label-field fallback iterated the `SearchableFields` *map*, so any entity with two or more searchable fields got a different picker label — and a different SDUI cache fingerprint — between runs. |
| `api/handler/list_query.go` *(new)* | The read-side query contract: `queryableFields`, `validateQueryFields` (tree-walking, reports every offender at once, exempts custom-field predicates), `searchFilter`, `searchTerm`, `searchUnsupportedError`. |
| `api/handler/crud.go` | `List` validates filter and sort fields before building SQL and applies `?q=`; `?q=` on an entity with no search fields is a 400 naming the parameter rather than a silently ignored argument. |
| `runtime/pipeline.go` | `validateDeclaredConstraints` — `MaxLen` (rune-counted, text types only), `Select`/`MultiSelect` option sets, numeric `Min`/`Max` — called from `validateFields`, so every write path is covered. `RunAuditRecord` now passes the compiled schema's Sensitive set to the audit writer. |
| `contrib/pgx/repo.go` | WHERE clauses built with `BuildWithAllowlist` against an allowlist cached on the repository; `checkWritableField` returns a typed `*runtime.ValidationError` naming the field (was a bare error → HTTP 500); `Create`, `Update` and `BulkCreate` call the link-reference check. |
| `contrib/pgx/link_references.go` *(new)* | Tenant-scoped validation of Link/LinkList values on write, inside the write's own transaction. |
| `sdui/adapt/adapt.go` | Carries `CompiledLookup.SearchParam` into `widget.DataSource`. |
| `sdui/amis/renderer.go` | `applyRemoteSearch` emits `autoComplete` as a real API (`…?q=$term`) for Link and LinkList pickers; removed the inert `"autoComplete": true`. |
| `sdui/generator/generator.go` | A `NodeStaticText` field with no content now binds to its own value, so a `dynamic_link` shows what is stored instead of an empty labelled slot. |
| `audit/record.go`, `audit/sanitizer.go`, `audit/transactional_writer.go` | `AuditRecord.SensitiveFields` + `Sanitizer.StripWith`, so audit redaction uses the compiled schema rather than only the process-global `def` registry (§G.1). |
| `def/types.go` | `FieldTypeDynamicLink` documents both contract gaps and the fail-safe rendering. |
| `web/dist/index.html` | `adaptResponse` emits `options` alongside `items`, so one list endpoint serves both the crud table (`itemsKey`) and a picker's option source. |

### Tests

| File | Change |
|---|---|
| `api/router/sdui_acceptance_pg_test.go` *(new)* | The 15-step acceptance scenario on one entity covering the full field-type surface. |
| `api/handler/list_query_test.go` *(new)* | 16 cases: allowlist, nested-tree validation, search construction, Sensitive exclusion, determinism. |
| `runtime/pipeline_declared_constraints_test.go` *(new)* | 24 cases across MaxLen, options, numeric bounds, absent/nil handling. |
| `contrib/pgx/link_reference_scope_test.go` *(new)* | 6 real-PostgreSQL tests under `awo_app`: same-tenant accepted, cross-tenant refused on create and update, LinkList element-by-element, dangling and malformed ids, null/absent permitted. |
| `sdui/amis/link_picker_test.go` *(new)* | 5 cases pinning the AMIS picker contract, including that no search API is emitted for a target that cannot serve one. |
| `compiler/schema_test.go` | Replaced the three `buildLookup` label tests with `deriveDisplayField` tests (the heuristic moved), plus a 50-iteration determinism test, a Sensitive-skip test, a `deriveSearchFields` test and a search-contract test. |
| `sdui/adapt/adapt_test.go` | Two tests that the search contract reaches the widget tree, and that it is omitted when the lookup has none. |
| `api/router/tenant_identity_pg_test.go` | Harness: added `tokenNP` (authenticated, same tenant, no grant) so authorization can be tested without re-testing the tenant boundary; wired the real `AuditQueryer` and an opt-in real `LinkResolver`. |
| `api/router/expense_demo_pg_test.go` | Fixed two harness defects that were masking real behaviour (§E). |
| `examples/expense/expense_pg_test.go` | `GRANT SELECT ON iam_user TO awo_app` — the serving role must be able to read a link target to validate a reference against it. |
| `web/form-navigation.test.cjs` | Updated the two `adaptResponse` shape assertions. |

### Documentation

`docs/audit/MVP_CAPABILITY_BASELINE.md` (§3.2 closed, rows 9 and 17 revised),
`docs/audit/MVP_ACCEPTANCE_SCENARIO.md` (steps 8 and 10 closed; §3.1, §3.2, §3.5
closed), this report.

**No files were reset, stashed or discarded. Nothing was committed or pushed.**

---

## E. Acceptance evidence

All fifteen steps run as one named scenario,
`TestSDUIAcceptance_EndToEnd_PG` in `api/router/sdui_acceptance_pg_test.go`, on
`business_sduicheck` — an entity with data, currency, select, long-text, Link
(→ `iam_user`), LinkList, DynamicLink, and one field per protection flag — against
the real `platform_tenant`, `iam_user` and `platform_audit_log` migrations.

| # | Scenario | Result | Test | API behaviour | Database verification |
|---|---|---|---|---|---|
| 1 | Open the generated entity list | **PASS** | `/01_generated_list_opens_and_binds_to_the_real_api` | 200; schema declares `pagination` and a data endpoint under `/api/v1/business/sduichecks`; no `secret_token`, no `internal_note` | — |
| 2 | Search and filter | **PASS** | `/02_search_and_filter_through_the_real_api` (7 subtests) | `?q=Alpha` → only the matching row; `?q=NoSuchTitle` → `[]`; `filter[category][eq]=meals` narrows; `?filter[nosuchfield][eq]=x` → **400** naming the field (was 500); `?orderBy=nosuchfield` → **400**; `?orderBy=title&page_size=1` → one row + `"page_size":1` | rows read back via `dataIDs` |
| 3 | Open a record detail view | **PASS** | `/03_generated_detail_view` | 200; no Sensitive or Hidden field; every declared URL under `/api/v1/`, none under `/api/v1/ui/` | — |
| 4 | Create through a generated form | **PASS** | `/04_create_through_the_generated_form_endpoint` | the form's own declared save endpoint is the entity route; `POST` → 201 | `tenant_id` read as table owner equals the **session's** tenant, not the payload's |
| 5 | Update an existing record | **PASS** | `/05_update_through_the_generated_edit_endpoint` | `PATCH` → 200 | `title` column read back as owner |
| 6 | Select through a Link field | **PASS** | `/06_link_field_picker_searches_the_real_tenant_scoped_api` (6 subtests) | control is `select` + `searchable` + `autoComplete{url: /api/v1/iam/users?q=$term}`; the **declared URL is then executed** with `$term`→`Alice` and returns Alice but not Zoe; `$term`→`Bob` returns nothing; `password_hash` absent; a cross-tenant `owner` → refused; `owner_label` resolves to "Alice Searchable" | cross-tenant create wrote no row; audit count unchanged |
| 7 | Dynamic Link | **BLOCKED at the time of this report; CLOSED by Sprint 3** | `/07_dynamic_link_resolves_and_validates_its_target` (rewritten) | at the time: rendered `tpl` (non-input), not `input-text`, with no option source. Now: a type selector over the declared targets plus a dependent record picker; undeclared, half-set and cross-tenant targets each refused with 422 | the id/type pair read back as the table owner |
| 8 | Submit invalid data | **PASS** | `/08_server_side_validation_is_authoritative` (5 subtests) | missing Required → **422** naming `title`; invalid Select → **422** naming `category` (was 400 naming a constraint); over-length → **422** naming `title` (was 500 `internal_error`); below `Min` → **422** naming `amount`; form also carries `required` and `maxLength` client-side | row count unchanged before/after each |
| 9 | Modify a ReadOnly field | **PASS** | `/09_readonly_field_cannot_be_written` | `PATCH {"server_state":…}` → 422 naming the field; form control is `disabled` | `server_state` column still NULL |
| 10 | Modify an Immutable field | **PASS** | `/10_immutable_field_is_frozen_after_creation` | `PATCH {"external_ref":…}` → 422 naming the field | `external_ref` still `EXT-1` |
| 11 | Sensitive not exposed | **PASS** | `/11_sensitive_field_never_leaves_the_server` | the value is absent from all six surfaces: list, detail, search, generated list/create/detail schemas | the value **is** in the row (read as owner) — proving absence is redaction, not absence of data |
| 12 | Hidden semantics | **PASS** | `/12_hidden_is_presentation_only_and_documented_as_such` | absent from generated UI; **present** in the API response, as `def/field.go` documents | value written and read back |
| 13 | Cross-tenant with a real session | **PASS** | `/13_cross_tenant_access_is_refused_everywhere` (5 subtests) | entity API → 403; generated screens → 403; link-picker search → 403; own-tenant reads exclude tenant B's row | tenant B's `title` unchanged, read as owner |
| 14 | Unauthorized users | **PASS** | `/14_an_unauthorized_viewer_reaches_nothing` | all six operations → 403 for an authenticated same-tenant viewer with no grant; 4 surfaces → 401 unauthenticated | the record survives every refused mutation |
| 15 | Writes produce audit records | **PASS** | `/15_writes_are_audited` | `/history` lists `create` and `update`; the Sensitive value is **not** in the history response | `platform_audit_log` counted directly as owner: exactly 1 `create`, ≥1 `update` |

**Score at the time of this report: 14 PASS, 1 BLOCKED (DynamicLink), 0 FAIL.**
**Score after MVP Sprint 3: 15 PASS, 0 BLOCKED, 0 FAIL** — Sprint 3 closed both contract gaps (`def.FieldDef.LinkTargets` and the generated `{field}_type` column) and rewrote step 07 to verify the feature instead of documenting its absence. See [`MVP_SPRINT3_SCHEMA_REPORT.md`](MVP_SPRINT3_SCHEMA_REPORT.md) §E.

### Pre-existing failures found and resolved

`TestMVPDemo_Expense_SDUI_PG` was **failing on `main`** before this sprint — 4 of
11 subtests. Two were production defects (now fixed, §A.3 and the
non-writable-field 500); two were harness defects that made the suite's evidence
unreliable:

- `row()` scanned `uuid` columns into an `any`, giving pgx's native `[16]byte`
  (`"[34 8 117 …]"`), which compares equal to no UUID string any assertion would
  write. Fixed with `::text`.
- `AuditQueryer` was never wired, so the router substituted `audit.NoopQueryer`
  and every `/history` response was `{"data":[]}`. The write side was real all
  along; step 11 was asserting against a stub.

All 11 now pass.

---

## F. Test results

```
$ gofmt -l .          # (excluding node_modules, web/dist)
(no output)

$ go vet ./...
(no output, exit 0)

$ go build ./...
(no output, exit 0)

$ TEST_DATABASE_URL=… REDIS_URL=… go test ./... -count=1 -p 2
EXIT=0
71 packages ok
38 packages with no test files
0 FAIL
```

```
$ go test ./api/router/ -run TestSDUIAcceptance_EndToEnd_PG -count=1 -v
--- PASS: TestSDUIAcceptance_EndToEnd_PG (0.59s)
    … 38 subtests, all PASS
ok      awo.so/awo/api/router

$ go test ./api/router/ -run TestMVPDemo_Expense_SDUI_PG -count=1 -v
--- PASS: TestMVPDemo_Expense_SDUI_PG (0.62s)
    … 11 subtests, all PASS

$ go test ./contrib/pgx/ -run TestLinkReferences -count=1
ok      awo.so/awo/contrib/pgx  1.257s

$ node web/form-navigation.test.cjs
22/22 passed
```

**Environment note.** PostgreSQL and Redis were not running at the start of the
session and were started (`pg_ctl start`, `redis-server`). No configuration was
changed, no test was skipped, and no test environment was altered to make a test
pass. The one test-fixture change that was required —
`GRANT SELECT ON iam_user TO awo_app` in `examples/expense/expense_pg_test.go` —
grants the serving role a privilege it genuinely needs to validate a link
reference, and which any entity reachable as a link target already has (it has a
generated read route).

---

## G. Remaining risks

### G.1 Resolved in passing, worth recording

**The audit sanitizer's primary source is the process-global `def` registry.**
`Sanitizer.sensitiveFields` calls `def.Lookup(entityName)`, populated by
`def.Register` from module `init()`. Any schema compiled from an explicit
definition list — `registry.BuildFrom` without a matching `def.Register` — is
absent from that registry, and its Sensitive values were written to
`platform_audit_log` **in the clear**. Found by scenario 11, which asserted the
value was absent from `/history` and found it there.

Fixed by passing the compiled schema's `SensitiveFields` on the `AuditRecord`
(the same source the API response path strips from), so the two cannot disagree.
Production entities register via `init()` and were therefore redacted correctly,
so this was latent rather than live — but it was a second definition of
"sensitive", and now there is one.

### G.2 Verified

- `?q=` searches only metadata-declared, non-Sensitive text columns, in
  declaration order. Field names never come from the request.
- Every link reference on create, update and bulk-create is validated under the
  request's own tenant GUC, inside the write's transaction, for Link and for
  every LinkList element.
- Filter and sort fields are checked twice: a 400 at the handler, an allowlist in
  the repository.
- Generated screens declare no data path outside `/api/v1/`, and none pointing
  back at the SDUI endpoint.
- Sensitive is absent from list, detail, search, all three generated schemas,
  and audit history; the value is in the row, so this is redaction.
- `Hidden` remains presentation-only, in both directions, by test.

### G.3 Unverified or assumed

- **AMIS client behaviour.** The emitted `autoComplete`/`source`/`labelField`
  shape is asserted against the schema, and the URL it declares is executed
  server-side with `$term` substituted by hand. What is **not** verified is that
  amis@6.7.0 itself performs that substitution and renders the returned options
  — there is no browser-level test in this repository. The response envelope was
  widened (`options` alongside `items`) specifically to remove the one
  shape-mismatch risk, but this remains the weakest link in the chain.
  **A browser or headless UI test is the right next verification step.**
- **`?q=` performance at scale.** The search is `ILIKE '%term%'` OR-ed across the
  entity's search fields. The DDL generator creates GIN trigram indexes for
  `Searchable` `Data`/`SmallText` fields, which those predicates can use — but a
  field that is in `SearchFields` only because it is the display field (not
  marked `Searchable`) has no trigram index and will sequential-scan. Not
  measured; no entity in this repository is large enough for it to show.
- **One extra round trip per link field per write.** The reference check is a
  `SELECT id … WHERE id = ANY($1)` inside the existing transaction. Correct and
  cheap, but it is a new query on the write path; not benchmarked.
- **Serving-role privileges.** Validating a link reference requires `SELECT` on
  the target table. If a deployment has granted `SELECT` on an entity's table but
  not on a table it links to, writes naming that link will now fail with a
  permission error rather than silently accepting a cross-tenant id. That is the
  correct direction, but it is a deployment-visible behaviour change.
- **`LinkList` storage round-trip.** `contrib/pgx/repo.go` notes that
  `FieldTypeLinkList` has no typed scan destination (unlike `FieldTypeLink`).
  Writing and validating a `uuid[]` is covered by the new tests; reading one back
  into a typed `[]uuid.UUID` is not, and no registered entity uses the type.
- **Everything the baseline already lists as a gap** is untouched: document
  lifecycle, generator-authoritative schema, reports, workspaces, the P1-5 /
  P2-9 / PgBouncer / PostgreSQL-15-16 risks in §6 of the baseline.

### G.4 Known defects left open

None found and left unfixed within scope. The one capability that does not work
— `FieldTypeDynamicLink` — is blocked on a contract change this sprint is scoped
out of making, is documented in code, and is pinned by a test asserting it fails
safe.

---

## H. Next recommendation — not started

**Document lifecycle (draft / submit / cancel)**, as specified in
[`MVP_CAPABILITY_BASELINE.md`](MVP_CAPABILITY_BASELINE.md) §3.1. It is the largest
remaining product gap and the one that makes "ERP framework" an accurate
description.

Two adjustments to its stated plan, based on what this sprint found:

1. **Sequence it after generator-authoritative schema, not before.** Lifecycle
   adds a framework-owned `doc_status` column with a `CHECK` constraint. This
   sprint found that the *last* two places where metadata and DDL were the only
   enforcement — `MaxLen` and `Select` options — produced 500s and
   constraint-name errors because nothing in the application layer read the same
   metadata. Adding another metadata-plus-DDL pair before the generator is
   authoritative repeats that. The baseline already says this; it is worth
   restating.
2. **Fold `DynamicLink`'s `{name}_type` column into that same phase.** It is the
   same shape of work — a second generated column the generator does not
   currently emit — and doing both at once means the generator contract is
   revisited once rather than twice.

The SDUI half of lifecycle is already in place: `buildFieldNode` honours a
view-level read-only flag, and the acceptance harness can assert a read-only
generated form the moment `doc_status` exists.

---

*Awaiting review and approval before starting the next sprint.*

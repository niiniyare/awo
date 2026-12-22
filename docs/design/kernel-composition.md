# Awo kernel: entity extension architecture (K0 to K3)

This prompt is self-contained and replaces earlier instructions and plans. docs/design/platform-composition.md is NOT the design (it holds an old review request). docs/pipeline-arch.md is not the design either. Base commit: 8873eab, branch modules.

Follow .claude/skills/awo-engineering-discipline/SKILL.md. Where it or an existing ADR conflicts with a decision below, the decision below wins and you record the change in a new ADR. Report any other conflict to me.

## Authorisation
- K0 is approved. Implement it now, commit per slice, do not push, then stop and report.
- K1 to K3 are not approved. After K0, revise the K1 plan against this prompt and wait.

## Goal
A business entity declares its meaning: profile, fields, field roles, actions. Other modules join its actions without the entity naming them, and the kernel imports no platform or business module.

| Kind | Runs | May do |
|---|---|---|
| Control | before any business write | read; pass, warn, refuse or require approval |
| Contribution | same transaction | write its own tables through a typed port |
| Consumer | after commit | react, with its own retries |

Keep it simple: modular monolith, compiled Go declarations, one database transaction per action. No dependency-graph planner, named facts, reserve/compensate, operation journal, runtime plugins or new process language. No new package without justifying it.

## Design
Profiles (closed set, one per entity, no inheritance):
| Profile | Lifecycle | Audit |
|---|---|---|
| Document | draft, pending approval, submitted, cancelled; editable only as draft | mandatory |
| Transaction | posted, reversed; never edited or deleted | mandatory |
| Master | active, archived | mandatory |
| Configuration | draft, active, archived | mandatory |
| Reference | active, archived; system or admin only | mandatory |
| Operational | owner-defined | opt-in |
| Internal | none; no API or UI unless declared | none |

"Unprofiled" is a migration state, not Internal: audit mandatory, API, UI and behaviour unchanged, listed in the compiler report.

Capabilities: a module declares a name, a disposition per profile (mandatory, default, opt-in, forbidden; all seven or the build fails), and its controls, contributions, consumers and facets. An entity may opt in or out with a reason; it cannot remove a mandatory one. Mandatory business work such as ledger posting is declared on the entity's own action.

Availability (is it compiled in), enablement (is it on here) and authorisation (may this user) are separate. Flags and settings can only narrow optional behaviour.

## Invariants
- Tenant isolation, authorisation, audit, approval and the row version check cannot be disabled in production by a flag, setting, module option or subscription order.
- Controls and authorisation fail closed.
- New tables have tenant_id and forced RLS. Schema changes are new migrations.
- EntityDefinition, def.ActionRuntime, def.Actor and audit.AuditWriter are frozen contracts. Extend through optional interfaces and new struct fields. If a frozen contract must change, stop and ask. The one approved change is removing the audit enable switches.
- Extend def.ActionDef; keep every existing field, including ConfirmMessage, Icon, Hidden and WorkflowEvent.

## Working rules
- Verify each file and line reference below before editing. Line numbers may have moved.
- Test first for every security or correctness fix: show it failing, then passing.
- Every commit builds and passes. Never two executors owning a live path.
- Tests use awo_test only, never DATABASE_URL. RLS tests run as a role without superuser or BYPASSRLS.
- Run: gofmt -l . ; go vet ./... ; go build ./... ; go test -p 1 -parallel 1 -count=1 ./... ; git diff --check. go mod tidy must leave go.mod and go.sum unchanged.
- Skipped tests are not passes; name them. CI runs PostgreSQL 15 and 16 and -race. You cannot push, so report those as not run.

## K0: correctness (approved)

K0-0 Preserve. Commit my four uncommitted files on archive/operation-pipeline (from modules). Create kernel/composition from modules without them. Save this prompt as docs/design/kernel-composition.md and commit it.

K0-1 Decisions. Add an ADR (next free number) that supersedes ADR-017 and ADR-023 and amends the audit.EntityAuditConfig contract: every audit failure rolls back the mutation; only the profile may excuse audit. It also supersedes ADR-009, to be implemented in K1: idempotency keys live in PostgreSQL, claimed inside the mutation transaction, with a request hash, kept 24 hours, same X-Idempotency-Key header. Update the register index.

K0-2 Retire platform/operation and examples/orderdemo, their migration registrations (cmd/awo/migrate.go, cmd/migrate/main.go) and the schema parity entry. You confirmed the migration was never applied, so no drop migration. Keep contrib/pgx/transactor.go and fix its comment. Mark docs/pipeline-arch.md as not adopted.

K0-3 Test harness. testutil/db must fail if the role is superuser or BYPASSRLS. Test that AWO_DEV_INSECURE_NO_AUTH is refused outside development and that audit stays on when it is used. Keep the flag.

K0-4 Audit always on. Remove the database flag and both loaders, DisableAudit, EntityAuditConfig.Enabled and FailurePolicySilentSuppress; keep category and sensitive-field configuration. Check every writer to platform_audit_log, including platform/audit/service.go. Prove that a failed audit write rolls back an ordinary change, and that password and token hashes never appear in audit data, iam_session included.

K0-5 Row version. Column row_version BIGINT NOT NULL DEFAULT 1 on every entity table: framework, module, generated and custom storage. Do not call it version: platform/registry has a business field with that name. row_version is framework-managed and clients cannot set it. Read and lock the row inside the transaction. Update, delete and record actions from the API require the expected value, sent as a body field; a mismatch is 409. SDUI forms carry it hidden. BulkUpdate skips the check but still increments it. List every caller and every table.

K0-6 Custom actions run in a transaction (api/handler/crud.go). Notify returns an error when unwired. State that actions still lack audit and version-safe writes until K1 unless K0 already covers them.

K0-7 Remaining defects:
- delete platform/notification (singular); keep platform/notifications
- make flag cache invalidation match the written keys
- a failing workflow input builder or marshal fails the transaction
- wire naming series, pass the tenant ID, allocate inside the create transaction
- outbox events without a subscriber: log and count only

Organisation isolation does not exist and is not part of K0 to K3. Keep refusing organisation-scoped definitions. Do not edit ADR-012; report where it disagrees with the code.

Before* hooks stay as the legacy path in K0.

K0 is done when PostgreSQL tests prove: concurrent updates conflict, cross-tenant access fails, audit failure rolls back, and no audit switch remains.

## K1: module, profiles, executor (plan only for now)
- def.Module with explicit entities and capabilities; def.Register keeps working. Profile is an optional interface. Field roles: state, number, amount. Rename CapabilityGrant to PermissionGrant.
- Bring a minimal Capability (dispositions, controls, contributions) into K1; otherwise one module cannot extend another's entity.
- Executor in api/service, order: resolve tenant and actor; permission; begin, set tenant context, claim idempotency key, lock record, check version, state and row policy; gate; validate; run all controls and collect results; if approval unmet, set pending, store requirements and fingerprints, audit, emit, commit; allocate number (Documents at submit); contributions; change state, audit, outbox; commit.
- Controls must be unable to write, enforced by the database, not only by interface shape. Prove a writing control fails. A control error refuses. Record refusals in a separate short transaction.
- Approval is a control. Add requirement and decision tables, approve and reject actions and their permissions. The fingerprint covers material fields, child lines and outside facts such as a payee bank account. No self-approval unless allowed. Stored requirements survive rule changes. Check permissions again at posting.
- A profiled entity goes through the executor, may not declare Before* hooks, and generic update cannot write its state field.
- Proof: examples/expense gets a submit action, Document profile, state and amount roles, a stub ledger contribution and an approval control. A changed amount voids approval; a repeated key posts once; a changed request with the same key is refused; a fault after each step leaves no partial rows.

## K2: delivery
Build on the events_outbox design in ADR-025. Envelope with ID, name, version, tenant, entity, record ID and row version, actor, time, correlation, causation, depth and an empty optional organisation. One event_delivery row per consumer with its own retry and dead letter; effect and delivery mark commit together; replay; depth limit.

## K3: composition
Full capability matrix, compiler pass producing an immutable plan per entity, awo explain with a golden test, validated record references, then history and attachments facets with a blob storage port and local-disk adapter. Each facet request rechecks tenant, parent record, gate and permission.

## Report after K0
Commits; commands and real results; skipped tests; tables and callers changed; ADR changes; deviations; what is not done; decisions needed. Then the revised K1 plan.

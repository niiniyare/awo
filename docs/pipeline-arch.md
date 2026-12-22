# Operation Pipeline Specification

> **NOT ADOPTED — superseded, retired 2026-12-22.**
>
> This specification describes the Operation Pipeline (`platform/operation`,
> `examples/orderdemo`), which was removed in K0-2. Its dependency-graph step
> planner, named facts between steps, reserve/compensate phases and
> `platform_operation*` journal tables are explicitly out of scope for the
> kernel. Its migration was never applied to any database.
>
> The adopted design is [`design/kernel-composition.md`](design/kernel-composition.md):
> one executor, one transaction per action, controls / contributions /
> consumers. This file is kept for the reasoning it records, not as a plan.
> The preserved code is on branch `archive/operation-pipeline`.

```
Category:  Design Specification
Status:    Draft 2
Scope:     Multi-step business operations in modular, multi-tenant systems
Examples:  Go (illustrative; the protocol is language-neutral)
```

## Status of This Document

This document is a draft specification. It is not an IETF RFC, but it borrows the RFC form so that requirements are precise and testable. It replaces an earlier implementation-specific design. [Appendix C](#appendix-c-changes-from-the-previous-draft) lists the behavioural changes and why they were made.

## Abstract

An *operation pipeline* executes one business action, such as posting a supplier invoice, as a sequence of small steps contributed by independent modules. The set of steps depends on tenant configuration. An operation may wait days for a human decision, call external systems, and fail at any point.

This specification defines the execution model, the step contract, the failure and compensation rules, suspension and resumption, idempotency, tenant-defined rules, previews, persistence, and an HTTP binding.

## Table of Contents

1. [Introduction](#1-introduction)
2. [Conventions and Terminology](#2-conventions-and-terminology)
3. [Architecture](#3-architecture)
4. [Data Model](#4-data-model)
5. [Steps](#5-steps)
6. [Planning](#6-planning)
7. [Extensibility](#7-extensibility)
8. [Execution](#8-execution)
9. [Failure, Retry, and Compensation](#9-failure-retry-and-compensation)
10. [Suspension and Decisions](#10-suspension-and-decisions)
11. [Idempotency](#11-idempotency)
12. [Conditions and Tenant Rules](#12-conditions-and-tenant-rules)
13. [Preview (Dry Run)](#13-preview-dry-run)
14. [Persistence](#14-persistence)
15. [HTTP Binding](#15-http-binding)
16. [Workflow Engine Integration](#16-workflow-engine-integration)
17. [Observability and User Interface](#17-observability-and-user-interface)
18. [Security Considerations](#18-security-considerations)
19. [Performance Considerations](#19-performance-considerations)
20. [Conformance and Testing](#20-conformance-and-testing)
21. [Operational Guidance](#21-operational-guidance)
22. [References](#22-references)

Appendices: [A. Go Reference](#appendix-a-go-reference) · [B. Worked Example](#appendix-b-worked-example-supplier-invoice) · [C. Changes](#appendix-c-changes-from-the-previous-draft)

---

## 1. Introduction

### 1.1 Problem

A business operation that grows with the product tends to become one function full of conditionals:

```
process_invoice(invoice):
    check_duplicate(invoice)
    if enabled("procurement"):  match_purchase_order(invoice)
    if enabled("budget"):       check_budget(invoice)
    if enabled("tax"):          invoice.tax = calculate_tax(invoice)
    if enabled("workflow"):     if not approved(invoice): return PENDING
    post_to_ledger(invoice)
    if enabled("documents"):    archive(invoice)
    if enabled("banking"):      schedule_payment(invoice)
    notify(invoice)
```

This has five structural defects:

1. Each new module requires editing the function.
2. Ordering rules exist only in the author's head.
3. A pending approval has no durable representation.
4. A failure halfway leaves the system in an undefined state.
5. Nothing records which checks ran, which were skipped, or why.

### 1.2 Goals

- Modules add behaviour without editing the operation or each other.
- The steps for a given request are deterministic and inspectable before execution.
- A crash, retry, or duplicate request never applies an effect twice.
- A control (budget, sanctions, approval) is never bypassed by an error.
- Every decision is auditable.

### 1.3 Non-Goals

- A general-purpose workflow language or visual process designer (see [Section 16](#16-workflow-engine-integration)).
- Distributed ACID transactions.
- Real-time or sub-millisecond processing.

### 1.4 When Not to Use a Pipeline

An operation with one transaction, no optional behaviour, and no external effects SHOULD remain an ordinary function. The pipeline's journal and state machine are costs that need a reason.

---

## 2. Conventions and Terminology

The key words MUST, MUST NOT, REQUIRED, SHALL, SHALL NOT, SHOULD, SHOULD NOT, RECOMMENDED, NOT RECOMMENDED, MAY, and OPTIONAL are to be interpreted as described in BCP 14 [RFC2119] [RFC8174] when, and only when, they appear in all capitals.

| Term | Meaning |
|---|---|
| **Operation** | A named business action, e.g. `payables.invoice.process`. |
| **Operation instance** | One durable execution of an operation, identified by `operation_id`. |
| **Step** | The smallest unit of work, owned by one module. |
| **Phase** | A fixed stage of execution. A step belongs to exactly one. |
| **Plan** | The ordered, versioned list of steps for one operation instance. |
| **Fact** | A typed, namespaced value produced by a step. |
| **Control** | A step that can reject an operation or require a decision. |
| **Requirement** | A decision the operation needs before it can proceed. |
| **Effect** | Any change observable outside the executing step. |
| **Commit point** | The atomic action after which the operation is no longer undone, only completed. |
| **Journal** | The durable record of state transitions and step attempts. |
| **Outbox** | Durable tasks written atomically with the commit, delivered afterwards [OUTBOX]. |
| **Compensation** | A new action that semantically reverses an earlier effect [SAGAS]. |

---

## 3. Architecture

### 3.1 Components

```
   Module startup                          Request time
  +----------------+
  | Module A steps |--+
  +----------------+  |   +----------+    +---------+    +----------+
  | Module B steps |--+-->| Registry |--->| Planner |--->| Executor |
  +----------------+  |   +----------+    +----^----+    +----+-----+
  | Module C steps |--+    validated           |              |
  +----------------+       at startup    tenant config        |
                                                              v
                  +-----------------------------------------------------+
                  | Database: operations, attempts, decisions, outbox,  |
                  |           and the domain tables                     |
                  +--------------------------+--------------------------+
                                             |
                                             v
                                   +-------------------+
                                   | Outbox dispatcher |--> external systems
                                   +-------------------+
```

### 3.2 Phases

Every operation moves through the same phases in the same order. The phase of a step determines what that step is allowed to do.

```
 VALIDATE > ENRICH > CHECK > COMPUTE > GATE > RESERVE > COMMIT > DISPATCH
 |                                        |   |       |        |        |
 +------------ no effects ----------------+   +undoable+ atomic +retried+
                                                              ^
                                                         commit point

 Rejection is possible up to and including COMMIT.
 Suspension is possible only up to and including GATE.
```

| Phase | Purpose | Permitted effects |
|---|---|---|
| `validate` | Shape and invariants of the input | None |
| `enrich` | Load and resolve referenced data | None |
| `check` | Business controls | None |
| `compute` | Derive values (tax, accounts, entries) | None |
| `gate` | Human or policy approval | None |
| `reserve` | Acquire something that can be released | Compensatable |
| `commit` | Change the system of record | One atomic unit |
| `dispatch` | Inform and update the outside world | Idempotent, retried |

### 3.3 Invariants

A conforming implementation MUST preserve all of the following.

- **I1.** No step before `reserve` produces an effect.
- **I2.** An operation suspends only before `reserve`. A waiting operation therefore holds nothing that needs releasing.
- **I3.** The `commit` phase is atomic.
- **I4.** After the commit point, failures are retried or escalated. They never trigger automatic compensation.
- **I5.** A control that errors, times out, or cannot evaluate MUST NOT be treated as passed.
- **I6.** Every state transition is durable before the executor acts on it.
- **I7.** Every effect carries a stable idempotency key.

---

## 4. Data Model

### 4.1 Operation Instance

| Field | Requirement |
|---|---|
| `operation_id` | REQUIRED. Unique, assigned at acceptance, never reused. |
| `tenant_id`, `initiator_id` | REQUIRED. Taken from authentication, never from the payload. |
| `operation_key` | REQUIRED. `{module}.{resource}.{action}`. |
| `subject` | REQUIRED. Type, identifier, and version of the record acted upon. |
| `input` | REQUIRED. Schema-versioned and serialisable. |
| `plan` | REQUIRED. Step identifiers and versions, frozen at acceptance. |
| `config_snapshot` | REQUIRED. Flags and settings used for planning. |
| `state` | REQUIRED. See [Section 8.1](#81-states). |
| `version` | REQUIRED. Incremented on every write; used for fencing. |

### 4.2 Facts

Steps communicate only through facts. A step MUST NOT call another step or assume another module is installed.

- A fact name MUST be `{step_id}.{name}`. The executor MUST reject a write outside the step's own namespace.
- A step MUST receive facts as read-only and return new facts as output. It MUST NOT mutate shared state.
- Facts MUST survive serialisation without loss. Producers SHOULD declare typed keys ([Appendix A](#appendix-a-go-reference)) so that a type mismatch is an explicit error, not a runtime panic.
- Money MUST NOT use binary floating point. Use decimal or integer minor units, always with a currency.

### 4.3 Request Context

The language's cancellation and deadline mechanism (`context.Context` in Go) is separate from operation data. It MUST NOT be persisted, and it MUST NOT be replaced by a pooled or reused domain object.

---

## 5. Steps

### 5.1 Specification

Each step declares:

| Attribute | Meaning |
|---|---|
| `id` | Globally unique, `{module}.{name}`. |
| `version` | Changes when behaviour changes incompatibly. |
| `operations` | Operation keys it joins. Explicit keys are RECOMMENDED over wildcards. |
| `phase` | One of [Section 3.2](#32-phases). |
| `feature` | OPTIONAL flag. When off, the step is not planned. |
| `needs` | Steps that MUST be planned and succeed first. |
| `after` | Steps that run first *if* they are planned. |
| `on_error` | `abort` (default) or `continue`. |
| `control` | True if the step can reject or require a decision. |
| `timeout` | REQUIRED upper bound per attempt. |

A control MUST use `on_error = abort`. A step in `reserve` MUST implement compensation. A step in `commit` MUST abort on error.

`on_error = continue` describes what happens when the step *malfunctions*. It never turns a business refusal into a warning.

### 5.2 Outcomes and Errors

A step returns either an **outcome** (it worked, and this is what it concluded) or an **error** (it could not do its job). These MUST NOT be conflated.

| Result | Meaning | Executor action |
|---|---|---|
| `ok` | Done; facts attached | Continue |
| `skip(reason)` | Not applicable to this input | Record and continue |
| `reject(code, message)` | Business refusal | Compensate, end as `rejected` |
| `require(requirement)` | A decision is needed | Record; suspend at end of `gate` |
| error | Malfunction | Retry, then apply `on_error` |

`require` is valid only in `check` and `gate`. The executor collects all requirements and suspends once, so that approvers see the full picture instead of a series of surprises.

### 5.3 Interfaces

```go
type Step interface {
	Spec() Spec
	Run(ctx context.Context, env Env) (Result, error)
}

// REQUIRED for reserve steps. MUST be idempotent, and MUST succeed
// when the original effect never happened.
type Compensator interface {
	Compensate(ctx context.Context, env Env) error
}

// OPTIONAL. Describes what Run would do, with no effects.
type Previewer interface {
	Preview(ctx context.Context, env Env) (Result, error)
}
```

### 5.4 Example: A Budget Control

The *mode* is tenant configuration. A hard limit is a `reject`, so no `on_error` setting can weaken it.

```go
func (s BudgetCheck) Run(ctx context.Context, env Env) (Result, error) {
	inv, err := DecodeInput[Invoice](env)
	if err != nil {
		return Result{}, err
	}
	available, err := s.Budgets.Available(ctx, env.TenantID, inv.CostCentre)
	if err != nil {
		return Result{}, fmt.Errorf("read budget: %w", err) // fails closed
	}
	if inv.Total.Currency != available.Currency {
		return Result{}, errors.New("budget currency mismatch")
	}
	if inv.Total.Minor <= available.Minor {
		return OK(), nil
	}
	switch env.Setting("budget.control_mode", "hard_block") {
	case "warn":
		return Warn("BUDGET_EXCEEDED", "Invoice exceeds available budget"), nil
	case "soft_block":
		return Require(Requirement{
			ID:     "budget.override",
			Role:   "budget_owner",
			Digest: Digest(inv), // binds the approval to these exact facts
		}), nil
	case "hard_block":
		return Reject("BUDGET_EXCEEDED", "Invoice exceeds available budget"), nil
	default:
		return Result{}, errors.New("unknown budget.control_mode")
	}
}
```

The check is advisory until the funds are held. The matching `reserve` step MUST test and reserve atomically, or two concurrent invoices can both pass:

```sql
UPDATE budgets
   SET reserved = reserved + :amount
 WHERE tenant_id = :tenant AND cost_centre = :cc
   AND limit_amount - spent - reserved >= :amount;   -- 0 rows: reject
```

An approved override relaxes this predicate only for that operation and amount.

---

## 6. Planning

### 6.1 Algorithm

```
plan(operation_key, config):
    steps  = registry.for(operation_key)
    steps  = [s for s in steps if s.feature is empty or config.enabled(s.feature)]
    for s in steps:
        require every s.needs is in steps, in the same or an earlier phase
    for phase in PHASE_ORDER:
        topologically sort that phase by needs and after
        break ties by step id
    fail on any cycle
    return [(s.id, s.version) for s in sorted steps]
```

Planning MUST be deterministic: the same registry, operation, and configuration yield the same plan. Numeric priorities are NOT RECOMMENDED; they collide, and they hide the reason for an ordering.

### 6.2 Startup Validation

The registry MUST refuse to start on:

- a duplicate step `id` and `version`;
- a `needs` or `after` reference to an unknown step;
- a `reserve` step without compensation;
- a control with `on_error = continue`;
- a condition expression that does not compile.

Planning MUST fail if an operation that changes a system of record has no `commit` step.

### 6.3 Plan Freezing

The plan is stored with the instance at acceptance. Configuration changes MUST NOT alter an instance in flight; otherwise disabling a feature could silently remove a pending approval.

A deployment MUST keep every step version referenced by a non-terminal instance, or explicitly migrate or cancel those instances.

### 6.4 Caching

Planning is cheap and usually needs no cache. If one is measured to be necessary, key it on `(registry_version, operation_key, digest(planning_inputs))`. Such a key is self-invalidating, which is safer than broadcasting invalidations between processes.

---

## 7. Extensibility

A module extends an operation in one of three ways.

| Extension | Mechanism | Can block? |
|---|---|---|
| **Control** | A step in `check` or `gate` | Yes |
| **Participant** | A step in `reserve` or `commit` | Yes |
| **Reaction** | A step in `dispatch`, or an event subscriber | No |

There are deliberately no "before step X" or "after step X" hooks. Anchoring to another module's step name fails silently when that step is renamed, disabled, or absent from an operation. An approval hook anchored before a ledger-posting step, for example, would never fire on an operation that commits without posting to the ledger.

Anchoring to a **phase** has no such failure mode: every operation has a `gate` phase ahead of its commit.

Cross-cutting concerns:

- **Audit** is written by the executor into the journal. It is not an optional step and cannot be disabled by a module.
- **Metrics and tracing** are executor middleware. They MUST NOT change outcomes.
- **Notifications** are `dispatch` steps.

---

## 8. Execution

### 8.1 States

```
                  +----------+
                  | accepted |
                  +----+-----+
                       v            decision approved
                  +---------+ <-----------------------+
                  | running |                         |
                  +----+----+ -----------------> +-----------+
                       |        requirement      | suspended |
          +------------+-----------+             +-----+-----+
          | commit ok              | reject/error      | denied, expired,
          v                        v                   | or cancelled
    +-----------+           +--------------+           v
    | committed |           | compensating |    rejected / cancelled
    +-----+-----+           +------+-------+
          | dispatch done          | done
          v                        v
    +-----------+          rejected / failed
    | succeeded |
    +-----------+

  compensation or dispatch exhausted  -->  needs_intervention
```

Terminal states are `succeeded`, `rejected`, `failed`, and `cancelled`. `needs_intervention` requires a person and MUST raise an alert. `committed` means the business change **has happened**, even if follow-up work is outstanding. Clients MUST NOT resubmit it.

### 8.2 Executor

```
execute(op):
    lease = acquire(op)                        # else another worker owns it
    facts, requirements = {}, []

    for phase in [validate, enrich, check, compute, gate]:
        for step in op.plan[phase]:
            r = attempt(step, facts)           # journalled, retried
            if r is reject:  return finish(op, rejected, r)
            if r is require: requirements += unsatisfied(r, op.decisions)
            facts += r.facts

    if requirements:
        atomically:
            save(op, state=suspended, requirements)
            outbox.add(request_decisions(requirements))
        return

    for step in op.plan[reserve]:
        journal(step, "started")               # BEFORE the call
        r = attempt(step, facts)
        if r failed or rejected: return compensate(op, cause=r)
        facts += r.facts

    BEGIN TRANSACTION
        assert op.version unchanged            # fencing
        assert subject.version == op.subject.version
        for step in op.plan[commit]:  facts += step.run(tx, facts)
        outbox.add(op.plan[dispatch], facts)
        save(op, state=committed)
    COMMIT            on any failure: ROLLBACK, then compensate(op)
```

The dispatcher delivers each outbox task at least once, retries with backoff, and moves the operation to `succeeded` when all tasks are done. A crash after the commit loses nothing, because the tasks were committed with it.

### 8.3 Attempts and the Journal

The executor MUST record each attempt's start before invoking a step that can produce an effect, and its result afterwards. Journal writes MUST be synchronous. A "fire and forget" log cannot support recovery or audit.

An attempt that started and has no recorded result has an **unknown outcome**.

### 8.4 Leases and Fencing

Only one worker may advance an instance at a time. A lease expires so that a dead worker's operation can be recovered. Because a paused worker can wake after its lease expired, every write, including the commit, MUST be conditional on the instance `version`.

### 8.5 Recovery

```
on lease expiry:
    accepted or running, pre-reserve -> re-run from the start (no effects exist)
    state running, during reserve  -> retry with the same effect keys,
                                      or compensate
    state compensating             -> continue compensating
    state committed                -> nothing; the dispatcher owns it
```

### 8.6 Remote Commit Points

If the system of record is remote, `commit` MUST consist of exactly one idempotent remote call. On an unknown outcome the executor MUST query the remote system, or repeat the call with the same key, until the result is known. It MUST NOT compensate while the commit may have succeeded.

### 8.7 Concurrency Within a Phase

Steps in `validate` through `compute` with no `needs` or `after` relation MAY run concurrently. Each receives an immutable view of the facts and returns its own output; the executor merges outputs after all have finished, in step-ID order. Concurrent writes to a shared map are a defect even when the keys differ.

---

## 9. Failure, Retry, and Compensation

### 9.1 Classification

| Class | Example | Action |
|---|---|---|
| Rejection | Duplicate invoice, budget exceeded | No retry |
| Transient | HTTP 503, serialisation conflict | Retry |
| Permanent | Bad configuration, invalid request | Fail immediately |
| Unknown outcome | Timeout after sending a request | Retry with the same key, or query |

Unclassified errors SHOULD be treated as permanent.

### 9.2 Retry

Retries MUST be bounded, MUST honour cancellation, and MUST be used only where the call is idempotent. Exponential backoff with jitter is RECOMMENDED. Long waits belong in a durable scheduler, not in a sleeping request handler.

```go
func Retry(ctx context.Context, max int, base time.Duration,
	transient func(error) bool, fn func(context.Context) error) error {
	var err error
	for attempt := 0; attempt < max; attempt++ {
		if err = fn(ctx); err == nil || !transient(err) {
			return err
		}
		if attempt == max-1 {
			break
		}
		ceiling := base << attempt
		timer := time.NewTimer(rand.N(ceiling) + 1) // full jitter
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(ctx.Err(), err)
		case <-timer.C:
		}
	}
	return fmt.Errorf("after %d attempts: %w", max, err)
}
```

`max` and `base` MUST be small enough that the shift cannot overflow.

### 9.3 Compensation

```
compensate(op, cause):
    save(op, state=compensating)
    for step in reverse(reserve steps with a "started" record):
        # includes failed and unknown outcomes, not only successes
        retry: step.compensate(effect_key(op, step))
        journal(step, result)
    if any compensation exhausted:
        save(op, state=needs_intervention)
    else:
        save(op, state = rejected if cause is rejection else failed)
```

- Compensation MUST run under its own deadline, detached from the client request (in Go, `context.WithoutCancel` plus a timeout).
- One failed compensation MUST NOT stop the others.
- The remote side SHOULD refuse a late original request whose key has already been cancelled.
- A committed accounting record is never deleted. Correcting it is a **new operation** (a reversal) with its own controls and audit trail.

### 9.4 Choosing a Phase for an Effect

```
Must the business change be refused if this effect cannot happen?
  no  -> dispatch
  yes -> can it be released cleanly?
           yes -> reserve  (with compensation)
           no  -> it is the commit point; allow only one such remote effect
```

For example, document archiving and notifications are `dispatch`. A tax authority that must clear an invoice *before* it may be booked belongs in `reserve` if the clearance can be cancelled, and is otherwise the commit point.

---

## 10. Suspension and Decisions

### 10.1 Requirements

A requirement records: `id`, the subject digest, who may decide (role or principals), the quorum rule, and an expiry.

The **subject digest** is a hash over a canonical encoding of every material fact the approver relies on: for a payment, at least amount, currency, payee, payee account, and line items.

### 10.2 Resumption

```
decide(operation_id, requirement_id, decision, actor):
    op = load(tenant_of(actor), operation_id)
    require op.state == suspended
    require actor may decide this requirement
    require actor != op.initiator              # unless policy allows it
    BEGIN
        insert decision (unique per operation, requirement, actor)
        if quorum says denied:    op.state = rejected
        elif all requirements met: op.state = running; enqueue(op)
    COMMIT
```

A resumed operation **re-runs its frozen plan from the beginning**. Steps before `reserve` have no effects, so this is safe, and it has two benefits:

- Checks see current data. A budget consumed during a three-day wait is detected.
- No in-memory state needs to be serialised and reconstructed.

A decision satisfies a requirement only if the requirement ID **and digest** match. If the invoice changed, the old approval does not apply and a new one is requested.

A denial MUST end the operation. An implementation MUST NOT infer approval from the fact that a callback arrived.

### 10.3 Authority at Resume Time

The stored configuration snapshot is for audit and planning. Permissions MUST be evaluated as they are **now**: if the initiator or approver has since lost access, the operation MUST NOT proceed on the old authority.

### 10.4 Expiry, Escalation, and Cancellation

Every requirement MUST expire. A scheduler escalates or rejects expired requirements. The initiator or an administrator MAY cancel a suspended instance. Late decisions on a non-suspended instance MUST return a conflict.

---

## 11. Idempotency

### 11.1 Request Level

Operations with effects SHOULD require a client-supplied idempotency key, scoped to tenant and operation.

The server MUST claim the key **atomically** with creating the instance, using a unique constraint. A "look up, then insert" sequence lets two concurrent requests both execute.

```
accept(key, fingerprint):
    INSERT operation ... ON CONFLICT (tenant, operation_key, key) DO NOTHING
    if inserted:                       return new instance
    existing = select by (tenant, operation_key, key)
    if existing.fingerprint != fingerprint: return 422
    return existing
```

The fingerprint is a hash of the canonical request. Retention of keys MUST be documented.

### 11.2 Effect Level

Each external call MUST carry `effect_key = operation_id + "/" + step_id`, stable across attempts and recovery. Outbox consumers MUST deduplicate on it.

### 11.3 Domain Level

Idempotency keys do not stop a user from entering the same invoice twice. Business uniqueness MUST be enforced by the database:

```sql
CREATE UNIQUE INDEX uniq_supplier_invoice
    ON invoices (tenant_id, supplier_id, supplier_reference)
    WHERE status <> 'void';
```

A duplicate-check step improves the error message; the constraint provides the guarantee.

---

## 12. Conditions and Tenant Rules

### 12.1 Built-in Conditions

Applicability that depends on input belongs in the step's code, returning `skip(reason)`. It is typed, testable, and visible in the journal.

### 12.2 Tenant Expressions

Where tenants author rules, the implementation SHOULD use a sandboxed, side-effect-free expression language such as [CEL] or [EXPR], and:

- compile and type-check each expression when it is saved;
- expose an explicit allowlist of variables and pure functions, never the whole settings or session object;
- bound source size, evaluation cost, memory, and time (a non-Turing-complete language can still be expensive);
- record the rule version in the journal.

An evaluation error, a missing variable, or a timeout in a control MUST fail closed.

Tenant rules SHOULD only be able to **add** strictness: reject, or require a decision. They SHOULD NOT skip platform controls or choose the next step.

```
rule "large-subsidiary-invoice"  (phase: gate)
  when   invoice.total_minor > 10000000 && entity.type == "subsidiary"
  then   require role "finance_controller", expires 72h
```

A placeholder domain function that always returns `true` is a disabled control. Unimplemented functions MUST NOT be registered.

---

## 13. Preview (Dry Run)

A preview answers "what would happen?" at a point in time.

```
preview(operation_key, input):
    plan = plan(operation_key, current_config)
    for step in plan:
        if step.phase before reserve:   r = step.run(env)
        elif step is Previewer:         r = step.preview(env)
        else:                           r = unknown("not previewable")
        collect r; continue past requirements and rejections where possible
```

- A preview MUST NOT call `run` on a `reserve`, `commit`, or `dispatch` step. Safety comes from the executor, not from each step remembering to test a flag.
- A preview MUST NOT create an operation instance, outbox task, or approval request.
- The response MUST distinguish `would_run`, `would_skip`, `would_require`, `would_reject`, and `unknown`.
- A preview is not a guarantee. Data and configuration can change before submission.

---

## 14. Persistence

The following is a PostgreSQL reference schema.

```sql
CREATE TABLE operations (
    operation_id     uuid        PRIMARY KEY,
    tenant_id        uuid        NOT NULL,
    initiator_id     uuid        NOT NULL,
    operation_key    text        NOT NULL,
    subject_type     text        NOT NULL,
    subject_id       uuid        NOT NULL,
    subject_version  bigint      NOT NULL,
    state            text        NOT NULL CHECK (state IN (
        'accepted','running','suspended','committed','compensating',
        'succeeded','rejected','failed','cancelled','needs_intervention')),
    input            jsonb       NOT NULL,
    plan             jsonb       NOT NULL,
    config_snapshot  jsonb       NOT NULL,
    idempotency_key  text,
    fingerprint      bytea       NOT NULL,
    version          bigint      NOT NULL DEFAULT 1,
    lease_owner      text,
    lease_until      timestamptz,
    error_code       text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, operation_key, idempotency_key)
);

CREATE INDEX operations_recoverable ON operations (lease_until)
    WHERE state IN ('accepted','running','compensating');

CREATE TABLE step_attempts (           -- append-only journal
    operation_id  uuid        NOT NULL REFERENCES operations,
    seq           bigint      NOT NULL,
    step_id       text        NOT NULL,
    step_version  int         NOT NULL,
    event         text        NOT NULL,  -- started | ok | skip | reject |
                                         -- require | error | compensated
    detail        jsonb       NOT NULL DEFAULT '{}',
    occurred_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (operation_id, seq)
);

CREATE TABLE requirements (
    operation_id   uuid        NOT NULL REFERENCES operations,
    requirement_id text        NOT NULL,
    digest         bytea       NOT NULL,
    rule           jsonb       NOT NULL,
    expires_at     timestamptz NOT NULL,
    PRIMARY KEY (operation_id, requirement_id, digest)
);

CREATE TABLE decisions (
    operation_id   uuid        NOT NULL,
    requirement_id text        NOT NULL,
    digest         bytea       NOT NULL,
    actor_id       uuid        NOT NULL,
    approved       boolean     NOT NULL,
    comment        text,
    decided_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (operation_id, requirement_id, digest, actor_id),
    FOREIGN KEY (operation_id, requirement_id, digest) REFERENCES requirements
);

CREATE TABLE outbox (
    effect_key    text        PRIMARY KEY,
    operation_id  uuid        NOT NULL REFERENCES operations,
    step_id       text        NOT NULL,
    payload       jsonb       NOT NULL,
    attempts      int         NOT NULL DEFAULT 0,
    next_attempt  timestamptz NOT NULL DEFAULT now(),
    done_at       timestamptz
);
```

Multi-tenant deployments SHOULD enforce tenant isolation in the database (for example, row-level security) in addition to application filters. Inputs and journal detail can contain personal or financial data: apply retention limits and redaction, and never store secrets in them.

---

## 15. HTTP Binding

### 15.1 Submission

The server durably accepts the operation, then executes it. It MAY wait briefly for a result. The execution MUST NOT depend on the client connection staying open, and request-scoped objects MUST NOT be used by work that outlives the handler.

```
Client                    API                   Worker
  |--- POST (key) -------->|                       |
  |                        |-- insert instance --->|
  |                        |   wait <= N seconds   |-- execute
  |<-- 200 final ----------|<----------------------|   finished in time
  |          or            |                       |
  |<-- 202 + Location -----|                       |-- continues
  |--- GET Location ------>|
```

| Situation | Response |
|---|---|
| `succeeded` | `200` with result |
| `accepted`, `running`, `committed`, `suspended`, `compensating`, `needs_intervention` | `202` with `Location` and state |
| `rejected` | `422` problem document |
| `failed` | `500` problem document |
| Required idempotency key missing | `400` |
| Key reused with a different payload | `422` |
| Original request with this key not yet durably accepted | `409` |

The `Idempotency-Key` header follows the IETF draft [IDEMPOTENCY], which is still a work in progress.

### 15.2 Errors

Errors use Problem Details [RFC9457]. They MUST NOT expose internal error strings.

```json
{
  "type": "https://example.com/problems/budget-exceeded",
  "title": "Budget exceeded",
  "status": 422,
  "detail": "The invoice exceeds the available budget.",
  "operation_id": "0198f0c2-7b1e-7c3a-9d52-1f0a6c9e4b11",
  "code": "BUDGET_EXCEEDED",
  "step": "budget.check"
}
```

### 15.3 Resources

```
GET  /operations/{id}                current state, requirements, step summary
GET  /operations/{id}/events         progress stream
POST /operations/{id}/decisions      approve or deny a requirement
POST /operations/{id}/cancel         cancel while suspended
POST /previews                       dry run
```

Every endpoint MUST authenticate and authorise the caller, including streams and internal callbacks. Lookups MUST include the tenant in the query and SHOULD return `404` for another tenant's instance.

A "retry" action on a `failed` or `rejected` instance creates a **new** instance linked to the old one.

### 15.4 Progress Stream

Server-Sent Events or WebSocket MAY be used. Events MUST carry a sequence number and support replay from a given point, because a client usually subscribes after execution has started.

---

## 16. Workflow Engine Integration

A pipeline and a workflow engine solve different problems.

| | Operation pipeline | Workflow engine |
|---|---|---|
| Purpose | Make one business change correctly | Coordinate people and processes |
| Authored by | Developers | Developers and business users |
| Definition | Code | Declarative definition |
| Duration | Usually seconds; can wait at a gate | Hours to months |

The pipeline depends only on a port. The engine (for example [TEMPORAL]) is an adapter behind it.

```go
type ApprovalRequester interface {
	// Idempotent on (operationID, requirement ID, digest).
	Request(ctx context.Context, operationID string, r Requirement) error
}
```

```
 pipeline                outbox           workflow engine        approver
    |-- suspend + task --->|                     |                  |
    |                      |-- Request() ------->|-- create task -->|
    |                      |                     |<-- decide -------|
    |<------------- POST /operations/{id}/decisions ---|            |
    |-- re-run plan, commit
```

Because the request is delivered from the outbox, a decision can never arrive before the suspended state exists. The callback is retried until the pipeline acknowledges it, and it is authenticated as described in [Section 10](#10-suspension-and-decisions).

**Events that start work.** A domain event MAY start an operation, a workflow, or both. A consumer that starts an operation MUST use the event ID as the idempotency key.

**Processes spanning operations** (order, receipt, invoice, payment) belong in the workflow engine, with each link being a pipeline operation. Undo is domain-specific: a mismatched invoice does not imply that received goods should be reversed, so process-level compensation MUST be designed per process rather than applied automatically in reverse order.

---

## 17. Observability and User Interface

The journal is the source of truth for what happened. Implementations SHOULD emit a trace span per attempt and metrics for duration, outcome, retries, suspension age, outbox lag, and `needs_intervention` count.

A user interface SHOULD:

- show the plan as a list of steps with state and, for skips, the reason;
- show who must approve, what they are approving, and when it expires;
- say "Posted; finishing follow-up tasks" for `committed`, never "failed";
- offer only actions that are valid in the current state;
- translate error codes into what the user can do next.

---

## 18. Security Considerations

| Threat | Mitigation |
|---|---|
| Forged approval callback | Authenticate and authorise every decision ([10.2](#102-resumption)) |
| Approval of one thing, execution of another | Subject digest ([10.1](#101-requirements)) |
| Self-approval | Separation-of-duties check |
| Cross-tenant access to status or events | Tenant in every query; authorise streams |
| Replay | Idempotency and effect keys ([11](#11-idempotency)) |
| Control bypass through errors | Fail closed (I5) |
| Control bypass through reconfiguration | Frozen plans; audit configuration changes |
| Hostile tenant expression | Sandbox and cost limits ([12.2](#122-tenant-expressions)) |
| Sensitive data in journals and events | Redaction, retention, access control |

Changes to flags that remove controls are security-relevant and SHOULD themselves require approval.

---

## 19. Performance Considerations

Measure before optimising. In most operations, database and network calls dominate; planning and allocation do not.

- Batch reference lookups in `enrich` and share the results as facts.
- Keep the commit transaction short, with no network calls inside it.
- Run independent pure steps concurrently only when profiling shows a gain ([8.7](#87-concurrency-within-a-phase)).
- Journal writes for effectful steps are part of correctness. Do not make them asynchronous. Pure-step records MAY be batched.
- Object pooling of operation state is NOT RECOMMENDED: a missed reset leaks one tenant's data into another's request.

---

## 20. Conformance and Testing

A conforming implementation passes tests for at least the following.

| # | Scenario | Expected |
|---|---|---|
| T1 | Same registry and config, many plans | Identical order |
| T2 | Control returns an error | Operation does not commit |
| T3 | Two concurrent requests, one key | One instance, one commit |
| T4 | Process killed after each journal write | Recovers; no duplicate effect |
| T5 | Reserve call times out after succeeding | Compensated or completed once |
| T6 | Commit fails | All reservations released |
| T7 | Dispatch fails repeatedly | Stays committed, then `needs_intervention` |
| T8 | Approval denied | Nothing committed |
| T9 | Input changed after approval | New approval required |
| T10 | Decision delivered twice or concurrently | One commit |
| T11 | Preview with spy adapters | Zero effects |
| T12 | Another tenant reads or decides | Refused |
| T13 | Stale worker resumes after lease loss | Its writes are refused |

Steps are unit-tested in isolation:

```go
func TestBudgetHardBlock(t *testing.T) {
	env := testEnv(t, Invoice{Total: Money{75_000, "USD"}},
		map[string]string{"budget.control_mode": "hard_block"})
	step := BudgetCheck{Budgets: fixedBudget{Money{50_000, "USD"}}}

	res, err := step.Run(t.Context(), env)

	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeReject || res.Code != "BUDGET_EXCEEDED" {
		t.Fatalf("got %+v", res)
	}
}
```

Recovery and concurrency properties (T3–T7, T10, T13) MUST be tested against a real database. Mocks cannot demonstrate transaction or locking behaviour.

---

## 21. Operational Guidance

**Why did a step not run?**

```sql
SELECT seq, step_id, event, detail->>'reason' AS reason, occurred_at
  FROM step_attempts
 WHERE operation_id = :id
 ORDER BY seq;
```

A step absent from the journal and from `operations.plan` was not planned: check its `operations` list and its feature flag *for that tenant* in `config_snapshot`.

**What is waiting or stuck?**

```sql
SELECT operation_id, operation_key, state, updated_at
  FROM operations
 WHERE tenant_id = :tenant
   AND (state IN ('suspended','needs_intervention')
        OR (state = 'committed' AND updated_at < now() - interval '15 minutes'))
 ORDER BY updated_at;
```

A `needs_intervention` runbook MUST state how to verify the external system, how to complete or reverse the effect with its effect key, and how to record the resolution. Operators MUST NOT edit journal rows.

### 21.1 Adding a Module

1. Implement the steps and, for `reserve` steps, compensation.
2. Register them at startup.
3. Declare `needs` and `after` only where a real data or ordering dependency exists.
4. Add step tests and run the conformance suite.

No existing operation or module changes.

---

## 22. References

### Normative

- **[RFC2119]** Bradner, S., "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119.
- **[RFC8174]** Leiba, B., "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174.
- **[RFC9110]** Fielding, R., et al., "HTTP Semantics", RFC 9110.
- **[RFC9457]** Nottingham, M., et al., "Problem Details for HTTP APIs", RFC 9457.

### Informative

- **[IDEMPOTENCY]** [The Idempotency-Key HTTP Header Field](https://datatracker.ietf.org/doc/draft-ietf-httpapi-idempotency-key-header/), Internet-Draft, work in progress.
- **[SAGAS]** Garcia-Molina, H. and Salem, K., "Sagas", ACM SIGMOD, 1987.
- **[OUTBOX]** Richardson, C., "Transactional outbox" pattern, microservices.io.
- **[CEL]** Common Expression Language, cel.dev.
- **[EXPR]** Expr language, expr-lang.org.
- **[TEMPORAL]** Temporal durable execution platform, temporal.io.

---

## Appendix A. Go Reference

The core types and planner, using only the standard library (Go 1.24 or later). This is a starting point, not a complete executor.

<!-- go:core -->
```go
package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type Phase int

const (
	Validate Phase = iota
	Enrich
	Check
	Compute
	Gate
	Reserve
	Commit
	Dispatch
)

type OnError int

const (
	Abort OnError = iota // zero value is the safe one
	Continue
)

type Spec struct {
	ID         string
	Version    int
	Operations []string
	Phase      Phase
	Feature    string
	Needs      []string
	After      []string
	OnError    OnError
	Control    bool
	Timeout    time.Duration
}

type Money struct {
	Minor    int64  `json:"minor"`
	Currency string `json:"currency"`
}

// Key is a typed fact name.
type Key[T any] string

type Facts map[string]json.RawMessage

func Put[T any](f Facts, k Key[T], v T) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("fact %s: %w", k, err)
	}
	f[string(k)] = b
	return nil
}

func Get[T any](f Facts, k Key[T]) (T, error) {
	var v T
	b, ok := f[string(k)]
	if !ok {
		return v, fmt.Errorf("fact %s: not present", k)
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, fmt.Errorf("fact %s: %w", k, err)
	}
	return v, nil
}

// Tx is the database transaction offered to commit steps.
type Tx interface {
	ExecContext(ctx context.Context, query string, args ...any) error
}

// Env is everything a step may see. Implementations pass copies of
// Facts and Settings so that a step cannot change shared state.
type Env struct {
	OperationID string
	TenantID    string
	Input       json.RawMessage
	Facts       Facts
	Settings    map[string]string
	EffectKey   string
	Tx          Tx // non-nil only in Commit
}

func (e Env) Setting(key, fallback string) string {
	if v, ok := e.Settings[key]; ok {
		return v
	}
	return fallback
}

func DecodeInput[T any](e Env) (T, error) {
	var v T
	err := json.Unmarshal(e.Input, &v)
	return v, err
}

// Digest hashes the JSON encoding of v. Pass a struct or map holding
// every material fact, with a deterministic order for any lists.
func Digest(v any) [32]byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("digest: %v", err)) // programming error
	}
	return sha256.Sum256(b)
}

type Outcome int

const (
	OutcomeInvalid Outcome = iota // a zero Result is not a pass
	OutcomeOK
	OutcomeSkip
	OutcomeReject
	OutcomeRequire
)

type Requirement struct {
	ID     string
	Role   string
	Digest [32]byte
}

type Result struct {
	Outcome     Outcome
	Code        string
	Message     string
	Warnings    []string
	Facts       Facts
	Requirement *Requirement
}

func OK() Result { return Result{Outcome: OutcomeOK} }

func Skip(why string) Result {
	return Result{Outcome: OutcomeSkip, Message: why}
}

func Reject(code, msg string) Result {
	return Result{Outcome: OutcomeReject, Code: code, Message: msg}
}

func Warn(code, msg string) Result {
	return Result{Outcome: OutcomeOK, Warnings: []string{code + ": " + msg}}
}

// Require asks for a decision. The executor, not the step, decides
// whether an existing decision already satisfies it.
func Require(r Requirement) Result {
	return Result{Outcome: OutcomeRequire, Requirement: &r}
}

type Step interface {
	Spec() Spec
	Run(ctx context.Context, env Env) (Result, error)
}

type Compensator interface {
	Compensate(ctx context.Context, env Env) error
}

type Previewer interface {
	Preview(ctx context.Context, env Env) (Result, error)
}

// Plan selects and orders the steps for one operation.
func Plan(all []Step, operation string, enabled func(string) bool) ([]Step, error) {
	byID := map[string]Step{}
	known := map[string]bool{}
	for _, s := range all {
		sp := s.Spec()
		known[sp.ID] = true
		if !slices.Contains(sp.Operations, operation) {
			continue
		}
		if sp.Feature != "" && !enabled(sp.Feature) {
			continue
		}
		if _, dup := byID[sp.ID]; dup {
			return nil, fmt.Errorf("duplicate step %q", sp.ID)
		}
		if err := validate(s); err != nil {
			return nil, err
		}
		byID[sp.ID] = s
	}

	for id, s := range byID {
		sp := s.Spec()
		for _, dep := range slices.Concat(sp.Needs, sp.After) {
			if !known[dep] {
				return nil, fmt.Errorf("%s: unknown dependency %q", id, dep)
			}
			d, planned := byID[dep]
			if !planned {
				if slices.Contains(sp.Needs, dep) {
					return nil, fmt.Errorf("%s needs unplanned %q", id, dep)
				}
				continue
			}
			if d.Spec().Phase > sp.Phase {
				return nil, fmt.Errorf("%s depends on later phase step %q", id, dep)
			}
		}
	}

	pending := make([]Step, 0, len(byID))
	for _, s := range byID {
		pending = append(pending, s)
	}
	slices.SortFunc(pending, func(a, b Step) int {
		x, y := a.Spec(), b.Spec()
		if x.Phase != y.Phase {
			return int(x.Phase - y.Phase)
		}
		return strings.Compare(x.ID, y.ID)
	})

	// Repeatedly take the first step whose planned dependencies are done.
	done := map[string]bool{}
	ordered := make([]Step, 0, len(pending))
	for len(pending) > 0 {
		phase := pending[0].Spec().Phase
		i := slices.IndexFunc(pending, func(s Step) bool {
			sp := s.Spec()
			if sp.Phase != phase {
				return false
			}
			for _, dep := range slices.Concat(sp.Needs, sp.After) {
				if _, planned := byID[dep]; planned && !done[dep] {
					return false
				}
			}
			return true
		})
		if i < 0 {
			return nil, errors.New("dependency cycle")
		}
		ordered = append(ordered, pending[i])
		done[pending[i].Spec().ID] = true
		pending = slices.Delete(pending, i, i+1)
	}
	return ordered, nil
}

func validate(s Step) error {
	sp := s.Spec()
	switch {
	case sp.Timeout <= 0:
		return fmt.Errorf("%s: timeout required", sp.ID)
	case sp.OnError == Continue && (sp.Control || sp.Phase == Commit):
		return fmt.Errorf("%s: must abort on error", sp.ID)
	case sp.Phase == Reserve:
		if _, ok := s.(Compensator); !ok {
			return fmt.Errorf("%s: reserve step needs compensation", sp.ID)
		}
	}
	return nil
}
```

## Appendix B. Worked Example: Supplier Invoice

Operation `payables.invoice.process`:

| Step | Phase | Feature | Notes |
|---|---|---|---|
| `payables.validate` | validate | | |
| `payables.resolve_supplier` | enrich | | |
| `payables.resolve_accounts` | enrich | | |
| `payables.duplicate_check` | check | | Backed by a unique index |
| `procurement.three_way_match` | check | `procurement` | Control: variance rejects or requires |
| `budget.check` | check | `budget` | Control |
| `compliance.sanctions` | check | `compliance` | Control: fails closed |
| `tax.calculate` | compute | `tax` | |
| `tax.withholding` | compute | `tax.withholding` | needs `tax.calculate` |
| `ledger.build_entries` | compute | | after `tax.calculate`, `tax.withholding` |
| `approval.policy` | gate | `approvals` | Control |
| `budget.reserve` | reserve | `budget` | Releasable |
| `ledger.post` | commit | | |
| `payables.apply_advances` | commit | `receivables.advances` | Same transaction |
| `budget.consume` | commit | `budget` | needs `budget.reserve`; turns it into spend |
| `documents.archive` | dispatch | `documents` | |
| `banking.schedule_payment` | dispatch | `banking` | |
| `notifications.send` | dispatch | `notifications` | |

A tenant with no optional features gets six steps: validate, resolve supplier, resolve accounts, duplicate check, build entries, and post. A fully enabled tenant gets eighteen. The operation's code is the same for both.

`budget.consume` and `ledger.post` share one transaction, so a budget can never show money spent that the ledger does not.

**An approval run:**

```
t=0     submit -> checks pass, approval.policy requires -> suspended (202)
        nothing posted, nothing reserved
t=2d    controller approves digest D
        plan re-runs: supplier still valid, budget re-read, digest still D
        reserve -> commit -> outbox
t=2d+   archive, schedule payment, notify -> succeeded
```

## Appendix C. Changes from the Previous Draft

If an implementation follows the previous draft, check the first group first.

### C.1 Could Cause Wrong or Duplicate Business Data

| Previous behaviour | Problem | Now |
|---|---|---|
| Resume set "approved" without reading the decision | A denial could still post | [10.2](#102-resumption) |
| Approval hook never checked for an existing approval | Resume could suspend again, forever | Requirements and decisions |
| Optional steps swallowed errors, including a budget "hard block" | Controls failed open | [5.2](#52-outcomes-and-errors) |
| Condition evaluation errors skipped the step | Controls failed open | I5 |
| Idempotency was look-up then insert | Concurrent duplicates | [11.1](#111-request-level) |
| Journal written only at the end, sometimes asynchronously | Crash left no record | [8.3](#83-attempts-and-the-journal) |
| Ledger posted, then compensated if a later step failed | Unnecessary reversals | Commit point, I4 |
| Failed step itself was not compensated | Orphaned effects after timeouts | [9.3](#93-compensation) |
| Dry run fell back to real execution, and hooks ran normally | Previews could send or submit | [13](#13-preview-dry-run) |
| Duplicate check without a database constraint | Race condition | [11.3](#113-domain-level) |

### C.2 Would Fail at Runtime

| Previous behaviour | Problem |
|---|---|
| Parallel steps wrote shared maps | Data race; Go can abort on concurrent map writes |
| Typed values persisted as JSON, then type-asserted | Panic on resume |
| Conditions read `input.*` from a struct never exposed to them | Steps silently skipped |
| Wildcard "after every stage" hook was never looked up | Audit hook never fired |
| Cache invalidated by tenant prefix, keyed by operation | Invalidation matched nothing |
| Handler returned the ID of a different, pooled context | Clients polled the wrong operation |
| Compensation used a registry the pipeline did not hold, with mismatched names | Compensations missed |

### C.3 Design Improvements

- Numeric priority bands became phases with declared dependencies.
- Before/after hooks became controls, participants, and reactions.
- Money no longer passes through floating point.
- Tenant scripts can add strictness but cannot route execution.
- Product-specific UI schemas, wiring, and module paths were removed.

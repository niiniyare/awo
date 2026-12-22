// Package operation implements the Awo Operation Pipeline: the execution
// engine for multi-step business actions contributed by independent modules.
//
// # Where this sits
//
// The pipeline is a PLATFORM SERVICE, not part of the framework kernel. It
// composes kernel capabilities (tx, events/outbox, runtime/tenant, auth,
// migration) and is consumed by business applications (accounting,
// procurement, inventory, …). It deliberately does not know about any
// business module, and no business module may edit another to extend an
// operation — modules contribute steps to a phase (see [Registry]).
//
// It is NOT the entity lifecycle pipeline. runtime.Pipeline runs the CRUD
// hook sequence for one record mutation; this package runs a named business
// action that may span many records, suspend for a human decision, and
// publish external effects. The two are independent.
//
// It is NOT a workflow engine. workflow.WorkflowExecutor coordinates people
// and long-running processes; one link of such a process is one operation
// executed here. The pipeline depends only on ports ([DecisionRequester]),
// never on Temporal.
//
// # Model
//
// An operation is a sequence of steps, each owned by one module and belonging
// to exactly one of eight fixed phases:
//
//	VALIDATE → ENRICH → CHECK → COMPUTE → GATE → RESERVE → COMMIT → DISPATCH
//	|                                       |   |         |       |        |
//	+------------- no effects --------------+   +undoable-+ atomic+retried+
//	                                                      ^
//	                                                 commit point
//
// Steps communicate only through facts: typed, namespaced, immutable values.
// A step receives a read-only [Facts] view and returns new facts in its own
// `{step_id}.{name}` namespace. There is no mutable shared context object and
// no step-to-step call: a step cannot assume another module is installed.
//
// context.Context carries cancellation, deadlines and the active database
// transaction only. It is never persisted and never used as operation data.
//
// # Invariants
//
// The executor preserves the specification's invariants:
//
//	I1  No step before RESERVE produces an effect.
//	I2  An operation suspends only before RESERVE.
//	I3  The COMMIT phase is one atomic transaction.
//	I4  After the commit point, failures are retried or escalated — never
//	    automatically compensated.
//	I5  A control that errors, times out, or cannot evaluate is never
//	    treated as passed.
//	I6  Every state transition is durable before the executor acts on it.
//	I7  Every effect carries a stable idempotency key.
//
// Enforcement is split deliberately:
//
//   - [Registry.Validate] refuses, at startup, specs that could violate an
//     invariant at runtime (a RESERVE step with no compensator, a control
//     with on_error=continue, a COMMIT step that continues on error, a
//     missing timeout, an unknown or later-phase dependency, a duplicate id).
//   - [Registry.Plan] produces a deterministic, frozen plan.
//   - [Executor] enforces the phase effect rules, fact namespacing, fail-closed
//     control handling, and the single commit transaction.
//
// # What this package does not yet do
//
// Leasing, fencing-driven recovery of abandoned instances, resumption from a
// decision, preview, and tenant expression rules are NOT implemented. See
// [Executor] for the precise list. Do not describe deployments of this package
// as crash-safe: the journal and version fencing exist, but no recovery worker
// reads them.
package operation

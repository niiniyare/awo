package operation

import (
	"context"
	"time"
)

// OnError says what the executor does when a step MALFUNCTIONS — not what it
// does when a step returns a business refusal. A refusal is an outcome
// ([OutcomeReject]); no OnError setting can weaken one into a warning.
type OnError int

const (
	// Abort ends the operation. It is the zero value deliberately: a spec
	// author who thinks about nothing gets the safe behaviour.
	Abort OnError = iota

	// Continue records the malfunction and proceeds. Forbidden for controls
	// and for COMMIT steps — see [Registry.Validate].
	Continue
)

func (o OnError) String() string {
	if o == Continue {
		return "continue"
	}
	return "abort"
}

// Spec is a step's declaration. It is read at startup for validation and at
// planning time for selection and ordering; it must be a pure value with no
// dependency on request state.
type Spec struct {
	// ID is globally unique, `{module}.{name}`. It is also the step's fact
	// namespace and its journal identity, so it is durable: renaming a step
	// is a breaking change for any non-terminal instance whose frozen plan
	// names it.
	ID string

	// Version changes when behaviour changes incompatibly. A deployment MUST
	// keep every step version referenced by a non-terminal instance.
	Version int

	// Operations lists the operation keys this step joins. Explicit keys
	// only — there is no wildcard, because a step that silently joins a new
	// operation is a control nobody reviewed.
	Operations []OperationKey

	// Phase is the one phase this step belongs to.
	Phase Phase

	// Feature is an optional flag name. When the flag is off for the tenant,
	// the step is not planned at all (it does not run and skip).
	Feature string

	// Needs lists steps that MUST be planned and succeed before this one.
	// Planning fails if a needed step is not planned.
	Needs []string

	// After lists steps that run first IF they are planned. An absent step
	// in After is not an error — that is what makes a module's ordering
	// preference safe to express about a module that may not be installed.
	After []string

	// OnError is the malfunction policy. Zero value is Abort.
	OnError OnError

	// Control marks a step that can reject the operation or require a
	// decision. A control MUST use Abort (I5).
	Control bool

	// Timeout bounds one attempt. Required: a step with no deadline is a
	// control that can hang instead of failing closed.
	Timeout time.Duration

	// Produces optionally declares the facts this step writes. When set, the
	// executor rejects any fact the step writes that is not declared, or
	// whose encoded shape differs from the declaration.
	Produces []FactSpec
}

// Step is the unit of work. Implementations MUST be safe for concurrent use
// by different operations and MUST NOT hold per-operation state.
type Step interface {
	// Spec returns the step's declaration. It MUST return the same value on
	// every call: the registry validates it once and the planner trusts it.
	Spec() Spec

	// Run does the step's work.
	//
	// It returns a [Result] when it worked — including when it concluded
	// that the operation must be refused — and a non-nil error only when it
	// could not do its job at all. The two MUST NOT be conflated: an error
	// is a malfunction and is handled by OnError; a refusal is an outcome
	// and ends the operation regardless of OnError.
	//
	// env is read-only. ctx carries cancellation, the attempt deadline, and
	// — in COMMIT only — the active database transaction.
	Run(ctx context.Context, env Env) (Result, error)
}

// Compensator semantically reverses a RESERVE step's effect. It is REQUIRED
// for every step in PhaseReserve; the registry refuses to start without it.
//
// Compensate MUST be idempotent and MUST succeed when the original effect
// never happened: the executor compensates attempts whose outcome is unknown
// (started, no recorded result) as well as those that are known to have
// succeeded.
type Compensator interface {
	Compensate(ctx context.Context, env Env) error
}

// Previewer describes what Run would do, without effects. Optional.
//
// Preview is not wired into an executor path in this phase; the interface is
// declared so that RESERVE/COMMIT/DISPATCH steps can be written against it
// now. Safety will come from the executor refusing to call Run on those
// phases, never from each step remembering to test a flag.
type Previewer interface {
	Preview(ctx context.Context, env Env) (Result, error)
}

// compile-time assertions that the optional interfaces are satisfiable by a
// Step implementation without embedding anything.
var (
	_ = Compensator(nil)
	_ = Previewer(nil)
)

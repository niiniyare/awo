package operation

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ErrFenced is returned by a conditional write whose expected version no
// longer matches. It means another worker (or a recovered instance of this
// one) has advanced the operation, and this worker MUST stop: its lease, if
// it ever held one, is gone.
var ErrFenced = errors.New("operation: write refused, instance version changed (fenced)")

// ErrNoTransaction is returned by a store whose context carries no active
// transaction. The operation tables are tenant-scoped and protected by
// row-level security, which needs the transaction-scoped tenant context; a
// store that quietly fell back to an auto-commit connection would be writing
// with no tenant context at all.
var ErrNoTransaction = errors.New("operation: no active transaction in context")

// StateTransition is one durable state change, fenced on the version the
// caller last observed.
type StateTransition struct {
	OperationID uuid.UUID
	TenantID    uuid.UUID

	// FromVersion is the version the caller read. The write applies only if
	// the stored version still matches; otherwise it returns [ErrFenced]
	// having changed nothing.
	FromVersion int64

	// To is the new state.
	To State

	// ErrorCode is the terminal reason code, when there is one.
	ErrorCode string
}

// Store is the pipeline's persistence boundary.
//
// Every method writes through the transaction carried in ctx. The executor
// therefore wraps each durable step in the application's existing transaction
// boundary ([Transactor]), which is also what lets the commit phase put
// domain writes, the operation state change and the dispatch tasks in ONE
// transaction.
//
// Implementations must not widen a failed conditional write into a successful
// one: an UPDATE that matched no row is [ErrFenced], not nil.
type Store interface {
	// CreateInstance durably records an accepted instance with its frozen
	// plan and configuration snapshot. It must claim any idempotency key
	// atomically with the insert, so two concurrent requests carrying one
	// key cannot both execute.
	CreateInstance(ctx context.Context, inst *Instance) error

	// AppendAttempt appends one journal entry. Journal writes are
	// synchronous: a "fire and forget" log cannot support recovery or audit.
	AppendAttempt(ctx context.Context, a Attempt) error

	// SaveRequirements records the decisions an operation is waiting for.
	// Called in the same transaction as the transition to suspended.
	SaveRequirements(ctx context.Context, operationID, tenantID uuid.UUID, reqs []PersistedRequirement) error

	// Transition applies a fenced state change. It returns the new version.
	Transition(ctx context.Context, t StateTransition) (int64, error)
}

// PersistedRequirement is a [Requirement] with its absolute expiry resolved.
type PersistedRequirement struct {
	Requirement
	ExpiresAt time.Time
}

// Transactor is the application's existing transaction boundary.
//
// driver.EntityRepository[*def.EntityRecord] satisfies this interface, which
// is deliberate: the pipeline does not open its own transactions or own a
// connection pool. It composes the boundary the rest of Awo already uses, so
// a commit step calling an entity repository joins the same transaction
// rather than opening a second one.
type Transactor interface {
	// WithTx runs fn inside a database transaction. The ctx passed to fn
	// carries the transacted connection. A nested call joins the existing
	// transaction rather than starting another.
	WithTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// DispatchTask is one effect to be delivered after the commit.
type DispatchTask struct {
	// EffectKey is the stable idempotency key, `{operation_id}/{step_id}`.
	// It is identical across retries and recovery; consumers deduplicate on
	// it (I7).
	EffectKey string

	OperationID uuid.UUID
	TenantID    uuid.UUID
	StepID      string

	// Subject is the record the operation acted upon.
	Subject Subject

	// Payload is the task's data.
	Payload json.RawMessage
}

// DispatchSink receives the dispatch tasks of a committing operation.
//
// It is called INSIDE the commit transaction: a task must be persisted
// atomically with the business change, so that a crash immediately after the
// commit loses nothing. Awo's transactional outbox is the implementation —
// see [NewOutboxDispatch]. There is deliberately no second outbox.
type DispatchSink interface {
	Enqueue(ctx context.Context, task DispatchTask) error
}

// DecisionRequester asks an external system — typically the workflow engine —
// to collect the decisions a suspended operation is waiting for.
//
// It is a port, not an implementation: the pipeline must not depend on
// Temporal. Request MUST be idempotent on (operationID, requirement id,
// digest), and is intended to be invoked from a dispatch task written with
// the suspension, so that a decision can never arrive before the suspended
// state exists.
//
// No implementation is wired in this phase.
type DecisionRequester interface {
	Request(ctx context.Context, operationID uuid.UUID, r PersistedRequirement) error
}

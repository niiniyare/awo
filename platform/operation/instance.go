package operation

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// State is an operation instance's durable state.
//
//	                  +----------+
//	                  | accepted |
//	                  +----+-----+
//	                       v            decision approved
//	                  +---------+ <-----------------------+
//	                  | running |                         |
//	                  +----+----+ -----------------> +-----------+
//	                       |        requirement      | suspended |
//	          +------------+-----------+             +-----+-----+
//	          | commit ok              | reject/error      | denied/expired
//	          v                        v                   v
//	    +-----------+           +--------------+    rejected / cancelled
//	    | committed |           | compensating |
//	    +-----+-----+           +------+-------+
//	          | dispatch done          | done
//	          v                        v
//	    +-----------+          rejected / failed
//	    | succeeded |
//	    +-----------+
//
//	compensation or dispatch exhausted --> needs_intervention
type State string

const (
	// StateAccepted means the instance is durable and planned, nothing has run.
	StateAccepted State = "accepted"

	// StateRunning means a worker is advancing it.
	StateRunning State = "running"

	// StateSuspended means it is waiting for a decision. Nothing is reserved
	// and nothing is committed (I2).
	StateSuspended State = "suspended"

	// StateCommitted means the business change HAS happened. Follow-up
	// dispatch work may still be outstanding. A client must never resubmit
	// a committed operation, and a UI must never show it as failed.
	StateCommitted State = "committed"

	// StateCompensating means reserved effects are being released.
	StateCompensating State = "compensating"

	// StateSucceeded is terminal: committed and all dispatch work done.
	StateSucceeded State = "succeeded"

	// StateRejected is terminal: refused on business grounds.
	StateRejected State = "rejected"

	// StateFailed is terminal: malfunctioned before the commit point.
	StateFailed State = "failed"

	// StateCancelled is terminal: cancelled while suspended.
	StateCancelled State = "cancelled"

	// StateNeedsIntervention requires a person and MUST raise an alert.
	StateNeedsIntervention State = "needs_intervention"
)

// Terminal reports whether no further automatic progress is possible.
func (s State) Terminal() bool {
	switch s {
	case StateSucceeded, StateRejected, StateFailed, StateCancelled:
		return true
	}
	return false
}

// Valid reports whether s is a defined state.
func (s State) Valid() bool {
	switch s {
	case StateAccepted, StateRunning, StateSuspended, StateCommitted,
		StateCompensating, StateSucceeded, StateRejected, StateFailed,
		StateCancelled, StateNeedsIntervention:
		return true
	}
	return false
}

// Instance is one durable execution of an operation.
type Instance struct {
	// ID is assigned at acceptance and never reused.
	ID uuid.UUID

	// TenantID and InitiatorID are taken from the authenticated execution
	// context, never from the payload.
	TenantID    uuid.UUID
	InitiatorID uuid.UUID

	// Key is the operation key.
	Key OperationKey

	// Subject is the record acted upon.
	Subject Subject

	// Input is the schema-versioned request payload.
	Input json.RawMessage

	// Plan is frozen at acceptance.
	Plan *Plan

	// Config is the flags and settings snapshot the plan was frozen against.
	Config Config

	// State is the current durable state.
	State State

	// Version increments on every write and is the fencing token: a worker
	// whose lease expired writes with a stale version and is refused.
	Version int64

	// IdempotencyKey is the client-supplied request key, if any.
	IdempotencyKey string

	// Fingerprint is a hash of the canonical request, used to detect a
	// reused idempotency key carrying a different payload.
	Fingerprint Hash

	// ErrorCode is the terminal reason code, if any.
	ErrorCode string

	CreatedAt time.Time
	UpdatedAt time.Time
}

// Attempt is one journal entry: a step attempt's start or its result.
//
// The journal is append-only and is the source of truth for what happened. An
// attempt with a "started" record and no result record has an UNKNOWN OUTCOME
// and must be compensated, not assumed to have failed.
type Attempt struct {
	OperationID uuid.UUID
	TenantID    uuid.UUID

	// Seq orders entries within one operation, from 1.
	Seq int64

	StepID      string
	StepVersion int
	Phase       Phase

	// Event is one of the AttemptEvent constants.
	Event AttemptEvent

	// Detail carries the outcome's code, message, reason, warnings or error
	// text. It must not carry secrets; inputs and journal detail can contain
	// personal or financial data and are subject to retention and redaction.
	Detail map[string]any

	OccurredAt time.Time
}

// AttemptEvent is the kind of journal entry.
type AttemptEvent string

const (
	// EventStarted is written BEFORE invoking a step that can produce an
	// effect. It is what makes an unknown outcome detectable.
	EventStarted AttemptEvent = "started"

	EventOK      AttemptEvent = "ok"
	EventSkip    AttemptEvent = "skip"
	EventReject  AttemptEvent = "reject"
	EventRequire AttemptEvent = "require"
	EventError   AttemptEvent = "error"

	// EventCompensated records a compensator run and its result.
	EventCompensated AttemptEvent = "compensated"
)

// ExecutionResult is what Execute returns to its caller.
type ExecutionResult struct {
	// OperationID identifies the durable instance. It is always set once the
	// instance was accepted, including for rejections and failures, so the
	// caller can always point an operator at the journal.
	OperationID uuid.UUID

	// State is the state the instance was left in.
	State State

	// Plan is the frozen plan, for display.
	Plan *Plan

	// Facts is the accumulated fact set. Empty for a rejection that happened
	// before any fact was produced.
	Facts Facts

	// Code and Message carry a rejection's reason.
	Code    string
	Message string

	// RejectedBy names the step that refused, when State is rejected.
	RejectedBy string

	// Requirements are the decisions this operation is waiting for, when
	// State is suspended.
	Requirements []Requirement

	// Warnings collects advisory findings from every step.
	Warnings []string

	// Skipped maps step id to the reason it did not apply.
	Skipped map[string]string

	// DispatchTasks are the effects enqueued atomically with the commit.
	DispatchTasks []DispatchTask
}

// Rejected reports whether the operation was refused on business grounds.
func (r *ExecutionResult) Rejected() bool { return r.State == StateRejected }

// Committed reports whether the business change happened.
func (r *ExecutionResult) Committed() bool {
	return r.State == StateCommitted || r.State == StateSucceeded
}

func (r *ExecutionResult) String() string {
	return fmt.Sprintf("operation %s: %s", r.OperationID, r.State)
}

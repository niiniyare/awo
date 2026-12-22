package operation

import (
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

// Subject is the record an operation acts upon.
type Subject struct {
	// Type is the subject's entity name, e.g. "finance_invoice".
	Type string `json:"type"`

	// ID is the record's primary key.
	ID uuid.UUID `json:"id"`

	// Version is the record version the operation was planned against. The
	// commit asserts it is unchanged, so a concurrent edit cannot be
	// silently overwritten by a decision taken two days ago.
	Version int64 `json:"version"`
}

// Config is the tenant configuration a plan is frozen against: which optional
// features are on, and the settings controls read. It is snapshotted at
// acceptance so that a configuration change cannot alter an instance in
// flight — disabling a feature must not silently remove a pending approval.
type Config struct {
	Features map[string]bool   `json:"features,omitempty"`
	Settings map[string]string `json:"settings,omitempty"`
}

// Enabled reports whether a feature flag is on. An unset flag is off: an
// optional step is planned only when its feature is explicitly enabled.
func (c Config) Enabled(feature string) bool { return c.Features[feature] }

// Setting returns a setting value, or fallback when unset.
func (c Config) Setting(key, fallback string) string {
	if v, ok := c.Settings[key]; ok {
		return v
	}
	return fallback
}

// Env is everything one step attempt may see.
//
// It is passed by value and every reference type inside it is either immutable
// ([Facts]) or unexported and reachable only through an accessor, so a step
// cannot reach shared state through it. There is deliberately no mutable
// "operation context" object: the previous design's shared context was how
// parallel steps raced on one map and how one tenant's data leaked into
// another's request through pooling.
//
// The database transaction is NOT a field here. Awo carries transactions via
// context.Context (package tx), and the executor supplies a transacted ctx to
// COMMIT steps only; a step reaches it with tx.QuerierFromContext(ctx). InTx
// reports whether that is the case, so a step can assert it rather than
// silently writing on an auto-commit connection.
type Env struct {
	// OperationID identifies this durable execution.
	OperationID uuid.UUID

	// TenantID and InitiatorID come from the authenticated execution
	// context. They are never read from the operation input.
	TenantID    uuid.UUID
	InitiatorID uuid.UUID

	// Key is the operation being executed.
	Key OperationKey

	// Subject is the record acted upon.
	Subject Subject

	// Input is the schema-versioned request payload.
	Input json.RawMessage

	// Facts is the read-only accumulated fact set.
	Facts Facts

	// EffectKey is this step's stable idempotency key,
	// `{operation_id}/{step_id}`. It is identical across retries and
	// recovery, which is what lets an external consumer deduplicate (I7).
	EffectKey string

	// StepID is the running step's id, and the namespace its facts must use.
	StepID string

	// Phase is the running step's phase.
	Phase Phase

	// inTx records whether ctx carries the commit transaction.
	inTx bool

	// config is unexported so a step cannot mutate the snapshot every other
	// step in the operation reads.
	config Config
}

// Setting returns a tenant setting from the frozen configuration snapshot.
func (e Env) Setting(key, fallback string) string { return e.config.Setting(key, fallback) }

// Feature reports whether a feature flag was enabled when the plan was frozen.
func (e Env) Feature(name string) bool { return e.config.Enabled(name) }

// InTx reports whether the step is running inside the commit transaction.
func (e Env) InTx() bool { return e.inTx }

// DecodeInput decodes the operation input into T.
func DecodeInput[T any](e Env) (T, error) {
	var v T
	if len(e.Input) == 0 {
		return v, fmt.Errorf("operation: input is empty")
	}
	if err := json.Unmarshal(e.Input, &v); err != nil {
		return v, fmt.Errorf("operation: decode input: %w", err)
	}
	return v, nil
}

// NewTestEnv builds an Env for unit-testing one step in isolation.
//
// Steps are the part of a pipeline most worth unit-testing — a control's
// behaviour under each configured mode, for instance — and they should not
// need an executor, a database or a registry to be tested. Production code
// never calls this: the executor builds its own Env per attempt.
func NewTestEnv(stepID string, input any, facts Output, settings map[string]string) Env {
	raw, err := json.Marshal(input)
	if err != nil {
		panic(fmt.Sprintf("operation.NewTestEnv: marshal input: %v", err))
	}
	opID := uuid.New()
	return Env{
		OperationID: opID,
		TenantID:    uuid.New(),
		InitiatorID: uuid.New(),
		Key:         OperationKey("test.subject.action"),
		Subject:     Subject{Type: "test_subject", ID: uuid.New()},
		Input:       raw,
		Facts:       NewFacts(facts),
		EffectKey:   effectKey(opID, stepID),
		StepID:      stepID,
		config:      Config{Settings: settings},
	}
}

// effectKey is the stable idempotency key for one step's effect within one
// operation (I7). It must not include an attempt number: the point is that
// every attempt and every recovery of the same step presents the same key.
func effectKey(operationID uuid.UUID, stepID string) string {
	return operationID.String() + "/" + stepID
}

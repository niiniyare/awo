package operation

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"
)

// Outcome is what a step concluded. It is distinct from an error: an error
// means the step could not do its job, an outcome means it did.
type Outcome int

const (
	// OutcomeInvalid is the zero value. A zero Result is NOT a pass — a step
	// that returns Result{} with a nil error is a bug, and the executor
	// treats it as one rather than as success.
	OutcomeInvalid Outcome = iota

	// OutcomeOK means done; any facts are attached.
	OutcomeOK

	// OutcomeSkip means not applicable to this input. Recorded with its
	// reason and execution continues.
	OutcomeSkip

	// OutcomeReject is a business refusal. The operation ends as rejected
	// (after compensating anything already reserved).
	OutcomeReject

	// OutcomeRequire asks for a decision. Valid only in CHECK and GATE.
	OutcomeRequire
)

var outcomeNames = [...]string{
	OutcomeInvalid: "invalid",
	OutcomeOK:      "ok",
	OutcomeSkip:    "skip",
	OutcomeReject:  "reject",
	OutcomeRequire: "require",
}

func (o Outcome) String() string {
	if o < 0 || int(o) >= len(outcomeNames) {
		return fmt.Sprintf("outcome(%d)", int(o))
	}
	return outcomeNames[o]
}

// Requirement records a decision the operation needs before it can proceed.
type Requirement struct {
	// ID identifies the requirement within the operation, e.g.
	// "budget.override". A decision satisfies a requirement only if both the
	// ID and the Digest match.
	ID string `json:"id"`

	// Role names who may decide. Either Role or Principals must be set.
	Role string `json:"role,omitempty"`

	// Principals names specific deciders, when the requirement is not
	// role-based.
	Principals []string `json:"principals,omitempty"`

	// Quorum is how many approvals are needed. Zero means one.
	Quorum int `json:"quorum,omitempty"`

	// Digest binds the requirement to the exact facts the approver relies
	// on. If the subject changes during the wait, the old approval does not
	// apply and a new one is requested. Use [Digest] to compute it over a
	// struct holding every material value.
	Digest Hash `json:"digest"`

	// ExpiresIn bounds the wait. Every requirement MUST expire; the executor
	// rejects one with a non-positive value rather than suspending forever.
	ExpiresIn time.Duration `json:"expires_in"`
}

// Hash is a 32-byte digest rendered as hex in JSON, so that a digest written
// to the journal is readable by an operator comparing it with a decision.
type Hash [sha256.Size]byte

func (h Hash) String() string { return fmt.Sprintf("%x", h[:]) }

// MarshalText implements encoding.TextMarshaler.
func (h Hash) MarshalText() ([]byte, error) { return []byte(h.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (h *Hash) UnmarshalText(b []byte) error {
	if len(b) != sha256.Size*2 {
		return fmt.Errorf("operation: digest must be %d hex characters, got %d", sha256.Size*2, len(b))
	}
	for i := 0; i < sha256.Size; i++ {
		var v byte
		if _, err := fmt.Sscanf(string(b[i*2:i*2+2]), "%02x", &v); err != nil {
			return fmt.Errorf("operation: digest: %w", err)
		}
		h[i] = v
	}
	return nil
}

// Digest hashes the JSON encoding of v. Pass a struct or map holding every
// material value the approver relies on, with a deterministic order for any
// slices.
//
// Unlike the specification's reference helper this returns an error instead
// of panicking: a step computing a digest over domain data it was handed
// should fail that attempt, not take the process down.
func Digest(v any) (Hash, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return Hash{}, fmt.Errorf("operation: digest: %w", err)
	}
	return sha256.Sum256(b), nil
}

// Result is what a step returns when it worked.
type Result struct {
	// Outcome is what the step concluded. Required — the zero value is
	// rejected by the executor.
	Outcome Outcome

	// Code is a stable machine-readable reason, e.g. "BUDGET_EXCEEDED".
	// Required for OutcomeReject.
	Code string

	// Message is human-readable detail. For OutcomeSkip it is the reason the
	// step did not apply, which is what an operator reads in the journal.
	Message string

	// Warnings carry advisory findings that did not change the outcome.
	Warnings []string

	// Facts are the facts produced, all inside the step's own namespace.
	Facts Output

	// Requirement is set only for OutcomeRequire.
	Requirement *Requirement
}

// OK reports success with no facts.
func OK() Result { return Result{Outcome: OutcomeOK} }

// OKWith reports success carrying facts.
func OKWith(facts Output) Result { return Result{Outcome: OutcomeOK, Facts: facts} }

// Skip records that the step does not apply to this input, with the reason
// an operator will read in the journal.
func Skip(why string) Result { return Result{Outcome: OutcomeSkip, Message: why} }

// Reject refuses the operation on business grounds.
func Reject(code, msg string) Result {
	return Result{Outcome: OutcomeReject, Code: code, Message: msg}
}

// Warn reports success with an advisory finding attached. It is deliberately
// not a weaker rejection: a tenant configuring a control to "warn" is choosing
// to let the operation through.
func Warn(code, msg string) Result {
	return Result{Outcome: OutcomeOK, Warnings: []string{code + ": " + msg}}
}

// Require asks for a decision. The executor — not the step — decides whether
// an existing decision already satisfies it.
func Require(r Requirement) Result {
	return Result{Outcome: OutcomeRequire, Requirement: &r}
}

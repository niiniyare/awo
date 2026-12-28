// Package idempotency makes a repeated request produce one business effect.
//
// # Why this is not a cache
//
// ADR-027 moved idempotency from Redis to PostgreSQL for one reason: a Redis
// key cannot be claimed inside the transaction that performs the mutation, so
// the claim and the mutation can disagree under failure — the key recorded
// and the mutation rolled back, or the mutation committed and the key write
// lost. Either way a retry does the wrong thing, and no amount of
// reconciliation afterwards can tell the two cases apart. The claim therefore
// lives in the same transaction as the business write, its audit record and
// its outbox event: all five commit, or none do.
//
// # Identity
//
// A key alone is not an identity. The same literal key from two tenants, two
// principals, or against two different operations must not collide — a
// client that reuses "retry-1" across endpoints would otherwise be handed an
// unrelated operation's result. See [Identity].
package idempotency

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// DefaultTTL is how long a completed record stays replayable (ADR-027).
// After it expires the key may be claimed again, which is correct: a client
// retrying a day later is making a new request, not continuing an old one.
const DefaultTTL = 24 * time.Hour

// Identity is what makes two requests "the same request".
//
// All four parts are load-bearing:
//
//   - TenantID: keys are client-chosen, so two tenants will collide by
//     accident. Without it, tenant B retrying "order-1" could be handed
//     tenant A's result — a cross-tenant data leak dressed as a replay.
//   - ActorID: a replay returns a previous response. Scoping to the
//     authenticated principal means one user can never be handed another's
//     result, whatever key they guess. Derived from the authenticated
//     context, never from the request body.
//   - Operation: the same key against "create invoice" and "cancel invoice"
//     are different requests. Without this, the second is answered with the
//     first's result.
//   - Key: the client's own value.
type Identity struct {
	TenantID  uuid.UUID
	ActorID   uuid.UUID
	Operation string
	Key       string
}

// Status is the lifecycle of a claim.
type Status string

const (
	// StatusInProgress is written when the claim is taken. It is only ever
	// visible to the claiming transaction: the row becomes visible to anyone
	// else at commit, by which time [Store.Complete] has moved it to
	// completed. A committed in_progress row therefore means something
	// unusual — see Outcome's doc.
	StatusInProgress Status = "in_progress"

	// StatusCompleted is written before commit, alongside the result.
	StatusCompleted Status = "completed"
)

// Outcome tells the caller what to do next.
type Outcome int

const (
	// OutcomeClaimed: this caller owns the operation and must execute it,
	// then call [Store.Complete] before committing.
	OutcomeClaimed Outcome = iota

	// OutcomeReplay: the same identity and the same request already
	// completed. Return the stored result without executing anything.
	OutcomeReplay

	// OutcomeConflict: the same identity arrived with a DIFFERENT request.
	// This is a client error, not a replay — answering it with the stored
	// result would silently discard the new request's intent. Refuse it.
	OutcomeConflict

	// OutcomeInProgress: a committed in_progress row exists. The claim and
	// the mutation share a transaction, so this state is not reachable by an
	// ordinary concurrent request — a second caller either waits for the
	// first to commit (and then sees completed) or finds the row gone after
	// a rollback. It is surfaced rather than ignored so that a genuinely
	// stuck record is visible instead of being mistaken for a conflict.
	OutcomeInProgress
)

func (o Outcome) String() string {
	switch o {
	case OutcomeClaimed:
		return "claimed"
	case OutcomeReplay:
		return "replay"
	case OutcomeConflict:
		return "conflict"
	case OutcomeInProgress:
		return "in_progress"
	default:
		return "unknown"
	}
}

// Record is a stored claim and, once completed, the response to replay.
type Record struct {
	Identity
	RequestHash string
	Status      Status
	StatusCode  int
	Result      []byte // canonical JSON of the original response body
	CreatedAt   time.Time
	CompletedAt *time.Time
	ExpiresAt   time.Time
}

// Store persists claims. Every method participates in the caller's
// transaction, which is the whole point: an implementation that opened its
// own connection would reintroduce exactly the split ADR-027 removed.
type Store interface {
	// Claim attempts to take ownership of id for a request whose canonical
	// fingerprint is requestHash.
	//
	// It must be called inside the transaction that will perform the
	// mutation. The returned Record is non-nil for OutcomeReplay and
	// OutcomeConflict.
	Claim(ctx context.Context, id Identity, requestHash string, ttl time.Duration) (Outcome, *Record, error)

	// Complete records the result against a claim this transaction owns.
	// Call it before committing; the row becomes visible to other
	// transactions only at that commit, already completed.
	Complete(ctx context.Context, id Identity, statusCode int, result []byte) error
}

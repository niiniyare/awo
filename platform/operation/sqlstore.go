package operation

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"awo.so/awo/tx"
)

// SQLStore is the PostgreSQL [Store].
//
// Every write goes through tx.Querier taken from the context — the same
// mechanism audit.TransactionalWriter and outbox.OutboxWriter use — so this
// file imports no database driver. There is deliberately no pool fallback:
// the operation tables carry row-level security keyed on the
// transaction-scoped tenant context, and a write that quietly ran on an
// auto-commit connection would be a write with no tenant context at all.
type SQLStore struct{}

// NewSQLStore returns the PostgreSQL store.
func NewSQLStore() *SQLStore { return &SQLStore{} }

var _ Store = (*SQLStore)(nil)

func querier(ctx context.Context) (tx.Querier, error) {
	q, ok := tx.QuerierFromContext(ctx)
	if !ok {
		return nil, ErrNoTransaction
	}
	return q, nil
}

// CreateInstance inserts the accepted instance with its frozen plan and
// configuration snapshot.
//
// The idempotency key is claimed by the insert itself: the unique index on
// (tenant_id, operation_key, idempotency_key) means two concurrent requests
// carrying one key cannot both produce an instance. A "look up, then insert"
// sequence would let both through.
func (s *SQLStore) CreateInstance(ctx context.Context, inst *Instance) error {
	q, err := querier(ctx)
	if err != nil {
		return err
	}
	if inst == nil || inst.ID == uuid.Nil {
		return fmt.Errorf("operation: CreateInstance: instance id is required")
	}
	if inst.TenantID == uuid.Nil {
		return fmt.Errorf("operation: CreateInstance: tenant id is required")
	}

	planJSON, err := json.Marshal(inst.Plan)
	if err != nil {
		return fmt.Errorf("operation: CreateInstance: encode plan: %w", err)
	}
	configJSON, err := json.Marshal(inst.Config)
	if err != nil {
		return fmt.Errorf("operation: CreateInstance: encode config: %w", err)
	}
	input := inst.Input
	if len(input) == 0 {
		input = json.RawMessage(`null`)
	}

	n, err := q.ExecSQL(ctx, `
INSERT INTO platform_operation (
    id, tenant_id, initiator_id, operation_key,
    subject_type, subject_id, subject_version,
    state, input, plan, config_snapshot,
    idempotency_key, fingerprint, version, created_at, updated_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		inst.ID, inst.TenantID, inst.InitiatorID, string(inst.Key),
		inst.Subject.Type, inst.Subject.ID, inst.Subject.Version,
		string(inst.State), []byte(input), planJSON, configJSON,
		nullIfEmpty(inst.IdempotencyKey), inst.Fingerprint[:], inst.Version,
		inst.CreatedAt, inst.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("operation: CreateInstance: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("operation: CreateInstance: inserted %d rows, want 1", n)
	}
	return nil
}

// AppendAttempt appends one journal entry.
func (s *SQLStore) AppendAttempt(ctx context.Context, a Attempt) error {
	q, err := querier(ctx)
	if err != nil {
		return err
	}
	detail, err := json.Marshal(a.Detail)
	if err != nil {
		return fmt.Errorf("operation: AppendAttempt: encode detail: %w", err)
	}
	_, err = q.ExecSQL(ctx, `
INSERT INTO platform_operation_attempt (
    operation_id, tenant_id, seq, step_id, step_version, phase, event, detail, occurred_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		a.OperationID, a.TenantID, a.Seq, a.StepID, a.StepVersion,
		a.Phase.String(), string(a.Event), detail, a.OccurredAt,
	)
	if err != nil {
		return fmt.Errorf("operation: AppendAttempt: %w", err)
	}
	return nil
}

// SaveRequirements records what the operation is waiting for.
func (s *SQLStore) SaveRequirements(ctx context.Context, operationID, tenantID uuid.UUID, reqs []PersistedRequirement) error {
	q, err := querier(ctx)
	if err != nil {
		return err
	}
	for _, r := range reqs {
		rule, err := json.Marshal(struct {
			Role       string   `json:"role,omitempty"`
			Principals []string `json:"principals,omitempty"`
			Quorum     int      `json:"quorum,omitempty"`
		}{r.Role, r.Principals, r.Quorum})
		if err != nil {
			return fmt.Errorf("operation: SaveRequirements: encode rule: %w", err)
		}
		digest := r.Digest
		_, err = q.ExecSQL(ctx, `
INSERT INTO platform_operation_requirement (
    operation_id, tenant_id, requirement_id, digest, rule, expires_at
) VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (operation_id, requirement_id, digest) DO NOTHING`,
			operationID, tenantID, r.ID, digest[:], rule, r.ExpiresAt,
		)
		if err != nil {
			return fmt.Errorf("operation: SaveRequirements: %w", err)
		}
	}
	return nil
}

// Transition applies a fenced state change and returns the new version.
//
// The UPDATE is conditional on the version the caller last observed. A worker
// that resumed after losing its lease writes with a stale version, matches no
// row, and gets [ErrFenced] — it must not then "try again with the current
// version", which is precisely the write fencing exists to refuse.
func (s *SQLStore) Transition(ctx context.Context, t StateTransition) (int64, error) {
	q, err := querier(ctx)
	if err != nil {
		return 0, err
	}
	if !t.To.Valid() {
		return 0, fmt.Errorf("operation: Transition: invalid state %q", t.To)
	}
	n, err := q.ExecSQL(ctx, `
UPDATE platform_operation
   SET state      = $1,
       error_code = COALESCE(NULLIF($2, ''), error_code),
       version    = version + 1,
       updated_at = now()
 WHERE id = $3
   AND tenant_id = $4
   AND version = $5`,
		string(t.To), t.ErrorCode, t.OperationID, t.TenantID, t.FromVersion,
	)
	if err != nil {
		return 0, fmt.Errorf("operation: Transition to %s: %w", t.To, err)
	}
	if n == 0 {
		return 0, fmt.Errorf("operation: transition to %s for %s: %w", t.To, t.OperationID, ErrFenced)
	}
	return t.FromVersion + 1, nil
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	pgxpool "github.com/jackc/pgx/v5/pgxpool"
)

// HistoryEntry is a single audit event in a document's timeline.
// It is the response element for the GET /:id/history endpoint.
type HistoryEntry struct {
	ID            uuid.UUID      `json:"id"`
	ActorID       *uuid.UUID     `json:"actor_id,omitempty"`
	Action        string         `json:"action"`
	OccurredAt    time.Time      `json:"occurred_at"`
	ChangedFields []string       `json:"changed_fields,omitempty"`
	Before        map[string]any `json:"before,omitempty"`
	After         map[string]any `json:"after,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// ErrTenantRequired is returned when a history query is attempted without a
// concrete tenant. It exists so the caller cannot accidentally turn a missing
// tenant into an unscoped, cross-tenant query: there is deliberately no code
// path through [Queryer] that omits the tenant predicate.
var ErrTenantRequired = errors.New("audit: a non-nil tenant ID is required for history queries")

// Queryer retrieves audit history for a specific entity record, scoped to one
// tenant.
//
// # Why the tenant is an explicit parameter
//
// platform_audit_log is a global, RLS-free table by deliberate architectural
// decision (ADR-018, Frozen; docs/12-audit/AUDIT_STORAGE.md §5 — "Do NOT add
// RLS policies to platform_audit_log"). That decision assigns tenant scoping
// for reads to the application layer: "Tenant scoping for reads is applied at
// the application layer by the audit query handler."
//
// That mandated application-layer filter was never implemented. Until it was
// added here, History filtered on (entity_name, record_id) only while its own
// documentation claimed "RLS on the connection already restricts results to
// the current tenant" — RLS that migration 001 explicitly DISABLEs. The result
// was verified cross-tenant disclosure of before_data/after_data row snapshots
// to any caller holding an entity-level read permission and a record UUID.
//
// The tenant is therefore a required argument rather than something read from
// ambient context: it makes the filter impossible to forget at a call site and
// impossible to satisfy with uuid.Nil.
//
// Implementations must be safe for concurrent use.
//
// # Cross-tenant compliance reads
//
// ADR-018 anticipates platform-admin compliance queries spanning tenants.
// This interface deliberately does NOT serve them — it fails closed instead.
// Such access must arrive as a separate, explicitly-named method with its own
// authorization gate, so that cross-tenant reads can never be reached by the
// ordinary per-record history route. No such caller exists today, so none is
// provided here.
type Queryer interface {
	// History returns audit entries for the given entity record belonging to
	// tenantID, in chronological order (oldest first). limit 0 means no
	// server-side limit.
	//
	// tenantID must be non-nil; implementations return [ErrTenantRequired]
	// for uuid.Nil rather than widening the query.
	History(ctx context.Context, tenantID uuid.UUID, entityName string, recordID uuid.UUID, limit int) ([]HistoryEntry, error)
}

// NoopQueryer returns empty history without error.
// Use as the default when audit querying is not configured (e.g. dev/test).
type NoopQueryer struct{}

// History implements Queryer. Always returns nil, nil.
func (NoopQueryer) History(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, _ int) ([]HistoryEntry, error) {
	return nil, nil
}

// PoolQueryer is a Queryer backed directly by a pgxpool.Pool.
// Construct one with NewPoolQueryer and pass it to router.RegisterOptions.AuditQueryer.
type PoolQueryer struct {
	pool *pgxpool.Pool
}

// NewPoolQueryer returns a PoolQueryer backed by pool.
// Panics if pool is nil to surface misconfiguration early.
func NewPoolQueryer(pool *pgxpool.Pool) *PoolQueryer {
	if pool == nil {
		panic("audit.NewPoolQueryer: pool must not be nil")
	}
	return &PoolQueryer{pool: pool}
}

// History queries platform_audit_log for all entries matching
// (tenantID, entityName, recordID) ordered chronologically (oldest first).
//
// The tenant_id predicate is the sole enforcement boundary for this read:
// platform_audit_log carries no RLS by design (ADR-018), so there is no
// database-level backstop here and the predicate below is load-bearing.
// It must never be made conditional.
//
// limit 0 means no LIMIT clause is added; the caller receives all matching
// rows. Use a non-zero limit for UI pagination (default: 100, max: 500
// enforced by the HTTP handler).
func (q *PoolQueryer) History(ctx context.Context, tenantID uuid.UUID, entityName string, recordID uuid.UUID, limit int) ([]HistoryEntry, error) {
	return queryHistory(ctx, q.pool, tenantID, entityName, recordID, limit)
}

// queryHistory is the shared SQL execution for all Queryer implementations.
func queryHistory(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, entityName string, recordID uuid.UUID, limit int) ([]HistoryEntry, error) {
	// Fail closed. A nil tenant must never degrade into an unscoped query:
	// that is precisely the shape of the disclosure this filter closes.
	if tenantID == uuid.Nil {
		return nil, ErrTenantRequired
	}

	query := `
SELECT
    id,
    actor_id,
    operation,
    created_at,
    changed_fields,
    before_data,
    after_data,
    context
FROM platform_audit_log
WHERE tenant_id   = $1
  AND entity_name = $2
  AND record_id   = $3
ORDER BY created_at ASC`

	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}

	rows, err := pool.Query(ctx, query, tenantID, entityName, recordID)
	if err != nil {
		return nil, fmt.Errorf("audit.Queryer.History: query: %w", err)
	}
	defer rows.Close()

	var entries []HistoryEntry
	for rows.Next() {
		var e HistoryEntry
		var actorID *uuid.UUID
		var changedFields []string
		var beforeRaw, afterRaw, metaRaw []byte

		if err := rows.Scan(
			&e.ID,
			&actorID,
			&e.Action,
			&e.OccurredAt,
			&changedFields,
			&beforeRaw,
			&afterRaw,
			&metaRaw,
		); err != nil {
			return nil, fmt.Errorf("audit.Queryer.History: scan: %w", err)
		}
		e.ActorID = actorID
		e.ChangedFields = changedFields
		if len(beforeRaw) > 0 {
			if err := json.Unmarshal(beforeRaw, &e.Before); err != nil {
				return nil, fmt.Errorf("audit.Queryer.History: unmarshal before_data: %w", err)
			}
		}
		if len(afterRaw) > 0 {
			if err := json.Unmarshal(afterRaw, &e.After); err != nil {
				return nil, fmt.Errorf("audit.Queryer.History: unmarshal after_data: %w", err)
			}
		}
		if len(metaRaw) > 0 {
			if err := json.Unmarshal(metaRaw, &e.Metadata); err != nil {
				return nil, fmt.Errorf("audit.Queryer.History: unmarshal context: %w", err)
			}
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit.Queryer.History: rows: %w", err)
	}
	return entries, nil
}

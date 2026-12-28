package pgx

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	pgxlib "github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/idempotency"
)

// IdempotencyStore is the PostgreSQL implementation of
// [idempotency.Store].
//
// Every statement runs on the connection already in the caller's context, so
// the claim, the business mutation, its audit record and its outbox event
// share one transaction. A store that opened its own connection would
// reintroduce precisely the split ADR-027 removed.
type IdempotencyStore struct {
	pool *pgxpool.Pool
}

// NewIdempotencyStore returns a store over pool. The pool is the fallback
// for a caller with no active transaction; in practice every caller has one,
// because claiming outside the mutation's transaction is the bug this
// replaces.
func NewIdempotencyStore(pool *pgxpool.Pool) *IdempotencyStore {
	if pool == nil {
		panic("pgx.NewIdempotencyStore: pool must not be nil")
	}
	return &IdempotencyStore{pool: pool}
}

var _ idempotency.Store = (*IdempotencyStore)(nil)

const claimSQL = `
INSERT INTO platform_idempotency_key
    (tenant_id, actor_id, operation, idempotency_key, request_hash, status, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (tenant_id, actor_id, operation, idempotency_key) DO NOTHING
RETURNING id`

const readSQL = `
SELECT request_hash, status, COALESCE(status_code, 0), COALESCE(result, 'null'::jsonb),
       created_at, completed_at, expires_at
  FROM platform_idempotency_key
 WHERE tenant_id = $1 AND actor_id = $2 AND operation = $3 AND idempotency_key = $4`

// Claim takes ownership of id, or reports what the existing claim means.
//
// # How exactly-once is obtained
//
// Two simultaneous requests with the same identity both run the INSERT.
// PostgreSQL's ON CONFLICT DO NOTHING performs a speculative insertion: the
// second transaction WAITS on the first's unclaimed unique-index entry
// rather than failing immediately. When the first ends, the second either
// sees the committed row and does nothing (so it reads a completed result),
// or — if the first rolled back — inserts its own and proceeds. Exactly-once
// therefore comes from the unique index, not from application timing, and
// holds across processes and restarts.
//
// An expired row is deleted and re-claimed in the same call: the key is free
// again, and leaving the stale row would refuse the new request forever.
func (s *IdempotencyStore) Claim(
	ctx context.Context, id idempotency.Identity, requestHash string, ttl time.Duration,
) (idempotency.Outcome, *idempotency.Record, error) {
	if err := validateIdentity(id); err != nil {
		return idempotency.OutcomeClaimed, nil, err
	}
	if ttl <= 0 {
		ttl = idempotency.DefaultTTL
	}
	conn := connFromContext(ctx, s.pool)
	db := conn.db()

	claimed, err := s.tryInsert(ctx, db, id, requestHash, ttl)
	if err != nil {
		return idempotency.OutcomeClaimed, nil, err
	}
	if claimed {
		return idempotency.OutcomeClaimed, nil, nil
	}

	existing, err := s.read(ctx, db, id)
	if err != nil {
		return idempotency.OutcomeClaimed, nil, err
	}
	if existing == nil {
		// Raced with an expiry sweep or a rollback between the insert and
		// the read. The key is free; try once more rather than reporting a
		// conflict against a row nobody holds.
		claimed, err = s.tryInsert(ctx, db, id, requestHash, ttl)
		if err != nil {
			return idempotency.OutcomeClaimed, nil, err
		}
		if claimed {
			return idempotency.OutcomeClaimed, nil, nil
		}
		return idempotency.OutcomeClaimed, nil, fmt.Errorf(
			"idempotency: key %q neither claimable nor readable", id.Key)
	}

	if !existing.ExpiresAt.After(time.Now().UTC()) {
		// Expired: the window in which this key meant something has closed.
		if _, err := db.Exec(ctx,
			`DELETE FROM platform_idempotency_key
			  WHERE tenant_id = $1 AND actor_id = $2 AND operation = $3 AND idempotency_key = $4`,
			id.TenantID, id.ActorID, id.Operation, id.Key); err != nil {
			return idempotency.OutcomeClaimed, nil, fmt.Errorf("idempotency: purge expired: %w", err)
		}
		claimed, err = s.tryInsert(ctx, db, id, requestHash, ttl)
		if err != nil {
			return idempotency.OutcomeClaimed, nil, err
		}
		if claimed {
			return idempotency.OutcomeClaimed, nil, nil
		}
	}

	// A different request reusing the key. Answering it with the stored
	// result would discard its intent silently, so it is refused — and the
	// hash is compared before anything else, so a conflicting caller never
	// reaches a stored response.
	if existing.RequestHash != requestHash {
		return idempotency.OutcomeConflict, existing, nil
	}
	if existing.Status == idempotency.StatusInProgress {
		return idempotency.OutcomeInProgress, existing, nil
	}
	return idempotency.OutcomeReplay, existing, nil
}

func (s *IdempotencyStore) tryInsert(
	ctx context.Context, db execer, id idempotency.Identity, requestHash string, ttl time.Duration,
) (bool, error) {
	now := time.Now().UTC()
	var inserted string
	err := db.QueryRow(ctx, claimSQL,
		id.TenantID, id.ActorID, id.Operation, id.Key, requestHash,
		string(idempotency.StatusInProgress), now.Add(ttl),
	).Scan(&inserted)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, pgxlib.ErrNoRows) {
		return false, nil // the row already exists
	}
	return false, fmt.Errorf("idempotency: claim: %w", err)
}

func (s *IdempotencyStore) read(
	ctx context.Context, db execer, id idempotency.Identity,
) (*idempotency.Record, error) {
	rec := &idempotency.Record{Identity: id}
	var status string
	var result []byte
	err := db.QueryRow(ctx, readSQL, id.TenantID, id.ActorID, id.Operation, id.Key).
		Scan(&rec.RequestHash, &status, &rec.StatusCode, &result,
			&rec.CreatedAt, &rec.CompletedAt, &rec.ExpiresAt)
	if errors.Is(err, pgxlib.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("idempotency: read: %w", err)
	}
	rec.Status = idempotency.Status(status)
	rec.Result = result
	return rec, nil
}

// Complete records the result against a claim this transaction owns.
//
// The WHERE clause includes status = 'in_progress', so completing a record
// twice, or completing one this transaction did not claim, affects no rows
// and is reported rather than passing silently.
func (s *IdempotencyStore) Complete(
	ctx context.Context, id idempotency.Identity, statusCode int, result []byte,
) error {
	if err := validateIdentity(id); err != nil {
		return err
	}
	if len(result) == 0 {
		result = []byte("null")
	}
	conn := connFromContext(ctx, s.pool)
	tag, err := conn.db().Exec(ctx, `
UPDATE platform_idempotency_key
   SET status = $5, status_code = $6, result = $7, completed_at = NOW()
 WHERE tenant_id = $1 AND actor_id = $2 AND operation = $3 AND idempotency_key = $4
   AND status = $8`,
		id.TenantID, id.ActorID, id.Operation, id.Key,
		string(idempotency.StatusCompleted), statusCode, result,
		string(idempotency.StatusInProgress))
	if err != nil {
		return fmt.Errorf("idempotency: complete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf(
			"idempotency: complete affected no rows for key %q: the claim is not held by this "+
				"transaction, or was already completed", id.Key)
	}
	return nil
}

func validateIdentity(id idempotency.Identity) error {
	switch {
	case id.TenantID == uuid.Nil:
		return errors.New("idempotency: identity requires a tenant")
	case id.ActorID == uuid.Nil:
		return errors.New("idempotency: identity requires an actor — it must come from the " +
			"authenticated context, never from the request")
	case id.Operation == "":
		return errors.New("idempotency: identity requires an operation")
	case id.Key == "":
		return errors.New("idempotency: identity requires a key")
	}
	return nil
}

package pgx

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Transactor is the write transaction boundary for platform services that own
// tables of their own rather than registered entities. The kernel action
// executor is its intended consumer: it owns the idempotency and approval
// tables, which belong to no entity schema.
//
// # Why this exists
//
// Repository.WithTx is the framework's transaction boundary, but it hangs off
// one entity's compiled schema. A service that writes its own infrastructure
// tables has no EntitySchema and therefore no Repository to call WithTx
// through, while still needing exactly the same behaviour: join an existing
// transaction when the caller already opened one, otherwise begin one,
// establish the RLS tenant context inside it, roll back on error or panic,
// and release the physical connection either way.
//
// Transactor shares that implementation (withTenantWriteTx) rather than
// duplicating it. Because it carries the transaction through context in the
// usual way (package tx), work done inside it composes: an entity repository
// called from within a Transactor transaction sees InTx() and joins it
// instead of opening a second one. That is what lets one commit transaction
// hold a domain write, an operation's state change and its outbox rows.
type Transactor struct {
	pool *pgxpool.Pool
}

// NewTransactor returns a Transactor backed by pool. Panics if pool is nil, to
// surface misconfiguration at wiring time rather than on the first write.
func NewTransactor(pool *pgxpool.Pool) *Transactor {
	if pool == nil {
		panic("pgx.NewTransactor: pool must not be nil")
	}
	return &Transactor{pool: pool}
}

// WithTx executes fn inside a database transaction, with the same semantics as
// Repository.WithTx. The ctx passed to fn carries the transacted connection,
// reachable via tx.QuerierFromContext.
func (t *Transactor) WithTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return withTenantWriteTx(ctx, t.pool, fn)
}

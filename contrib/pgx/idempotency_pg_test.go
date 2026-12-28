package pgx_test

import (
	"context"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/idempotency"
	idemmigrations "awo.so/awo/migration/idempotency"
	"awo.so/awo/runtime/tenant"
	testdb "awo.so/awo/testutil/db"
	"awo.so/awo/tx"
)

// These run against real PostgreSQL under the non-superuser awo_app role.
// Concurrency and RLS cannot be proved with a mock: the exactly-once
// guarantee comes from PostgreSQL's behaviour on a unique index, and RLS is
// bypassed entirely by a superuser.

func readIdemMigration(t *testing.T) string {
	t.Helper()
	fsys := idemmigrations.SQLFS()
	entries, err := fs.ReadDir(fsys, ".")
	require.NoError(t, err)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".up.sql") {
			b, err := fs.ReadFile(fsys, e.Name())
			require.NoError(t, err)
			return string(b)
		}
	}
	t.Fatal("no .up.sql embedded")
	return ""
}

type idemFixture struct {
	pool    *pgxpool.Pool
	store   *contribpgx.IdempotencyStore
	tenantA uuid.UUID
	tenantB uuid.UUID
	actorA  uuid.UUID
	actorB  uuid.UUID
}

func setupIdem(t *testing.T) *idemFixture {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	testdb.InstallTenantLifecycle(t, pool)
	// The real production migration, not a hand-written copy.
	testdb.ApplySQL(t, pool, readIdemMigration(t))

	f := &idemFixture{
		pool:   pool,
		store:  contribpgx.NewIdempotencyStore(pool),
		actorA: uuid.New(),
		actorB: uuid.New(),
	}
	f.tenantA = testdb.CreateTenant(t, pool, "ACTIVE")
	f.tenantB = testdb.CreateTenant(t, pool, "ACTIVE")
	testdb.ActivateTenant(t, pool, f.tenantA)
	return f
}

func (f *idemFixture) ctx(tenantID uuid.UUID) context.Context {
	return tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: tenantID})
}

func (f *idemFixture) id(tenantID, actorID uuid.UUID, op, key string) idempotency.Identity {
	return idempotency.Identity{TenantID: tenantID, ActorID: actorID, Operation: op, Key: key}
}

// claimInTx runs Claim inside a real transaction, which is the only supported
// usage: set_tenant_context sets a transaction-scoped GUC, so a claim issued
// outside a transaction has no tenant context and RLS refuses the insert —
// correctly. It is also the arrangement the design requires, the claim
// sharing the mutation's transaction.
func (f *idemFixture) claimInTx(
	t *testing.T, tenantID uuid.UUID, id idempotency.Identity, hash string, ttl time.Duration,
) (idempotency.Outcome, *idempotency.Record, error) {
	t.Helper()
	var (
		outcome idempotency.Outcome
		rec     *idempotency.Record
		inner   error
	)
	err := contribpgx.NewTransactor(f.pool).WithTx(f.ctx(tenantID), func(txCtx context.Context) error {
		outcome, rec, inner = f.store.Claim(txCtx, id, hash, ttl)
		return inner
	})
	if inner != nil {
		return outcome, rec, inner
	}
	return outcome, rec, err
}

// claimAndComplete performs a whole successful operation in one transaction,
// as a caller would.
func (f *idemFixture) claimAndComplete(
	t *testing.T, tenantID uuid.UUID, id idempotency.Identity, hash string,
	ttl time.Duration, code int, result []byte,
) {
	t.Helper()
	require.NoError(t, contribpgx.NewTransactor(f.pool).WithTx(f.ctx(tenantID),
		func(txCtx context.Context) error {
			outcome, _, err := f.store.Claim(txCtx, id, hash, ttl)
			if err != nil {
				return err
			}
			require.Equal(t, idempotency.OutcomeClaimed, outcome)
			return f.store.Complete(txCtx, id, code, result)
		}))
}

// ── First execution, replay, conflict ───────────────────────────────────────

func TestIdempotency_PG_FirstClaimThenReplay(t *testing.T) {
	f := setupIdem(t)
	ctx := f.ctx(f.tenantA)
	id := f.id(f.tenantA, f.actorA, "create:invoice", "k-1")

	// Claim, execute and complete in one transaction — the production shape.
	f.claimAndComplete(t, f.tenantA, id, "hash-A", idempotency.DefaultTTL, 201, []byte(`{"id":"inv-1"}`))
	_ = ctx

	outcome, rec, err := f.claimInTx(t, f.tenantA, id, "hash-A", idempotency.DefaultTTL)
	require.NoError(t, err)
	require.Equal(t, idempotency.OutcomeReplay, outcome, "the same key and payload must replay")
	require.NotNil(t, rec)
	assert.Equal(t, 201, rec.StatusCode)
	assert.JSONEq(t, `{"id":"inv-1"}`, string(rec.Result))
}

func TestIdempotency_PG_SameKeyDifferentPayloadConflicts(t *testing.T) {
	f := setupIdem(t)
	ctx := f.ctx(f.tenantA)
	id := f.id(f.tenantA, f.actorA, "create:invoice", "k-1")

	f.claimAndComplete(t, f.tenantA, id, "hash-A", idempotency.DefaultTTL, 201, []byte(`{"id":"inv-1"}`))
	_ = ctx

	outcome, rec, err := f.claimInTx(t, f.tenantA, id, "hash-B", idempotency.DefaultTTL)
	require.NoError(t, err)
	assert.Equal(t, idempotency.OutcomeConflict, outcome,
		"a different payload under the same key must conflict, not silently replay the old result")
	require.NotNil(t, rec)
	assert.Equal(t, "hash-A", rec.RequestHash)
}

// ── Scope separation ────────────────────────────────────────────────────────

func TestIdempotency_PG_ScopeSeparation(t *testing.T) {
	f := setupIdem(t)
	ctxA := f.ctx(f.tenantA)

	base := f.id(f.tenantA, f.actorA, "create:invoice", "shared-key")
	f.claimAndComplete(t, f.tenantA, base, "hash-A", idempotency.DefaultTTL, 201, []byte(`{"id":"A"}`))
	_ = ctxA

	t.Run("different operation is independent", func(t *testing.T) {
		other := f.id(f.tenantA, f.actorA, "cancel:invoice", "shared-key")
		outcome, _, err := f.claimInTx(t, f.tenantA, other, "hash-A", idempotency.DefaultTTL)
		require.NoError(t, err)
		assert.Equal(t, idempotency.OutcomeClaimed, outcome,
			"the same key against a different operation is a different request")
	})

	t.Run("different actor is independent", func(t *testing.T) {
		other := f.id(f.tenantA, f.actorB, "create:invoice", "shared-key")
		outcome, _, err := f.claimInTx(t, f.tenantA, other, "hash-A", idempotency.DefaultTTL)
		require.NoError(t, err)
		assert.Equal(t, idempotency.OutcomeClaimed, outcome,
			"one principal must never be handed another's stored response")
	})

	t.Run("different tenant is independent", func(t *testing.T) {
		testdb.ActivateTenant(t, f.pool, f.tenantB)
		defer testdb.ActivateTenant(t, f.pool, f.tenantA)

		other := f.id(f.tenantB, f.actorA, "create:invoice", "shared-key")
		outcome, _, err := f.claimInTx(t, f.tenantB, other, "hash-A", idempotency.DefaultTTL)
		require.NoError(t, err)
		assert.Equal(t, idempotency.OutcomeClaimed, outcome,
			"keys are client-chosen, so two tenants will collide by accident; tenant B must "+
				"never receive tenant A's result")
	})
}

// ── Tenant isolation at the database ────────────────────────────────────────

// TestIdempotency_PG_RLSHidesOtherTenantsRecords proves isolation is enforced
// by the policy, not by the query's WHERE clause. The read is issued with
// tenant A's identity while the session holds tenant B's context: RLS must
// hide the row even though every column in the predicate matches.
func TestIdempotency_PG_RLSHidesOtherTenantsRecords(t *testing.T) {
	f := setupIdem(t)
	id := f.id(f.tenantA, f.actorA, "create:invoice", "k-rls")

	f.claimAndComplete(t, f.tenantA, id, "hash-A", idempotency.DefaultTTL, 201, []byte(`{"id":"A"}`))

	// Switch the session to tenant B and ask for tenant A's exact identity.
	testdb.ActivateTenant(t, f.pool, f.tenantB)

	outcome, rec, err := f.claimInTx(t, f.tenantB, id, "hash-A", idempotency.DefaultTTL)
	// Under RLS the row is invisible, so the insert is attempted. It is
	// refused by the policy's WITH CHECK (the row's tenant_id is not the
	// session's), which is the correct outcome: a cross-tenant claim must
	// fail loudly rather than return someone else's response.
	if err == nil {
		assert.NotEqual(t, idempotency.OutcomeReplay, outcome,
			"tenant B must never be handed tenant A's stored response")
		if rec != nil {
			assert.NotContains(t, string(rec.Result), `"A"`,
				"tenant A's result leaked across the tenant boundary")
		}
	}
}

// ── Concurrency ─────────────────────────────────────────────────────────────

// TestIdempotency_PG_ConcurrentClaimsExecuteExactlyOnce is the core proof.
// Both goroutines open a real transaction and claim the same identity;
// PostgreSQL makes the loser wait on the unique index rather than fail fast,
// so exactly one executes and the other observes the committed result.
func TestIdempotency_PG_ConcurrentClaimsExecuteExactlyOnce(t *testing.T) {
	f := setupIdem(t)
	// A genuinely multi-connection pool: SetupTestDB pins one connection,
	// which would serialise the race out of existence.
	pool := testdb.OpenConcurrentPool(t, f.pool)
	store := contribpgx.NewIdempotencyStore(pool)

	testdb.ApplySQL(t, f.pool, `
CREATE TABLE IF NOT EXISTS idem_effect (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id uuid NOT NULL,
    note text NOT NULL
);
GRANT SELECT, INSERT ON idem_effect TO awo_app;`)
	testdb.ActivateTenant(t, f.pool, f.tenantA)

	id := f.id(f.tenantA, f.actorA, "create:invoice", "race-key")
	ctx := f.ctx(f.tenantA)

	// Four, not more: this device's PostgreSQL does not survive a larger
	// connection burst, and four already proves the property — the guarantee
	// comes from the unique index, not from the number of racers.
	const racers = 4
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		claimed   int
		replayed  int
		conflicts int
		errs      []error
	)
	start := make(chan struct{})

	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start

			err := contribpgx.NewTransactor(pool).WithTx(ctx, func(txCtx context.Context) error {
				outcome, _, err := store.Claim(txCtx, id, "hash-A", idempotency.DefaultTTL)
				if err != nil {
					return err
				}
				mu.Lock()
				switch outcome {
				case idempotency.OutcomeClaimed:
					claimed++
				case idempotency.OutcomeReplay:
					replayed++
				case idempotency.OutcomeConflict:
					conflicts++
				}
				mu.Unlock()

				if outcome != idempotency.OutcomeClaimed {
					return nil
				}
				// The business effect, in the same transaction as the claim.
				q, ok := tx.QuerierFromContext(txCtx)
				if !ok {
					return errNoTx
				}
				if _, err := q.ExecSQL(txCtx,
					`INSERT INTO idem_effect (tenant_id, note) VALUES ($1, 'executed')`,
					f.tenantA); err != nil {
					return err
				}
				return store.Complete(txCtx, id, 201, []byte(`{"ok":true}`))
			})
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	for _, err := range errs {
		t.Logf("racer error (acceptable if a serialisation failure): %v", err)
	}

	assert.Equal(t, 1, claimed,
		"exactly one of %d concurrent requests may claim the identity; got %d claimed, "+
			"%d replayed, %d conflicts", racers, claimed, replayed, conflicts)

	var effects int
	require.NoError(t, testdb.QueryRowSQL(t, f.pool,
		`SELECT COUNT(*) FROM idem_effect`).Scan(&effects))
	assert.Equal(t, 1, effects,
		"the business mutation ran %d times under %d concurrent identical requests — "+
			"duplicate effects are exactly what idempotency must prevent", effects, racers)

	var rows int
	require.NoError(t, testdb.QueryRowSQL(t, f.pool,
		`SELECT COUNT(*) FROM platform_idempotency_key`).Scan(&rows))
	assert.Equal(t, 1, rows, "exactly one claim row must exist")
}

// ── Rollback ────────────────────────────────────────────────────────────────

// TestIdempotency_PG_RollbackLeavesTheKeyClaimable: the claim lives in the
// mutation's transaction, so a failed execution must leave no trace. A key
// burned by a failure would refuse the client's legitimate retry forever.
func TestIdempotency_PG_RollbackLeavesTheKeyClaimable(t *testing.T) {
	f := setupIdem(t)
	ctx := f.ctx(f.tenantA)
	id := f.id(f.tenantA, f.actorA, "create:invoice", "k-rollback")

	wantErr := assertRollback(t, f.pool, ctx, func(txCtx context.Context) error {
		outcome, _, err := f.store.Claim(txCtx, id, "hash-A", idempotency.DefaultTTL)
		require.NoError(t, err)
		require.Equal(t, idempotency.OutcomeClaimed, outcome)
		return errDeliberate
	})
	require.ErrorIs(t, wantErr, errDeliberate)

	var rows int
	require.NoError(t, testdb.QueryRowSQL(t, f.pool,
		`SELECT COUNT(*) FROM platform_idempotency_key`).Scan(&rows))
	assert.Equal(t, 0, rows, "a rolled-back claim must leave no row behind")

	outcome, _, err := f.claimInTx(t, f.tenantA, id, "hash-A", idempotency.DefaultTTL)
	require.NoError(t, err)
	assert.Equal(t, idempotency.OutcomeClaimed, outcome,
		"after a rollback the client's retry must be allowed to execute")
}

var errDeliberate = &deliberateError{}

var errNoTx = &deliberateError{}

type deliberateError struct{}

func (*deliberateError) Error() string { return "deliberate failure" }

func assertRollback(t *testing.T, pool *pgxpool.Pool, ctx context.Context,
	fn func(context.Context) error) error {
	t.Helper()
	return contribpgx.NewTransactor(pool).WithTx(ctx, fn)
}

// ── Expiry ──────────────────────────────────────────────────────────────────

func TestIdempotency_PG_ExpiredRecordIsReclaimable(t *testing.T) {
	f := setupIdem(t)
	ctx := f.ctx(f.tenantA)
	id := f.id(f.tenantA, f.actorA, "create:invoice", "k-expired")

	f.claimAndComplete(t, f.tenantA, id, "hash-A", idempotency.DefaultTTL, 201, []byte(`{"id":"old"}`))
	_ = ctx

	// Age the record past its window. Claim coerces a non-positive ttl to
	// DefaultTTL — correct, since zero means "use the default" — so the row
	// has to be aged here rather than born expired.
	testdb.ApplySQL(t, f.pool,
		`UPDATE platform_idempotency_key SET expires_at = NOW() - INTERVAL '1 hour'`)
	testdb.ActivateTenant(t, f.pool, f.tenantA)

	outcome, _, err := f.claimInTx(t, f.tenantA, id, "hash-B", idempotency.DefaultTTL)
	require.NoError(t, err)
	assert.Equal(t, idempotency.OutcomeClaimed, outcome,
		"once the replay window closes the key is free again: a client retrying a day "+
			"later is making a new request")
}

// ── Identity validation ─────────────────────────────────────────────────────

func TestIdempotency_PG_IdentityMustBeComplete(t *testing.T) {
	f := setupIdem(t)

	for name, id := range map[string]idempotency.Identity{
		"no tenant":    {ActorID: f.actorA, Operation: "op", Key: "k"},
		"no actor":     {TenantID: f.tenantA, Operation: "op", Key: "k"},
		"no operation": {TenantID: f.tenantA, ActorID: f.actorA, Key: "k"},
		"no key":       {TenantID: f.tenantA, ActorID: f.actorA, Operation: "op"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := f.claimInTx(t, f.tenantA, id, "hash", idempotency.DefaultTTL)
			assert.Error(t, err, "an incomplete identity must be refused: a missing part is a "+
				"collision waiting to happen")
		})
	}
}

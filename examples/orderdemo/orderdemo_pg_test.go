package orderdemo_test

// Vertical-slice integration test for the Operation Pipeline.
//
// Everything here runs against real PostgreSQL, under the real non-superuser
// awo_app role and the real production set_tenant_context()
// (testdb.InstallTenantLifecycle), using the real, registered
// platform/operation migration rather than a hand-written copy of it. That
// matters for the three things only a real database can demonstrate:
// transactional atomicity of the commit, row-level security, and the
// deduplicating primary key on the outbox.
//
// Scope is the pipeline, not the demo's business rules — those are unit-tested
// in orderdemo_test.go.

import (
	"context"
	"io/fs"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"awo.so/awo/auth"
	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/events/outbox"
	outboxmigrations "awo.so/awo/events/outbox/migrations"
	"awo.so/awo/examples/orderdemo"
	"awo.so/awo/platform/operation"
	operationmigrations "awo.so/awo/platform/operation/migrations"
	"awo.so/awo/runtime/tenant"
	testdb "awo.so/awo/testutil/db"
)

// set_updated_at lives in migration/bootstrap/002_utilities.up.sql, which the
// isolated test schema does not apply. Stood up here with the same constant
// examples/expense's own PostgreSQL test uses.
const setUpdatedAtSQL = `
CREATE OR REPLACE FUNCTION set_updated_at()
    RETURNS trigger LANGUAGE plpgsql AS
$$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$;
`

// readUpMigration returns the single .up.sql file embedded in fsys. Reading
// the production migration rather than restating its DDL is what makes this
// test fail if the shipped schema and the store's SQL ever disagree.
func readUpMigration(t *testing.T, fsys fs.FS) string {
	t.Helper()
	entries, err := fs.ReadDir(fsys, ".")
	require.NoError(t, err)
	var sql []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".up.sql") {
			b, err := fs.ReadFile(fsys, e.Name())
			require.NoError(t, err)
			sql = append(sql, string(b))
		}
	}
	require.NotEmpty(t, sql, "no .up.sql files embedded")
	return strings.Join(sql, "\n")
}

// -------------------------------------------------------------------------
// PostgreSQL-backed collaborators for the demo's steps
// -------------------------------------------------------------------------

// withTenantTx runs fn in a transaction that has established the tenant
// context, which is what every read and write of a tenant-scoped table needs:
// the production set_tenant_context sets the RLS GUC with transaction scope.
func withTenantTx(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID, fn func(pgx.Tx) error) error {
	txn, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = txn.Rollback(ctx) }()

	if _, err := txn.Exec(ctx, "SELECT set_tenant_context($1)", tenantID.String()); err != nil {
		return err
	}
	if err := fn(txn); err != nil {
		return err
	}
	return txn.Commit(ctx)
}

type pgCustomers struct{ pool *pgxpool.Pool }

func (p pgCustomers) Load(ctx context.Context, tenantID, customerID uuid.UUID) (orderdemo.Customer, error) {
	var c orderdemo.Customer
	var currency string
	err := withTenantTx(ctx, p.pool, tenantID, func(txn pgx.Tx) error {
		return txn.QueryRow(ctx, `
SELECT id, name, credit_limit_minor, outstanding_minor, currency
  FROM demo_customer WHERE id = $1`, customerID).
			Scan(&c.ID, &c.Name, &c.CreditLimit.Minor, &c.Outstanding.Minor, &currency)
	})
	if err != nil {
		return orderdemo.Customer{}, err
	}
	c.CreditLimit.Currency = currency
	c.Outstanding.Currency = currency
	return c, nil
}

type pgStock struct {
	pool *pgxpool.Pool

	// failRelease makes Release fail, to exercise the needs_intervention path.
	failRelease bool
}

func (p *pgStock) Reserve(ctx context.Context, tenantID uuid.UUID, effectKey, sku string, quantity int64) error {
	return withTenantTx(ctx, p.pool, tenantID, func(txn pgx.Tx) error {
		// Keyed on the effect key, which is stable across attempts: a retry
		// of a call that already succeeded reserves nothing twice.
		_, err := txn.Exec(ctx, `
INSERT INTO demo_stock_reservation (effect_key, tenant_id, sku, quantity)
VALUES ($1,$2,$3,$4)
ON CONFLICT (effect_key) DO NOTHING`, effectKey, tenantID, sku, quantity)
		return err
	})
}

func (p *pgStock) Release(ctx context.Context, tenantID uuid.UUID, effectKey string) error {
	if p.failRelease {
		return context.DeadlineExceeded
	}
	// Deletes nothing when no reservation exists, so it is safe to run
	// against an attempt whose outcome was never recorded.
	return withTenantTx(ctx, p.pool, tenantID, func(txn pgx.Tx) error {
		_, err := txn.Exec(ctx,
			`DELETE FROM demo_stock_reservation WHERE effect_key = $1`, effectKey)
		return err
	})
}

// -------------------------------------------------------------------------
// Fixture
// -------------------------------------------------------------------------

type fixture struct {
	pool     *pgxpool.Pool
	exec     *operation.Executor
	stock    *pgStock
	tenantA  uuid.UUID
	tenantB  uuid.UUID
	customer uuid.UUID
	userID   uuid.UUID
}

func setup(t *testing.T) *fixture {
	t.Helper()

	pool := testdb.SetupTestDB(t)
	testdb.InstallTenantLifecycle(t, pool)
	testdb.ApplySQL(t, pool, setUpdatedAtSQL)
	testdb.ApplySQL(t, pool, readUpMigration(t, outboxmigrations.SQLFS()))

	opFS := operationmigrations.SQLFS()
	testdb.ApplySQL(t, pool, readUpMigration(t, opFS))
	testdb.ApplySQL(t, pool, orderdemo.SchemaDDL)

	tenantA := testdb.CreateTenant(t, pool, "ACTIVE")
	tenantB := testdb.CreateTenant(t, pool, "ACTIVE")

	// Credit limit 100_000 minor units, nothing outstanding.
	customer := uuid.New()
	_, err := pool.Exec(context.Background(), `
INSERT INTO demo_customer (id, tenant_id, name, credit_limit_minor, outstanding_minor, currency)
VALUES ($1,$2,'Acme Holdings',100000,0,'KES')`, customer, tenantA)
	require.NoError(t, err, "seed demo_customer")

	stock := &pgStock{pool: pool}
	registry := operation.NewRegistry()
	require.NoError(t, orderdemo.Register(registry, orderdemo.Deps{
		Customers: pgCustomers{pool: pool},
		Stock:     stock,
	}))
	require.NoError(t, registry.Seal(), "startup validation")

	dispatch, err := operation.NewOutboxDispatch(outbox.NewWriter(pool))
	require.NoError(t, err)

	exec, err := operation.NewExecutor(
		registry,
		operation.NewSQLStore(),
		// The pipeline composes Awo's existing write transaction boundary;
		// it does not open transactions of its own.
		contribpgx.NewTransactor(pool),
		operation.WithDispatchSink(dispatch),
	)
	require.NoError(t, err)

	// SET ROLE awo_app for everything that follows, so RLS is actually
	// enforced. A superuser bypasses RLS even under FORCE ROW LEVEL
	// SECURITY, which would make every isolation assertion pass for the
	// wrong reason.
	testdb.ActivateTenant(t, pool, tenantA)

	return &fixture{
		pool: pool, exec: exec, stock: stock,
		tenantA: tenantA, tenantB: tenantB,
		customer: customer, userID: uuid.New(),
	}
}

func (f *fixture) ctx(t *testing.T, tenantID uuid.UUID) context.Context {
	t.Helper()
	ctx := tenant.WithContext(t.Context(), tenant.TenantContext{
		TenantID: tenantID, TenantSlug: "acme", Currency: "KES",
	})
	return auth.WithViewer(ctx, auth.NewViewer(&auth.Session{
		TenantID: tenantID,
		UserID:   f.userID,
		Roles:    []string{"role:tenant.user"},
	}))
}

// request builds a submission. quantity x unitPrice is the order total, which
// the credit control compares against the customer's available credit.
func (f *fixture) request(quantity, unitPriceMinor int64, features map[string]bool, settings map[string]string) operation.Request {
	in := []byte(`{"customer_id":"` + f.customer.String() +
		`","sku":"WIDGET-1","quantity":` + itoa(quantity) +
		`,"unit_price_minor":` + itoa(unitPriceMinor) + `,"currency":"KES"}`)
	return operation.Request{
		Key:     orderdemo.OperationKey,
		Subject: operation.Subject{Type: orderdemo.SubjectType, ID: uuid.New(), Version: 1},
		Input:   in,
		Config:  operation.Config{Features: features, Settings: settings},
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// reactivate restores the awo_app role after a helper that reset it.
func (f *fixture) reactivate(t *testing.T) {
	t.Helper()
	testdb.ActivateTenant(t, f.pool, f.tenantA)
}

func countRows(t *testing.T, f *fixture, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, testdb.QueryRowSQL(t, f.pool, sql, args...).Scan(&n))
	f.reactivate(t)
	return n
}

// -------------------------------------------------------------------------
// The slice
// -------------------------------------------------------------------------

func TestPipeline_FullSlice_CommitsAndEnqueuesDispatchAtomically(t *testing.T) {
	f := setup(t)
	inventoryOn := map[string]bool{orderdemo.FeatureInventory: true}

	req := f.request(2, 10_000, inventoryOn, nil) // 20_000 of 100_000 credit
	res, err := f.exec.Execute(f.ctx(t, f.tenantA), req)
	require.NoError(t, err)

	// A dispatch step is planned, so follow-up work is outstanding: the
	// business change HAS happened and the relay owns the rest.
	require.Equal(t, operation.StateCommitted, res.State, "state")
	require.True(t, res.Committed())
	require.Len(t, res.DispatchTasks, 1)

	// The commit step wrote the order through the executor's transaction.
	var reference, sku string
	var total int64
	var opID uuid.UUID
	require.NoError(t, testdb.QueryRowSQL(t, f.pool,
		`SELECT reference, sku, total_minor, operation_id FROM demo_order WHERE id = $1`,
		req.Subject.ID,
	).Scan(&reference, &sku, &total, &opID))
	f.reactivate(t)
	require.Equal(t, int64(20_000), total, "order total")
	require.Equal(t, "WIDGET-1", sku)
	require.Equal(t, res.OperationID, opID, "the order records the operation that created it")
	require.NotEmpty(t, reference)

	// The instance is durable, in the committed state, under tenant A.
	var state string
	var storedTenant uuid.UUID
	var version int64
	require.NoError(t, testdb.QueryRowSQL(t, f.pool,
		`SELECT state, tenant_id, version FROM platform_operation WHERE id = $1`, res.OperationID,
	).Scan(&state, &storedTenant, &version))
	f.reactivate(t)
	require.Equal(t, string(operation.StateCommitted), state)
	require.Equal(t, f.tenantA, storedTenant)
	require.Greater(t, version, int64(1), "every write bumps the fencing version")

	// The dispatch task was written to the EXISTING outbox, with a row id
	// derived deterministically from the effect key.
	wantOutboxID := operation.DispatchEventID(res.DispatchTasks[0].EffectKey)
	var outboxType string
	var outboxTenant uuid.UUID
	require.NoError(t, testdb.QueryRowSQL(t, f.pool,
		`SELECT type, tenant_id FROM events_outbox WHERE id = $1`, wantOutboxID,
	).Scan(&outboxType, &outboxTenant))
	f.reactivate(t)
	require.Equal(t, string(operation.EventOperationDispatch), outboxType)
	require.Equal(t, f.tenantA, outboxTenant)

	// The stock reservation survived, keyed on the step's effect key.
	require.Equal(t, 1, countRows(t, f,
		`SELECT count(*) FROM demo_stock_reservation WHERE effect_key = $1`,
		res.OperationID.String()+"/demo.reserve_stock"))

	// The journal records every attempt, in order, with the reserve step's
	// start written before its result.
	rows, err := testdb.QueryRowsSQL(t, f.pool,
		`SELECT step_id, event, phase FROM platform_operation_attempt
		  WHERE operation_id = $1 ORDER BY seq`, res.OperationID)
	require.NoError(t, err)
	var journal []string
	for rows.Next() {
		var step, event, phase string
		require.NoError(t, rows.Scan(&step, &event, &phase))
		journal = append(journal, step+":"+event)
	}
	rows.Close()
	f.reactivate(t)

	require.Equal(t, []string{
		"demo.validate_order:ok",
		"demo.load_customer:ok",
		"demo.credit_limit:ok",
		"demo.price_order:ok",
		"demo.reserve_stock:started",
		"demo.reserve_stock:ok",
		"demo.record_order:started",
		"demo.record_order:ok",
	}, journal)
}

func TestPipeline_WithoutInventory_CommitsWithNoReservation(t *testing.T) {
	f := setup(t)

	req := f.request(1, 1_000, nil, nil)
	res, err := f.exec.Execute(f.ctx(t, f.tenantA), req)
	require.NoError(t, err)
	require.Equal(t, operation.StateCommitted, res.State)

	require.Equal(t, 1, countRows(t, f, `SELECT count(*) FROM demo_order WHERE id = $1`, req.Subject.ID))
	require.Equal(t, 0, countRows(t, f, `SELECT count(*) FROM demo_stock_reservation`),
		"a tenant without the inventory feature reserved stock anyway")
}

// -------------------------------------------------------------------------
// A failed control cannot reach the commit
// -------------------------------------------------------------------------

func TestPipeline_ControlRejection_CommitsNothingAndEnqueuesNothing(t *testing.T) {
	f := setup(t)
	inventoryOn := map[string]bool{orderdemo.FeatureInventory: true}

	// 150_000 against a 100_000 limit, with the default hard_block mode.
	req := f.request(15, 10_000, inventoryOn, nil)
	res, err := f.exec.Execute(f.ctx(t, f.tenantA), req)
	require.NoError(t, err, "a business rejection must not be returned as an error")

	require.Equal(t, operation.StateRejected, res.State)
	require.Equal(t, "CREDIT_LIMIT_EXCEEDED", res.Code)
	require.Equal(t, "demo.credit_limit", res.RejectedBy)
	require.False(t, res.Committed())

	require.Equal(t, 0, countRows(t, f, `SELECT count(*) FROM demo_order`),
		"an order was written despite the control refusing it")
	require.Equal(t, 0, countRows(t, f, `SELECT count(*) FROM demo_stock_reservation`),
		"stock was reserved despite the control refusing the order")
	require.Equal(t, 0, countRows(t, f, `SELECT count(*) FROM events_outbox`),
		"a dispatch task was enqueued for a rejected operation")

	var state, errorCode string
	require.NoError(t, testdb.QueryRowSQL(t, f.pool,
		`SELECT state, error_code FROM platform_operation WHERE id = $1`, res.OperationID,
	).Scan(&state, &errorCode))
	f.reactivate(t)
	require.Equal(t, string(operation.StateRejected), state)
	require.Equal(t, "CREDIT_LIMIT_EXCEEDED", errorCode)
}

func TestPipeline_ControlRequiringApproval_SuspendsHoldingNothing(t *testing.T) {
	f := setup(t)

	req := f.request(15, 10_000,
		map[string]bool{orderdemo.FeatureInventory: true},
		map[string]string{orderdemo.SettingCreditMode: "soft_block"})

	res, err := f.exec.Execute(f.ctx(t, f.tenantA), req)
	require.NoError(t, err)
	require.Equal(t, operation.StateSuspended, res.State)
	require.Len(t, res.Requirements, 1)

	// I2: a waiting operation holds nothing that needs releasing.
	require.Equal(t, 0, countRows(t, f, `SELECT count(*) FROM demo_stock_reservation`),
		"stock was reserved while the operation waits for a decision")
	require.Equal(t, 0, countRows(t, f, `SELECT count(*) FROM demo_order`))

	// The requirement is durable, with an expiry and the digest that binds
	// the approval to this exact order.
	var requirementID string
	var digest []byte
	require.NoError(t, testdb.QueryRowSQL(t, f.pool,
		`SELECT requirement_id, digest FROM platform_operation_requirement
		  WHERE operation_id = $1`, res.OperationID,
	).Scan(&requirementID, &digest))
	f.reactivate(t)
	require.Equal(t, "demo.credit_override", requirementID)
	require.Equal(t, res.Requirements[0].Digest[:], digest)
}

// seedConflictingOrder occupies an order's primary key, so that the commit
// step's INSERT violates it. It writes under tenant context because
// demo_order carries RLS and the session is already on the restricted role —
// a plain pool insert here is refused, which is itself a sign RLS is live.
func seedConflictingOrder(f *fixture, orderID uuid.UUID) error {
	return withTenantTx(context.Background(), f.pool, f.tenantA, func(txn pgx.Tx) error {
		_, err := txn.Exec(context.Background(), `
INSERT INTO demo_order (id, tenant_id, reference, customer_id, sku, quantity, total_minor, currency, operation_id)
VALUES ($1,$2,'PRE-EXISTING',$3,'WIDGET-1',1,1,'KES',$4)`,
			orderID, f.tenantA, f.customer, uuid.New())
		return err
	})
}

// -------------------------------------------------------------------------
// Atomicity and compensation
// -------------------------------------------------------------------------

func TestPipeline_CommitFailure_RollsBackAndReleasesTheReservation(t *testing.T) {
	f := setup(t)
	inventoryOn := map[string]bool{orderdemo.FeatureInventory: true}

	req := f.request(1, 1_000, inventoryOn, nil)

	// Occupy the order's primary key so the commit step's INSERT violates it.
	// This is a real constraint failure inside the commit transaction, not an
	// injected error: it is the shape of failure the invariant is about.
	require.NoError(t, seedConflictingOrder(f, req.Subject.ID))

	res, execErr := f.exec.Execute(f.ctx(t, f.tenantA), req)
	require.Error(t, execErr, "a failing commit must surface as an error")
	require.Equal(t, operation.StateFailed, res.State)

	// The whole commit transaction rolled back: no second order row, and no
	// dispatch task survived with it.
	require.Equal(t, 1, countRows(t, f, `SELECT count(*) FROM demo_order`),
		"the pre-existing row should be the only one")
	require.Equal(t, 0, countRows(t, f, `SELECT count(*) FROM events_outbox`),
		"a dispatch task survived a rolled-back commit")

	// The reservation taken before the commit point was released.
	require.Equal(t, 0, countRows(t, f, `SELECT count(*) FROM demo_stock_reservation`),
		"the stock reservation was orphaned by the failed commit")

	// The journal records the compensation.
	require.Equal(t, 1, countRows(t, f,
		`SELECT count(*) FROM platform_operation_attempt
		  WHERE operation_id = $1 AND step_id = 'demo.reserve_stock' AND event = 'compensated'`,
		res.OperationID))
}

func TestPipeline_FailedCompensation_EndsInNeedsIntervention(t *testing.T) {
	f := setup(t)
	f.stock.failRelease = true
	inventoryOn := map[string]bool{orderdemo.FeatureInventory: true}

	req := f.request(1, 1_000, inventoryOn, nil)
	require.NoError(t, seedConflictingOrder(f, req.Subject.ID))

	res, _ := f.exec.Execute(f.ctx(t, f.tenantA), req)
	require.Equal(t, operation.StateNeedsIntervention, res.State,
		"a reservation that could not be released must require a person")

	var state, errorCode string
	require.NoError(t, testdb.QueryRowSQL(t, f.pool,
		`SELECT state, error_code FROM platform_operation WHERE id = $1`, res.OperationID,
	).Scan(&state, &errorCode))
	f.reactivate(t)
	require.Equal(t, string(operation.StateNeedsIntervention), state)
	require.Equal(t, "COMPENSATION_EXHAUSTED", errorCode)
}

// -------------------------------------------------------------------------
// Idempotency and tenancy
// -------------------------------------------------------------------------

func TestPipeline_IdempotencyKeyIsClaimedByTheInsert(t *testing.T) {
	f := setup(t)

	first := f.request(1, 1_000, nil, nil)
	first.IdempotencyKey = "client-key-1"
	res, err := f.exec.Execute(f.ctx(t, f.tenantA), first)
	require.NoError(t, err)
	require.Equal(t, operation.StateCommitted, res.State)

	// The unique index claims the key with the INSERT. A look-up-then-insert
	// sequence would let two concurrent requests both execute.
	second := f.request(1, 1_000, nil, nil)
	second.IdempotencyKey = "client-key-1"
	_, err = f.exec.Execute(f.ctx(t, f.tenantA), second)
	require.Error(t, err, "a reused idempotency key produced a second instance")

	require.Equal(t, 1, countRows(t, f,
		`SELECT count(*) FROM platform_operation WHERE idempotency_key = 'client-key-1'`))
	require.Equal(t, 1, countRows(t, f, `SELECT count(*) FROM demo_order`),
		"the duplicate submission committed a second order")
}

func TestPipeline_AnotherTenantCannotSeeTheInstanceOrItsJournal(t *testing.T) {
	f := setup(t)

	res, err := f.exec.Execute(f.ctx(t, f.tenantA), f.request(1, 1_000, nil, nil))
	require.NoError(t, err)

	// Read as the restricted role under tenant B's context. RLS, not an
	// application filter, is what must hide these rows.
	var visibleOperations, visibleAttempts int
	require.NoError(t, withTenantTx(context.Background(), f.pool, f.tenantB, func(txn pgx.Tx) error {
		if err := txn.QueryRow(context.Background(),
			`SELECT count(*) FROM platform_operation WHERE id = $1`, res.OperationID,
		).Scan(&visibleOperations); err != nil {
			return err
		}
		return txn.QueryRow(context.Background(),
			`SELECT count(*) FROM platform_operation_attempt WHERE operation_id = $1`, res.OperationID,
		).Scan(&visibleAttempts)
	}))

	require.Equal(t, 0, visibleOperations, "tenant B can read tenant A's operation instance")
	require.Equal(t, 0, visibleAttempts, "tenant B can read tenant A's operation journal")

	// Tenant A still sees its own, so the zero above is isolation and not an
	// empty table.
	var ownOperations int
	require.NoError(t, withTenantTx(context.Background(), f.pool, f.tenantA, func(txn pgx.Tx) error {
		return txn.QueryRow(context.Background(),
			`SELECT count(*) FROM platform_operation WHERE id = $1`, res.OperationID,
		).Scan(&ownOperations)
	}))
	require.Equal(t, 1, ownOperations)
}

func TestPipeline_StoreRefusesToWriteWithoutATransaction(t *testing.T) {
	f := setup(t)
	store := operation.NewSQLStore()

	// The operation tables are RLS-protected on the transaction-scoped tenant
	// context. A store that quietly fell back to an auto-commit connection
	// would be writing with no tenant context at all.
	err := store.AppendAttempt(context.Background(), operation.Attempt{
		OperationID: uuid.New(), TenantID: f.tenantA, Seq: 1,
		StepID: "demo.x", StepVersion: 1, Event: operation.EventOK,
	})
	require.ErrorIs(t, err, operation.ErrNoTransaction)
}

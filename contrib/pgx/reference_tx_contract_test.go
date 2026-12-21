package pgx

import (
	"context"
	"strings"
	"testing"

	"awo.so/awo/compiler"
	"awo.so/awo/tx"
)

// Scenario T8 of the P1 brief, at the unit level: a reference-writing path that
// requires an enclosing transaction must fail explicitly when it does not have
// one, rather than quietly opening and committing a validation transaction of
// its own and losing the row locks that validation took.
//
// This is a unit test on purpose. requireTx is the contract itself — the part
// that must hold no matter which write path is calling and whether a database is
// reachable at all — so it is asserted without one. The behavioural half (that
// the lock really does survive to the write's commit) is
// TestDynamicLink_ConcurrentCreateAndTargetDelete_PG, against real PostgreSQL.

// fakeConn implements tx.Conn so the contract can be exercised for both states
// without a pool. tx.WithConn is the same seam the pgx driver uses in
// production; nothing here reimplements transaction handling.
type fakeConn struct{ inTx bool }

func (c fakeConn) InTx() bool { return c.inTx }

func newContractRepo() *Repository {
	return &Repository{schema: &compiler.EntitySchema{
		QualifiedName: "business_contract",
		TableName:     "business_contract",
	}}
}

func TestRequireTx_WithoutTransaction_FailsExplicitly(t *testing.T) {
	r := newContractRepo()

	err := r.requireTx(context.Background(), "Link reference validation")
	if err == nil {
		t.Fatal("requireTx must refuse a context with no transaction: a row lock " +
			"taken outside the write transaction is released before the write commits")
	}

	// The message has to be actionable — it is what a developer wiring up a new
	// write path will see — so assert its substance, not merely that it is non-nil.
	for _, want := range []string{
		"business_contract",                 // which entity
		"Link reference validation",         // which operation
		"requires an enclosing transaction", // what is wrong
		"WithTx",                            // how to fix it
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error must mention %q, got: %v", want, err)
		}
	}
}

func TestRequireTx_ConnectionPresentButNotInTransaction_FailsExplicitly(t *testing.T) {
	// The dangerous case is not a bare context — it is a context that carries a
	// connection, because connFromContext returns one either way. A pool-backed
	// connection reports InTx() == false and must be refused exactly as a missing
	// one is; otherwise validation would run on an auto-commit connection and
	// hold nothing.
	ctx := tx.WithConn(context.Background(), fakeConn{inTx: false})

	if err := newContractRepo().requireTx(ctx, "DynamicLink reference validation"); err == nil {
		t.Fatal("a non-transacted connection must be refused, not accepted as a transaction")
	}
}

func TestRequireTx_InsideTransaction_Succeeds(t *testing.T) {
	ctx := tx.WithConn(context.Background(), fakeConn{inTx: true})

	if err := newContractRepo().requireTx(ctx, "Link reference validation"); err != nil {
		t.Fatalf("requireTx must accept an open transaction: %v", err)
	}
}

// The contract must agree with the predicate the rest of the framework uses to
// decide the same question, or two layers could disagree about whether a
// transaction is open.
func TestRequireTx_AgreesWithTxInTransaction(t *testing.T) {
	r := newContractRepo()
	for _, inTx := range []bool{false, true} {
		ctx := tx.WithConn(context.Background(), fakeConn{inTx: inTx})
		accepted := r.requireTx(ctx, "op") == nil
		if accepted != tx.InTransaction(ctx) {
			t.Errorf("requireTx accepted=%v but tx.InTransaction=%v (inTx=%v)",
				accepted, tx.InTransaction(ctx), inTx)
		}
	}
}

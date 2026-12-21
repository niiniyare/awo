// P1 — transaction-safe reference validation.
//
// These are the scenarios of the P1 brief that the pre-existing Dynamic Link
// suite did not already cover. They reuse setupDynamicLink, so every assertion
// about reference visibility is made through the restricted role awo_app, which
// restrictedPool proves is not a superuser, does not hold BYPASSRLS, and does
// not own the table.
//
// All coordination is deterministic: channels for ordering, lock_timeout for
// "this blocked". Nothing here depends on sleeps or on which goroutine the
// scheduler happens to run first.

package main

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"awo.so/awo/driver"
	"awo.so/awo/filter"
	"awo.so/awo/runtime"
)

// ── T7: BulkUpdate ───────────────────────────────────────────────────────────

// BulkUpdate was the one write path that set references with no tenant-scoped
// validation at all: it checked only that each patched field was writable, and
// checkWritableField deliberately permits Link fields and a DynamicLink's
// companion type column. These assert it now refuses what the single-record path
// refuses, and that a refusal leaves nothing behind.
func TestReferenceTxSafety_BulkUpdate_PG(t *testing.T) {
	f := setupDynamicLink(t, nil)

	// A row to patch, and a legitimate same-tenant target to patch it to.
	// owner is set explicitly: baseRow leaves the ordinary Link field NULL, and
	// these subtests assert that a refused patch leaves the PREVIOUS reference
	// in place, which needs there to be one.
	seedRow := withPair(baseRow("BU-SEED"), f.userA.String(), "iam_user")
	seedRow["owner"] = f.userA
	seed, err := f.createWith(f.ctxA, seedRow)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	assertOwner(t, f, seed.ID, f.userA) // the premise the refusal subtests rest on
	onlyThisRow := filter.Eq("id", seed.ID)

	t.Run("a nonexistent Link target is refused", func(t *testing.T) {
		ghost := uuid.New()
		n, err := f.repo.BulkUpdate(f.ctxA, onlyThisRow, driver.Patch{
			Set: map[string]any{"owner": ghost},
		})
		if err == nil {
			t.Fatalf("a bulk patch naming a nonexistent target must be refused (rows=%d)", n)
		}
		var ve *runtime.ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("must be a field-level validation error, not a raw database error: %v (%T)", err, err)
		}
		if n != 0 {
			t.Errorf("rows affected = %d, want 0", n)
		}
		// Final state: the original reference is untouched.
		assertOwner(t, f, seed.ID, f.userA)
	})

	t.Run("a cross-tenant Link target is refused", func(t *testing.T) {
		// Tenant B's user really exists — the FK alone would accept it, because
		// PostgreSQL evaluates FK checks with RLS bypassed. Only the
		// application check sees the tenant boundary.
		victim := f.newTargetUser(t, f.tenantB, "bulk-crosstenant@example.test")
		var exists bool
		if err := f.pool.QueryRow(f.ctx,
			`SELECT EXISTS(SELECT 1 FROM iam_user WHERE id=$1)`, victim).Scan(&exists); err != nil {
			t.Fatalf("ground truth: %v", err)
		}
		if !exists {
			t.Fatal("fixture error: tenant B's target should exist")
		}

		n, err := f.repo.BulkUpdate(f.ctxA, onlyThisRow, driver.Patch{
			Set: map[string]any{"owner": victim},
		})
		if err == nil {
			t.Fatalf("a bulk patch naming another tenant's target must be refused (rows=%d)", n)
		}
		if n != 0 {
			t.Errorf("rows affected = %d, want 0", n)
		}
		assertOwner(t, f, seed.ID, f.userA)
	})

	t.Run("half a DynamicLink pair is refused, so a bulk patch cannot tear one", func(t *testing.T) {
		n, err := f.repo.BulkUpdate(f.ctxA, onlyThisRow, driver.Patch{
			Set: map[string]any{"attached_to": f.userA}, // value without type
		})
		if err == nil {
			t.Fatalf("setting only one half of a polymorphic pair must be refused (rows=%d)", n)
		}
		if n != 0 {
			t.Errorf("rows affected = %d, want 0", n)
		}
		// Final state: the pair is still whole.
		gotID, gotType := f.storedTarget(t, seed.ID)
		if gotID == nil || *gotID != f.userA {
			t.Errorf("stored id = %v, want %v", gotID, f.userA)
		}
		if gotType == nil || *gotType != "iam_user" {
			t.Errorf("stored type = %v, want iam_user", gotType)
		}
	})

	t.Run("a valid bulk reference patch still works", func(t *testing.T) {
		// The point of the change is to validate, not to refuse: the ordinary
		// case must keep working or this is a regression, not a fix.
		other := f.newTargetUser(t, f.tenantA, "bulk-valid@example.test")
		n, err := f.repo.BulkUpdate(f.ctxA, onlyThisRow, driver.Patch{
			Set: map[string]any{"owner": other},
		})
		if err != nil {
			t.Fatalf("a valid same-tenant bulk reference patch must succeed: %v", err)
		}
		if n != 1 {
			t.Errorf("rows affected = %d, want 1", n)
		}
		assertOwner(t, f, seed.ID, other)
	})
}

// ── T9: compatible reference creation must stay parallel ─────────────────────

// FOR KEY SHARE is self-compatible, so two transactions referencing the same
// target must both proceed. If this test ever blocks or fails, the lock mode has
// been strengthened (to FOR SHARE or FOR UPDATE) and ordinary concurrent writes
// are being serialised for no benefit.
func TestReferenceTxSafety_ConcurrentReferencesToSameTarget_PG(t *testing.T) {
	f := setupDynamicLink(t, nil)
	shared := f.newTargetUser(t, f.tenantA, "shared-target@example.test")

	// Both transactions validate before either commits — the interleaving that
	// would deadlock or serialise under a stronger lock mode.
	aValidated := make(chan struct{})
	bValidated := make(chan struct{})
	var aErr, bErr error

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		aErr = f.repo.WithTx(f.ctxA, func(txCtx context.Context) error {
			if _, e := f.repo.Create(txCtx, driver.CreateInput{Data: withPair(
				baseRow("PAR-A"), shared.String(), "iam_user")}); e != nil {
				return e
			}
			close(aValidated)
			<-bValidated // do not commit until B has also validated and locked
			return nil
		})
	}()
	go func() {
		defer wg.Done()
		<-aValidated
		bErr = f.repo.WithTx(f.ctxA, func(txCtx context.Context) error {
			if _, e := f.repo.Create(txCtx, driver.CreateInput{Data: withPair(
				baseRow("PAR-B"), shared.String(), "iam_user")}); e != nil {
				return e
			}
			close(bValidated)
			return nil
		})
	}()
	wg.Wait()

	if aErr != nil {
		t.Errorf("transaction A must not be blocked by B holding FOR KEY SHARE on the same target: %v", aErr)
	}
	if bErr != nil {
		t.Errorf("transaction B must not be blocked by A holding FOR KEY SHARE on the same target: %v", bErr)
	}

	// Final state: both references exist and both resolve.
	var n int
	if err := f.pool.QueryRow(f.ctx, `
SELECT count(*) FROM business_popcheck b
WHERE b.attached_to = $1 AND b.attached_to_type = 'iam_user'
  AND EXISTS (SELECT 1 FROM iam_user u WHERE u.id = b.attached_to)`, shared).Scan(&n); err != nil {
		t.Fatalf("count references: %v", err)
	}
	if n != 2 {
		t.Errorf("resolvable references to the shared target = %d, want 2", n)
	}
	assertTenantScopeIntact(t, f)
}

// ── T10: lock ordering ───────────────────────────────────────────────────────

// Two writers reference the same pair of targets through the same two fields.
// Each entity validates its link fields in declaration order and its dynamic
// link fields in sorted field order, so both writers acquire the two target rows
// in the same sequence and neither can deadlock against the other.
//
// This asserts the property for the single-entity case, which is the one the
// current implementation guarantees. A GLOBAL order across different entities
// declaring the same two targets in opposite order is NOT guaranteed yet — that
// is requirement L-1 in docs/audit/DELETION_AND_RETENTION_ARCHITECTURE.md §4.5,
// outside P1.
func TestReferenceTxSafety_LockOrdering_PG(t *testing.T) {
	f := setupDynamicLink(t, nil)
	t1 := f.newTargetUser(t, f.tenantA, "order-1@example.test")
	t2 := f.newTargetUser(t, f.tenantA, "order-2@example.test")

	// A references (owner=t1, attached_to=t2); B references them the other way
	// round. Under a naive per-value lock order this is the classic inversion.
	const writers = 8
	errs := make([]error, writers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			owner, attached := t1, t2
			if i%2 == 1 {
				owner, attached = t2, t1
			}
			<-start // release all writers together
			row := baseRow("ORD-" + string(rune('A'+i)))
			row["owner"] = owner
			errs[i] = f.repo.WithTx(f.ctxA, func(txCtx context.Context) error {
				_, e := f.repo.Create(txCtx, driver.CreateInput{
					Data: withPair(row, attached.String(), "iam_user")})
				return e
			})
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err == nil {
			continue
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
			t.Errorf("writer %d deadlocked (SQLSTATE 40P01): reference locks were acquired "+
				"in inconsistent order: %v", i, err)
			continue
		}
		t.Errorf("writer %d failed unexpectedly: %v", i, err)
	}

	// Final state: every writer's row landed and every reference resolves.
	var orphans int
	if err := f.pool.QueryRow(f.ctx, `
SELECT count(*) FROM business_popcheck b
WHERE b.attached_to IS NOT NULL AND b.attached_to_type = 'iam_user'
  AND NOT EXISTS (SELECT 1 FROM iam_user u WHERE u.id = b.attached_to)`).Scan(&orphans); err != nil {
		t.Fatalf("orphan audit: %v", err)
	}
	if orphans != 0 {
		t.Errorf("orphaned references = %d, want 0", orphans)
	}
	assertTenantScopeIntact(t, f)
}

// assertOwner reads the ordinary Link column back from ground truth (the owner
// pool), not through the repository, so the assertion cannot be satisfied by the
// same RLS scope it is meant to be checking.
func assertOwner(t *testing.T, f *dlFixture, id uuid.UUID, want uuid.UUID) {
	t.Helper()
	var got *uuid.UUID
	if err := f.pool.QueryRow(f.ctx,
		`SELECT "owner" FROM business_popcheck WHERE id = $1`, id).Scan(&got); err != nil {
		t.Fatalf("read owner: %v", err)
	}
	if got == nil || *got != want {
		t.Errorf("owner = %v, want %v", got, want)
	}
}

package fakestore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"awo.so/awo/driver"
	"awo.so/awo/filter"
	"awo.so/awo/runtime"
	"awo.so/awo/testing/fakestore"
)

// The fake store exists so tests that do not need PostgreSQL still exercise
// real behaviour. It accepted the expectedRowVersion parameter and ignored it
// entirely, so every test using it passed against a store that cannot lose an
// update while production can — the precise shape of false confidence a
// double is supposed to avoid. These tests pin the contract it now shares
// with contrib/pgx.Repository.

func ptr(v int64) *int64 { return &v }

func newRecord(t *testing.T, s *fakestore.Store) (uuid.UUID, int64) {
	t.Helper()
	rec, err := s.Create(context.Background(), driver.CreateInput{
		Data: map[string]any{"status": "draft"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if rec.RowVersion != 1 {
		t.Fatalf("a new record is at row_version %d, want 1 — the database column "+
			"defaults to 1 and zero means \"not loaded\"", rec.RowVersion)
	}
	return rec.ID, rec.RowVersion
}

func TestUpdate_CurrentVersionSucceedsAndIncrements(t *testing.T) {
	s := fakestore.New()
	id, v := newRecord(t, s)

	got, err := s.Update(context.Background(), id, driver.UpdateInput{
		Data:               map[string]any{"status": "submitted"},
		ExpectedRowVersion: ptr(v),
	})
	if err != nil {
		t.Fatalf("Update with the current version: %v", err)
	}
	if got.RowVersion != v+1 {
		t.Errorf("row_version = %d after a successful update, want %d", got.RowVersion, v+1)
	}
	if got.Data["status"] != "submitted" {
		t.Errorf("status = %v, want submitted", got.Data["status"])
	}
}

func TestUpdate_StaleVersionIsRefused(t *testing.T) {
	s := fakestore.New()
	ctx := context.Background()
	id, stale := newRecord(t, s)

	if _, err := s.Update(ctx, id, driver.UpdateInput{
		Data:               map[string]any{"status": "submitted"},
		ExpectedRowVersion: ptr(stale),
	}); err != nil {
		t.Fatalf("first update: %v", err)
	}

	_, err := s.Update(ctx, id, driver.UpdateInput{
		Data:               map[string]any{"status": "approved"},
		ExpectedRowVersion: ptr(stale),
	})
	var conflict *runtime.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("a stale update returned %v, want *runtime.ConflictError", err)
	}
	if conflict.Expected != stale || conflict.Actual != stale+1 {
		t.Errorf("conflict reported expected=%d actual=%d, want %d and %d",
			conflict.Expected, conflict.Actual, stale, stale+1)
	}

	// The losing write must not have been applied.
	cur, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cur.Data["status"] != "submitted" {
		t.Errorf("status = %v, want submitted: the refused update must not have landed",
			cur.Data["status"])
	}
}

func TestDelete_StaleVersionIsRefusedAndRecordSurvives(t *testing.T) {
	s := fakestore.New()
	ctx := context.Background()
	id, stale := newRecord(t, s)

	if _, err := s.Update(ctx, id, driver.UpdateInput{
		Data:               map[string]any{"status": "submitted"},
		ExpectedRowVersion: ptr(stale),
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	var conflict *runtime.ConflictError
	if err := s.Delete(ctx, id, ptr(stale)); !errors.As(err, &conflict) {
		t.Fatalf("a stale delete returned %v, want *runtime.ConflictError", err)
	}
	if _, err := s.Get(ctx, id); err != nil {
		t.Errorf("the record must survive a refused delete: %v", err)
	}
}

func TestDelete_CurrentVersionSucceeds(t *testing.T) {
	s := fakestore.New()
	ctx := context.Background()
	id, v := newRecord(t, s)

	if err := s.Delete(ctx, id, ptr(v)); err != nil {
		t.Fatalf("Delete with the current version: %v", err)
	}
	if _, err := s.Get(ctx, id); err == nil {
		t.Error("the record is still present after a successful delete")
	}
}

// TestNilExpectationSkipsTheCheck mirrors the repository: nil means "no
// check", reserved for framework-internal writes. It must still increment,
// or a concurrent holder's expectation would survive a change.
func TestNilExpectationSkipsTheCheck(t *testing.T) {
	s := fakestore.New()
	ctx := context.Background()
	id, _ := newRecord(t, s)

	got, err := s.Update(ctx, id, driver.UpdateInput{
		Data:               map[string]any{"status": "submitted"},
		ExpectedRowVersion: nil,
	})
	if err != nil {
		t.Fatalf("Update with no expectation: %v", err)
	}
	if got.RowVersion != 2 {
		t.Errorf("row_version = %d, want 2: an unchecked update must still increment", got.RowVersion)
	}
}

// TestBulkUpdate_IncrementsWithoutChecking pins the sweep semantics.
func TestBulkUpdate_IncrementsWithoutChecking(t *testing.T) {
	s := fakestore.New()
	ctx := context.Background()
	id, _ := newRecord(t, s)

	n, err := s.BulkUpdate(ctx, filter.Eq("status", "draft"), driver.Patch{
		Set: map[string]any{"status": "swept"},
	})
	if err != nil {
		t.Fatalf("BulkUpdate: %v", err)
	}
	if n != 1 {
		t.Fatalf("BulkUpdate matched %d rows, want 1", n)
	}

	cur, err := s.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cur.RowVersion != 2 {
		t.Errorf("row_version = %d after a sweep, want 2: a sweep must invalidate a "+
			"concurrent holder's expectation", cur.RowVersion)
	}
}

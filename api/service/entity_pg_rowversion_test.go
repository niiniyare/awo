package service_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/audit"
	"awo.so/awo/def"
	"awo.so/awo/runtime"
	testdb "awo.so/awo/testutil/db"
)

// Optimistic concurrency (K0-5). Before row_version existed, Update issued
// UPDATE ... WHERE id = $1 with no further predicate, and read the current
// row in a separate transaction beforehand. Two users editing the same record
// both succeeded and the later write silently erased the earlier one, with no
// error anywhere and an audit trail that recorded both as applied.

// TestEntityService_PG_Update_StaleRowVersionConflicts is the core case: two
// callers read the same version, both submit it, and exactly one wins.
func TestEntityService_PG_Update_StaleRowVersionConflicts(t *testing.T) {
	h := setupPGService(t, pgEntityName, audit.CategoryData)
	tenantID, ctx := pgActivateTenant(t, h.pool)
	actor := &def.Actor{UserID: uuid.New(), TenantID: tenantID}

	created, err := h.svc.Create(ctx, map[string]any{"status": "draft"}, actor)
	require.NoError(t, err)
	require.EqualValues(t, 1, created.RowVersion, "a new row starts at row_version 1")

	// Both callers hold the same version — the realistic shape of the race:
	// two browser tabs, or a retry racing the original request.
	stale := created.RowVersion

	first, err := h.svc.Update(ctx, created.ID, map[string]any{"status": "submitted"}, actor, &stale)
	require.NoError(t, err, "the first writer holds the current version and must succeed")
	assert.EqualValues(t, 2, first.RowVersion, "a successful update increments row_version")

	_, err = h.svc.Update(ctx, created.ID, map[string]any{"status": "approved"}, actor, &stale)
	require.Error(t, err, "the second writer holds a stale version and must be refused")

	var conflict *runtime.ConflictError
	require.ErrorAs(t, err, &conflict, "a stale version must surface as ConflictError, which the API maps to 409")

	var status string
	require.NoError(t, testdb.QueryRowSQL(t,
		h.pool, `SELECT status FROM `+pgEntityName+` WHERE id = $1`, created.ID).Scan(&status))
	assert.Equal(t, "submitted", status, "the losing write must not have overwritten the winner")
}

// TestEntityService_PG_Update_NilExpectationSkipsTheCheck documents the
// service-level contract deliberately, because it is the one place the
// mechanism can be bypassed.
//
// Nil means "no check" and exists for framework-internal writes that cannot
// have raced anyone — a platform service writing its own row, a hook, a
// filter-driven sweep. It is NOT the API's behaviour: api/handler requires
// the field and refuses the request without it (see
// TestTakeExpectedRowVersion_*), so a caller cannot reach this path by
// forgetting to send a value.
func TestEntityService_PG_Update_NilExpectationSkipsTheCheck(t *testing.T) {
	h := setupPGService(t, pgEntityName, audit.CategoryData)
	tenantID, ctx := pgActivateTenant(t, h.pool)
	actor := &def.Actor{UserID: uuid.New(), TenantID: tenantID}

	created, err := h.svc.Create(ctx, map[string]any{"status": "draft"}, actor)
	require.NoError(t, err)

	updated, err := h.svc.Update(ctx, created.ID, map[string]any{"status": "submitted"}, actor, nil)
	require.NoError(t, err, "an internal caller may write without an expectation")
	assert.EqualValues(t, 2, updated.RowVersion,
		"the token still increments, so a concurrent holder of version 1 goes stale")
}

// TestEntityService_PG_Delete_StaleRowVersionConflicts covers delete, where a
// lost update is unrecoverable rather than merely wrong.
func TestEntityService_PG_Delete_StaleRowVersionConflicts(t *testing.T) {
	h := setupPGService(t, pgEntityName, audit.CategoryData)
	tenantID, ctx := pgActivateTenant(t, h.pool)
	actor := &def.Actor{UserID: uuid.New(), TenantID: tenantID}

	created, err := h.svc.Create(ctx, map[string]any{"status": "draft"}, actor)
	require.NoError(t, err)
	stale := created.RowVersion

	_, err = h.svc.Update(ctx, created.ID, map[string]any{"status": "submitted"}, actor, &stale)
	require.NoError(t, err)

	err = h.svc.Delete(ctx, created.ID, actor, &stale)
	require.Error(t, err, "deleting against a version someone else has superseded must be refused")

	var count int
	require.NoError(t, testdb.QueryRowSQL(t,
		h.pool, `SELECT COUNT(*) FROM `+pgEntityName+` WHERE id = $1`, created.ID).Scan(&count))
	assert.Equal(t, 1, count, "the row must survive a refused delete")
}

// TestEntityService_PG_RowVersion_IsNotClientWritable proves the column is
// framework-managed. If a caller could set it, it would be able to forge the
// expectation it is checked against and defeat the whole mechanism.
func TestEntityService_PG_RowVersion_IsNotClientWritable(t *testing.T) {
	h := setupPGService(t, pgEntityName, audit.CategoryData)
	tenantID, ctx := pgActivateTenant(t, h.pool)
	actor := &def.Actor{UserID: uuid.New(), TenantID: tenantID}

	_, err := h.svc.Create(ctx, map[string]any{"status": "draft", "row_version": 99}, actor)
	require.Error(t, err, "row_version must be refused as a client-supplied field on create")

	created, err := h.svc.Create(ctx, map[string]any{"status": "draft"}, actor)
	require.NoError(t, err)
	v := created.RowVersion

	_, err = h.svc.Update(ctx, created.ID, map[string]any{"row_version": 99}, actor, &v)
	require.Error(t, err, "row_version must be refused as a client-supplied field on update")
}

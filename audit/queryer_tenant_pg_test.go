package audit_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/audit"
	testdb "awo.so/awo/testutil/db"
)

// This file is the database-level regression test for P0-A: cross-tenant audit
// history disclosure.
//
// The defect: audit.queryHistory filtered on (entity_name, record_id) only,
// while its own doc comment claimed "RLS on the connection already restricts
// results to the current tenant". platform_audit_log has RLS explicitly
// DISABLEd (platform/audit/migrations/001_platform_audit_log.up.sql), by
// deliberate architectural decision — ADR-018 (Frozen) makes it a global table
// and assigns tenant scoping for reads to the application layer. That
// application-layer filter was never written, so any caller holding an
// entity-level read permission could retrieve another tenant's
// before_data/after_data row snapshots given only a record UUID.
//
// Because ADR-018 deliberately keeps this table RLS-free, there is no database
// backstop here: the tenant_id predicate in queryHistory is the *entire*
// enforcement boundary. These tests therefore run against the real table
// produced by the real migration, through the real audit.PoolQueryer — not
// against a hand-built table or a bare SQL string.

// auditMigrationSQL reads the real migration file from disk.
func auditMigrationSQL(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "platform", "audit", "migrations", name)
	b, err := os.ReadFile(path)
	require.NoError(t, err, "read real audit migration %s", name)
	return string(b)
}

// seedAuditRow inserts one audit row directly, bypassing the writer. The point
// of these tests is the read boundary, so the rows are placed unambiguously.
const seedAuditRowSQL = `
INSERT INTO platform_audit_log
    (tenant_id, entity_name, record_id, operation, created_at,
     changed_fields, before_data, after_data, context)
VALUES ($1, $2, $3, 'update', now(),
        ARRAY['amount'], $4::jsonb, $5::jsonb, '{}'::jsonb)`

func TestPoolQueryer_History_TenantIsolation_PG(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)

	// Real migration, not a hand-written copy.
	testdb.ApplySQL(t, pool, auditMigrationSQL(t, "001_platform_audit_log.up.sql"))
	testdb.ApplySQL(t, pool, `GRANT SELECT, INSERT ON platform_audit_log TO `+testdb.AppRole+`;`)

	tenantA := uuid.New()
	tenantB := uuid.New()
	recordA := uuid.New()
	recordB := uuid.New()

	for _, row := range []struct {
		tenant uuid.UUID
		record uuid.UUID
		before string
		after  string
	}{
		{tenantA, recordA, `{"amount":1}`, `{"amount":2}`},
		{tenantB, recordB, `{"amount":"TENANT-B-SECRET-BEFORE"}`, `{"amount":"TENANT-B-SECRET-AFTER"}`},
	} {
		_, err := pool.Exec(ctx, seedAuditRowSQL, row.tenant, "business_expense", row.record, row.before, row.after)
		require.NoError(t, err, "seed audit row")
	}

	q := audit.NewPoolQueryer(pool)

	t.Run("TenantCanReadItsOwnHistory", func(t *testing.T) {
		entries, err := q.History(ctx, tenantA, "business_expense", recordA, 0)
		require.NoError(t, err)
		require.Len(t, entries, 1, "tenant A must see its own audit entry")
		assert.Equal(t, float64(1), entries[0].Before["amount"])
	})

	t.Run("OtherTenantCanReadItsOwnHistory", func(t *testing.T) {
		entries, err := q.History(ctx, tenantB, "business_expense", recordB, 0)
		require.NoError(t, err)
		require.Len(t, entries, 1, "tenant B must see its own audit entry")
		assert.Equal(t, "TENANT-B-SECRET-BEFORE", entries[0].Before["amount"])
	})

	// The core regression. Before the fix this returned tenant B's full
	// before_data/after_data snapshots.
	t.Run("TenantCannotReadAnotherTenantsHistoryEvenKnowingTheRecordUUID", func(t *testing.T) {
		entries, err := q.History(ctx, tenantA, "business_expense", recordB, 0)
		require.NoError(t, err, "the denial must be an empty result, not an error that leaks existence")
		assert.Empty(t, entries,
			"tenant A must receive nothing for tenant B's record UUID — got %d entry/entries", len(entries))
	})

	t.Run("NilTenantIsRefusedRatherThanQueryingUnscoped", func(t *testing.T) {
		entries, err := q.History(ctx, uuid.Nil, "business_expense", recordB, 0)
		require.Error(t, err, "a nil tenant must never widen the query")
		assert.ErrorIs(t, err, audit.ErrTenantRequired)
		assert.Empty(t, entries)
	})

	// A record that exists for nobody must look exactly like a record that
	// exists for another tenant — no existence oracle.
	t.Run("UnknownRecordIsIndistinguishableFromAnotherTenantsRecord", func(t *testing.T) {
		unknown, err := q.History(ctx, tenantA, "business_expense", uuid.New(), 0)
		require.NoError(t, err)
		crossTenant, err := q.History(ctx, tenantA, "business_expense", recordB, 0)
		require.NoError(t, err)
		assert.Equal(t, len(unknown), len(crossTenant),
			"a cross-tenant record must be indistinguishable from a nonexistent one")
	})

	t.Run("LimitStillApplies", func(t *testing.T) {
		_, err := pool.Exec(ctx, seedAuditRowSQL, tenantA, "business_expense", recordA,
			`{"amount":2}`, `{"amount":3}`)
		require.NoError(t, err)

		all, err := q.History(ctx, tenantA, "business_expense", recordA, 0)
		require.NoError(t, err)
		require.Len(t, all, 2, "tenant A now has two entries for its record")

		limited, err := q.History(ctx, tenantA, "business_expense", recordA, 1)
		require.NoError(t, err)
		assert.Len(t, limited, 1, "limit must still be honoured")
	})
}

// TestAuditRetentionRole_PrivilegesUnchanged_PG confirms the remediation did
// not disturb the retention privilege model ADR-018 defines: the application
// role keeps INSERT+SELECT only, and audit_retention_role keeps the UPDATE and
// DELETE needed for GDPR anonymisation and archival.
//
// This matters because the obvious alternative fix — enabling RLS on
// platform_audit_log — would have silently overturned a Frozen ADR and broken
// both the no-transaction audit write path (login/logout events, which run
// outside any tenant-context transaction) and these retention operations.
// The chosen fix changes no database object at all, and this test pins that.
func TestAuditRetentionRole_PrivilegesUnchanged_PG(t *testing.T) {
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)
	testdb.ApplySQL(t, pool, auditMigrationSQL(t, "001_platform_audit_log.up.sql"))
	testdb.ApplySQL(t, pool, `GRANT SELECT, INSERT ON platform_audit_log TO `+testdb.AppRole+`;`)

	// RLS must still be off — ADR-018. If someone enables it, the no-tx audit
	// write path and retention jobs break, so this is a deliberate guard, not
	// an endorsement of the exemption.
	var rowSecurity, forced bool
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT c.relrowsecurity, c.relforcerowsecurity
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = 'platform_audit_log'
		  AND n.nspname = current_schema()`).Scan(&rowSecurity, &forced))
	assert.False(t, rowSecurity,
		"platform_audit_log must remain RLS-free per ADR-018; tenant scoping for reads is the "+
			"application-layer predicate in audit.queryHistory, which is tested above")
	assert.False(t, forced)

	for _, tc := range []struct {
		role      string
		privilege string
		want      bool
		why       string
	}{
		{testdb.AppRole, "SELECT", true, "the serving role reads history"},
		{testdb.AppRole, "INSERT", true, "the serving role appends audit records"},
		{testdb.AppRole, "UPDATE", false, "audit records are append-only for the serving role"},
		{testdb.AppRole, "DELETE", false, "audit records are append-only for the serving role"},
		{"audit_retention_role", "UPDATE", true, "GDPR anonymisation"},
		{"audit_retention_role", "DELETE", true, "archival"},
	} {
		var has bool
		err := pool.QueryRow(ctx,
			`SELECT has_table_privilege($1, (current_schema() || '.platform_audit_log'), $2)`,
			tc.role, tc.privilege).Scan(&has)
		require.NoError(t, err)
		assert.Equal(t, tc.want, has,
			"role %q privilege %s: expected %v (%s)", tc.role, tc.privilege, tc.want, tc.why)
	}
}

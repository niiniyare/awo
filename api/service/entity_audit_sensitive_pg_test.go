package service_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/audit"
	"awo.so/awo/def"
	testdb "awo.so/awo/testutil/db"
)

// Audit became unconditional in K0-4, so entities that previously opted out —
// iam_session among them — now write a platform_audit_log row for every
// mutation. That makes redaction load-bearing where it was not before: the
// audit table is append-only and broadly readable (ADR-018), so a credential
// that reaches it cannot be withdrawn.
//
// The declaration side is covered by platform/iam's
// TestIAMSecretFields_AreDeclaredSensitive and TestAuditSanitizer_Redacts*.
// What was missing is the end-to-end path: that a Sensitive field's value
// never appears in a real audit row, for create, update AND delete. Delete is
// the one most easily missed — its audit record carries the pre-deletion
// snapshot as before_data, which is the full row including the secret.

const auditSecret = "argon2id$v=19$UNIQUE-NEEDLE-5f3c1a"

// auditLogContains reports whether any audit row's snapshots mention needle.
// It reads as the table owner, so it sees ground truth rather than whatever a
// tenant-scoped read would show.
func auditLogContains(t *testing.T, h *pgServiceHarness, needle string) bool {
	t.Helper()
	rows, err := testdb.QueryRowsSQL(t, h.pool,
		`SELECT COALESCE(before_data::text, '') || COALESCE(after_data::text, '')
		   FROM platform_audit_log`)
	require.NoError(t, err)
	defer rows.Close()

	found := false
	for rows.Next() {
		var blob string
		require.NoError(t, rows.Scan(&blob))
		if strings.Contains(blob, needle) {
			found = true
		}
	}
	require.NoError(t, rows.Err())
	return found
}

func auditRowsTotal(t *testing.T, h *pgServiceHarness) int {
	t.Helper()
	var n int
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT COUNT(*) FROM platform_audit_log`).Scan(&n))
	return n
}

func TestEntityService_PG_SensitiveField_NeverReachesTheAuditLog(t *testing.T) {
	h := setupPGService(t, pgEntityName, audit.CategoryData)
	tenantID, ctx := pgActivateTenant(t, h.pool)
	actor := &def.Actor{UserID: uuid.New(), TenantID: tenantID}

	// ── create ──────────────────────────────────────────────────────────
	created, err := h.svc.Create(ctx, map[string]any{
		"status": "draft",
		"ssn":    auditSecret,
	}, actor)
	require.NoError(t, err)
	require.GreaterOrEqual(t, auditRowsTotal(t, h), 1, "audit is unconditional: the create must be recorded")
	assert.False(t, auditLogContains(t, h, auditSecret),
		"the Sensitive field's value reached platform_audit_log on create")

	// ── update ──────────────────────────────────────────────────────────
	v := created.RowVersion
	_, err = h.svc.Update(ctx, created.ID, map[string]any{"status": "submitted"}, actor, &v)
	require.NoError(t, err)
	assert.False(t, auditLogContains(t, h, auditSecret),
		"the Sensitive field's value reached platform_audit_log on update — it is carried "+
			"in both the before and after snapshots of an unrelated field change")

	// ── delete ──────────────────────────────────────────────────────────
	// The audit record for a delete carries the whole pre-deletion row as
	// before_data, so this is where an unredacted secret is most likely.
	var v2 int64
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT row_version FROM `+pgEntityName+` WHERE id = $1`, created.ID).Scan(&v2))
	require.NoError(t, h.svc.Delete(ctx, created.ID, actor, &v2))
	assert.False(t, auditLogContains(t, h, auditSecret),
		"the Sensitive field's value reached platform_audit_log on delete, via the "+
			"pre-deletion snapshot")
}

// TestEntityService_PG_SensitiveField_RedactedNotDropped checks the audit
// trail still says a sensitive field was present and changed. Dropping the
// key entirely would be safe but would also make the trail claim nothing
// happened to it, which defeats the point of auditing the mutation.
func TestEntityService_PG_SensitiveField_RedactedNotDropped(t *testing.T) {
	h := setupPGService(t, pgEntityName, audit.CategoryData)
	tenantID, ctx := pgActivateTenant(t, h.pool)
	actor := &def.Actor{UserID: uuid.New(), TenantID: tenantID}

	_, err := h.svc.Create(ctx, map[string]any{"status": "draft", "ssn": auditSecret}, actor)
	require.NoError(t, err)

	var after string
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT COALESCE(after_data::text, '') FROM platform_audit_log LIMIT 1`).Scan(&after))

	assert.NotContains(t, after, auditSecret, "the raw value must not be stored")
	assert.Contains(t, after, "ssn",
		"the field name must survive so the trail records that a sensitive field was written")
	assert.Contains(t, after, "REDACTED",
		"the value must be replaced by the redaction marker, not silently dropped")
}

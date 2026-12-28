package audit_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"awo.so/awo/audit"
	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/def"
	testdb "awo.so/awo/testutil/db"
)

// Redaction must hold at the persistence boundary, not at one call site.
//
// audit.Apply redacts, which covers every framework integration point — but
// AuditWriter is an exported interface and both production writers are
// exported constructors, so any code holding one can call Write directly and
// bypass Apply entirely. platform_audit_log is append-only (ADR-018): a
// credential that lands there cannot be withdrawn, so "the supported call
// path redacts" is not a strong enough invariant. These tests drive each
// writer DIRECTLY, deliberately skipping Apply.

const boundarySecret = "argon2id$v=19$BOUNDARY-NEEDLE-91af3c"

func auditLogHasNeedle(t *testing.T, pool *pgxpool.Pool, needle string) bool {
	t.Helper()
	var n int
	require.NoError(t, testdb.QueryRowSQL(t, pool,
		`SELECT COUNT(*) FROM platform_audit_log
		  WHERE COALESCE(before_data::text,'') || COALESCE(after_data::text,'') LIKE '%'||$1||'%'`,
		needle).Scan(&n))
	return n > 0
}

// sensitiveRecord carries the secret in both snapshots, with the field
// declared sensitive on the record itself — the path RunAuditRecord uses.
func sensitiveRecord() audit.AuditRecord {
	return audit.AuditRecord{
		ID:            uuid.New(),
		TenantID:      uuid.New(),
		EntityName:    "boundary_probe",
		RecordID:      uuid.New(),
		Operation:     audit.OperationUpdate,
		EventCategory: audit.CategoryData,
		// PostgresWriter does not derive severity the way TransactionalWriter
		// does, and the table constrains the column.
		Severity:        audit.SeverityInfo,
		Actor:           &def.Actor{UserID: uuid.New()},
		SensitiveFields: []string{"token_hash"},
		BeforeData:      map[string]any{"token_hash": boundarySecret, "status": "draft"},
		AfterData:       map[string]any{"token_hash": boundarySecret, "status": "submitted"},
	}
}

// newWriter builds each production writer over its own isolated schema, so
// one writer's row cannot satisfy or spoil another's assertion.
func newWriter(t *testing.T, kind string) (audit.AuditWriter, *pgxpool.Pool) {
	t.Helper()
	pool := testdb.SetupTestDB(t)
	testdb.ApplySQL(t, pool, auditMigrationSQL(t, "001_platform_audit_log.up.sql"))
	testdb.ApplySQL(t, pool, `GRANT SELECT, INSERT ON platform_audit_log TO `+testdb.AppRole+`;`)

	q := contribpgx.NewPoolQuerier(pool)
	switch kind {
	case "PostgresWriter":
		return audit.NewPostgresWriter(q), pool
	case "TransactionalWriter":
		return audit.NewTransactionalWriter(q, audit.NewSanitizer(), audit.NewRiskScorer()), pool
	}
	t.Fatalf("unknown writer %q", kind)
	return nil, nil
}

func TestWriters_RedactAtThePersistenceBoundary(t *testing.T) {
	for _, kind := range []string{"PostgresWriter", "TransactionalWriter"} {
		t.Run(kind, func(t *testing.T) {
			w, pool := newWriter(t, kind)

			// Direct Write, NOT through audit.Apply.
			require.NoError(t, w.Write(context.Background(), sensitiveRecord()))

			require.False(t, auditLogHasNeedle(t, pool, boundarySecret),
				"%s.Write stored the raw sensitive value: platform_audit_log is append-only, "+
					"so a credential written here cannot be withdrawn", kind)
		})
	}
}

// TestWriters_RedactButKeepTheFieldName confirms the trail still records that
// a sensitive field changed. Dropping the key would be safe but would make
// the record claim nothing happened to it.
func TestWriters_RedactButKeepTheFieldName(t *testing.T) {
	w, pool := newWriter(t, "PostgresWriter")
	require.NoError(t, w.Write(context.Background(), sensitiveRecord()))

	var after string
	require.NoError(t, testdb.QueryRowSQL(t, pool,
		`SELECT COALESCE(after_data::text,'') FROM platform_audit_log LIMIT 1`).Scan(&after))

	require.NotContains(t, after, boundarySecret)
	require.True(t, strings.Contains(after, "token_hash"),
		"the field name must survive so the trail records that a sensitive field was written")
	require.True(t, strings.Contains(after, "REDACTED"),
		"the value must be replaced by the redaction marker, not silently dropped")
}

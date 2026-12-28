package router_test

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/def"
	idemmigrations "awo.so/awo/migration/idempotency"
	testdb "awo.so/awo/testutil/db"
)

// End-to-end idempotency over the real HTTP route. The unit of the guarantee
// is a transaction, so what matters is not that the second request returns
// the same bytes but that the business table, the audit log and the outbox
// each gained exactly one row.

const idemEntity = "business_idemcheck"

var idemEntityDDL = fmt.Sprintf(`
CREATE TABLE %s (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid NOT NULL REFERENCES platform_tenant(id),
    created_at    timestamptz NOT NULL DEFAULT NOW(),
    updated_at    timestamptz NOT NULL DEFAULT NOW(),
    label         varchar(100) NOT NULL,
    custom_fields jsonb NOT NULL DEFAULT '{}',
    row_version   bigint NOT NULL DEFAULT 1
);
ALTER TABLE %s ENABLE ROW LEVEL SECURITY;
ALTER TABLE %s FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON %s USING (tenant_id = current_tenant_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON %s TO awo_app;
`, idemEntity, idemEntity, idemEntity, idemEntity, idemEntity)

func idemDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:   "idemcheck",
		Module: "business",
		Label:  "IdemCheck",
		Fields: []def.FieldDef{
			{Name: "label", Type: def.FieldTypeData, Required: true, MaxLen: 100},
		},
		Permissions: def.PermissionSet{
			Create: []string{"business.idemcheck.create"},
			Read:   []string{"business.idemcheck.read"},
			Write:  []string{"business.idemcheck.update"},
			Delete: []string{"business.idemcheck.delete"},
		},
	}
}

func setupIdemHarness(t *testing.T) *identityHarness {
	t.Helper()
	// withAudit wires the real TransactionalWriter. Without it the harness
	// uses NoopAuditWriter, and "the replay wrote no second audit record"
	// would hold because no audit record is ever written — a vacuous pass.
	h := setupIdentityHarnessFor(t, idemDef(), idemEntityDDL, idemEntity, withAudit())
	// The real production migration for the claim table.
	testdb.ApplySQL(t, h.pool, readIdemMigrationSQL(t))
	testdb.ActivateTenant(t, h.pool, h.tenantA)
	return h
}

func readIdemMigrationSQL(t *testing.T) string {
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

// post issues a POST carrying an optional idempotency key and returns the
// status, body and whether the response was served from a stored result.
func (h *identityHarness) postIdem(t *testing.T, body, key string) (int, string, bool) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, h.basePath, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+h.tokenA)
	req.Header.Set("X-Tenant-ID", h.tenantA.String())
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-Idempotency-Key", key)
	}
	resp, err := h.app.Test(req, -1)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), resp.Header.Get("X-Idempotency-Replay") == "true"
}

func (h *identityHarness) countIdem(t *testing.T, table string) int {
	t.Helper()
	var n int
	require.NoError(t, testdb.QueryRowSQL(t, h.pool, `SELECT COUNT(*) FROM `+table).Scan(&n))
	return n
}

// countIdemLabel counts only the rows a test created, identified by the
// label it posted. setupIdentityHarnessFor pre-seeds recordA and recordB, so
// a whole-table count would measure the fixture rather than the behaviour.
func (h *identityHarness) countIdemLabel(t *testing.T, label string) int {
	t.Helper()
	var n int
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT COUNT(*) FROM `+idemEntity+` WHERE label = $1`, label).Scan(&n))
	return n
}

// TestIdempotency_HTTP_RepeatedPostCreatesOneRecord is the acceptance test:
// business row, audit row and outbox row must each be singular.
func TestIdempotency_HTTP_RepeatedPostCreatesOneRecord(t *testing.T) {
	h := setupIdemHarness(t)
	const body = `{"label":"first"}`

	status, first, replay := h.postIdem(t, body, "key-1")
	require.Equal(t, http.StatusCreated, status, first)
	require.False(t, replay, "the first request is executed, not replayed")

	before := h.countIdem(t, "platform_audit_log")
	outboxBefore := h.countIdem(t, "events_outbox")

	status, second, replay := h.postIdem(t, body, "key-1")
	require.Equal(t, http.StatusCreated, status, second)
	assert.True(t, replay, "the retry must be marked as a replay")

	assert.Equal(t, 1, h.countIdemLabel(t, "first"),
		"a retried POST created more than one record — the duplicate this exists to prevent")
	assert.Equal(t, before, h.countIdem(t, "platform_audit_log"),
		"the replay wrote another audit record: a replay performs no mutation and must leave no trail of one")
	assert.Equal(t, outboxBefore, h.countIdem(t, "events_outbox"),
		"the replay emitted another outbox event: downstream consumers would see the operation twice")

	// The replayed body must carry the original record, not an empty success.
	var env struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(second), &env))
	assert.Equal(t, "first", env.Data["label"], "the replay must reproduce the original response")

	var firstEnv struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(first), &firstEnv))
	assert.Equal(t, firstEnv.Data["id"], env.Data["id"],
		"the replay must name the record the original request created")
}

// TestIdempotency_HTTP_SameKeyDifferentPayloadConflicts: answering a changed
// request with the old result would discard its intent silently.
func TestIdempotency_HTTP_SameKeyDifferentPayloadConflicts(t *testing.T) {
	h := setupIdemHarness(t)

	status, body, _ := h.postIdem(t, `{"label":"original"}`, "key-2")
	require.Equal(t, http.StatusCreated, status, body)

	status, body, _ = h.postIdem(t, `{"label":"changed"}`, "key-2")
	assert.Equal(t, http.StatusConflict, status,
		"the same key with a different payload must be a 409, not a replay: %s", body)
	assert.Equal(t, 1, h.countIdemLabel(t, "original"),
		"the original must survive")
	assert.Equal(t, 0, h.countIdemLabel(t, "changed"),
		"the conflicting request must not have created anything")
}

// TestIdempotency_HTTP_KeyOrderDoesNotCauseAConflict: a client that
// re-serialises its own payload on retry must still be recognised.
func TestIdempotency_HTTP_KeyOrderDoesNotCauseAConflict(t *testing.T) {
	h := setupIdemHarness(t)

	status, body, _ := h.postIdem(t, `{"label":"x","custom_fields":{}}`, "key-3")
	require.Equal(t, http.StatusCreated, status, body)

	status, body, replay := h.postIdem(t, `{"custom_fields":{},"label":"x"}`, "key-3")
	assert.Equal(t, http.StatusCreated, status, body)
	assert.True(t, replay,
		"reordered object keys are the same request; treating them as a conflict would "+
			"refuse every legitimate retry that re-encoded its body")
}

// TestIdempotency_HTTP_WithoutAKeyNothingIsStored keeps the feature opt-in:
// a caller that sends no key gets the previous behaviour exactly.
func TestIdempotency_HTTP_WithoutAKeyNothingIsStored(t *testing.T) {
	h := setupIdemHarness(t)

	for i := 0; i < 2; i++ {
		status, body, replay := h.postIdem(t, `{"label":"no-key"}`, "")
		require.Equal(t, http.StatusCreated, status, body)
		require.False(t, replay)
	}
	assert.Equal(t, 2, h.countIdemLabel(t, "no-key"),
		"without a key two POSTs are two requests — idempotency must stay opt-in")
	assert.Equal(t, 0, h.countIdem(t, "platform_idempotency_key"),
		"no key means no claim row")
}

// TestIdempotency_HTTP_DifferentTenantsDoNotCollide: keys are client-chosen,
// so collisions across tenants are expected, and a leak here would hand one
// tenant another's response.
func TestIdempotency_HTTP_DifferentTenantsDoNotCollide(t *testing.T) {
	h := setupIdemHarness(t)

	status, body, _ := h.postIdem(t, `{"label":"tenant-a"}`, "shared")
	require.Equal(t, http.StatusCreated, status, body)

	var claims int
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT COUNT(*) FROM platform_idempotency_key WHERE tenant_id = $1`, h.tenantA).Scan(&claims))
	assert.Equal(t, 1, claims, "tenant A's claim must be recorded against tenant A")

	var otherTenantClaims int
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT COUNT(*) FROM platform_idempotency_key WHERE tenant_id <> $1`, h.tenantA).Scan(&otherTenantClaims))
	assert.Equal(t, 0, otherTenantClaims, "no claim may be attributed to another tenant")
}

// TestIdempotency_HTTP_FailedRequestLeavesTheKeyFree: a validation failure
// rolls the claim back with the mutation, so the client's corrected retry is
// not refused as a conflict against a request that never happened.
func TestIdempotency_HTTP_FailedRequestLeavesTheKeyFree(t *testing.T) {
	h := setupIdemHarness(t)

	// label is Required, so this fails validation inside the transaction.
	status, body, _ := h.postIdem(t, `{}`, "key-fail")
	require.Equal(t, http.StatusUnprocessableEntity, status, body)

	assert.Equal(t, 0, h.countIdem(t, "platform_idempotency_key"),
		"a rolled-back claim must leave no row: the key would otherwise be burned by a failure")

	status, body, replay := h.postIdem(t, `{"label":"corrected"}`, "key-fail")
	assert.Equal(t, http.StatusCreated, status, body)
	assert.False(t, replay, "the corrected retry must execute, not replay a failure")
	assert.Equal(t, 1, h.countIdemLabel(t, "corrected"))
}

func TestIdempotency_HTTP_OverlongKeyIsRefused(t *testing.T) {
	h := setupIdemHarness(t)
	status, body, _ := h.postIdem(t, `{"label":"x"}`, strings.Repeat("k", 300))
	assert.Equal(t, http.StatusUnprocessableEntity, status,
		"an overlong key must be refused with a clear message, not a database error: %s", body)
	assert.Equal(t, 0, h.countIdemLabel(t, "x"),
		"a refused request must create nothing")
}

var _ = uuid.Nil

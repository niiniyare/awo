package router_test

// Server-side field-permission tests (TECHNICAL_DEBT.md P1-6).
//
// Hidden and ReadOnly were presentation-only: they changed how the SDUI
// generator rendered a field and nothing more. Sensitive was honoured by the
// audit sanitizer and the OpenAPI generator but NOT on the response path, even
// though def.FieldDef.Sensitive documented itself as excluding the field from
// "standard API" responses and platform/iam's own migration claimed
// password_hash was "Hidden from API responses".
//
// Every test here goes through real HTTP against real PostgreSQL and
// deliberately BYPASSES the generated UI — submitting protected fields
// directly in the request body, which is exactly what the presentation-only
// flags could not stop. Asserting on generated form behaviour would prove
// nothing about the server.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/def"
	testdb "awo.so/awo/testutil/db"
)

// fieldPermsEntity exercises one field per protection the metadata model
// expresses, so each assertion maps to exactly one flag.
func fieldPermsDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:        "fieldperm",
		Module:      "business",
		Label:       "Field Perm",
		LabelPlural: "Field Perms",
		Fields: []def.FieldDef{
			{Name: "label", Type: def.FieldTypeData, Label: "Label", Required: true, MaxLen: 100},
			// Server-managed: a client may never set it.
			{Name: "server_state", Type: def.FieldTypeData, Label: "Server State", ReadOnly: true, MaxLen: 50},
			// Withheld from responses.
			{Name: "secret_token", Type: def.FieldTypeData, Label: "Secret Token", Sensitive: true, MaxLen: 100},
			// Frozen after creation.
			{Name: "external_ref", Type: def.FieldTypeData, Label: "External Ref", Immutable: true, MaxLen: 50},
			// Presentation-only: deliberately NOT a security control.
			{Name: "internal_note", Type: def.FieldTypeData, Label: "Internal Note", Hidden: true, MaxLen: 100},
		},
		Permissions: def.PermissionSet{
			Create: []string{"business.fieldperm.create"},
			Read:   []string{"business.fieldperm.read"},
			Write:  []string{"business.fieldperm.update"},
			Delete: []string{"business.fieldperm.delete"},
		},
	}
}

const fieldPermsDDL = `
CREATE TABLE IF NOT EXISTS business_fieldperm (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid        NOT NULL REFERENCES platform_tenant(id),
    created_at    timestamptz NOT NULL DEFAULT NOW(),
    updated_at    timestamptz NOT NULL DEFAULT NOW(),
    label         varchar(100) NOT NULL,
    server_state  varchar(50),
    secret_token  varchar(100),
    external_ref  varchar(50),
    internal_note varchar(100),
    custom_fields jsonb       NOT NULL DEFAULT '{}',
    row_version bigint NOT NULL DEFAULT 1
);
ALTER TABLE business_fieldperm ENABLE ROW LEVEL SECURITY;
ALTER TABLE business_fieldperm FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON business_fieldperm
    USING (tenant_id = current_tenant_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON business_fieldperm TO awo_app;
`

// columnOf reads one column straight from the table as its owner, so write
// assertions reflect the database rather than the API's own echo.
func (h *identityHarness) columnOf(t *testing.T, column string, id uuid.UUID) (any, bool) {
	t.Helper()
	testdb.ResetRole(t, h.pool)
	defer func() { _ = testdb.TryActivateTenant(h.pool, h.tenantA) }()

	var v any
	err := h.pool.QueryRow(context.Background(),
		fmt.Sprintf(`SELECT %s FROM business_fieldperm WHERE id = $1`, column), id).Scan(&v)
	if err != nil {
		return nil, false
	}
	return v, true
}

func TestFieldPermissions_PG_ReadOnlyFieldRejectsDirectWrites(t *testing.T) {
	h := setupFieldPermsHarness(t)
	a := h.tenantA.String()

	t.Run("rejected on create", func(t *testing.T) {
		status, body := h.do(t, http.MethodPost, h.basePath, h.tokenA, a,
			`{"label":"x","server_state":"client-set-this"}`)
		assert.Equal(t, http.StatusUnprocessableEntity, status,
			"a create supplying a ReadOnly field must be refused: %s", body)
		assert.Contains(t, body, "server_state",
			"the error must name the offending field so the client can fix the request")
	})

	t.Run("rejected on update, and the stored value is unchanged", func(t *testing.T) {
		// Create legitimately, then have the server set the value itself.
		id := h.createFieldPerm(t, `{"label":"base"}`)
		testdb.ResetRole(t, h.pool)
		_, err := h.pool.Exec(context.Background(),
			`UPDATE business_fieldperm SET server_state = 'set-by-server' WHERE id = $1`, id)
		require.NoError(t, err)
		require.NoError(t, testdb.TryActivateTenant(h.pool, h.tenantA))

		status, body := h.do(t, http.MethodPatch, h.basePath+"/"+id.String(), h.tokenA, a,
			`{"server_state":"client-overwrote-it"}`)
		assert.Equal(t, http.StatusUnprocessableEntity, status,
			"an update supplying a ReadOnly field must be refused: %s", body)

		got, found := h.columnOf(t, "server_state", id)
		require.True(t, found)
		assert.Equal(t, "set-by-server", got,
			"the server-managed value must survive a rejected client write")
	})

	t.Run("ordinary fields still writable", func(t *testing.T) {
		id := h.createFieldPerm(t, `{"label":"before"}`)
		status, body := h.do(t, http.MethodPatch, h.basePath+"/"+id.String(), h.tokenA, a,
			`{"label":"after"}`)
		require.Equal(t, http.StatusOK, status, body)
		got, _ := h.columnOf(t, "label", id)
		assert.Equal(t, "after", got, "the protection must not break normal writes")
	})
}

func TestFieldPermissions_PG_SensitiveFieldIsNeverReturned(t *testing.T) {
	h := setupFieldPermsHarness(t)
	a := h.tenantA.String()

	// The value is accepted on write — Sensitive is read protection, not write
	// protection — and must then never come back out.
	id := h.createFieldPerm(t, `{"label":"holder","secret_token":"SUPER-SECRET-VALUE"}`)

	stored, found := h.columnOf(t, "secret_token", id)
	require.True(t, found)
	require.Equal(t, "SUPER-SECRET-VALUE", stored, "the value must genuinely be persisted")

	for _, tc := range []struct{ name, method, path, body string }{
		{"GET", http.MethodGet, h.basePath + "/" + id.String(), ""},
		{"LIST", http.MethodGet, h.basePath, ""},
		{"PATCH response", http.MethodPatch, h.basePath + "/" + id.String(), `{"label":"touched"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := h.do(t, tc.method, tc.path, h.tokenA, a, tc.body)
			require.True(t, status == http.StatusOK || status == http.StatusCreated,
				"unexpected status %d: %s", status, body)
			assert.NotContains(t, body, "SUPER-SECRET-VALUE",
				"a Sensitive field's value must never appear in an API response")
			assert.NotContains(t, body, "secret_token",
				"the Sensitive field must be absent entirely, not merely blanked")
		})
	}

	t.Run("CREATE response", func(t *testing.T) {
		status, body := h.do(t, http.MethodPost, h.basePath, h.tokenA, a,
			`{"label":"second","secret_token":"ANOTHER-SECRET"}`)
		require.Equal(t, http.StatusCreated, status, body)
		assert.NotContains(t, body, "ANOTHER-SECRET",
			"the create response must not echo a Sensitive value back")
	})
}

func TestFieldPermissions_PG_ImmutableFieldStillEnforced(t *testing.T) {
	h := setupFieldPermsHarness(t)
	a := h.tenantA.String()

	id := h.createFieldPerm(t, `{"label":"x","external_ref":"REF-1"}`)

	status, body := h.do(t, http.MethodPatch, h.basePath+"/"+id.String(), h.tokenA, a,
		`{"external_ref":"REF-2"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, status,
		"an Immutable field must stay unchangeable: %s", body)

	got, _ := h.columnOf(t, "external_ref", id)
	assert.Equal(t, "REF-1", got)
}

// Hidden is presentation-only by design. Pinning that keeps the distinction
// honest: if someone later makes Hidden strip responses, this test fails and
// forces the documentation to be updated with it.
func TestFieldPermissions_PG_HiddenIsPresentationOnlyNotSecurity(t *testing.T) {
	h := setupFieldPermsHarness(t)
	a := h.tenantA.String()

	id := h.createFieldPerm(t, `{"label":"x","internal_note":"VISIBLE-VIA-API"}`)

	status, body := h.do(t, http.MethodGet, h.basePath+"/"+id.String(), h.tokenA, a, "")
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, "VISIBLE-VIA-API",
		"Hidden is documented as presentation-only and must NOT be mistaken for a "+
			"security control — use Sensitive to withhold a field from responses")
	_ = id
}

// Tenant ownership fields are server-owned: a client cannot redirect a record
// into another tenant by supplying tenant_id in the body.
func TestFieldPermissions_PG_TenantOwnershipCannotBeSetByTheClient(t *testing.T) {
	h := setupFieldPermsHarness(t)

	// Baseline: the harness seeds one row per tenant, so the assertion below
	// must be "no NEW row in tenant B", not "tenant B is empty".
	beforeB := h.rowCount(t, h.tenantB)

	status, body := h.do(t, http.MethodPost, h.basePath, h.tokenA, h.tenantA.String(),
		fmt.Sprintf(`{"label":"ownership","tenant_id":"%s"}`, h.tenantB))
	require.True(t, status == http.StatusCreated || status == http.StatusUnprocessableEntity,
		"unexpected status %d: %s", status, body)

	if status == http.StatusCreated {
		var created struct {
			Data struct {
				TenantID uuid.UUID `json:"tenant_id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &created))
		assert.Equal(t, h.tenantA, created.Data.TenantID,
			"tenant_id must come from the authenticated session, never from the request body")
	}

	// Either way, no NEW row may have landed in tenant B.
	assert.Equal(t, beforeB, h.rowCount(t, h.tenantB),
		"a client-supplied tenant_id must not place a row in another tenant")
}

// ── harness ──────────────────────────────────────────────────────────────────

// setupFieldPermsHarness reuses the identity harness's real router wiring and
// swaps in the field-permission entity.
func setupFieldPermsHarness(t *testing.T) *identityHarness {
	t.Helper()
	h := setupIdentityHarnessFor(t, fieldPermsDef(), fieldPermsDDL, "business_fieldperm")
	return h
}

// createFieldPerm creates one record through the real API and returns its id.
func (h *identityHarness) createFieldPerm(t *testing.T, body string) uuid.UUID {
	t.Helper()
	status, resp := h.do(t, http.MethodPost, h.basePath, h.tokenA, h.tenantA.String(), body)
	require.Equal(t, http.StatusCreated, status, resp)
	var created struct {
		Data struct {
			ID uuid.UUID `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp), &created))
	require.NotEqual(t, uuid.Nil, created.Data.ID)
	return created.Data.ID
}

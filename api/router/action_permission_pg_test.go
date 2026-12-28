package router_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/def"
	testdb "awo.so/awo/testutil/db"
)

// ActionDef.Permission and PermissionSet.Actions were two sources of truth
// for one decision, and the compiler read only the second.
// PermissionSet.Actions' own doc comment says "the framework verifies the
// caller holds the permission declared on ActionDef.Permission", which was
// not what happened: emitPermissionGrants iterated PermissionSet.Actions
// alone, so an entity declaring Permission on the ActionDef and nothing in
// the map produced no grant at all. The route was still mounted with a
// permission check, which then could not pass for anyone — the action was
// unreachable for every caller, including those holding exactly the
// permission it declared.
//
// Fail-closed, so not an access hole, but a declared permission silently
// ignored. These tests drive the real HTTP route, which is where the two
// declarations meet.

const actionPermEntity = "business_actionperm"

var actionPermDDL = fmt.Sprintf(`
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
`, actionPermEntity, actionPermEntity, actionPermEntity, actionPermEntity, actionPermEntity)

// actionPermDef declares its action permission ONLY on the ActionDef, with no
// PermissionSet.Actions entry — the combination that used to be unreachable.
func actionPermDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:   "actionperm",
		Module: "business",
		Label:  "ActionPerm",
		Fields: []def.FieldDef{
			{Name: "label", Type: def.FieldTypeData, Required: true, MaxLen: 100},
		},
		Permissions: def.PermissionSet{
			Create: []string{"business.actionperm.create"},
			Read:   []string{"business.actionperm.read"},
			Write:  []string{"business.actionperm.update"},
			Delete: []string{"business.actionperm.delete"},
			// Deliberately no Actions map.
		},
		Actions: []def.ActionDef{
			{
				Name:       "touch",
				Label:      "Touch",
				Permission: "business.actionperm.update",
				HandlerFunc: func(actx *def.ActionContext) (*def.ActionResult, error) {
					repo := actx.Runtime.Repo(actionPermEntity)
					if _, err := repo.Update(actx.Ctx, actx.RecordID,
						map[string]any{"label": "touched"}); err != nil {
						return nil, err
					}
					return &def.ActionResult{Message: "touched"}, nil
				},
			},
		},
	}
}

func setupActionPermHarness(t *testing.T) *identityHarness {
	t.Helper()
	return setupIdentityHarnessFor(t, actionPermDef(), actionPermDDL, actionPermEntity)
}

// TestAction_PG_PermissionOnActionDefIsHonoured is the regression test: a
// holder of the declared permission must be able to invoke the action.
func TestAction_PG_PermissionOnActionDefIsHonoured(t *testing.T) {
	h := setupActionPermHarness(t)

	status, body := h.do(t, http.MethodPost,
		h.basePath+"/"+h.recordA.String()+"/touch", h.tokenA, h.tenantA.String(), "")

	assert.Equal(t, http.StatusOK, status,
		"the caller holds business.actionperm.update, which the ActionDef declares: %s", body)
}

// TestAction_PG_UnauthorizedCallerIsRefused is the other half, and the one
// that matters for security: honouring ActionDef.Permission must not be
// achieved by skipping the check.
func TestAction_PG_UnauthorizedCallerIsRefused(t *testing.T) {
	h := setupActionPermHarness(t)

	// tokenNP is authenticated in tenant A but holds no permission on this
	// entity at all.
	status, body := h.do(t, http.MethodPost,
		h.basePath+"/"+h.recordA.String()+"/touch", h.tokenNP, h.tenantA.String(), "")

	assert.Equal(t, http.StatusForbidden, status,
		"a caller with no permission must be refused, not allowed through: %s", body)

	var label string
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT label FROM `+actionPermEntity+` WHERE id = $1`, h.recordA).Scan(&label))
	assert.NotEqual(t, "touched", label,
		"the refused action must not have run its handler")
}

// TestAction_PG_CrossTenantActionIsRefused keeps tenant isolation explicit on
// the action route, not only on CRUD.
func TestAction_PG_CrossTenantActionIsRefused(t *testing.T) {
	h := setupActionPermHarness(t)

	// Tenant A's token, claiming tenant B via the header.
	status, body := h.do(t, http.MethodPost,
		h.basePath+"/"+h.recordA.String()+"/touch", h.tokenA, h.tenantB.String(), "")

	assert.NotEqual(t, http.StatusOK, status,
		"an action invoked against another tenant must not succeed: %s", body)
}

package router_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/def"
	"awo.so/awo/runtime"
	testdb "awo.so/awo/testutil/db"
)

// A custom action's handler used to be called bare, outside any transaction
// the framework opened. Everything it wrote through ActionContext.Repo
// committed statement by statement, so a handler that wrote and then failed
// left the write behind while reporting the failure. A handler could open its
// own transaction through Runtime.Tx, but nothing required it, and a handler
// that did not was indistinguishable from one that did.
//
// K0-6 wraps the handler in one transaction. These tests exercise the real
// HTTP route, because the wrapping lives in the handler: asserting it at the
// service layer would only re-prove that WithTx rolls back.

const actionTxEntity = "business_actiontx"

var actionTxDDL = fmt.Sprintf(`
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
`, actionTxEntity, actionTxEntity, actionTxEntity, actionTxEntity, actionTxEntity)

// actionTxDef declares two actions over the same write, differing only in
// what happens after it. That is the whole experiment: the write is
// identical, so any difference in the stored result is the transaction.
func actionTxDef() *def.SystemDefinition {
	write := func(actx *def.ActionContext) error {
		repo := actx.Runtime.Repo(actionTxEntity)
		_, err := repo.Update(actx.Ctx, actx.RecordID, map[string]any{"label": "written-by-action"})
		return err
	}
	return &def.SystemDefinition{
		Name:   "actiontx",
		Module: "business",
		Label:  "ActionTx",
		Fields: []def.FieldDef{
			{Name: "label", Type: def.FieldTypeData, Required: true, MaxLen: 100},
		},
		Permissions: def.PermissionSet{
			Create: []string{"business.actiontx.create"},
			Read:   []string{"business.actiontx.read"},
			Write:  []string{"business.actiontx.update"},
			Delete: []string{"business.actiontx.delete"},
			// The route's Casbin check is (entity, actionName), and the grant
			// binding a permission to that pair comes from this map — not
			// from ActionDef.Permission, which the compiler does not read.
			Actions: map[string][]string{
				"commits":           {"business.actiontx.update"},
				"writes_then_fails": {"business.actiontx.update"},
			},
		},
		Actions: []def.ActionDef{
			{
				Name:       "commits",
				Label:      "Commits",
				Permission: "business.actiontx.update",
				HandlerFunc: func(actx *def.ActionContext) (*def.ActionResult, error) {
					if err := write(actx); err != nil {
						return nil, err
					}
					return &def.ActionResult{Message: "written"}, nil
				},
			},
			{
				Name:       "writes_then_fails",
				Label:      "Writes then fails",
				Permission: "business.actiontx.update",
				HandlerFunc: func(actx *def.ActionContext) (*def.ActionResult, error) {
					if err := write(actx); err != nil {
						return nil, err
					}
					return nil, &runtime.BusinessError{
						Code:    "action.deliberate_failure",
						Message: "failing after a successful write, on purpose",
						Status:  422,
					}
				},
			},
		},
	}
}

func setupActionTxHarness(t *testing.T) *identityHarness {
	t.Helper()
	return setupIdentityHarnessFor(t, actionTxDef(), actionTxDDL, actionTxEntity)
}

func actionTxLabel(t *testing.T, h *identityHarness) string {
	t.Helper()
	var label string
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT label FROM `+actionTxEntity+` WHERE id = $1`, h.recordA).Scan(&label))
	return label
}

// TestAction_PG_FailureRollsBackTheHandlersWrites is the regression test. The
// handler writes, then returns an error; the write must not survive.
func TestAction_PG_FailureRollsBackTheHandlersWrites(t *testing.T) {
	h := setupActionTxHarness(t)
	before := actionTxLabel(t, h)

	status, body := h.do(t, http.MethodPost,
		h.basePath+"/"+h.recordA.String()+"/writes_then_fails", h.tokenA, h.tenantA.String(), "")

	assert.Equal(t, http.StatusUnprocessableEntity, status,
		"the handler's own error must reach the client: %s", body)
	assert.Equal(t, before, actionTxLabel(t, h),
		"a failed action must leave no part of its write behind")
}

// TestAction_PG_SuccessCommitsTheHandlersWrites is the other half: wrapping
// the handler must not swallow a successful write.
func TestAction_PG_SuccessCommitsTheHandlersWrites(t *testing.T) {
	h := setupActionTxHarness(t)

	status, body := h.do(t, http.MethodPost,
		h.basePath+"/"+h.recordA.String()+"/commits", h.tokenA, h.tenantA.String(), "")

	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "written-by-action", actionTxLabel(t, h),
		"a successful action must commit its write")
}

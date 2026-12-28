package router_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/def"
	"awo.so/awo/runtime"
	testdb "awo.so/awo/testutil/db"
)

// The complete document lifecycle through the real HTTP API, proving every
// operation reaches the same executor: create, update, submit, cancel.
//
// What matters is not that each call returns a status but that the
// enforcement holds from the outside — a client cannot set the state field
// directly, cannot submit twice, cannot submit a stale document, and cannot
// renumber one.

const lcEntity = "business_lifecheck"

var lcDDL = fmt.Sprintf(`
CREATE TABLE %s (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid NOT NULL REFERENCES platform_tenant(id),
    created_at    timestamptz NOT NULL DEFAULT NOW(),
    updated_at    timestamptz NOT NULL DEFAULT NOW(),
    label         varchar(100) NOT NULL,
    status        varchar(20)  NOT NULL DEFAULT 'draft',
    doc_no        varchar(50),
    custom_fields jsonb NOT NULL DEFAULT '{}',
    row_version   bigint NOT NULL DEFAULT 1
);
ALTER TABLE %s ENABLE ROW LEVEL SECURITY;
ALTER TABLE %s FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON %s USING (tenant_id = current_tenant_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON %s TO awo_app;
`, lcEntity, lcEntity, lcEntity, lcEntity, lcEntity)

func lcDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:    "lifecheck",
		Module:  "business",
		Label:   "LifeCheck",
		Profile: def.ProfileDocument,
		Fields: []def.FieldDef{
			{Name: "label", Type: def.FieldTypeData, Required: true, MaxLen: 100},
			{Name: "status", Type: def.FieldTypeSelect, Role: def.RoleState, MaxLen: 20,
				Options: []string{"draft", "submitted", "cancelled"},
				Default: func() any { return "draft" }},
			{Name: "doc_no", Type: def.FieldTypeData, Role: def.RoleNumber, MaxLen: 50},
		},
		Permissions: def.PermissionSet{
			Create: []string{"business.lifecheck.create"},
			Read:   []string{"business.lifecheck.read"},
			Write:  []string{"business.lifecheck.update"},
			Delete: []string{"business.lifecheck.delete"},
			Actions: map[string][]string{
				"submit": {"business.lifecheck.update"},
				"cancel": {"business.lifecheck.update"},
			},
		},
		Actions: []def.ActionDef{
			{Name: "submit", Label: "Submit", Kind: def.ActionKindTransition,
				From: []string{"draft"}, To: "submitted",
				Permission: "business.lifecheck.update"},
			{Name: "cancel", Label: "Cancel", Kind: def.ActionKindTransition,
				From: []string{"draft", "submitted"}, To: "cancelled",
				Permission: "business.lifecheck.update"},
		},
	}
}

func setupLifecycle(t *testing.T) *identityHarness {
	t.Helper()
	// withAudit wires the real TransactionalWriter. Without it the harness
	// uses NoopAuditWriter and every audit assertion below would compare 0
	// to 0 and pass without proving anything.
	h := setupIdentityHarnessFor(t, lcDef(), lcDDL, lcEntity, withAudit(), withOutbox())
	testdb.ApplySQL(t, h.pool, readIdemMigrationSQL(t))
	testdb.ActivateTenant(t, h.pool, h.tenantA)
	return h
}

type lcDoc struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Label      string `json:"label"`
	DocNo      any    `json:"doc_no"`
	RowVersion int64  `json:"row_version"`
}

func lcDecode(t *testing.T, body string) lcDoc {
	t.Helper()
	var env struct {
		Data lcDoc `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &env), "body: %s", body)
	return env.Data
}

func (h *identityHarness) lcCreate(t *testing.T, label string) lcDoc {
	t.Helper()
	status, body := h.do(t, http.MethodPost, h.basePath, h.tokenA, h.tenantA.String(),
		fmt.Sprintf(`{"label":%q}`, label))
	require.Equal(t, http.StatusCreated, status, body)
	return lcDecode(t, body)
}

func (h *identityHarness) lcAction(t *testing.T, id, action string, version int64) (int, string) {
	t.Helper()
	return h.do(t, http.MethodPost, h.basePath+"/"+id+"/"+action, h.tokenA, h.tenantA.String(),
		fmt.Sprintf(`{"row_version":%d}`, version))
}

// TestLifecycle_HTTP_FullPath walks create → update → submit → cancel.
func TestLifecycle_HTTP_FullPath(t *testing.T) {
	h := setupLifecycle(t)

	doc := h.lcCreate(t, "first")
	assert.Equal(t, "draft", doc.Status, "a new document starts in the profile's initial state")
	require.EqualValues(t, 1, doc.RowVersion)

	// Update while draft.
	status, body := h.do(t, http.MethodPatch, h.basePath+"/"+doc.ID, h.tokenA, h.tenantA.String(),
		`{"label":"revised"}`)
	require.Equal(t, http.StatusOK, status, body)
	updated := lcDecode(t, body)
	assert.Equal(t, "revised", updated.Label)
	assert.EqualValues(t, 2, updated.RowVersion)

	// Submit.
	status, body = h.lcAction(t, doc.ID, "submit", updated.RowVersion)
	require.Equal(t, http.StatusOK, status, body)
	submitted := lcDecode(t, body)
	assert.Equal(t, "submitted", submitted.Status,
		"the declared transition must move the state; the client never sent it")
	assert.Greater(t, submitted.RowVersion, updated.RowVersion,
		"a lifecycle move is a mutation and must bump row_version")

	// Cancel from submitted.
	status, body = h.lcAction(t, doc.ID, "cancel", submitted.RowVersion)
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "cancelled", lcDecode(t, body).Status)
}

// TestLifecycle_HTTP_StateFieldNotWritableDirectly is the central guarantee:
// if a client can PATCH the state, every From check is bypassable and a
// document can reach "submitted" without passing its gate.
func TestLifecycle_HTTP_StateFieldNotWritableDirectly(t *testing.T) {
	h := setupLifecycle(t)
	doc := h.lcCreate(t, "guarded")

	status, body := h.do(t, http.MethodPatch, h.basePath+"/"+doc.ID, h.tokenA, h.tenantA.String(),
		`{"status":"submitted"}`)
	assert.Equal(t, http.StatusConflict, status,
		"sending the state as a field must be refused: %s", body)
	assert.Contains(t, body, "field_not_writable")

	var stored string
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT status FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&stored))
	assert.Equal(t, "draft", stored, "the refused write must not have landed")
}

// TestLifecycle_HTTP_InvalidTransitionRefused: submit applies in draft only,
// so submitting twice must fail rather than silently re-submit.
func TestLifecycle_HTTP_InvalidTransitionRefused(t *testing.T) {
	h := setupLifecycle(t)
	doc := h.lcCreate(t, "once")

	status, body := h.lcAction(t, doc.ID, "submit", doc.RowVersion)
	require.Equal(t, http.StatusOK, status, body)
	submitted := lcDecode(t, body)

	status, body = h.lcAction(t, doc.ID, "submit", submitted.RowVersion)
	assert.Equal(t, http.StatusConflict, status,
		"a second submit must be refused: %s", body)
	assert.Contains(t, body, "invalid_state_transition")
	assert.Contains(t, body, "draft", "the error should name the states the action applies in")
}

// TestLifecycle_HTTP_StaleVersionRefusedOnAction: two clients reading the
// same draft must not both submit it.
func TestLifecycle_HTTP_StaleVersionRefusedOnAction(t *testing.T) {
	h := setupLifecycle(t)
	doc := h.lcCreate(t, "race")
	stale := doc.RowVersion

	status, body := h.lcAction(t, doc.ID, "submit", stale)
	require.Equal(t, http.StatusOK, status, body)

	status, body = h.lcAction(t, doc.ID, "cancel", stale)
	assert.Equal(t, http.StatusConflict, status,
		"an action against a superseded version must be refused: %s", body)
}

// TestLifecycle_HTTP_GeneratedNumberNotRenumberable: a document's identifier
// is assigned once; changing it breaks every reference to it.
func TestLifecycle_HTTP_GeneratedNumberNotRenumberable(t *testing.T) {
	h := setupLifecycle(t)

	// Supplying the number AT CREATION is legitimate — an imported document
	// already carrying its own.
	status, body := h.do(t, http.MethodPost, h.basePath, h.tokenA, h.tenantA.String(),
		`{"label":"imported","doc_no":"EXT-1"}`)
	require.Equal(t, http.StatusCreated, status, body)
	doc := lcDecode(t, body)
	assert.Equal(t, "EXT-1", doc.DocNo, "an externally supplied identifier must survive creation")

	status, body = h.do(t, http.MethodPatch, h.basePath+"/"+doc.ID, h.tokenA, h.tenantA.String(),
		`{"doc_no":"EXT-2"}`)
	assert.Equal(t, http.StatusConflict, status,
		"renumbering an existing document must be refused: %s", body)
	assert.Contains(t, body, "field_not_writable")
}

// TestLifecycle_HTTP_UnauthorizedActionRefused: the executor consults the
// evaluator itself, so the check does not depend on route middleware alone.
func TestLifecycle_HTTP_UnauthorizedActionRefused(t *testing.T) {
	h := setupLifecycle(t)
	doc := h.lcCreate(t, "guarded")

	status, body := h.do(t, http.MethodPost, h.basePath+"/"+doc.ID+"/submit",
		h.tokenNP, h.tenantA.String(), fmt.Sprintf(`{"row_version":%d}`, doc.RowVersion))
	assert.Equal(t, http.StatusForbidden, status,
		"a caller without the action's permission must be refused: %s", body)

	var stored string
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT status FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&stored))
	assert.Equal(t, "draft", stored, "the refused action must not have moved the document")
}

// TestLifecycle_HTTP_AuditAndOutboxRecordTheTransition: a lifecycle move is a
// mutation and must leave the same trail as any other change.
func TestLifecycle_HTTP_AuditAndOutboxRecordTheTransition(t *testing.T) {
	h := setupLifecycle(t)
	doc := h.lcCreate(t, "audited")

	auditBefore := h.countIdem(t, "platform_audit_log")
	outboxBefore := h.countIdem(t, "events_outbox")

	status, body := h.lcAction(t, doc.ID, "submit", doc.RowVersion)
	require.Equal(t, http.StatusOK, status, body)

	assert.Greater(t, h.countIdem(t, "platform_audit_log"), auditBefore,
		"the transition must produce an audit record")

	assert.Greater(t, h.countIdem(t, "events_outbox"), outboxBefore,
		"the transition must produce an outbox event")

	var before, after string
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT COALESCE(before_data::text,''), COALESCE(after_data::text,'')
		   FROM platform_audit_log ORDER BY created_at DESC LIMIT 1`).Scan(&before, &after))
	assert.Contains(t, before, "draft", "the audit record must show the state it moved from")
	assert.Contains(t, after, "submitted", "and the state it moved to")
}

// TestLifecycle_HTTP_RepeatedSubmitIsIdempotent: with a key, a retried submit
// produces one transition and one audit record.
func TestLifecycle_HTTP_RepeatedSubmitIsIdempotent(t *testing.T) {
	h := setupLifecycle(t)
	doc := h.lcCreate(t, "retried")

	post := func(key string) (int, string, bool) {
		req := newLCRequest(t, h, doc.ID, doc.RowVersion, key)
		resp, err := h.app.Test(req, -1)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw := readAllString(t, resp.Body)
		return resp.StatusCode, raw, resp.Header.Get("X-Idempotency-Replay") == "true"
	}

	status, body, replay := post("submit-key")
	require.Equal(t, http.StatusOK, status, body)
	require.False(t, replay)

	auditAfterFirst := h.countIdem(t, "platform_audit_log")

	status, body, replay = post("submit-key")
	require.Equal(t, http.StatusOK, status, body)
	assert.True(t, replay, "the retry must be served from the stored result")
	assert.Equal(t, auditAfterFirst, h.countIdem(t, "platform_audit_log"),
		"a replay performs no mutation and must leave no second audit record")

	var stored string
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT status FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&stored))
	assert.Equal(t, "submitted", stored)
}

func newLCRequest(t *testing.T, h *identityHarness, id string, version int64, key string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		h.basePath+"/"+id+"/submit",
		strings.NewReader(fmt.Sprintf(`{"row_version":%d}`, version)))
	req.Header.Set("Authorization", "Bearer "+h.tokenA)
	req.Header.Set("X-Tenant-ID", h.tenantA.String())
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-Idempotency-Key", key)
	}
	return req
}

func readAllString(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(b)
}

// ── Batch delete ────────────────────────────────────────────────────────────

// TestLifecycle_HTTP_BatchDeleteIsVersionAware replaces the earlier test that
// asserted batch delete refused lifecycle entities outright.
//
// That refusal existed because the route deleted without any expected
// row_version, which made it the one mutation path that could lose a
// concurrent update. Now every batch entry carries a version and each delete
// goes through the executor, so batch delete has parity with single delete
// and the blanket refusal is no longer the right answer — a profiled entity
// is deletable exactly as it is one at a time.
func TestLifecycle_HTTP_BatchDeleteIsVersionAware(t *testing.T) {
	h := setupLifecycle(t)
	doc := h.lcCreate(t, "batch-target")

	status, body := h.do(t, http.MethodDelete, h.basePath, h.tokenA, h.tenantA.String(),
		fmt.Sprintf(`{"records":[{"id":%q,"row_version":%d}]}`, doc.ID, doc.RowVersion))
	require.Equal(t, http.StatusOK, status, body)

	var stored int
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT COUNT(*) FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&stored))
	assert.Equal(t, 0, stored, "the versioned batch delete must have removed the record")
}

// ── Custom action handler limits ────────────────────────────────────────────

// lcHandlerDef adds two handler-backed actions to the lifecycle entity, each
// writing through ActionContext.Repo — the in-process port a custom handler
// gets. def.ActionEntityRepo cannot carry an expected row_version without
// changing def.ActionRuntime, which is frozen, so what a handler can and
// cannot bypass through it is pinned here rather than assumed.
func lcHandlerDef() *def.SystemDefinition {
	d := lcDef()
	d.Permissions.Actions["sneak_state"] = []string{"business.lifecheck.update"}
	d.Permissions.Actions["touch_label"] = []string{"business.lifecheck.update"}
	d.Actions = append(d.Actions,
		def.ActionDef{
			Name: "sneak_state", Label: "Sneak state",
			Permission: "business.lifecheck.update",
			HandlerFunc: func(actx *def.ActionContext) (*def.ActionResult, error) {
				// The bypass attempt: set the lifecycle state directly,
				// skipping every From check the declarations enforce.
				_, err := actx.Runtime.Repo(lcEntity).
					Update(actx.Ctx, actx.RecordID, map[string]any{"status": "submitted"})
				if err != nil {
					return nil, err
				}
				return &def.ActionResult{Message: "moved"}, nil
			},
		},
		def.ActionDef{
			Name: "touch_label", Label: "Touch label",
			Permission: "business.lifecheck.update",
			HandlerFunc: func(actx *def.ActionContext) (*def.ActionResult, error) {
				// An ordinary write, which must keep working.
				_, err := actx.Runtime.Repo(lcEntity).
					Update(actx.Ctx, actx.RecordID, map[string]any{"label": "touched-by-handler"})
				if err != nil {
					return nil, err
				}
				return &def.ActionResult{Message: "touched"}, nil
			},
		},
	)
	return d
}

func setupLifecycleWithHandlers(t *testing.T) *identityHarness {
	t.Helper()
	h := setupIdentityHarnessFor(t, lcHandlerDef(), lcDDL, lcEntity, withAudit(), withOutbox())
	testdb.ApplySQL(t, h.pool, readIdemMigrationSQL(t))
	testdb.ActivateTenant(t, h.pool, h.tenantA)
	return h
}

// TestCustomAction_CannotWriteStateThroughRepo proves the field-role
// safeguard reaches a custom handler.
//
// Executor.checkFieldRoles only sees commands that reach the executor, and a
// handler writing through ActionContext.Repo calls EntityService directly.
// The guard therefore lives in EntityService.Update, which closes this path
// and every other direct caller, and the executor marks the one context in
// which a declared transition may write the state.
func TestCustomAction_CannotWriteStateThroughRepo(t *testing.T) {
	h := setupLifecycleWithHandlers(t)
	doc := h.lcCreate(t, "sneaky")

	status, body := h.do(t, http.MethodPost,
		h.basePath+"/"+doc.ID+"/sneak_state", h.tokenA, h.tenantA.String(), "")

	assert.Equal(t, http.StatusConflict, status,
		"a handler writing the state field through Repo must be refused: %s", body)
	assert.Contains(t, body, "field_not_writable")

	var stored string
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT status FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&stored))
	assert.Equal(t, "draft", stored,
		"the refused handler write must have rolled back with its transaction")
}

// TestCustomAction_OrdinaryWriteThroughRepoStillWorks: the safeguard must be
// narrow. Refusing every handler write would break every module that has one.
func TestCustomAction_OrdinaryWriteThroughRepoStillWorks(t *testing.T) {
	h := setupLifecycleWithHandlers(t)
	doc := h.lcCreate(t, "ordinary")

	status, body := h.do(t, http.MethodPost,
		h.basePath+"/"+doc.ID+"/touch_label", h.tokenA, h.tenantA.String(), "")
	require.Equal(t, http.StatusOK, status, body)

	var label string
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT label FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&label))
	assert.Equal(t, "touched-by-handler", label)
}

// TestCustomAction_RepoWriteBypassesRowVersion documents the limitation that
// REMAINS, as a test rather than as prose, so its scope is exact and a future
// change that closes it fails here and gets noticed.
//
// ActionContext.Repo.Update passes a nil expectation, because
// def.ActionEntityRepo has no field for one and widening it would change the
// frozen def.ActionRuntime. A handler write therefore succeeds against a
// record another writer has already moved. What it does NOT bypass:
// validation, hooks, the audit record, the outbox event, tenant isolation, or
// — since this correction — the lifecycle state field.
func TestCustomAction_RepoWriteBypassesRowVersion(t *testing.T) {
	h := setupLifecycleWithHandlers(t)
	doc := h.lcCreate(t, "versioned")

	// Move the document so any version the handler might have held is stale.
	status, body := h.do(t, http.MethodPatch, h.basePath+"/"+doc.ID, h.tokenA, h.tenantA.String(),
		`{"label":"moved-on"}`)
	require.Equal(t, http.StatusOK, status, body)
	moved := lcDecode(t, body)
	require.Greater(t, moved.RowVersion, doc.RowVersion)

	// The handler writes anyway. This passing is the limitation, not a bug
	// to be surprised by: the port carries no expectation to check.
	status, body = h.do(t, http.MethodPost,
		h.basePath+"/"+doc.ID+"/touch_label", h.tokenA, h.tenantA.String(), "")
	assert.Equal(t, http.StatusOK, status,
		"a handler write through Repo carries no expected row_version and so cannot be "+
			"refused as stale — the remaining K1-3 limitation: %s", body)

	var audited int
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT COUNT(*) FROM platform_audit_log WHERE record_id = $1`, doc.ID).Scan(&audited)) //nolint
	assert.Greater(t, audited, 0,
		"the handler's write is still audited: audit is not among the bypassed protections")
}

// ── Rollback and concurrency ────────────────────────────────────────────────

// lcFailingDef adds a transition whose handler writes and then fails, so the
// rollback can be observed across all four stores at once.
func lcFailingDef() *def.SystemDefinition {
	d := lcDef()
	d.Permissions.Actions["submit_but_fail"] = []string{"business.lifecheck.update"}
	d.Actions = append(d.Actions, def.ActionDef{
		Name: "submit_but_fail", Label: "Submit but fail",
		Kind: def.ActionKindTransition, From: []string{"draft"}, To: "submitted",
		Permission: "business.lifecheck.update",
		HandlerFunc: func(actx *def.ActionContext) (*def.ActionResult, error) {
			// A related write first, so the rollback has something to undo
			// besides the transition itself.
			if _, err := actx.Runtime.Repo(lcEntity).
				Update(actx.Ctx, actx.RecordID, map[string]any{"label": "handler-wrote-this"}); err != nil {
				return nil, err
			}
			return nil, &runtime.BusinessError{
				Code: "lifecheck.deliberate_failure", Message: "failing after writing", Status: 422,
			}
		},
	})
	return d
}

func setupLifecycleFailing(t *testing.T) *identityHarness {
	t.Helper()
	h := setupIdentityHarnessFor(t, lcFailingDef(), lcDDL, lcEntity, withAudit(), withOutbox())
	testdb.ApplySQL(t, h.pool, readIdemMigrationSQL(t))
	testdb.ActivateTenant(t, h.pool, h.tenantA)
	return h
}

// TestLifecycle_HTTP_FailingHandlerRollsBackEverything: state, the handler's
// related write, the audit record and the outbox event must roll back
// together. A partial commit here is the worst outcome — a document half
// moved, with a trail saying it moved.
func TestLifecycle_HTTP_FailingHandlerRollsBackEverything(t *testing.T) {
	h := setupLifecycleFailing(t)
	doc := h.lcCreate(t, "rollback-probe")

	auditBefore := h.countIdem(t, "platform_audit_log")
	outboxBefore := h.countIdem(t, "events_outbox")

	status, body := h.do(t, http.MethodPost,
		h.basePath+"/"+doc.ID+"/submit_but_fail", h.tokenA, h.tenantA.String(),
		fmt.Sprintf(`{"row_version":%d}`, doc.RowVersion))
	require.Equal(t, http.StatusUnprocessableEntity, status,
		"the handler's own error must reach the client: %s", body)

	var status_, label string
	var version int64
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT status, label, row_version FROM `+lcEntity+` WHERE id = $1`, doc.ID).
		Scan(&status_, &label, &version))

	assert.Equal(t, "draft", status_, "the state must not have moved")
	assert.Equal(t, "rollback-probe", label, "the handler's related write must have rolled back")
	assert.Equal(t, doc.RowVersion, version, "row_version must not have advanced")
	assert.Equal(t, auditBefore, h.countIdem(t, "platform_audit_log"),
		"a failed transition must leave no audit record claiming it happened")
	assert.Equal(t, outboxBefore, h.countIdem(t, "events_outbox"),
		"a failed transition must emit no event: a consumer would act on a move that never occurred")
}

// TestLifecycle_HTTP_SameVersionSubmittedManyTimesAdvancesOnce: several
// clients hold the same draft version and all submit it. Exactly one may
// succeed; the rest must get a conflict.
//
// What this does and does not prove. SetupTestDB pins its pool to a single
// connection (pool_max_conns=1, so session SET ROLE and the tenant GUC
// behave), which means these requests serialise at the database rather than
// contending. So this proves the property that matters to a client — a held
// version is good for exactly one transition — but NOT that the guarantee
// survives genuine parallel contention. That is proved at the level where it
// actually lives, against a real multi-connection pool, by
// contrib/pgx's TestIdempotency_PG_ConcurrentClaimsExecuteExactlyOnce and by
// the row_version predicate itself, which is a single atomic UPDATE.
func TestLifecycle_HTTP_SameVersionSubmittedManyTimesAdvancesOnce(t *testing.T) {
	h := setupLifecycle(t)
	doc := h.lcCreate(t, "concurrent")

	const racers = 4
	type outcome struct {
		status int
		body   string
	}
	results := make(chan outcome, racers)
	start := make(chan struct{})

	for i := 0; i < racers; i++ {
		go func() {
			<-start
			req := httptest.NewRequest(http.MethodPost,
				h.basePath+"/"+doc.ID+"/submit",
				strings.NewReader(fmt.Sprintf(`{"row_version":%d}`, doc.RowVersion)))
			req.Header.Set("Authorization", "Bearer "+h.tokenA)
			req.Header.Set("X-Tenant-ID", h.tenantA.String())
			req.Header.Set("Content-Type", "application/json")
			resp, err := h.app.Test(req, -1)
			if err != nil {
				results <- outcome{status: 0, body: err.Error()}
				return
			}
			defer resp.Body.Close()
			results <- outcome{status: resp.StatusCode, body: readAllString(t, resp.Body)}
		}()
	}
	close(start)

	var succeeded, refused int
	for i := 0; i < racers; i++ {
		r := <-results
		switch r.status {
		case http.StatusOK:
			succeeded++
		case http.StatusConflict:
			refused++
		default:
			t.Logf("unexpected status %d: %s", r.status, r.body)
		}
	}

	assert.Equal(t, 1, succeeded,
		"exactly one of %d submits holding the same version may succeed; got %d succeeded, "+
			"%d refused", racers, succeeded, refused)

	var stored string
	var version int64
	require.NoError(t, testdb.QueryRowSQL(t, h.pool,
		`SELECT status, row_version FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&stored, &version))
	assert.Equal(t, "submitted", stored)
	assert.Equal(t, doc.RowVersion+1, version,
		"the state must have advanced exactly once, not once per request")
}

// ── Version-aware batch delete ──────────────────────────────────────────────

// TestBatchDelete_PG_VersionAware covers the route end to end against real
// PostgreSQL: every entry carries an expectation, each delete goes through
// the executor, and a single stale version rolls the whole batch back.
func TestBatchDelete_PG_VersionAware(t *testing.T) {
	t.Run("succeeds when every version is current", func(t *testing.T) {
		h := setupLifecycle(t)
		a := h.lcCreate(t, "batch-a")
		b := h.lcCreate(t, "batch-b")

		auditBefore := h.countIdem(t, "platform_audit_log")
		outboxBefore := h.countIdem(t, "events_outbox")

		status, body := h.do(t, http.MethodDelete, h.basePath, h.tokenA, h.tenantA.String(),
			fmt.Sprintf(`{"records":[{"id":%q,"row_version":%d},{"id":%q,"row_version":%d}]}`,
				a.ID, a.RowVersion, b.ID, b.RowVersion))
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, `"deleted":2`)

		for _, id := range []string{a.ID, b.ID} {
			var n int
			require.NoError(t, testdb.QueryRowSQL(t, h.pool,
				`SELECT COUNT(*) FROM `+lcEntity+` WHERE id = $1`, id).Scan(&n))
			assert.Equal(t, 0, n, "record %s must be gone", id)
		}
		assert.Greater(t, h.countIdem(t, "platform_audit_log"), auditBefore,
			"each delete must be audited")
		assert.Greater(t, h.countIdem(t, "events_outbox"), outboxBefore,
			"each delete must emit an outbox event")
	})

	t.Run("refuses a missing version without deleting anything", func(t *testing.T) {
		h := setupLifecycle(t)
		doc := h.lcCreate(t, "needs-version")

		status, body := h.do(t, http.MethodDelete, h.basePath, h.tokenA, h.tenantA.String(),
			fmt.Sprintf(`{"records":[{"id":%q}]}`, doc.ID))
		assert.Equal(t, http.StatusUnprocessableEntity, status, body)
		assert.Contains(t, body, "row_version")

		var n int
		require.NoError(t, testdb.QueryRowSQL(t, h.pool,
			`SELECT COUNT(*) FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&n))
		assert.Equal(t, 1, n, "nothing may be deleted when the request is refused")
	})

	t.Run("refuses a stale version", func(t *testing.T) {
		h := setupLifecycle(t)
		doc := h.lcCreate(t, "stale")
		stale := doc.RowVersion

		// Move it, so the held version is superseded.
		status, body := h.do(t, http.MethodPatch, h.basePath+"/"+doc.ID, h.tokenA,
			h.tenantA.String(), `{"label":"moved"}`)
		require.Equal(t, http.StatusOK, status, body)

		status, body = h.do(t, http.MethodDelete, h.basePath, h.tokenA, h.tenantA.String(),
			fmt.Sprintf(`{"records":[{"id":%q,"row_version":%d}]}`, doc.ID, stale))
		assert.Equal(t, http.StatusConflict, status,
			"a stale version must be refused: %s", body)

		var n int
		require.NoError(t, testdb.QueryRowSQL(t, h.pool,
			`SELECT COUNT(*) FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&n))
		assert.Equal(t, 1, n, "the record must survive a refused delete")
	})

	// The reason batch delete is one transaction: a partially applied batch
	// is the worst outcome, because the caller cannot tell which half ran.
	t.Run("one stale version rolls the whole batch back", func(t *testing.T) {
		h := setupLifecycle(t)
		good := h.lcCreate(t, "good")
		bad := h.lcCreate(t, "bad")
		staleForBad := bad.RowVersion

		status, body := h.do(t, http.MethodPatch, h.basePath+"/"+bad.ID, h.tokenA,
			h.tenantA.String(), `{"label":"moved"}`)
		require.Equal(t, http.StatusOK, status, body)

		auditBefore := h.countIdem(t, "platform_audit_log")
		outboxBefore := h.countIdem(t, "events_outbox")

		// good first, so it would already have been deleted when bad fails.
		status, body = h.do(t, http.MethodDelete, h.basePath, h.tokenA, h.tenantA.String(),
			fmt.Sprintf(`{"records":[{"id":%q,"row_version":%d},{"id":%q,"row_version":%d}]}`,
				good.ID, good.RowVersion, bad.ID, staleForBad))
		assert.Equal(t, http.StatusConflict, status, body)

		var n int
		require.NoError(t, testdb.QueryRowSQL(t, h.pool,
			`SELECT COUNT(*) FROM `+lcEntity+` WHERE id = $1`, good.ID).Scan(&n))
		assert.Equal(t, 1, n,
			"the record whose version was current must be restored: the batch is all-or-nothing")

		assert.Equal(t, auditBefore, h.countIdem(t, "platform_audit_log"),
			"a rolled-back batch must leave no audit record claiming a delete happened")
		assert.Equal(t, outboxBefore, h.countIdem(t, "events_outbox"),
			"and no outbox event a consumer would act on")
	})

	t.Run("refuses an unauthorized caller", func(t *testing.T) {
		h := setupLifecycle(t)
		doc := h.lcCreate(t, "protected")

		status, body := h.do(t, http.MethodDelete, h.basePath, h.tokenNP, h.tenantA.String(),
			fmt.Sprintf(`{"records":[{"id":%q,"row_version":%d}]}`, doc.ID, doc.RowVersion))
		assert.Equal(t, http.StatusForbidden, status, body)

		var n int
		require.NoError(t, testdb.QueryRowSQL(t, h.pool,
			`SELECT COUNT(*) FROM `+lcEntity+` WHERE id = $1`, doc.ID).Scan(&n))
		assert.Equal(t, 1, n)
	})
}

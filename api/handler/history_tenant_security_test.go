package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/api/handler"
	"awo.so/awo/audit"
	"awo.so/awo/auth"
	"awo.so/awo/runtime/tenant"
	testdb "awo.so/awo/testutil/db"
)

// HTTP-level regression tests for P0-A: cross-tenant audit history disclosure.
//
// The database-level predicate is covered by
// audit/queryer_tenant_pg_test.go. These tests cover the half of the defect
// that lived in the handler: GET /:id/history validated only that the entity
// type allows auditing, then passed the caller's record UUID straight to the
// queryer with no tenant at all. A predicate test alone would not have caught
// that, so the request path is exercised here end to end.
//
// Two tenant identities reach a handler and they are NOT equally trustworthy:
// the viewer's tenant comes from the session RequireAuth validated, while
// tenant.TenantContext comes from the client's own X-Tenant-ID header
// (api/middleware/tenant.go) and is not reconciled with the session anywhere
// in the pipeline. These tests pin that the audit read follows the session.

// buildHistoryApp mounts the handler behind middleware that injects the given
// viewer and (optionally) a resolved tenant context, mirroring the production
// ordering: TenantResolver, then RequireAuth, then the route.
func buildHistoryApp(h *handler.HistoryHandler, viewer auth.ViewerContext, resolvedTenant *uuid.UUID) *fiber.App {
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c *fiber.Ctx, err error) error {
			return c.Status(fiber.StatusInternalServerError).SendString(err.Error())
		},
	})
	app.Use(func(c *fiber.Ctx) error {
		ctx := c.UserContext()
		if resolvedTenant != nil {
			ctx = tenant.WithContext(ctx, tenant.TenantContext{TenantID: *resolvedTenant})
		}
		if viewer != nil {
			ctx = auth.WithViewer(ctx, viewer)
		}
		c.SetUserContext(ctx)
		return c.Next()
	})
	app.Get("/:id/history", h.Handle)
	return app
}

func getHistory(t *testing.T, app *fiber.App, recordID uuid.UUID) (*http.Response, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/"+recordID.String()+"/history", nil)
	resp, err := app.Test(req, -1)
	require.NoError(t, err)
	defer resp.Body.Close()
	var buf [1 << 16]byte
	n, _ := resp.Body.Read(buf[:])
	return resp, buf[:n]
}

func TestHistoryHandler_UnauthenticatedRequestIsRefused(t *testing.T) {
	q := &stubQueryer{entries: []audit.HistoryEntry{{ID: uuid.New(), Action: "update"}}}
	// No viewer at all — an unauthenticated request, or auth middleware absent.
	app := buildHistoryApp(handler.NewHistoryHandler(auditSchema(true), q), nil, nil)

	resp, body := getHistory(t, app, uuid.New())

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode,
		"an unauthenticated history request must be refused, not served")
	assert.Equal(t, 0, q.calls,
		"the queryer must never be reached without an authenticated tenant — "+
			"reaching it is what produced the cross-tenant disclosure")
	assert.NotContains(t, string(body), "update",
		"the refusal must not leak any audit content")
}

func TestHistoryHandler_ViewerWithNilTenantIsRefused(t *testing.T) {
	q := &stubQueryer{}
	// A viewer whose tenant is uuid.Nil must not become an unscoped query.
	app := buildHistoryApp(handler.NewHistoryHandler(auditSchema(true), q),
		auth.NewSystemViewer(uuid.Nil), nil)

	resp, _ := getHistory(t, app, uuid.New())

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, 0, q.calls, "a nil-tenant viewer must not reach the queryer")
}

func TestHistoryHandler_ScopesQueryToAuthenticatedSessionTenant(t *testing.T) {
	q := &stubQueryer{}
	sessionTenant := uuid.New()
	app := buildHistoryApp(handler.NewHistoryHandler(auditSchema(true), q),
		auth.NewSystemViewer(sessionTenant), &sessionTenant)

	resp, _ := getHistory(t, app, uuid.New())

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 1, q.calls)
	assert.Equal(t, sessionTenant, q.capturedTenantID,
		"the history query must be scoped to the authenticated session's tenant")
}

// The header-vs-session divergence. A caller authenticated to tenant A who
// sends X-Tenant-ID for tenant B must not get tenant B's audit trail — and
// must not get tenant A's under a tenant-B pretext either.
func TestHistoryHandler_HeaderTenantDifferentFromSessionTenantIsRefused(t *testing.T) {
	q := &stubQueryer{entries: []audit.HistoryEntry{{ID: uuid.New(), Action: "update"}}}
	sessionTenant := uuid.New()
	headerTenant := uuid.New()
	app := buildHistoryApp(handler.NewHistoryHandler(auditSchema(true), q),
		auth.NewSystemViewer(sessionTenant), &headerTenant)

	resp, body := getHistory(t, app, uuid.New())

	assert.Equal(t, http.StatusForbidden, resp.StatusCode,
		"a resolved tenant that disagrees with the session's tenant must be refused")
	assert.Equal(t, 0, q.calls, "the queryer must not be reached on a tenant mismatch")
	assert.NotContains(t, string(body), "update")
	assert.NotContains(t, string(body), headerTenant.String(),
		"the refusal must not echo the requested tenant back")
}

// A platform admin is still scoped to its own session tenant on this route.
// ADR-018 anticipates cross-tenant compliance reads, but they must arrive via
// a separate, explicitly-authorized API — never by widening this one.
func TestHistoryHandler_PlatformAdminIsStillTenantScopedHere(t *testing.T) {
	q := &stubQueryer{}
	adminTenant := uuid.New()
	admin := auth.NewSystemViewer(adminTenant) // IsPlatformAdmin() == true
	require.True(t, admin.IsPlatformAdmin())

	app := buildHistoryApp(handler.NewHistoryHandler(auditSchema(true), q), admin, nil)
	resp, _ := getHistory(t, app, uuid.New())

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 1, q.calls)
	assert.Equal(t, adminTenant, q.capturedTenantID,
		"platform-admin must not implicitly widen this route to all tenants")
}

// ── End-to-end: real HTTP request → real handler → real PoolQueryer → real DB ──

// TestHistoryHandler_CrossTenantDenied_EndToEnd_PG is the test that would have
// caught P0-A as originally shipped: a real HTTP request, through the real
// handler, backed by the real audit.PoolQueryer against the real
// platform_audit_log table built by its real migration.
func TestHistoryHandler_CrossTenantDenied_EndToEnd_PG(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping end-to-end history security test")
	}
	ctx := context.Background()
	pool := testdb.SetupTestDB(t)

	migrationSQL, err := os.ReadFile(filepath.Join("..", "..", "platform", "audit", "migrations",
		"001_platform_audit_log.up.sql"))
	require.NoError(t, err, "read real platform_audit_log migration")
	testdb.ApplySQL(t, pool, string(migrationSQL))
	testdb.ApplySQL(t, pool, `GRANT SELECT, INSERT ON platform_audit_log TO `+testdb.AppRole+`;`)

	tenantA, tenantB := uuid.New(), uuid.New()
	recordA, recordB := uuid.New(), uuid.New()

	const insertSQL = `
INSERT INTO platform_audit_log
    (tenant_id, entity_name, record_id, operation, created_at,
     changed_fields, before_data, after_data, context)
VALUES ($1, 'finance_invoice', $2, 'update', now(),
        ARRAY['amount'], $3::jsonb, $4::jsonb, '{}'::jsonb)`

	_, err = pool.Exec(ctx, insertSQL, tenantA, recordA, `{"amount":10}`, `{"amount":11}`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, insertSQL, tenantB, recordB,
		`{"amount":"TENANT-B-SECRET-BEFORE"}`, `{"amount":"TENANT-B-SECRET-AFTER"}`)
	require.NoError(t, err)

	realQueryer := audit.NewPoolQueryer(pool)
	h := handler.NewHistoryHandler(auditSchema(true), realQueryer)

	// Authenticated as tenant A throughout.
	app := buildHistoryApp(h, auth.NewSystemViewer(tenantA), &tenantA)

	t.Run("TenantAReadsItsOwnRecordHistory", func(t *testing.T) {
		resp, body := getHistory(t, app, recordA)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var envelope struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(body, &envelope))
		require.Len(t, envelope.Data, 1, "tenant A must see its own audit entry over HTTP")
	})

	t.Run("TenantACannotReadTenantBsRecordHistory", func(t *testing.T) {
		resp, body := getHistory(t, app, recordB)

		// A safe, non-disclosing response: the record simply has no history
		// for this tenant. Identical in shape to an unknown record.
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var envelope struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(body, &envelope))
		assert.Empty(t, envelope.Data,
			"tenant A must receive no audit entries for tenant B's record")
		assert.NotContains(t, string(body), "TENANT-B-SECRET-BEFORE",
			"tenant B's before_data must never appear in tenant A's response")
		assert.NotContains(t, string(body), "TENANT-B-SECRET-AFTER",
			"tenant B's after_data must never appear in tenant A's response")
		assert.NotContains(t, string(body), tenantB.String())
	})

	t.Run("UnknownRecordLooksIdenticalToAnotherTenantsRecord", func(t *testing.T) {
		_, unknownBody := getHistory(t, app, uuid.New())
		_, crossBody := getHistory(t, app, recordB)
		assert.JSONEq(t, string(unknownBody), string(crossBody),
			"a cross-tenant record must be indistinguishable from a nonexistent one")
	})

	t.Run("TenantBReadsItsOwnRecordHistory", func(t *testing.T) {
		appB := buildHistoryApp(h, auth.NewSystemViewer(tenantB), &tenantB)
		resp, body := getHistory(t, appB, recordB)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var envelope struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(body, &envelope))
		require.Len(t, envelope.Data, 1, "tenant B must still see its own audit entry")
		assert.Contains(t, string(body), "TENANT-B-SECRET-BEFORE",
			"tenant B's own data must remain readable to tenant B")
	})

	t.Run("UnauthenticatedRequestReachesNoAuditData", func(t *testing.T) {
		anon := buildHistoryApp(h, nil, nil)
		resp, body := getHistory(t, anon, recordB)
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.NotContains(t, string(body), "TENANT-B-SECRET-BEFORE")
	})
}

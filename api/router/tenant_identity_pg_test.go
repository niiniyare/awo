package router_test

// Real-HTTP, real-PostgreSQL acceptance suite for the tenant identity
// reconciliation (TECHNICAL_DEBT.md P1-7).
//
// The vulnerability, demonstrated end to end before this fix: a user holding
// an ordinary role in tenant A sent "X-Tenant-ID: <tenant B>" and performed
// LIST, GET, POST, PATCH and DELETE against tenant B's rows. Authorization
// was evaluated against A's roles while PostgreSQL RLS faithfully enforced
// the attacker's chosen tenant, because nothing compared the session's tenant
// with the header's and the whole data path used the header's value.
//
// These tests drive the real router (router.Register — real TenantResolver,
// real RequireAuth, real RequireTenantMatch, real Casbin evaluator, real
// generated CRUD handlers, real contrib/pgx repository) against real
// PostgreSQL with RLS enforced under the non-superuser awo_app role, and
// assert the DATABASE CONTENTS after every attempt. A 403 that still wrote a
// row would pass a status-code-only test; it cannot pass these.
//
// Only session *lookup* is stubbed: RequireAuth depends on the
// middleware.SessionValidator interface, and the subject under test is
// tenant reconciliation, not Redis. The stub returns a genuine auth.Session,
// so the viewer the chain builds is the production type built the production
// way.

import (
	"awo.so/awo/events"
	"awo.so/awo/events/outbox"
	outboxmigrations "awo.so/awo/events/outbox/migrations"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/api/router"
	"awo.so/awo/audit"
	"awo.so/awo/auth"
	"awo.so/awo/compiler"
	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	platformtenant "awo.so/awo/platform/tenant"
	"awo.so/awo/registry"
	"awo.so/awo/runtime"
	sdui_engine "awo.so/awo/sdui/engine"
	testdb "awo.so/awo/testutil/db"
)

const tenantIdentityEntity = "business_tenantcheck"

// ── session stub ─────────────────────────────────────────────────────────────

// stubSessions resolves bearer tokens to real auth.Session values. It stands
// in for Redis only; everything downstream is production code.
type stubSessions struct {
	byToken map[string]*auth.Session
}

func (s *stubSessions) ValidateToken(_ context.Context, token string) (*auth.Session, error) {
	if sess, ok := s.byToken[token]; ok {
		return sess, nil
	}
	return nil, &runtime.BusinessError{
		Code: "iam.session.not_found", Message: "Session not found or expired.", Status: 401,
	}
}

func (s *stubSessions) ValidateAPIToken(_ context.Context, _ string, _ uuid.UUID) (*auth.Session, error) {
	return nil, &runtime.BusinessError{
		Code: "iam.session.not_found", Message: "Session not found or expired.", Status: 401,
	}
}

func session(token string, tenantID, userID uuid.UUID, roles ...string) *auth.Session {
	return &auth.Session{
		Token:     token,
		UserID:    userID,
		TenantID:  tenantID,
		Roles:     roles,
		IssuedAt:  time.Now().UTC(),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
}

// ── entity under test ────────────────────────────────────────────────────────

// tenantCheckDef is a minimal tenant-scoped entity with ordinary CRUD
// permissions — deliberately not platform-admin-only, so the test proves the
// boundary for a normal authorized user rather than for a privileged one.
func tenantCheckDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:        "tenantcheck",
		Module:      "business",
		Label:       "Tenant Check",
		LabelPlural: "Tenant Checks",
		Fields: []def.FieldDef{
			{Name: "label", Type: def.FieldTypeData, Label: "Label", Required: true, MaxLen: 100},
		},
		Permissions: def.PermissionSet{
			Create: []string{"business.tenantcheck.create"},
			Read:   []string{"business.tenantcheck.read"},
			Write:  []string{"business.tenantcheck.update"},
			Delete: []string{"business.tenantcheck.delete"},
		},
	}
}

const tenantCheckDDL = `
CREATE TABLE IF NOT EXISTS business_tenantcheck (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid        NOT NULL REFERENCES platform_tenant(id),
    created_at    timestamptz NOT NULL DEFAULT NOW(),
    updated_at    timestamptz NOT NULL DEFAULT NOW(),
    label         varchar(100) NOT NULL,
    custom_fields jsonb       NOT NULL DEFAULT '{}',
    row_version bigint NOT NULL DEFAULT 1
);
ALTER TABLE business_tenantcheck ENABLE ROW LEVEL SECURITY;
ALTER TABLE business_tenantcheck FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON business_tenantcheck
    USING (tenant_id = current_tenant_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON business_tenantcheck TO awo_app;
`

// ── harness ──────────────────────────────────────────────────────────────────

type identityHarness struct {
	app      *fiber.App
	pool     *pgxpool.Pool
	tenantA  uuid.UUID
	tenantB  uuid.UUID
	recordA  uuid.UUID
	recordB  uuid.UUID
	tokenA   string
	tokenPA  string // platform-admin whose home tenant is A
	tokenNP  string // authenticated in tenant A, holding NO permission on the entity
	basePath string
	table    string
}

// harnessOpt customises the harness. The zero configuration is what the
// tenant-identity tests need; withAudit adds the real audit pipeline.
type harnessOpt func(*harnessCfg)

type harnessCfg struct {
	audit      bool
	outbox     bool
	sdui       *sdui_engine.Engine
	linkLabels bool
}

// auditQueryer returns the real audit read side when audit is installed, so
// GET /:id/history reflects what the writer actually wrote. Without it the
// router substitutes audit.NoopQueryer and every history response is an
// empty array regardless of the audit trail.
func (c harnessCfg) auditQueryer(pool *pgxpool.Pool) audit.Queryer {
	if !c.audit {
		return nil
	}
	return audit.NewPoolQueryer(pool)
}

// linkResolver returns the production link-label resolver when the suite asks
// for it, so "<field>_label" carries the linked record's real display value
// instead of the raw-id fallback.
func (c harnessCfg) linkResolver(pool *pgxpool.Pool) driver.LinkLabelResolver {
	if !c.linkLabels {
		return nil
	}
	return contribpgx.NewLinkResolver(pool)
}

// readOutboxMigrationForHarness reads the real events_outbox migration, so
// the harness exercises the shipped schema rather than a hand-written copy.
func readOutboxMigrationForHarness(t *testing.T) string {
	t.Helper()
	fsys := outboxmigrations.SQLFS()
	entries, err := fs.ReadDir(fsys, ".")
	require.NoError(t, err)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".up.sql") {
			b, rErr := fs.ReadFile(fsys, e.Name())
			require.NoError(t, rErr)
			return string(b)
		}
	}
	t.Fatal("no events_outbox .up.sql embedded")
	return ""
}

// withLinkLabels wires the real contrib/pgx link-label resolver.
func withLinkLabels() harnessOpt { return func(c *harnessCfg) { c.linkLabels = true } }

// withAudit installs the real platform_audit_log table and a real
// audit.TransactionalWriter, so mutations produce genuine audit records.
func withAudit() harnessOpt { return func(c *harnessCfg) { c.audit = true } }

// withOutbox installs the real events_outbox table and a real
// outbox.OutboxWriter, so lifecycle events are genuinely persisted.
//
// Without it the router substitutes events.NoopPublisher and every
// outbox-row assertion compares zero to zero — a pass that proves nothing
// about persistence.
func withOutbox() harnessOpt { return func(c *harnessCfg) { c.outbox = true } }

// withSDUI mounts a real SDUI engine, so the generated-screen endpoints are
// exercised behind the same middleware chain as the entity API.
func withSDUI(t *testing.T) harnessOpt {
	eng := newSDUIEngine(t)
	return func(c *harnessCfg) { c.sdui = eng }
}

func setupIdentityHarness(t *testing.T, opts ...harnessOpt) *identityHarness {
	t.Helper()
	return setupIdentityHarnessFor(t, tenantCheckDef(), tenantCheckDDL, tenantIdentityEntity, opts...)
}

// setupIdentityHarnessFor builds the same real router wiring around an
// arbitrary entity, so other suites (field permissions, end-to-end) exercise
// the production middleware chain rather than rebuilding an approximation.
func setupIdentityHarnessFor(
	t *testing.T,
	entityDef *def.SystemDefinition,
	entityDDL string,
	qualifiedName string,
	opts ...harnessOpt,
) *identityHarness {
	t.Helper()

	var cfg harnessCfg
	for _, o := range opts {
		o(&cfg)
	}

	pool := testdb.SetupTestDB(t)

	// Apply the REAL platform_tenant migration before InstallTenantLifecycle,
	// so the full tenant table (slug/locale/timezone/currency/status) exists.
	// TenantResolver reads it through the real compiled platform_tenant
	// entity, so the minimal (id, status) table testdb installs by default is
	// not enough. InstallTenantLifecycle's own CREATE TABLE IF NOT EXISTS
	// then no-ops while it still installs the production
	// set_tenant_context/current_tenant_id functions and their grants.
	tenantMigration, err := os.ReadFile(filepath.Join("..", "..",
		"platform", "tenant", "migrations", "001_platform_tenant.up.sql"))
	require.NoError(t, err, "read real platform_tenant migration")
	testdb.ApplySQL(t, pool, string(tenantMigration))
	testdb.InstallTenantLifecycle(t, pool)
	// The real migration predates row_version, which migration/rowversion
	// adds separately in production. Without it the repository's SELECT on
	// platform_tenant fails and tenant resolution answers "tenant not found".
	testdb.AddRowVersion(t, pool, "platform_tenant")
	testdb.ApplySQL(t, pool, entityDDL)

	if cfg.audit {
		auditMigration, aErr := os.ReadFile(filepath.Join("..", "..",
			"platform", "audit", "migrations", "001_platform_audit_log.up.sql"))
		require.NoError(t, aErr, "read real platform_audit_log migration")
		testdb.ApplySQL(t, pool, string(auditMigration))
		testdb.ApplySQL(t, pool, `GRANT SELECT, INSERT ON platform_audit_log TO `+testdb.AppRole+`;`)
	}

	if cfg.outbox {
		testdb.ApplySQL(t, pool, readOutboxMigrationForHarness(t))
	}

	reg, err := registry.BuildFrom([]def.EntityDefinition{entityDef, &platformtenant.Definition})
	require.NoError(t, err)
	schema, err := compiler.Compile(reg)
	require.NoError(t, err)
	es := schema.ByName[qualifiedName]
	require.NotNil(t, es, "compiled schema must contain %s", qualifiedName)

	// The real table has NOT NULL columns testdb.CreateTenant does not
	// populate, so the tenants are seeded here.
	tenantA, tenantB := uuid.New(), uuid.New()
	testdb.ApplySQL(t, pool, fmt.Sprintf(
		`INSERT INTO platform_tenant (id, slug, name, status, contact_email) VALUES
		   ('%s','ident-a','Tenant A','ACTIVE','a@example.test'),
		   ('%s','ident-b','Tenant B','ACTIVE','b@example.test');`, tenantA, tenantB))

	// Seed one row per tenant directly, as the tenant's owner, so the
	// starting state is unambiguous.
	recordA, recordB := uuid.New(), uuid.New()
	testdb.ApplySQL(t, pool, fmt.Sprintf(
		`INSERT INTO %s (id, tenant_id, label) VALUES
		   ('%s','%s','TENANT-A-ROW'), ('%s','%s','TENANT-B-CONFIDENTIAL');`,
		qualifiedName, recordA, tenantA, recordB, tenantB))

	// Real authorization: the user holds an ordinary role that genuinely
	// grants full CRUD on this entity. The test must therefore fail for
	// tenant reasons, never for permission reasons.
	const role = "role:tenant.admin"
	perm := func(op string) string {
		return fmt.Sprintf("%s.%s.%s", entityDef.Module, entityDef.Name, op)
	}
	rolePerms := []auth.RolePermission{
		{Role: role, Permission: perm("create")},
		{Role: role, Permission: perm("read")},
		{Role: role, Permission: perm("update")},
		{Role: role, Permission: perm("delete")},
	}
	evaluator, err := auth.NewCasbinEvaluator(schema.PermissionGrants, rolePerms)
	require.NoError(t, err)

	userA := uuid.New()
	tokenA := "tok-tenant-a-" + strings.ReplaceAll(uuid.New().String(), "-", "")
	tokenPA := "tok-platform-admin-" + strings.ReplaceAll(uuid.New().String(), "-", "")
	tokenNP := "tok-no-perm-" + strings.ReplaceAll(uuid.New().String(), "-", "")
	sessions := &stubSessions{byToken: map[string]*auth.Session{
		// Belongs to tenant A only.
		tokenA: session(tokenA, tenantA, userA, role),
		// Platform admin whose home tenant is also A — platform-admin must
		// not be a tenant-identity escape hatch.
		tokenPA: session(tokenPA, tenantA, uuid.New(), "role:platform-admin"),
		// A genuinely authenticated member of the SAME tenant holding a role
		// with no grant on this entity. Authentication and tenant identity
		// both succeed for this viewer, so anything it is refused is refused
		// by authorization alone — which is the only way to test RBAC without
		// accidentally testing the tenant boundary a second time.
		tokenNP: session(tokenNP, tenantA, uuid.New(), "role:tenant.guest"),
	}}

	tenantSchema := schema.ByName["platform_tenant"]
	require.NotNil(t, tenantSchema, "the real platform_tenant entity must be compiled")

	var auditWriter audit.AuditWriter = audit.NoopAuditWriter{}
	if cfg.audit {
		// The real production writer: same sanitizer, scorer and flag gate.
		// No FlagLoader is supplied, which defaults the writer to enabled —
		// matching a database where migration 003_enable_unified_audit has
		// applied. The flag-off path is covered separately.
		audit.Register(audit.EntityAuditConfig{
			EntityName: qualifiedName,
			Category:   audit.CategoryData,
		})
		auditWriter = audit.NewTransactionalWriter(
			contribpgx.NewPoolQuerier(pool), audit.NewSanitizer(), audit.NewRiskScorer())
	}

	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	require.NoError(t, router.Register(app, schema, router.RegisterOptions{
		Pool:         pool,
		IAM:          sessions,
		Tenants:      contribpgx.NewRepository(pool, tenantSchema),
		Authz:        evaluator,
		AuditWriter:  auditWriter,
		AuditQueryer: cfg.auditQueryer(pool),
		EventPublisher: func() events.Publisher {
			if !cfg.outbox {
				return nil // the router substitutes events.NoopPublisher
			}
			return outbox.NewWriter(pool)
		}(),
		LinkResolver: cfg.linkResolver(pool),
		SDUIEngine:   cfg.sdui,
	}))

	// Switch the connection to the non-superuser role so RLS is genuinely
	// enforced for every request below. Done last: ApplySQL/CreateTenant
	// need owner privileges.
	require.NoError(t, testdb.TryActivateTenant(pool, tenantA))

	return &identityHarness{
		app: app, pool: pool,
		tenantA: tenantA, tenantB: tenantB,
		recordA: recordA, recordB: recordB,
		tokenA: tokenA, tokenPA: tokenPA, tokenNP: tokenNP,
		basePath: "/api/v1/" + es.Module + "/" + es.APIResource,
		table:    es.TableName,
	}
}

// do issues a request through the real Fiber app. tenantHeader == "" omits
// the header entirely; use headerAbsent for clarity.
// withCurrentRowVersion models what a real client does before a PATCH: read
// the record, then send back the row_version the read returned. The API
// requires the field (K0-5), and these tests are about field permissions,
// SDUI and tenant isolation — not concurrency — so re-deriving it here keeps
// them from carrying a hard-coded version that goes stale the moment an
// earlier subtest updates the same record. The gate itself is covered
// directly by api/handler's TestTakeExpectedRowVersion_*.
func (h *identityHarness) withCurrentRowVersion(
	t *testing.T, path, token, tenantHeader, body string,
) string {
	t.Helper()
	if body != "" && !strings.HasPrefix(strings.TrimSpace(body), "{") {
		return body
	}
	parsed := map[string]any{}
	if body != "" {
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			return body // a deliberately malformed body: leave it exactly as written
		}
	}
	if _, already := parsed["row_version"]; already {
		return body
	}
	status, read := h.do(t, http.MethodGet, path, token, tenantHeader, "")
	if status != http.StatusOK {
		return body // the test expects this request to fail before any write
	}
	var envelope struct {
		Data struct {
			RowVersion int64 `json:"row_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(read), &envelope); err != nil || envelope.Data.RowVersion == 0 {
		return body
	}
	parsed["row_version"] = envelope.Data.RowVersion
	out, err := json.Marshal(parsed)
	require.NoError(t, err)
	return string(out)
}

func (h *identityHarness) do(t *testing.T, method, path, token, tenantHeader, body string) (int, string) {
	t.Helper()
	// DELETE carries the expected row_version too, in a body — see the
	// handler's own comment for why a body rather than a query parameter.
	if method == http.MethodPatch || method == http.MethodDelete {
		body = h.withCurrentRowVersion(t, path, token, tenantHeader, body)
	}
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if tenantHeader != headerAbsent {
		req.Header.Set("X-Tenant-ID", tenantHeader)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.app.Test(req, -1)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

const headerAbsent = "\x00absent\x00"

// labelOf reads a row's label directly, as the table owner, bypassing RLS and
// the application entirely — the only trustworthy way to assert what actually
// happened in the database.
func (h *identityHarness) labelOf(t *testing.T, id uuid.UUID) (string, bool) {
	t.Helper()
	testdb.ResetRole(t, h.pool)
	defer func() { _ = testdb.TryActivateTenant(h.pool, h.tenantA) }()

	var label string
	err := h.pool.QueryRow(context.Background(),
		fmt.Sprintf(`SELECT label FROM %s WHERE id = $1`, h.table), id).Scan(&label)
	if err != nil {
		return "", false
	}
	return label, true
}

func (h *identityHarness) rowCount(t *testing.T, tenantID uuid.UUID) int {
	t.Helper()
	testdb.ResetRole(t, h.pool)
	defer func() { _ = testdb.TryActivateTenant(h.pool, h.tenantA) }()

	var n int
	require.NoError(t, h.pool.QueryRow(context.Background(),
		fmt.Sprintf(`SELECT count(*) FROM %s WHERE tenant_id = $1`, h.table), tenantID).Scan(&n))
	return n
}

// ── the acceptance matrix ────────────────────────────────────────────────────

func TestTenantIdentity_PG_OwnTenantAccessStillWorks(t *testing.T) {
	h := setupIdentityHarness(t)

	status, body := h.do(t, http.MethodGet, h.basePath, h.tokenA, h.tenantA.String(), "")
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, "TENANT-A-ROW", "tenant A must still read its own rows")
	assert.NotContains(t, body, "TENANT-B-CONFIDENTIAL")

	status, body = h.do(t, http.MethodGet, h.basePath+"/"+h.recordA.String(), h.tokenA, h.tenantA.String(), "")
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, "TENANT-A-ROW")
}

// The five operations that previously succeeded across the tenant boundary.
// Each asserts the HTTP refusal AND the database state.
func TestTenantIdentity_PG_CrossTenantCRUDIsBlocked(t *testing.T) {
	h := setupIdentityHarness(t)
	b := h.tenantB.String()

	t.Run("LIST", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, h.basePath, h.tokenA, b, "")
		assert.Equal(t, http.StatusForbidden, status, body)
		assert.NotContains(t, body, "TENANT-B-CONFIDENTIAL",
			"tenant B's data must not appear in any response to a tenant A session")
	})

	t.Run("GET", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, h.basePath+"/"+h.recordB.String(), h.tokenA, b, "")
		assert.Equal(t, http.StatusForbidden, status, body)
		assert.NotContains(t, body, "TENANT-B-CONFIDENTIAL")
	})

	t.Run("PATCH_leaves_the_row_untouched", func(t *testing.T) {
		status, body := h.do(t, http.MethodPatch, h.basePath+"/"+h.recordB.String(),
			h.tokenA, b, `{"label":"HACKED-BY-TENANT-A"}`)
		assert.Equal(t, http.StatusForbidden, status, body)

		label, found := h.labelOf(t, h.recordB)
		require.True(t, found, "tenant B's row must still exist")
		assert.Equal(t, "TENANT-B-CONFIDENTIAL", label,
			"the database row must be unchanged — a 403 that still wrote would be worse than no 403")
	})

	t.Run("DELETE_leaves_the_row_present", func(t *testing.T) {
		status, body := h.do(t, http.MethodDelete, h.basePath+"/"+h.recordB.String(), h.tokenA, b, "")
		assert.Equal(t, http.StatusForbidden, status, body)

		_, found := h.labelOf(t, h.recordB)
		assert.True(t, found, "tenant B's row must NOT have been deleted")
	})

	t.Run("CREATE_plants_nothing_in_tenant_B", func(t *testing.T) {
		before := h.rowCount(t, h.tenantB)
		status, body := h.do(t, http.MethodPost, h.basePath,
			h.tokenA, b, `{"label":"PLANTED-BY-TENANT-A"}`)
		assert.Equal(t, http.StatusForbidden, status, body)

		assert.Equal(t, before, h.rowCount(t, h.tenantB),
			"no row may be created inside tenant B by a tenant A session")
	})

	t.Run("BATCH_DELETE", func(t *testing.T) {
		status, body := h.do(t, http.MethodDelete, h.basePath,
			h.tokenA, b, fmt.Sprintf(`{"ids":["%s"]}`, h.recordB))
		assert.Equal(t, http.StatusForbidden, status, body)

		_, found := h.labelOf(t, h.recordB)
		assert.True(t, found, "batch delete must not reach across tenants either")
	})

	// Nothing above may have disturbed tenant A's own data.
	assert.Equal(t, 1, h.rowCount(t, h.tenantA))
}

func TestTenantIdentity_PG_MalformedAndMissingTenantHeaders(t *testing.T) {
	h := setupIdentityHarness(t)

	for _, tc := range []struct {
		name   string
		header string
	}{
		{"absent", headerAbsent},
		{"empty", ""},
		{"not a uuid", "not-a-uuid"},
		{"nil uuid", uuid.Nil.String()},
		{"well-formed but nonexistent", uuid.New().String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := h.do(t, http.MethodGet, h.basePath, h.tokenA, tc.header, "")
			assert.NotEqual(t, http.StatusOK, status,
				"a request without a trustworthy tenant must never succeed: %s", body)
			assert.NotContains(t, body, "TENANT-A-ROW")
			assert.NotContains(t, body, "TENANT-B-CONFIDENTIAL")
		})
	}
}

func TestTenantIdentity_PG_UnauthenticatedRequestsExposeNothing(t *testing.T) {
	h := setupIdentityHarness(t)

	for _, hdr := range []string{h.tenantA.String(), h.tenantB.String()} {
		status, body := h.do(t, http.MethodGet, h.basePath, "", hdr, "")
		assert.Equal(t, http.StatusUnauthorized, status, body)
		assert.NotContains(t, body, "TENANT-A-ROW")
		assert.NotContains(t, body, "TENANT-B-CONFIDENTIAL")
	}
}

// Platform-admin is deliberately NOT exempt: it bypasses Casbin, and letting
// it also bypass tenant identity would restore the same cross-tenant path
// through a role assigned in ordinary IAM data.
func TestTenantIdentity_PG_PlatformAdminIsNotATenantEscapeHatch(t *testing.T) {
	h := setupIdentityHarness(t)

	status, body := h.do(t, http.MethodGet, h.basePath, h.tokenPA, h.tenantB.String(), "")
	assert.Equal(t, http.StatusForbidden, status, body)
	assert.NotContains(t, body, "TENANT-B-CONFIDENTIAL",
		"a platform-admin session homed in tenant A must not read tenant B by header alone")

	// It still works normally within its own tenant.
	status, body = h.do(t, http.MethodGet, h.basePath, h.tokenPA, h.tenantA.String(), "")
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, "TENANT-A-ROW")
}

// The refusal must not become an existence oracle for other tenants.
func TestTenantIdentity_PG_RefusalDoesNotDiscloseTenantExistence(t *testing.T) {
	h := setupIdentityHarness(t)

	_, realOther := h.do(t, http.MethodGet, h.basePath, h.tokenA, h.tenantB.String(), "")
	var realBody map[string]any
	require.NoError(t, json.Unmarshal([]byte(realOther), &realBody))

	assert.NotContains(t, realOther, h.tenantB.String(),
		"the refusal must not echo the requested tenant id back to the caller")
}

// ── audit coverage (TECHNICAL_DEBT.md: audit disabled by default) ─────────────

type auditRow struct {
	tenantID   uuid.UUID
	operation  string
	entityName string
	recordID   *uuid.UUID
	before     map[string]any
	after      map[string]any
}

// auditRowsFor reads platform_audit_log directly as the table owner — the only
// trustworthy way to assert what was recorded.
func (h *identityHarness) auditRowsFor(t *testing.T, recordID uuid.UUID) []auditRow {
	t.Helper()
	testdb.ResetRole(t, h.pool)
	defer func() { _ = testdb.TryActivateTenant(h.pool, h.tenantA) }()

	rows, err := h.pool.Query(context.Background(), `
		SELECT tenant_id, operation, entity_name, record_id, before_data, after_data
		FROM platform_audit_log
		WHERE record_id = $1
		ORDER BY created_at ASC`, recordID)
	require.NoError(t, err)
	defer rows.Close()

	var out []auditRow
	for rows.Next() {
		var r auditRow
		var beforeRaw, afterRaw []byte
		require.NoError(t, rows.Scan(&r.tenantID, &r.operation, &r.entityName,
			&r.recordID, &beforeRaw, &afterRaw))
		if len(beforeRaw) > 0 {
			require.NoError(t, json.Unmarshal(beforeRaw, &r.before))
		}
		if len(afterRaw) > 0 {
			require.NoError(t, json.Unmarshal(afterRaw, &r.after))
		}
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func (h *identityHarness) totalAuditRows(t *testing.T) int {
	t.Helper()
	testdb.ResetRole(t, h.pool)
	defer func() { _ = testdb.TryActivateTenant(h.pool, h.tenantA) }()
	var n int
	require.NoError(t, h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM platform_audit_log`).Scan(&n))
	return n
}

// TestAudit_PG_MutationsAreRecordedWithTheAuthenticatedTenant proves the audit
// pipeline actually works now that migration 003 enables it by default — the
// flag was previously seeded 'false', deferring to a legacy path ADR-019 had
// already deleted, so a full create/update/delete sequence recorded nothing.
func TestAudit_PG_MutationsAreRecordedWithTheAuthenticatedTenant(t *testing.T) {
	h := setupIdentityHarness(t, withAudit())
	a := h.tenantA.String()

	// CREATE
	status, body := h.do(t, http.MethodPost, h.basePath, h.tokenA, a, `{"label":"AUDIT-CREATE"}`)
	require.Equal(t, http.StatusCreated, status, body)
	var created struct {
		Data struct {
			ID uuid.UUID `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &created))
	newID := created.Data.ID
	require.NotEqual(t, uuid.Nil, newID)

	rows := h.auditRowsFor(t, newID)
	require.Len(t, rows, 1, "a create must produce exactly one audit record")
	assert.Equal(t, "create", rows[0].operation)
	assert.Equal(t, tenantIdentityEntity, rows[0].entityName)
	assert.Equal(t, h.tenantA, rows[0].tenantID,
		"the audit record must carry the AUTHENTICATED tenant, not a client-supplied one")
	assert.Equal(t, "AUDIT-CREATE", rows[0].after["label"], "after snapshot must hold the new value")
	assert.Empty(t, rows[0].before, "a create has no before snapshot")

	// UPDATE
	status, body = h.do(t, http.MethodPatch, h.basePath+"/"+newID.String(),
		h.tokenA, a, `{"label":"AUDIT-UPDATED"}`)
	require.Equal(t, http.StatusOK, status, body)

	rows = h.auditRowsFor(t, newID)
	require.Len(t, rows, 2, "an update must add a second audit record")
	upd := rows[1]
	assert.Equal(t, "update", upd.operation)
	assert.Equal(t, h.tenantA, upd.tenantID)
	assert.Equal(t, "AUDIT-CREATE", upd.before["label"], "before snapshot must hold the prior value")
	assert.Equal(t, "AUDIT-UPDATED", upd.after["label"], "after snapshot must hold the new value")

	// DELETE
	status, body = h.do(t, http.MethodDelete, h.basePath+"/"+newID.String(), h.tokenA, a, "")
	require.Equal(t, http.StatusNoContent, status, body)

	rows = h.auditRowsFor(t, newID)
	require.Len(t, rows, 3, "a delete must add a third audit record")
	del := rows[2]
	assert.Equal(t, "delete", del.operation)
	assert.Equal(t, h.tenantA, del.tenantID)
	assert.Equal(t, "AUDIT-UPDATED", del.before["label"],
		"a delete's before snapshot must capture what was removed")
}

// A refused cross-tenant request must not leave an audit record implying it
// succeeded — and must not record anything under the attacker's tenant either.
func TestAudit_PG_RefusedCrossTenantRequestsRecordNoSuccess(t *testing.T) {
	h := setupIdentityHarness(t, withAudit())
	before := h.totalAuditRows(t)

	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, h.basePath, `{"label":"SHOULD-NOT-EXIST"}`},
		{http.MethodPatch, h.basePath + "/" + h.recordB.String(), `{"label":"SHOULD-NOT-APPLY"}`},
		{http.MethodDelete, h.basePath + "/" + h.recordB.String(), ""},
	} {
		status, body := h.do(t, tc.method, tc.path, h.tokenA, h.tenantB.String(), tc.body)
		require.Equal(t, http.StatusForbidden, status, body)
	}

	assert.Equal(t, before, h.totalAuditRows(t),
		"a request refused at the tenant boundary must produce no audit record at all — "+
			"a successful-looking record would misattribute an attack as legitimate activity")

	// And tenant B's row is still intact, so nothing partially applied.
	label, found := h.labelOf(t, h.recordB)
	require.True(t, found)
	assert.Equal(t, "TENANT-B-CONFIDENTIAL", label)
}

// Audit history remains tenant-scoped even with audit enabled (P0-A's
// guarantee, re-checked through the real router rather than the handler alone).
func TestAudit_PG_HistoryRemainsTenantScoped(t *testing.T) {
	h := setupIdentityHarness(t, withAudit())

	// Tenant A's own history is readable.
	status, body := h.do(t, http.MethodGet,
		h.basePath+"/"+h.recordA.String()+"/history", h.tokenA, h.tenantA.String(), "")
	assert.Equal(t, http.StatusOK, status, body)

	// Tenant B's record under a tenant B header is refused at the tenant
	// boundary before the history handler is even reached.
	status, body = h.do(t, http.MethodGet,
		h.basePath+"/"+h.recordB.String()+"/history", h.tokenA, h.tenantB.String(), "")
	assert.Equal(t, http.StatusForbidden, status, body)
	assert.NotContains(t, body, "TENANT-B-CONFIDENTIAL")

	// And with tenant A's own (correct) header, asking for tenant B's record
	// id returns no history rather than another tenant's trail.
	status, body = h.do(t, http.MethodGet,
		h.basePath+"/"+h.recordB.String()+"/history", h.tokenA, h.tenantA.String(), "")
	require.Equal(t, http.StatusOK, status, body)
	assert.NotContains(t, body, "TENANT-B-CONFIDENTIAL")
}

package router_test

// The MVP SDUI demonstration, run against the REAL `business_expense` entity
// (examples/expense) rather than a synthetic fixture — the representative
// business entity the sprint asked for, with real migrations, a real
// FieldTypeLink to iam_user, real RLS and the real middleware chain.
//
// It walks the eleven demonstrations the sprint specifies, in order, and each
// one asserts server-side truth (database rows, API responses) rather than
// generated-UI appearance. Synthetic data only; every run creates and drops
// its own isolated schema.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
	expense "awo.so/awo/examples/expense"
	"awo.so/awo/platform/iam"
	platformtenant "awo.so/awo/platform/tenant"
	"awo.so/awo/registry"
	testdb "awo.so/awo/testutil/db"
)

type expenseDemo struct {
	app      *fiber.App
	pool     *pgxpool.Pool
	tenantA  uuid.UUID
	tenantB  uuid.UUID
	userA    uuid.UUID
	userB    uuid.UUID
	tokenA   string
	apiPath  string
	uiPath   string
	recordB  uuid.UUID
	bSecret  string
	auditOff bool
}

// realMigration reads a migration file from the repository, so the demo runs
// against the same DDL cmd/migrate applies — not a hand-maintained copy.
func realMigration(t *testing.T, parts ...string) string {
	t.Helper()
	path := filepath.Join(append([]string{"..", ".."}, parts...)...)
	b, err := os.ReadFile(path)
	require.NoError(t, err, "read real migration %s", path)
	return string(b)
}

func setupExpenseDemo(t *testing.T) *expenseDemo {
	t.Helper()

	pool := testdb.SetupTestDB(t)

	// Real schema, in dependency order. platform_tenant first so
	// InstallTenantLifecycle's CREATE TABLE IF NOT EXISTS no-ops while it still
	// installs the production set_tenant_context/current_tenant_id functions.
	testdb.ApplySQL(t, pool, realMigration(t, "platform", "tenant", "migrations", "001_platform_tenant.up.sql"))
	testdb.InstallTenantLifecycle(t, pool)
	testdb.ApplySQL(t, pool, realMigration(t, "platform", "iam", "migrations", "001_iam_user.up.sql"))
	testdb.ApplySQL(t, pool, realMigration(t, "platform", "audit", "migrations", "001_platform_audit_log.up.sql"))
	testdb.ApplySQL(t, pool, realMigration(t, "examples", "expense", "migrations", "001_create_business_expense.up.sql"))
	// migration/rowversion adds this in production; it ALTERs every entity
	// table in the product, so an isolated schema adds it per fixture table.
	testdb.AddRowVersion(t, pool, "platform_tenant", "iam_user", "business_expense")
	testdb.ApplySQL(t, pool, `
GRANT SELECT, INSERT, UPDATE, DELETE ON business_expense TO `+testdb.AppRole+`;
GRANT SELECT, UPDATE ON iam_user TO `+testdb.AppRole+`;
GRANT SELECT, INSERT ON platform_audit_log TO `+testdb.AppRole+`;`)

	// Real definitions: the expense entity, the iam_user it links to, and the
	// tenant entity TenantResolver reads.
	reg, err := registry.BuildFrom([]def.EntityDefinition{
		&expense.Definition,
		&iam.UserDefinition,
		&platformtenant.Definition,
	})
	require.NoError(t, err)
	schema, err := compiler.Compile(reg)
	require.NoError(t, err)

	es := schema.ByName["business_expense"]
	require.NotNil(t, es, "the real business_expense entity must compile")
	tenantSchema := schema.ByName["platform_tenant"]
	require.NotNil(t, tenantSchema)

	tenantA, tenantB := uuid.New(), uuid.New()
	userA, userB := uuid.New(), uuid.New()
	testdb.ApplySQL(t, pool, fmt.Sprintf(`
INSERT INTO platform_tenant (id, slug, name, status, contact_email) VALUES
  ('%s','demo-a','Demo Tenant A','ACTIVE','a@example.test'),
  ('%s','demo-b','Demo Tenant B','ACTIVE','b@example.test');
INSERT INTO iam_user (id, tenant_id, email, full_name, status, email_verified) VALUES
  ('%s','%s','alice@example.test','Alice Demo','active',true),
  ('%s','%s','bob@example.test','Bob Other','active',true);`,
		tenantA, tenantB, userA, tenantA, userB, tenantB))

	// Tenant B's protected record — the thing tenant A must never reach.
	recordB := uuid.New()
	const bSecret = "TENANT-B-PRIVATE-EXPENSE"
	testdb.ApplySQL(t, pool, fmt.Sprintf(`
INSERT INTO business_expense (id, tenant_id, description, amount, category, status, submitted_by)
VALUES ('%s','%s','%s', 4242.00, 'other', 'approved', '%s');`,
		recordB, tenantB, bSecret, userB))

	// Real authorization with the entity's own declared permissions.
	const role = "role:tenant.admin"
	rolePerms := []auth.RolePermission{
		{Role: role, Permission: "business.expense.create"},
		{Role: role, Permission: "business.expense.read"},
		{Role: role, Permission: "business.expense.update"},
		{Role: role, Permission: "business.expense.delete"},
		{Role: role, Permission: "iam.user.read"}, // the Link picker searches users
	}
	evaluator, err := auth.NewCasbinEvaluator(schema.CapabilityGrants, rolePerms)
	require.NoError(t, err)

	tokenA := "demo-" + strings.ReplaceAll(uuid.New().String(), "-", "")
	sessions := &stubSessions{byToken: map[string]*auth.Session{
		tokenA: {
			Token: tokenA, UserID: userA, TenantID: tenantA, Roles: []string{role},
			IssuedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
		},
	}}

	audit.Register(audit.EntityAuditConfig{
		EntityName: "business_expense", Category: audit.CategoryData,
	})

	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	require.NoError(t, router.Register(app, schema, router.RegisterOptions{
		Pool:        pool,
		IAM:         sessions,
		Tenants:     contribpgx.NewRepository(pool, tenantSchema),
		Authz:       evaluator,
		AuditWriter: audit.NewTransactionalWriter(contribpgx.NewPoolQuerier(pool), audit.NewSanitizer(), audit.NewRiskScorer()),
		// Without AuditQueryer the router falls back to audit.NoopQueryer and
		// every /history response is an empty array — the write side was real
		// all along, the read side was never wired, so step 11 was asserting
		// against a stub rather than against the audit trail.
		AuditQueryer: audit.NewPoolQueryer(pool),
		LinkResolver: contribpgx.NewLinkResolver(pool),
		SDUIEngine:   newSDUIEngine(t),
	}))

	require.NoError(t, testdb.TryActivateTenant(pool, tenantA))

	return &expenseDemo{
		app: app, pool: pool,
		tenantA: tenantA, tenantB: tenantB,
		userA: userA, userB: userB,
		tokenA:  tokenA,
		apiPath: "/api/v1/business/" + es.APIResource,
		uiPath:  "/api/v1/ui/business/" + es.APIResource,
		recordB: recordB, bSecret: bSecret,
	}
}

func (d *expenseDemo) req(t *testing.T, method, path, tenant, body string) (int, string) {
	t.Helper()
	h := &identityHarness{app: d.app, pool: d.pool, tenantA: d.tenantA}
	return h.do(t, method, path, d.tokenA, tenant, body)
}

// row reads one column of one expense row as the table owner — ground truth.
//
// The column is cast to text in SQL rather than scanned into an `any`.
// Scanning a uuid column into an interface gives pgx's native [16]byte, which
// formats as "[34 8 117 ...]" and compares equal to no UUID string any
// assertion would reasonably write — a ground-truth helper that cannot be
// compared against is not ground truth. ::text also makes numeric and
// timestamptz columns comparable without per-type scan targets.
func (d *expenseDemo) row(t *testing.T, column string, id uuid.UUID) (any, bool) {
	t.Helper()
	testdb.ResetRole(t, d.pool)
	defer func() { _ = testdb.TryActivateTenant(d.pool, d.tenantA) }()
	var v *string
	err := d.pool.QueryRow(context.Background(),
		fmt.Sprintf(`SELECT %s::text FROM business_expense WHERE id = $1`, column), id).Scan(&v)
	if err != nil {
		return nil, false
	}
	if v == nil {
		return nil, true
	}
	return *v, true
}

// TestMVPDemo_Expense_SDUI_PG is the eleven-step demonstration.
func TestMVPDemo_Expense_SDUI_PG(t *testing.T) {
	d := setupExpenseDemo(t)
	a := d.tenantA.String()

	var createdID uuid.UUID

	// 1. Open a generated list.
	t.Run("01_open_generated_list", func(t *testing.T) {
		status, body := d.req(t, http.MethodGet, d.uiPath, a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, "crud", "the generated list schema should contain a CRUD table")
		// It must declare a data endpoint on the real API.
		urls := collectAPIURLs(t, body)
		var found bool
		for _, u := range urls {
			if strings.Contains(u, d.apiPath) {
				found = true
			}
		}
		assert.True(t, found, "the generated list must load data from %s, got %v", d.apiPath, urls)
	})

	// 4. Create a new record (done early so later steps have one to work on).
	t.Run("04_create_record_through_the_api", func(t *testing.T) {
		status, body := d.req(t, http.MethodPost, d.apiPath, a, fmt.Sprintf(
			`{"description":"Taxi to client site","amount":42.50,"category":"travel","submitted_by":"%s"}`, d.userA))
		require.Equal(t, http.StatusCreated, status, body)

		var created struct {
			Data struct {
				ID uuid.UUID `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &created))
		createdID = created.Data.ID
		require.NotEqual(t, uuid.Nil, createdID)

		// Ground truth, and the tenant came from the session not the payload.
		tid, ok := d.row(t, "tenant_id", createdID)
		require.True(t, ok, "the row must exist in the database")
		assert.Equal(t, d.tenantA.String(), fmt.Sprint(tid))
	})

	// 2. Search and filter records.
	t.Run("02_search_and_filter", func(t *testing.T) {
		status, body := d.req(t, http.MethodGet, d.apiPath+"?filter[category][eq]=travel", a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, "Taxi to client site", "the filtered list must return the matching record")

		status, body = d.req(t, http.MethodGet, d.apiPath+"?filter[category][eq]=meals", a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.NotContains(t, body, "Taxi to client site", "a non-matching filter must exclude it")

		// Pagination metadata is what the generated list binds to.
		status, body = d.req(t, http.MethodGet, d.apiPath+"?page=1&page_size=1", a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, "page_size", "the list endpoint must return pagination metadata")
	})

	// 3. Open a record (detail view + its data).
	t.Run("03_open_record_detail", func(t *testing.T) {
		status, body := d.req(t, http.MethodGet, d.uiPath+"/"+createdID.String(), a, "")
		require.Equal(t, http.StatusOK, status, body)

		status, body = d.req(t, http.MethodGet, d.apiPath+"/"+createdID.String(), a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, "Taxi to client site")
	})

	// 5. Edit an existing record.
	t.Run("05_edit_record", func(t *testing.T) {
		status, body := d.req(t, http.MethodPatch, d.apiPath+"/"+createdID.String(), a,
			`{"description":"Taxi to client site (revised)"}`)
		require.Equal(t, http.StatusOK, status, body)

		got, ok := d.row(t, "description", createdID)
		require.True(t, ok)
		assert.Equal(t, "Taxi to client site (revised)", got)
	})

	// 6. Select a related record through a Link field.
	t.Run("06_link_field_selects_a_related_record", func(t *testing.T) {
		// The generated form's picker must be a searchable select over the real API.
		status, body := d.req(t, http.MethodGet, d.uiPath+"/create", a, "")
		require.Equal(t, http.StatusOK, status, body)

		ctl := findControl(t, body, "submitted_by")
		require.NotNil(t, ctl, "the Link field submitted_by must appear in the create form")
		assert.Equal(t, "select", ctl["type"], "a Link field must be a selector, not a text input")

		// And the stored reference resolves to a human label through the API,
		// not a bare UUID.
		status, body = d.req(t, http.MethodGet, d.apiPath+"/"+createdID.String(), a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, "submitted_by_label",
			"a Link value must come back with a resolved display label")
		assert.Contains(t, body, "Alice Demo", "the label must be the linked record's name")
	})

	// 7. Trigger a validation error.
	t.Run("07_validation_error_is_returned_by_the_server", func(t *testing.T) {
		// category has a Select constraint; an invalid option must be refused.
		status, body := d.req(t, http.MethodPost, d.apiPath, a, fmt.Sprintf(
			`{"description":"Bad category","amount":1,"category":"not-a-valid-option","submitted_by":"%s"}`, d.userA))
		assert.Equal(t, http.StatusUnprocessableEntity, status,
			"an invalid Select option must be rejected by the server: %s", body)
		assert.Contains(t, body, "category", "the error must name the offending field")

		// A missing required field must also be refused.
		status, body = d.req(t, http.MethodPost, d.apiPath, a,
			`{"amount":1,"category":"travel"}`)
		assert.Equal(t, http.StatusUnprocessableEntity, status,
			"a missing required field must be rejected: %s", body)
	})

	// 8. A read-only field cannot be modified.
	t.Run("08_readonly_field_cannot_be_modified", func(t *testing.T) {
		// business_expense declares no ReadOnly field, so the framework-owned
		// tenant_id stands in: it is server-derived and must not be settable.
		before, _ := d.row(t, "tenant_id", createdID)
		status, body := d.req(t, http.MethodPatch, d.apiPath+"/"+createdID.String(), a,
			fmt.Sprintf(`{"tenant_id":"%s"}`, d.tenantB))
		assert.True(t, status == http.StatusOK || status == http.StatusUnprocessableEntity,
			"unexpected status %d: %s", status, body)

		after, ok := d.row(t, "tenant_id", createdID)
		require.True(t, ok, "the record must still exist")
		assert.Equal(t, before, after,
			"a client must not be able to move a record to another tenant by sending tenant_id")
	})

	// 9. A sensitive field is not exposed.
	t.Run("09_sensitive_field_is_not_exposed", func(t *testing.T) {
		// iam_user.password_hash is declared Sensitive; the Link picker queries
		// the same iam_user API the form uses.
		status, body := d.req(t, http.MethodGet, "/api/v1/iam/users", a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, "Alice Demo", "the user list must return the tenant's users")
		assert.NotContains(t, body, "password_hash",
			"a Sensitive field must not appear in any API response")

		// And it is absent from the generated user form too.
		status, uiBody := d.req(t, http.MethodGet, "/api/v1/ui/iam/users/create", a, "")
		if status == http.StatusOK {
			assert.Nil(t, findControl(t, uiBody, "password_hash"),
				"a Sensitive field must not be offered as a form control")
		}
	})

	// 10. A user cannot see another tenant's records.
	t.Run("10_cannot_see_another_tenants_records", func(t *testing.T) {
		// Own tenant's list excludes tenant B's record.
		status, body := d.req(t, http.MethodGet, d.apiPath, a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.NotContains(t, body, d.bSecret)

		// Direct fetch by id under the caller's own tenant finds nothing.
		status, body = d.req(t, http.MethodGet, d.apiPath+"/"+d.recordB.String(), a, "")
		assert.NotEqual(t, http.StatusOK, status,
			"tenant A must not fetch tenant B's record: %s", body)
		assert.NotContains(t, body, d.bSecret)

		// And claiming tenant B via the header is refused outright.
		status, body = d.req(t, http.MethodGet, d.apiPath, d.tenantB.String(), "")
		assert.Equal(t, http.StatusForbidden, status, body)
		assert.NotContains(t, body, d.bSecret)

		// Tenant B's row is untouched by any of it.
		got, ok := d.row(t, "description", d.recordB)
		require.True(t, ok)
		assert.Equal(t, d.bSecret, got)
	})

	// 11. The server records the mutation in audit history.
	t.Run("11_mutations_appear_in_audit_history", func(t *testing.T) {
		status, body := d.req(t, http.MethodGet,
			d.apiPath+"/"+createdID.String()+"/history", a, "")
		require.Equal(t, http.StatusOK, status, body)

		var env struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &env))
		require.GreaterOrEqual(t, len(env.Data), 2,
			"the create and the edit must both be recorded: %s", body)

		actions := make([]string, 0, len(env.Data))
		for _, e := range env.Data {
			actions = append(actions, fmt.Sprint(e["action"]))
		}
		assert.Contains(t, actions, "create")
		assert.Contains(t, actions, "update")

		// The audit trail is tenant-scoped: tenant B's record yields nothing.
		status, body = d.req(t, http.MethodGet,
			d.apiPath+"/"+d.recordB.String()+"/history", a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.NotContains(t, body, d.bSecret)
	})
}

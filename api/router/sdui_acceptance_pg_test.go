package router_test

// MVP Sprint 2 — the SDUI completeness acceptance scenario, end to end.
//
// One registered entity with the full field-type surface the sprint names
// (data, currency, select, long text, Link, LinkList, DynamicLink, plus one
// field per field-protection flag), driven through the REAL stack: real
// definitions → registry.BuildFrom → compiler.Compile → real migrations →
// router.Register with the production middleware chain → real contrib/pgx
// repository → real Casbin evaluator → real audit writer and reader, against
// real PostgreSQL with RLS enforced under the non-superuser awo_app role.
//
// Every step asserts server-side truth. A generated screen is never trusted
// as documentation: where a screen declares a data URL, the test takes that
// URL and calls it. Where a write is refused, the test reads the row back as
// the table owner to confirm nothing changed.
//
// Only session lookup is stubbed (stubSessions), for the reason stated in
// tenant_identity_pg_test.go: RequireAuth depends on an interface, and the
// subject under test is the request pipeline, not Redis.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
	"awo.so/awo/platform/iam"
	platformtenant "awo.so/awo/platform/tenant"
	"awo.so/awo/registry"
	testdb "awo.so/awo/testutil/db"
)

// ── the entity under test ────────────────────────────────────────────────────

// sduiCheckDef exercises one field per SDUI capability the sprint scopes, so
// each assertion below maps to exactly one metadata declaration.
func sduiCheckDef() *def.SystemDefinition {
	min := 0.0
	return &def.SystemDefinition{
		Name:        "sduicheck",
		Module:      "business",
		Label:       "SDUI Check",
		LabelPlural: "SDUI Checks",
		Fields: []def.FieldDef{
			// Display field (priority list) and the primary search target.
			{Name: "title", Type: def.FieldTypeData, Label: "Title", Required: true, Searchable: true, MaxLen: 100},
			{Name: "amount", Type: def.FieldTypeCurrency, Label: "Amount", Required: true, Min: &min},
			{Name: "category", Type: def.FieldTypeSelect, Label: "Category", Required: true,
				Options: []string{"travel", "meals", "supplies"}},
			// Single reference: must render a searchable picker over the real API.
			{Name: "owner", Type: def.FieldTypeLink, Label: "Owner", LinkTarget: "iam_user", Required: true},
			// Many-reference: must render a remote multi-select, not free text.
			{Name: "watchers", Type: def.FieldTypeLinkList, Label: "Watchers", LinkTarget: "iam_user"},
			// Polymorphic reference. Sprint 2 reported this as BLOCKED —
			// def.FieldDef had no way to declare a polymorphic target set, so
			// no picker could be generated and no submitted target could be
			// validated. Sprint 3 added LinkTargets, the companion
			// "<field>_type" column and the runtime target check, so step 07
			// below now verifies it instead of documenting its absence.
			{Name: "attached_to", Type: def.FieldTypeDynamicLink, Label: "Attached To",
				LinkTargets: []string{"iam_user", "platform_tenant"}},
			// One field per protection flag.
			{Name: "server_state", Type: def.FieldTypeData, Label: "Server State", ReadOnly: true, MaxLen: 50},
			{Name: "external_ref", Type: def.FieldTypeData, Label: "External Ref", Immutable: true, MaxLen: 50},
			{Name: "secret_token", Type: def.FieldTypeData, Label: "Secret Token", Sensitive: true, MaxLen: 100},
			{Name: "internal_note", Type: def.FieldTypeData, Label: "Internal Note", Hidden: true, MaxLen: 100},
			{Name: "notes", Type: def.FieldTypeLongText, Label: "Notes"},
		},
		Permissions: def.PermissionSet{
			Create: []string{"business.sduicheck.create"},
			Read:   []string{"business.sduicheck.read"},
			Write:  []string{"business.sduicheck.update"},
			Delete: []string{"business.sduicheck.delete"},
		},
	}
}

// sduiCheckDDL mirrors what the schema generator emits for sduiCheckDef:
// VARCHAR(MaxLen) per bounded text field, NUMERIC(20,4) for currency, a CHECK
// constraint for the Select option set, uuid FK for Link, uuid[] for LinkList,
// and for DynamicLink the value column plus its "<field>_type" companion, a
// CHECK restricting the type to the declared targets and a CHECK requiring the
// pair to be set together — then the standard RLS policy and GRANT.
const sduiCheckDDL = `
CREATE TABLE IF NOT EXISTS business_sduicheck (
    id            uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid         NOT NULL REFERENCES platform_tenant(id),
    created_at    timestamptz  NOT NULL DEFAULT NOW(),
    updated_at    timestamptz  NOT NULL DEFAULT NOW(),
    title         varchar(100) NOT NULL,
    amount        numeric(20,4) NOT NULL,
    category      varchar(100) NOT NULL,
    owner         uuid         NOT NULL REFERENCES iam_user(id),
    watchers      uuid[],
    attached_to      uuid,
    attached_to_type text,
    server_state  varchar(50),
    external_ref  varchar(50),
    secret_token  varchar(100),
    internal_note varchar(100),
    notes         text,
    custom_fields jsonb        NOT NULL DEFAULT '{}',
    CONSTRAINT business_sduicheck_category_check
        CHECK (category IN ('travel','meals','supplies')),
    CONSTRAINT business_sduicheck_attached_to_type_check
        CHECK (attached_to_type IN ('iam_user','platform_tenant')),
    CONSTRAINT business_sduicheck_attached_to_pair_check
        CHECK ((attached_to IS NULL) = (attached_to_type IS NULL)),
    row_version bigint NOT NULL DEFAULT 1
);
ALTER TABLE business_sduicheck ENABLE ROW LEVEL SECURITY;
ALTER TABLE business_sduicheck FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON business_sduicheck
    USING (tenant_id = current_tenant_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON business_sduicheck TO awo_app;
`

// ── harness ──────────────────────────────────────────────────────────────────

type sduiAcceptance struct {
	app     *fiber.App
	pool    *pgxpool.Pool
	tenantA uuid.UUID
	tenantB uuid.UUID
	userA   uuid.UUID // "Alice Searchable" — tenant A
	userA2  uuid.UUID // "Zoe Distinct"     — tenant A
	userB   uuid.UUID // "Bob Other"        — tenant B (must never be selectable by A)
	tokenA  string    // full CRUD on the entity, plus iam.user.read
	tokenNP string    // authenticated in tenant A, no grant on the entity
	api     string
	ui      string
	userAPI string
	recordB uuid.UUID
	secretB string
}

func setupSDUIAcceptance(t *testing.T) *sduiAcceptance {
	t.Helper()

	pool := testdb.SetupTestDB(t)

	// Real migrations, in dependency order.
	testdb.ApplySQL(t, pool, realMigration(t, "platform", "tenant", "migrations", "001_platform_tenant.up.sql"))
	testdb.InstallTenantLifecycle(t, pool)
	testdb.ApplySQL(t, pool, realMigration(t, "platform", "iam", "migrations", "001_iam_user.up.sql"))
	testdb.ApplySQL(t, pool, realMigration(t, "platform", "audit", "migrations", "001_platform_audit_log.up.sql"))
	testdb.AddRowVersion(t, pool, "platform_tenant", "iam_user")
	testdb.ApplySQL(t, pool, sduiCheckDDL)
	testdb.ApplySQL(t, pool, `
GRANT SELECT, UPDATE ON iam_user TO `+testdb.AppRole+`;
GRANT SELECT, INSERT ON platform_audit_log TO `+testdb.AppRole+`;`)

	reg, err := registry.BuildFrom([]def.EntityDefinition{
		sduiCheckDef(),
		&iam.UserDefinition,
		&platformtenant.Definition,
	})
	require.NoError(t, err)
	schema, err := compiler.Compile(reg)
	require.NoError(t, err)

	es := schema.ByName["business_sduicheck"]
	require.NotNil(t, es, "the entity under test must compile")
	userES := schema.ByName["iam_user"]
	require.NotNil(t, userES)
	tenantES := schema.ByName["platform_tenant"]
	require.NotNil(t, tenantES)

	tenantA, tenantB := uuid.New(), uuid.New()
	userA, userA2, userB := uuid.New(), uuid.New(), uuid.New()
	testdb.ApplySQL(t, pool, fmt.Sprintf(`
INSERT INTO platform_tenant (id, slug, name, status, contact_email) VALUES
  ('%s','sdui-a','SDUI Tenant A','ACTIVE','a@example.test'),
  ('%s','sdui-b','SDUI Tenant B','ACTIVE','b@example.test');
INSERT INTO iam_user (id, tenant_id, email, full_name, status, email_verified) VALUES
  ('%s','%s','alice@example.test','Alice Searchable','active',true),
  ('%s','%s','zoe@example.test','Zoe Distinct','active',true),
  ('%s','%s','bob@example.test','Bob OtherTenant','active',true);`,
		tenantA, tenantB, userA, tenantA, userA2, tenantA, userB, tenantB))

	recordB := uuid.New()
	const secretB = "TENANT-B-PRIVATE-TITLE"
	testdb.ApplySQL(t, pool, fmt.Sprintf(`
INSERT INTO business_sduicheck (id, tenant_id, title, amount, category, owner)
VALUES ('%s','%s','%s', 99.00, 'supplies', '%s');`,
		recordB, tenantB, secretB, userB))

	const role = "role:tenant.admin"
	rolePerms := []auth.RolePermission{
		{Role: role, Permission: "business.sduicheck.create"},
		{Role: role, Permission: "business.sduicheck.read"},
		{Role: role, Permission: "business.sduicheck.update"},
		{Role: role, Permission: "business.sduicheck.delete"},
		// The Link picker searches iam_user through the real API, so the
		// viewer must genuinely hold that permission — the picker is not
		// exempt from authorization.
		{Role: role, Permission: "iam.user.read"},
	}
	evaluator, err := auth.NewCasbinEvaluator(schema.CapabilityGrants, rolePerms)
	require.NoError(t, err)

	tokenA := "sdui-a-" + strings.ReplaceAll(uuid.New().String(), "-", "")
	tokenNP := "sdui-np-" + strings.ReplaceAll(uuid.New().String(), "-", "")
	sessions := &stubSessions{byToken: map[string]*auth.Session{
		tokenA: {
			Token: tokenA, UserID: userA, TenantID: tenantA, Roles: []string{role},
			IssuedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
		},
		// Same tenant, authenticated, but holding a role with no grant on
		// this entity — so a refusal for this viewer is an authorization
		// refusal and nothing else.
		tokenNP: {
			Token: tokenNP, UserID: uuid.New(), TenantID: tenantA, Roles: []string{"role:tenant.guest"},
			IssuedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
		},
	}}

	audit.Register(audit.EntityAuditConfig{
		EntityName: "business_sduicheck", Category: audit.CategoryData,
	})

	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	require.NoError(t, router.Register(app, schema, router.RegisterOptions{
		Pool:    pool,
		IAM:     sessions,
		Tenants: contribpgx.NewRepository(pool, tenantES),
		Authz:   evaluator,
		AuditWriter: audit.NewTransactionalWriter(
			contribpgx.NewPoolQuerier(pool), audit.NewSanitizer(), audit.NewRiskScorer()),
		AuditQueryer: audit.NewPoolQueryer(pool),
		LinkResolver: contribpgx.NewLinkResolver(pool),
		SDUIEngine:   newSDUIEngine(t),
	}))

	require.NoError(t, testdb.TryActivateTenant(pool, tenantA))

	return &sduiAcceptance{
		app: pool2app(app), pool: pool,
		tenantA: tenantA, tenantB: tenantB,
		userA: userA, userA2: userA2, userB: userB,
		tokenA: tokenA, tokenNP: tokenNP,
		api:     "/api/v1/business/" + es.APIResource,
		ui:      "/api/v1/ui/business/" + es.APIResource,
		userAPI: userES.RoutePrefix,
		recordB: recordB, secretB: secretB,
	}
}

// pool2app exists only to keep the struct literal above readable.
func pool2app(app *fiber.App) *fiber.App { return app }

func (d *sduiAcceptance) req(t *testing.T, method, path, token, body string) (int, string) {
	t.Helper()
	h := &identityHarness{app: d.app, pool: d.pool, tenantA: d.tenantA}
	return h.do(t, method, path, token, d.tenantA.String(), body)
}

// reqTenant issues a request claiming an arbitrary tenant via the header.
func (d *sduiAcceptance) reqTenant(t *testing.T, method, path, token, tenant, body string) (int, string) {
	t.Helper()
	h := &identityHarness{app: d.app, pool: d.pool, tenantA: d.tenantA}
	return h.do(t, method, path, token, tenant, body)
}

// col reads one column as the table owner, bypassing RLS and the application
// entirely — the only trustworthy way to assert what actually happened.
// Cast to text so uuid/numeric/timestamptz values are comparable as written.
func (d *sduiAcceptance) col(t *testing.T, column string, id uuid.UUID) (any, bool) {
	t.Helper()
	testdb.ResetRole(t, d.pool)
	defer func() { _ = testdb.TryActivateTenant(d.pool, d.tenantA) }()
	var v *string
	err := d.pool.QueryRow(context.Background(),
		fmt.Sprintf(`SELECT %s::text FROM business_sduicheck WHERE id = $1`, column), id).Scan(&v)
	if err != nil {
		return nil, false
	}
	if v == nil {
		return nil, true
	}
	return *v, true
}

// auditRows counts platform_audit_log entries for one record and operation,
// read as the table owner.
//
// The column is "operation"; "action" is only the name the HistoryEntry JSON
// uses for it on the way out.
func (d *sduiAcceptance) auditRows(t *testing.T, recordID uuid.UUID, operation string) int {
	t.Helper()
	testdb.ResetRole(t, d.pool)
	defer func() { _ = testdb.TryActivateTenant(d.pool, d.tenantA) }()
	var n int
	require.NoError(t, d.pool.QueryRow(context.Background(), `
SELECT count(*) FROM platform_audit_log
 WHERE record_id = $1 AND entity_name = 'business_sduicheck' AND operation = $2`,
		recordID, operation).Scan(&n))
	return n
}

// dataIDs decodes the ids from a list/search response envelope.
func dataIDs(t *testing.T, body string) []string {
	t.Helper()
	var env struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &env), "list response must be valid JSON: %s", body)
	out := make([]string, 0, len(env.Data))
	for _, row := range env.Data {
		out = append(out, fmt.Sprint(row["id"]))
	}
	return out
}

// sourceURLOf returns the option-source URL a generated picker declares.
func sourceURLOf(ctl map[string]any) string {
	switch x := ctl["source"].(type) {
	case string:
		return x
	case map[string]any:
		u, _ := x["url"].(string)
		return u
	}
	return ""
}

// autoCompleteURLOf returns the remote-search URL a generated picker declares.
func autoCompleteURLOf(ctl map[string]any) string {
	switch x := ctl["autoComplete"].(type) {
	case string:
		return x
	case map[string]any:
		u, _ := x["url"].(string)
		return u
	}
	return ""
}

// ── the acceptance scenario ──────────────────────────────────────────────────

// TestSDUIAcceptance_EndToEnd_PG walks the fifteen demonstrations MVP Sprint 2
// specifies, in order, as one named scenario — so a single failing name tells
// a reviewer "the generated-UI workflow is broken" rather than "one of forty
// assertions failed".
func TestSDUIAcceptance_EndToEnd_PG(t *testing.T) {
	d := setupSDUIAcceptance(t)

	var created uuid.UUID

	// ── 1. Open the generated entity list ────────────────────────────────────
	t.Run("01_generated_list_opens_and_binds_to_the_real_api", func(t *testing.T) {
		status, body := d.req(t, http.MethodGet, d.ui, d.tokenA, "")
		require.Equal(t, http.StatusOK, status, body)

		// Columns the metadata declares listable.
		assert.Contains(t, body, "Title")
		assert.Contains(t, body, "pagination", "the generated list must offer pagination")

		// Every data endpoint it declares is inside the protected API.
		urls := collectAPIURLs(t, body)
		require.NotEmpty(t, urls, "a list with no data endpoint cannot work")
		var bound bool
		for _, u := range urls {
			if strings.HasPrefix(stripMethodPrefix(u), d.api) {
				bound = true
			}
		}
		assert.True(t, bound, "the generated list must load from %s, got %v", d.api, urls)

		// Sensitive must not be advertised; Hidden must not be rendered.
		assert.NotContains(t, body, "secret_token", "a Sensitive field must not appear in a generated list")
		assert.NotContains(t, body, "internal_note", "a Hidden field is omitted from generated UI")
	})

	// ── 4. Create a record through the generated form's own save endpoint ────
	// Run early so later steps have a record; numbered per the sprint's list.
	t.Run("04_create_through_the_generated_form_endpoint", func(t *testing.T) {
		// Take the create form's declared save endpoint and use that, rather
		// than assuming it is the entity route.
		status, form := d.req(t, http.MethodGet, d.ui+"/create", d.tokenA, "")
		require.Equal(t, http.StatusOK, status, form)
		saveURL := ""
		for _, u := range collectAPIURLs(t, form) {
			if stripMethodPrefix(u) == d.api {
				saveURL = d.api
			}
		}
		require.Equal(t, d.api, saveURL,
			"the generated create form must submit to the entity's real API route")

		status, body := d.req(t, http.MethodPost, saveURL, d.tokenA, fmt.Sprintf(
			`{"title":"Alpha Unique Marker","amount":42.5,"category":"travel",
			  "owner":"%s","external_ref":"EXT-1","notes":"n"}`, d.userA))
		require.Equal(t, http.StatusCreated, status, body)

		var env struct {
			Data struct {
				ID uuid.UUID `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &env))
		created = env.Data.ID
		require.NotEqual(t, uuid.Nil, created)

		// The tenant came from the session, not the payload.
		got, ok := d.col(t, "tenant_id", created)
		require.True(t, ok, "the row must exist in the database")
		assert.Equal(t, d.tenantA.String(), got)
	})

	// ── 2. Search and filter ─────────────────────────────────────────────────
	t.Run("02_search_and_filter_through_the_real_api", func(t *testing.T) {
		other, body := d.req(t, http.MethodPost, d.api, d.tokenA, fmt.Sprintf(
			`{"title":"Beta Other Marker","amount":1,"category":"meals","owner":"%s"}`, d.userA))
		require.Equal(t, http.StatusCreated, other, body)

		t.Run("free_text_q_actually_filters", func(t *testing.T) {
			status, body := d.req(t, http.MethodGet, d.api+"?q=Alpha", d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			assert.Contains(t, body, "Alpha Unique Marker")
			assert.NotContains(t, body, "Beta Other Marker",
				"?q= must narrow the result set — silently ignoring it is the defect "+
					"that made every generated picker search only its first page")
		})

		t.Run("q_matches_nothing_returns_nothing", func(t *testing.T) {
			status, body := d.req(t, http.MethodGet, d.api+"?q=NoSuchTitleAnywhere", d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			assert.Empty(t, dataIDs(t, body), "a non-matching search must return no rows: %s", body)
		})

		t.Run("q_never_searches_a_sensitive_field", func(t *testing.T) {
			// Store a Sensitive value, then try to find the record by it.
			status, body := d.req(t, http.MethodPatch, d.api+"/"+created.String(), d.tokenA,
				`{"secret_token":"SECRETNEEDLE"}`)
			require.Equal(t, http.StatusOK, status, body)

			status, body = d.req(t, http.MethodGet, d.api+"?q=SECRETNEEDLE", d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			assert.Empty(t, dataIDs(t, body),
				"a substring search over a Sensitive field reads a withheld value one "+
					"character at a time; the compiler must exclude it from SearchFields: %s", body)
		})

		t.Run("structured_filter_narrows", func(t *testing.T) {
			status, body := d.req(t, http.MethodGet, d.api+"?filter[category][eq]=meals", d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			assert.Contains(t, body, "Beta Other Marker")
			assert.NotContains(t, body, "Alpha Unique Marker")
		})

		t.Run("unknown_filter_field_is_a_bad_request_naming_the_field", func(t *testing.T) {
			status, body := d.req(t, http.MethodGet, d.api+"?filter[nosuchfield][eq]=x", d.tokenA, "")
			assert.Equal(t, http.StatusBadRequest, status,
				"an unknown filter field is a client error, not a server failure: %s", body)
			assert.Contains(t, body, "nosuchfield", "the error must name the offending field")
			assert.NotContains(t, body, "internal_error")
		})

		t.Run("unknown_sort_field_is_a_bad_request", func(t *testing.T) {
			status, body := d.req(t, http.MethodGet, d.api+"?orderBy=nosuchfield", d.tokenA, "")
			assert.Equal(t, http.StatusBadRequest, status, body)
			assert.Contains(t, body, "orderBy")
		})

		t.Run("sorting_and_pagination_work", func(t *testing.T) {
			status, body := d.req(t, http.MethodGet, d.api+"?orderBy=title&orderDir=asc&page=1&page_size=1", d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			ids := dataIDs(t, body)
			require.Len(t, ids, 1, "page_size=1 must return exactly one row: %s", body)
			assert.Contains(t, body, `"page_size":1`)
		})
	})

	// ── 3. Open a record detail view ─────────────────────────────────────────
	t.Run("03_generated_detail_view", func(t *testing.T) {
		status, body := d.req(t, http.MethodGet, d.ui+"/"+created.String(), d.tokenA, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.NotContains(t, body, "secret_token", "Sensitive is absent from the detail view")
		assert.NotContains(t, body, "internal_note", "Hidden is absent from generated UI")

		// It reads through the entity's own API, not a second data path.
		for _, u := range collectAPIURLs(t, body) {
			// A "${...}" value is an AMIS data binding, not a URL: the
			// polymorphic picker's source resolves from a hidden field the
			// server itself fills from the option list it emitted. Step 07
			// asserts those resolved routes are real API routes; here there is
			// no URL yet to check.
			if strings.HasPrefix(u, "${") {
				continue
			}
			p := stripMethodPrefix(u)
			assert.True(t, strings.HasPrefix(p, "/api/v1/"),
				"a detail view must not introduce a data path outside the real API: %q", u)
			assert.NotContains(t, p, "/api/v1/ui/",
				"a data endpoint must not point back at the SDUI schema endpoint")
		}

		status, body = d.req(t, http.MethodGet, d.api+"/"+created.String(), d.tokenA, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, "Alpha Unique Marker")
	})

	// ── 5. Update an existing record ─────────────────────────────────────────
	t.Run("05_update_through_the_generated_edit_endpoint", func(t *testing.T) {
		status, body := d.req(t, http.MethodPatch, d.api+"/"+created.String(), d.tokenA,
			`{"title":"Alpha Unique Marker (revised)"}`)
		require.Equal(t, http.StatusOK, status, body)

		got, ok := d.col(t, "title", created)
		require.True(t, ok)
		assert.Equal(t, "Alpha Unique Marker (revised)", got)
	})

	// ── 6. Select a related record through a Link field ──────────────────────
	t.Run("06_link_field_picker_searches_the_real_tenant_scoped_api", func(t *testing.T) {
		status, form := d.req(t, http.MethodGet, d.ui+"/create", d.tokenA, "")
		require.Equal(t, http.StatusOK, status, form)

		ctl := findControl(t, form, "owner")
		require.NotNil(t, ctl, "the Link field must appear in the create form")
		assert.Equal(t, "select", ctl["type"], "a Link field must be a selector, not a text input")
		searchable, _ := ctl["searchable"].(bool)
		assert.True(t, searchable, "a Link picker must support searching related records")

		src := sourceURLOf(ctl)
		require.NotEmpty(t, src, "the picker has no option source — nothing to select")
		assert.True(t, strings.HasPrefix(src, d.userAPI),
			"the picker must load options from the linked entity's real API route, got %q", src)
		assert.NotContains(t, src, "tenant_id",
			"the picker URL must carry no client-supplied tenant — scope comes from the session")

		// The remote-search URL must exist and must actually search.
		search := autoCompleteURLOf(ctl)
		require.NotEmpty(t, search,
			"the picker declares no remote-search API, so typing filters only the first "+
				"loaded page — the defect this sprint closes")
		assert.Contains(t, search, "q=", "remote search must use the ?q= contract: %q", search)

		t.Run("the_declared_search_url_executes_and_filters", func(t *testing.T) {
			// Substitute AMIS's own $term binding, then call it for real.
			path := strings.Replace(search, "$term", "Alice", 1)
			status, body := d.req(t, http.MethodGet, path, d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			assert.Contains(t, body, "Alice Searchable")
			assert.NotContains(t, body, "Zoe Distinct",
				"the picker's own search URL must narrow results server-side: %s", body)
		})

		t.Run("the_picker_never_returns_another_tenants_records", func(t *testing.T) {
			path := strings.Replace(search, "$term", "Bob", 1)
			status, body := d.req(t, http.MethodGet, path, d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			assert.NotContains(t, body, "Bob OtherTenant",
				"a Link picker must never expose cross-tenant records: %s", body)
			assert.Empty(t, dataIDs(t, body))
		})

		t.Run("the_picker_never_returns_a_sensitive_field", func(t *testing.T) {
			status, body := d.req(t, http.MethodGet, d.userAPI, d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			assert.Contains(t, body, "Alice Searchable")
			assert.NotContains(t, body, "password_hash",
				"iam_user.password_hash is Sensitive and must not reach a picker's option list")
		})

		t.Run("a_cross_tenant_link_value_is_refused_server_side", func(t *testing.T) {
			before := d.auditRows(t, created, "update")
			status, body := d.req(t, http.MethodPost, d.api, d.tokenA, fmt.Sprintf(
				`{"title":"Cross tenant owner","amount":1,"category":"travel","owner":"%s"}`, d.userB))
			assert.NotEqual(t, http.StatusCreated, status,
				"selecting another tenant's record through a Link field must be refused "+
					"by the server, not merely hidden by the picker: %s", body)
			assert.Equal(t, before, d.auditRows(t, created, "update"))
		})

		t.Run("a_stored_link_resolves_to_a_display_label", func(t *testing.T) {
			status, body := d.req(t, http.MethodGet, d.api+"/"+created.String(), d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			assert.Contains(t, body, "owner_label")
			assert.Contains(t, body, "Alice Searchable",
				"a Link value must come back with the linked record's real label, not a bare UUID")
		})

		t.Run("a_LinkList_field_is_a_remote_multi_select_not_free_text", func(t *testing.T) {
			wctl := findControl(t, form, "watchers")
			require.NotNil(t, wctl, "the LinkList field must appear in the create form")
			assert.Equal(t, "select", wctl["type"],
				"a LinkList rendered as a text input would accept arbitrary identifiers")
			multiple, _ := wctl["multiple"].(bool)
			assert.True(t, multiple, "a LinkList picker must allow selecting several records")
			assert.True(t, strings.HasPrefix(sourceURLOf(wctl), d.userAPI),
				"a LinkList picker must search the linked entity's real API")
			assert.Contains(t, autoCompleteURLOf(wctl), "q=",
				"a LinkList picker needs the same server-side search a Link picker gets")
		})
	})

	// ── 7. Dynamic Link — resolved and selectable ────────────────────────────
	t.Run("07_dynamic_link_resolves_and_validates_its_target", func(t *testing.T) {
		// Sprint 2 reported this scenario BLOCKED: def.FieldDef could express
		// only a single LinkTarget, generator.columnDef emitted no companion
		// type column, and so a stored id could not say what it pointed at.
		// Sprint 3 closed all three. What follows is the verification that
		// replaces that report.
		status, form := d.req(t, http.MethodGet, d.ui+"/create", d.tokenA, "")
		require.Equal(t, http.StatusOK, status, form)

		t.Run("the form offers a type selector over the declared targets", func(t *testing.T) {
			typeCtl := findControl(t, form, "attached_to_type")
			require.NotNil(t, typeCtl, "a polymorphic reference needs a target-type selector")
			assert.Equal(t, "select", typeCtl["type"])

			// Exactly the declared set, and nothing else: the options are the
			// same list the database CHECK constrains the column to.
			raw, _ := typeCtl["options"].([]any)
			require.Len(t, raw, 2, "expected one option per declared target: %v", typeCtl["options"])
			var values []string
			for _, o := range raw {
				m, ok := o.(map[string]any)
				require.True(t, ok)
				values = append(values, fmt.Sprint(m["value"]))
				listURL := fmt.Sprint(m["listUrl"])
				assert.True(t, strings.HasPrefix(listURL, "/api/v1/"),
					"each target's route must be inside the real API so the picker "+
						"inherits authentication, tenant identity and RBAC, got %q", listURL)
			}
			assert.ElementsMatch(t, []string{"iam_user", "platform_tenant"}, values)
		})

		t.Run("the record picker is dependent, not a free-text identifier box", func(t *testing.T) {
			ctl := findControl(t, form, "attached_to")
			require.NotNil(t, ctl, "the value control must be present")
			assert.NotEqual(t, "input-text", ctl["type"],
				"an editable identifier box accepts any id for any entity with nothing to validate it")
			assert.Equal(t, "select", ctl["type"])
			// Its source resolves from the chosen type rather than being fixed.
			assert.Contains(t, fmt.Sprint(ctl["source"]), "_attached_to_route",
				"the picker's endpoint must follow the selected target")
		})

		t.Run("a valid target is accepted and round-trips", func(t *testing.T) {
			status, body := d.req(t, http.MethodPatch, d.api+"/"+created.String(), d.tokenA,
				fmt.Sprintf(`{"attached_to":"%s","attached_to_type":"iam_user"}`, d.userA))
			require.Equal(t, http.StatusOK, status, body)

			gotID, ok := d.col(t, "attached_to", created)
			require.True(t, ok)
			assert.Equal(t, d.userA.String(), gotID)
			gotType, ok := d.col(t, "attached_to_type", created)
			require.True(t, ok)
			assert.Equal(t, "iam_user", gotType,
				"the stored id must be accompanied by the type that identifies it")

			// And it comes back through the API as both halves.
			status, read := d.req(t, http.MethodGet, d.api+"/"+created.String(), d.tokenA, "")
			require.Equal(t, http.StatusOK, status, read)
			assert.Contains(t, read, "attached_to_type",
				"a read must return the companion type, or the id is unidentifiable")
		})

		t.Run("an undeclared target type is refused", func(t *testing.T) {
			status, body := d.req(t, http.MethodPatch, d.api+"/"+created.String(), d.tokenA,
				fmt.Sprintf(`{"attached_to":"%s","attached_to_type":"platform_audit_log"}`, d.userA))
			assert.Equal(t, http.StatusUnprocessableEntity, status,
				"a target outside the declared set must be refused: %s", body)
			assert.Contains(t, body, "attached_to_type")
		})

		t.Run("an id without a type is refused", func(t *testing.T) {
			// Asserted on CREATE, not PATCH: an update merges the patch over
			// the stored row, so sending only the id on a record that already
			// has a type yields a complete — and consistent — pair. Create is
			// where a half-set reference can actually be expressed.
			before := d.countRows(t, d.tenantA)
			status, body := d.req(t, http.MethodPost, d.api, d.tokenA, fmt.Sprintf(
				`{"title":"Half set","amount":1,"category":"travel","owner":"%s","attached_to":"%s"}`,
				d.userA, d.userA2))
			assert.Equal(t, http.StatusUnprocessableEntity, status,
				"an identifier that does not identify its target is exactly what must not be stored: %s", body)
			assert.Contains(t, body, "attached_to_type",
				"the error must name the half of the pair that is missing")
			assert.Equal(t, before, d.countRows(t, d.tenantA), "no row may be written")
		})

		t.Run("a type without an id is refused", func(t *testing.T) {
			before := d.countRows(t, d.tenantA)
			status, body := d.req(t, http.MethodPost, d.api, d.tokenA, fmt.Sprintf(
				`{"title":"Type only","amount":1,"category":"travel","owner":"%s","attached_to_type":"iam_user"}`,
				d.userA))
			assert.Equal(t, http.StatusUnprocessableEntity, status,
				"a target type with no record is equally meaningless: %s", body)
			assert.Equal(t, before, d.countRows(t, d.tenantA))
		})

		t.Run("a cross-tenant target is refused", func(t *testing.T) {
			// userB exists and its id is known to the caller — but it belongs
			// to tenant B. No foreign key can refuse this: a polymorphic
			// column has none, and an FK would bypass RLS anyway.
			status, body := d.req(t, http.MethodPatch, d.api+"/"+created.String(), d.tokenA,
				fmt.Sprintf(`{"attached_to":"%s","attached_to_type":"iam_user"}`, d.userB))
			assert.Equal(t, http.StatusUnprocessableEntity, status,
				"a polymorphic reference must be tenant-scoped by the runtime: %s", body)
			assert.Contains(t, body, "attached_to")

			// The previous, valid value survives the refusal.
			gotID, ok := d.col(t, "attached_to", created)
			require.True(t, ok)
			assert.Equal(t, d.userA.String(), gotID)
		})

		t.Run("the pair can be cleared", func(t *testing.T) {
			status, body := d.req(t, http.MethodPatch, d.api+"/"+created.String(), d.tokenA,
				`{"attached_to":null,"attached_to_type":null}`)
			require.Equal(t, http.StatusOK, status, body)
			gotID, ok := d.col(t, "attached_to", created)
			require.True(t, ok)
			assert.Nil(t, gotID)
		})
	})

	// ── 8. Invalid data is refused by the server ─────────────────────────────
	t.Run("08_server_side_validation_is_authoritative", func(t *testing.T) {
		cases := []struct {
			name, body, wantField string
		}{
			{"missing required field", `{"amount":1,"category":"travel"}`, "title"},
			{"invalid select option",
				fmt.Sprintf(`{"title":"x","amount":1,"category":"not-an-option","owner":"%s"}`, d.userA),
				"category"},
			{"over-length text",
				fmt.Sprintf(`{"title":"%s","amount":1,"category":"travel","owner":"%s"}`,
					strings.Repeat("x", 150), d.userA),
				"title"},
			{"below minimum",
				fmt.Sprintf(`{"title":"x","amount":-5,"category":"travel","owner":"%s"}`, d.userA),
				"amount"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := d.countRows(t, d.tenantA)
				status, body := d.req(t, http.MethodPost, d.api, d.tokenA, tc.body)
				assert.Equal(t, http.StatusUnprocessableEntity, status,
					"invalid input must be refused with a field-level error: %s", body)
				assert.Contains(t, body, tc.wantField, "the error must name the offending field")
				assert.NotContains(t, body, "internal_error",
					"a client's invalid value must never surface as a server failure")
				assert.Equal(t, before, d.countRows(t, d.tenantA), "no row may be written")
			})
		}

		t.Run("the generated form states the same rules client-side", func(t *testing.T) {
			status, form := d.req(t, http.MethodGet, d.ui+"/create", d.tokenA, "")
			require.Equal(t, http.StatusOK, status, form)
			ctl := findControl(t, form, "title")
			require.NotNil(t, ctl)
			required, _ := ctl["required"].(bool)
			assert.True(t, required, "a Required field must be marked required in the form")
			assert.Contains(t, form, "maxLength",
				"MaxLen must be projected as a client-side hint — the server still decides")
		})
	})

	// ── 9. ReadOnly ──────────────────────────────────────────────────────────
	t.Run("09_readonly_field_cannot_be_written", func(t *testing.T) {
		status, body := d.req(t, http.MethodPatch, d.api+"/"+created.String(), d.tokenA,
			`{"server_state":"client-set-this"}`)
		assert.Equal(t, http.StatusUnprocessableEntity, status, body)
		assert.Contains(t, body, "server_state")

		got, ok := d.col(t, "server_state", created)
		require.True(t, ok)
		assert.Nil(t, got, "the ReadOnly column must be untouched")

		// And the generated form does not offer it as editable.
		status, form := d.req(t, http.MethodGet, d.ui+"/create", d.tokenA, "")
		require.Equal(t, http.StatusOK, status, form)
		if ctl := findControl(t, form, "server_state"); ctl != nil {
			disabled, _ := ctl["disabled"].(bool)
			assert.True(t, disabled,
				"a ReadOnly field offered in a form must be disabled; the API answers 422")
		}
	})

	// ── 10. Immutable ────────────────────────────────────────────────────────
	t.Run("10_immutable_field_is_frozen_after_creation", func(t *testing.T) {
		status, body := d.req(t, http.MethodPatch, d.api+"/"+created.String(), d.tokenA,
			`{"external_ref":"EXT-CHANGED"}`)
		assert.Equal(t, http.StatusUnprocessableEntity, status, body)
		assert.Contains(t, body, "external_ref")

		got, ok := d.col(t, "external_ref", created)
		require.True(t, ok)
		assert.Equal(t, "EXT-1", got, "the Immutable value set at creation must survive")
	})

	// ── 11. Sensitive ────────────────────────────────────────────────────────
	t.Run("11_sensitive_field_never_leaves_the_server", func(t *testing.T) {
		// It is genuinely stored (step 02 wrote SECRETNEEDLE through the API).
		stored, ok := d.col(t, "secret_token", created)
		require.True(t, ok)
		require.Equal(t, "SECRETNEEDLE", stored, "the value must really be in the row")

		for _, path := range []string{
			d.api,                          // list
			d.api + "/" + created.String(), // detail
			d.api + "?q=Alpha",             // search
			d.ui,                           // generated list schema
			d.ui + "/create",               // generated create form
			d.ui + "/" + created.String(),  // generated detail schema
		} {
			status, body := d.req(t, http.MethodGet, path, d.tokenA, "")
			require.Equal(t, http.StatusOK, status, "%s: %s", path, body)
			assert.NotContains(t, body, "SECRETNEEDLE", "%s leaked a Sensitive value", path)
			assert.NotContains(t, body, "secret_token", "%s advertised a Sensitive field", path)
		}
	})

	// ── 12. Hidden ───────────────────────────────────────────────────────────
	t.Run("12_hidden_is_presentation_only_and_documented_as_such", func(t *testing.T) {
		// Hidden is NOT a security control (def/field.go says so explicitly).
		// Both halves of that deliberate asymmetry are pinned here, so neither
		// can drift into a false security claim or a surprise leak.
		status, body := d.req(t, http.MethodPatch, d.api+"/"+created.String(), d.tokenA,
			`{"internal_note":"STILL-IN-API"}`)
		require.Equal(t, http.StatusOK, status, body)

		status, form := d.req(t, http.MethodGet, d.ui+"/create", d.tokenA, "")
		require.Equal(t, http.StatusOK, status, form)
		assert.Nil(t, findControl(t, form, "internal_note"),
			"Hidden means omitted from generated UI")

		status, api := d.req(t, http.MethodGet, d.api+"/"+created.String(), d.tokenA, "")
		require.Equal(t, http.StatusOK, status, api)
		assert.Contains(t, api, "STILL-IN-API",
			"Hidden is a presentation hint, not read protection — the API still returns it")
	})

	// ── 13. Cross-tenant access with a real authenticated session ────────────
	t.Run("13_cross_tenant_access_is_refused_everywhere", func(t *testing.T) {
		b := d.tenantB.String()

		t.Run("entity API", func(t *testing.T) {
			status, body := d.reqTenant(t, http.MethodGet, d.api, d.tokenA, b, "")
			assert.Equal(t, http.StatusForbidden, status, body)
			assert.NotContains(t, body, d.secretB)
		})
		t.Run("generated screens", func(t *testing.T) {
			status, body := d.reqTenant(t, http.MethodGet, d.ui, d.tokenA, b, "")
			assert.Equal(t, http.StatusForbidden, status,
				"an SDUI request for another tenant leaks that tenant's field structure: %s", body)
		})
		t.Run("link picker search", func(t *testing.T) {
			status, body := d.reqTenant(t, http.MethodGet, d.userAPI+"?q=Bob", d.tokenA, b, "")
			assert.Equal(t, http.StatusForbidden, status, body)
			assert.NotContains(t, body, "Bob OtherTenant")
		})
		t.Run("own-tenant reads exclude the other tenant's row", func(t *testing.T) {
			status, body := d.req(t, http.MethodGet, d.api, d.tokenA, "")
			require.Equal(t, http.StatusOK, status, body)
			assert.NotContains(t, body, d.secretB)

			status, body = d.req(t, http.MethodGet, d.api+"/"+d.recordB.String(), d.tokenA, "")
			assert.NotEqual(t, http.StatusOK, status, body)
			assert.NotContains(t, body, d.secretB)
		})
		t.Run("the other tenant's row is untouched", func(t *testing.T) {
			testdb.ResetRole(t, d.pool)
			var title string
			require.NoError(t, d.pool.QueryRow(context.Background(),
				`SELECT title FROM business_sduicheck WHERE id = $1`, d.recordB).Scan(&title))
			require.NoError(t, testdb.TryActivateTenant(d.pool, d.tenantA))
			assert.Equal(t, d.secretB, title)
		})
	})

	// ── 14. Unauthorized users ───────────────────────────────────────────────
	t.Run("14_an_unauthorized_viewer_reaches_nothing", func(t *testing.T) {
		// Authenticated, correct tenant, no grant on this entity.
		for _, tc := range []struct{ method, path, body string }{
			{http.MethodGet, d.api, ""},
			{http.MethodGet, d.api + "/" + created.String(), ""},
			{http.MethodGet, d.api + "?q=Alpha", ""},
			{http.MethodPost, d.api, `{"title":"nope","amount":1,"category":"travel"}`},
			{http.MethodPatch, d.api + "/" + created.String(), `{"title":"nope"}`},
			{http.MethodDelete, d.api + "/" + created.String(), ""},
		} {
			status, body := d.req(t, tc.method, tc.path, d.tokenNP, tc.body)
			assert.Equal(t, http.StatusForbidden, status,
				"%s %s must be refused for a viewer with no grant: %s", tc.method, tc.path, body)
			assert.NotContains(t, body, "Alpha Unique Marker")
		}

		// The record survives every refused mutation.
		got, ok := d.col(t, "title", created)
		require.True(t, ok, "the record must still exist")
		assert.Equal(t, "Alpha Unique Marker (revised)", got)

		// Unauthenticated reaches nothing either, on the UI and the API alike.
		for _, path := range []string{d.api, d.ui, d.ui + "/create", d.userAPI + "?q=Alice"} {
			status, body := d.req(t, http.MethodGet, path, "", "")
			assert.Equal(t, http.StatusUnauthorized, status, "%s: %s", path, body)
		}
	})

	// ── 15. Successful writes produce audit records ──────────────────────────
	t.Run("15_writes_are_audited", func(t *testing.T) {
		assert.Equal(t, 1, d.auditRows(t, created, "create"),
			"the create must be recorded exactly once")
		assert.GreaterOrEqual(t, d.auditRows(t, created, "update"), 1,
			"every successful update must be recorded")

		// And the history endpoint the generated detail view links to agrees.
		status, body := d.req(t, http.MethodGet, d.api+"/"+created.String()+"/history", d.tokenA, "")
		require.Equal(t, http.StatusOK, status, body)
		var env struct {
			Data []map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &env))
		require.GreaterOrEqual(t, len(env.Data), 2, "create and update must both appear: %s", body)
		actions := make([]string, 0, len(env.Data))
		for _, e := range env.Data {
			actions = append(actions, fmt.Sprint(e["action"]))
		}
		assert.Contains(t, actions, "create")
		assert.Contains(t, actions, "update")

		// The audit trail must not become a second leak path for Sensitive data.
		assert.NotContains(t, body, "SECRETNEEDLE",
			"the audit sanitizer must redact Sensitive values from history responses")
	})
}

// countRows counts this tenant's rows as the table owner.
func (d *sduiAcceptance) countRows(t *testing.T, tenantID uuid.UUID) int {
	t.Helper()
	testdb.ResetRole(t, d.pool)
	defer func() { _ = testdb.TryActivateTenant(d.pool, d.tenantA) }()
	var n int
	require.NoError(t, d.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM business_sduicheck WHERE tenant_id = $1`, tenantID).Scan(&n))
	return n
}

// stripMethodPrefix removes an AMIS "METHOD:" prefix from a declared API
// string ("DELETE:/api/v1/..." → "/api/v1/..."), leaving a bare path
// unchanged. AMIS accepts either form and the renderer emits both.
func stripMethodPrefix(u string) string {
	if i := strings.Index(u, ":"); i > 0 && !strings.HasPrefix(u, "/") {
		return u[i+1:]
	}
	return u
}

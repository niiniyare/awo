package router_test

// SDUI ↔ API integration tests.
//
// The SDUI suites under sdui/* test schema generation in isolation: given a
// generator.EntitySchema, assert the widget tree and the rendered AMIS JSON.
// That proves the generator, not the system. It cannot catch the two things
// that actually matter for "can a developer build an application with this":
//
//  1. Do the generated screens point at the REAL API, or at some parallel
//     data path that bypasses authentication, tenant identity, RBAC and
//     field permissions?
//  2. Does what the generated screen declares agree with what the API
//     actually returns?
//
// These tests answer both by driving the real router — SDUI engine mounted by
// router.Register, behind the production middleware chain — against real
// PostgreSQL, and then **following the generated schema's own data URL through
// the real API**. The schema is not trusted as documentation; it is executed.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/def"
	sdui_amis "awo.so/awo/sdui/amis"
	sdui_cache "awo.so/awo/sdui/cache"
	sdui_engine "awo.so/awo/sdui/engine"
	sdui_generator "awo.so/awo/sdui/generator"
	sdui_layout "awo.so/awo/sdui/layout"
	sdui_renderer "awo.so/awo/sdui/renderer"
	sdui_validation "awo.so/awo/sdui/validation"
)

// newSDUIEngine builds the same engine the serving entrypoints build, minus
// the Redis cache (nil disables caching, which keeps these tests deterministic
// and makes every assertion reflect a fresh generation).
func newSDUIEngine(t *testing.T) *sdui_engine.Engine {
	t.Helper()
	return sdui_engine.New(sdui_engine.Options{
		Generator: sdui_generator.New(),
		Validator: sdui_validation.New(),
		Layout:    sdui_layout.New(),
		Renderers: map[string]sdui_renderer.Renderer{
			sdui_amis.RendererID: sdui_amis.New(),
		},
		DefaultRendererID: sdui_amis.RendererID,
		Cache:             (*sdui_cache.Cache)(nil),
	})
}

// uiPath builds the SDUI endpoint path for a view of the harness entity.
func (h *identityHarness) uiPath(suffix string) string {
	// h.basePath is "/api/v1/{module}/{resource}"; SDUI mirrors it under /ui.
	return strings.Replace(h.basePath, "/api/v1/", "/api/v1/ui/", 1) + suffix
}

// walkJSON visits every map in a decoded JSON tree. Returning false stops the
// walk. Used to search generated AMIS schemas without assuming their shape,
// which is a renderer implementation detail these tests must not depend on.
func walkJSON(v any, fn func(m map[string]any) bool) bool {
	switch t := v.(type) {
	case map[string]any:
		if !fn(t) {
			return false
		}
		for _, child := range t {
			if !walkJSON(child, fn) {
				return false
			}
		}
	case []any:
		for _, child := range t {
			if !walkJSON(child, fn) {
				return false
			}
		}
	}
	return true
}

// findControl locates the generated control for a field by its "name".
func findControl(t *testing.T, body string, field string) map[string]any {
	t.Helper()
	var root any
	require.NoError(t, json.Unmarshal([]byte(body), &root), "generated schema must be valid JSON")

	var found map[string]any
	walkJSON(root, func(m map[string]any) bool {
		if name, ok := m["name"].(string); ok && name == field {
			if _, isControl := m["type"]; isControl && found == nil {
				found = m
				return false
			}
		}
		return true
	})
	return found
}

// collectAPIURLs gathers every URL-ish string the generated schema would make
// the browser call. AMIS carries these under "api", "initApi" and "source",
// either as a bare string or as an object with a "url".
func collectAPIURLs(t *testing.T, body string) []string {
	t.Helper()
	var root any
	require.NoError(t, json.Unmarshal([]byte(body), &root))

	var urls []string
	add := func(v any) {
		switch x := v.(type) {
		case string:
			urls = append(urls, x)
		case map[string]any:
			if u, ok := x["url"].(string); ok {
				urls = append(urls, u)
			}
		}
	}
	walkJSON(root, func(m map[string]any) bool {
		for _, key := range []string{"api", "initApi", "source", "saveApi", "deleteApi", "quickSaveApi"} {
			if v, ok := m[key]; ok {
				add(v)
			}
		}
		return true
	})
	return urls
}

// ── security integration: SDUI inherits the whole chain ──────────────────────

// The SDUI endpoints sit inside the same /api/v1 group as the entity API, so
// they must inherit authentication, tenant resolution and tenant-identity
// reconciliation. A UI endpoint that leaks a schema for another tenant leaks
// that tenant's field structure and action set.
func TestSDUI_PG_EndpointsInheritTheSecurityChain(t *testing.T) {
	h := setupIdentityHarnessFor(t, tenantCheckDef(), tenantCheckDDL, tenantIdentityEntity, withSDUI(t))

	t.Run("unauthenticated is refused", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, h.uiPath(""), "", h.tenantA.String(), "")
		assert.Equal(t, http.StatusUnauthorized, status, body)
	})

	t.Run("cross-tenant header is refused", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, h.uiPath(""), h.tokenA, h.tenantB.String(), "")
		assert.Equal(t, http.StatusForbidden, status,
			"an SDUI request for another tenant must be refused by RequireTenantMatch: %s", body)
	})

	t.Run("own tenant succeeds", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, h.uiPath(""), h.tokenA, h.tenantA.String(), "")
		require.Equal(t, http.StatusOK, status, body)
		assert.NotEmpty(t, body)
	})
}

// The central claim of the SDUI architecture: generated screens are schemas,
// and all data flows through the real API. If a generated URL pointed anywhere
// else, every server-side protection would be bypassable by using the UI.
func TestSDUI_PG_GeneratedScreensUseOnlyTheRealAPI(t *testing.T) {
	h := setupIdentityHarnessFor(t, tenantCheckDef(), tenantCheckDDL, tenantIdentityEntity, withSDUI(t))

	for _, view := range []struct{ name, suffix string }{
		{"list", ""},
		{"create", "/create"},
		{"detail", "/" + h.recordA.String()},
		{"edit", "/" + h.recordA.String() + "/edit"},
	} {
		t.Run(view.name, func(t *testing.T) {
			status, body := h.do(t, http.MethodGet, h.uiPath(view.suffix), h.tokenA, h.tenantA.String(), "")
			require.Equal(t, http.StatusOK, status, body)

			urls := collectAPIURLs(t, body)
			require.NotEmpty(t, urls, "a %s screen with no data endpoint cannot work", view.name)

			for _, u := range urls {
				// Strip any AMIS method prefix ("GET:", "POST:").
				path := u
				if i := strings.Index(path, ":"); i > 0 && !strings.HasPrefix(path, "/") {
					path = path[i+1:]
				}
				assert.True(t, strings.HasPrefix(path, "/api/v1/"),
					"generated %s screen calls %q, which is outside the real API — "+
						"every data path must go through /api/v1 so it inherits "+
						"authentication, tenant identity, RBAC and field permissions",
					view.name, u)
				assert.NotContains(t, path, "/api/v1/ui/",
					"a data endpoint must not point back at the SDUI schema endpoint")
			}
		})
	}
}

// ── field permissions, as the UI sees them ───────────────────────────────────

// Sprint 1 made Sensitive fields unreachable through the API. The generated UI
// must agree: it must not advertise a field the API will never return.
func TestSDUI_PG_FieldPermissionsAreReflectedInGeneratedScreens(t *testing.T) {
	h := setupIdentityHarnessFor(t, fieldPermsDef(), fieldPermsDDL, "business_fieldperm", withSDUI(t))
	a := h.tenantA.String()

	t.Run("sensitive field is absent from the create form", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, h.uiPath("/create"), h.tokenA, a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.NotContains(t, body, "secret_token",
			"a Sensitive field must not appear in a generated form — the API strips it, "+
				"so a control for it could only ever submit or display nothing")
		assert.Nil(t, findControl(t, body, "secret_token"))
	})

	t.Run("sensitive field is absent from the list", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, h.uiPath(""), h.tokenA, a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.NotContains(t, body, "secret_token")
	})

	t.Run("read-only field is rendered non-editable", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, h.uiPath("/create"), h.tokenA, a, "")
		require.Equal(t, http.StatusOK, status, body)

		ctl := findControl(t, body, "server_state")
		if ctl == nil {
			// Excluding it from the form entirely is also correct — the field is
			// server-managed and the API rejects client writes to it.
			return
		}
		disabled, _ := ctl["disabled"].(bool)
		assert.True(t, disabled,
			"a ReadOnly field offered in a form must be disabled; the API rejects "+
				"writes to it with 422, so an editable control can only produce errors")
	})

	t.Run("hidden field is absent from generated screens but still API-visible", func(t *testing.T) {
		// Hidden is presentation-only by design: SDUI omits it, the API returns
		// it. This pins both halves of that deliberate asymmetry.
		status, uiBody := h.do(t, http.MethodGet, h.uiPath("/create"), h.tokenA, a, "")
		require.Equal(t, http.StatusOK, status, uiBody)
		assert.Nil(t, findControl(t, uiBody, "internal_note"),
			"Hidden means omitted from generated UI")

		id := h.createFieldPerm(t, `{"label":"x","internal_note":"STILL-IN-API"}`)
		status, apiBody := h.do(t, http.MethodGet, h.basePath+"/"+id.String(), h.tokenA, a, "")
		require.Equal(t, http.StatusOK, status, apiBody)
		assert.Contains(t, apiBody, "STILL-IN-API",
			"Hidden is NOT a security control — the API still returns it (def/field.go)")
	})

	t.Run("required field is marked required", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, h.uiPath("/create"), h.tokenA, a, "")
		require.Equal(t, http.StatusOK, status, body)
		ctl := findControl(t, body, "label")
		require.NotNil(t, ctl, "the required 'label' field must be in the create form")
		required, _ := ctl["required"].(bool)
		assert.True(t, required, "a Required field must be marked required in the generated form")
	})
}

// ── the generated schema, executed ───────────────────────────────────────────

// This is the test the sprint asks for: do not trust the generated schema as
// documentation — take its own data URL and call it through the real API.
func TestSDUI_PG_GeneratedListEndpointExecutedThroughTheRealAPI(t *testing.T) {
	h := setupIdentityHarnessFor(t, fieldPermsDef(), fieldPermsDDL, "business_fieldperm", withSDUI(t))
	a := h.tenantA.String()

	// Seed one row per tenant, with a Sensitive value in tenant A's.
	idA := h.createFieldPerm(t, `{"label":"TENANT-A-VISIBLE","secret_token":"MUST-NOT-LEAK"}`)
	require.NotEmpty(t, idA)

	status, listSchema := h.do(t, http.MethodGet, h.uiPath(""), h.tokenA, a, "")
	require.Equal(t, http.StatusOK, status, listSchema)

	// Pick the data endpoint the generated list would actually call.
	var dataPath string
	for _, u := range collectAPIURLs(t, listSchema) {
		p := u
		if i := strings.Index(p, ":"); i > 0 && !strings.HasPrefix(p, "/") {
			p = p[i+1:]
		}
		if strings.HasPrefix(p, h.basePath) {
			dataPath = p
			break
		}
	}
	require.NotEmpty(t, dataPath,
		"the generated list schema declares no endpoint under %s — the screen could not load data", h.basePath)

	// Strip AMIS template variables; they are substituted by the browser.
	if i := strings.Index(dataPath, "?"); i >= 0 {
		dataPath = dataPath[:i]
	}

	t.Run("returns the caller's own tenant data", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, dataPath, h.tokenA, a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, "TENANT-A-VISIBLE",
			"the endpoint the generated UI calls must actually return the tenant's records")
	})

	t.Run("strips the sensitive field the schema also omitted", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, dataPath, h.tokenA, a, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.NotContains(t, body, "MUST-NOT-LEAK",
			"schema and API must agree: the field is in neither")
		assert.NotContains(t, body, "secret_token")
	})

	t.Run("refuses the same endpoint for another tenant", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, dataPath, h.tokenA, h.tenantB.String(), "")
		assert.Equal(t, http.StatusForbidden, status,
			"the generated UI's own data endpoint must be tenant-identity enforced: %s", body)
		assert.NotContains(t, body, "TENANT-A-VISIBLE")
	})

	t.Run("refuses the same endpoint unauthenticated", func(t *testing.T) {
		status, body := h.do(t, http.MethodGet, dataPath, "", a, "")
		assert.Equal(t, http.StatusUnauthorized, status, body)
		assert.NotContains(t, body, "TENANT-A-VISIBLE")
	})
}

// ── link fields, end to end ──────────────────────────────────────────────────

// A Link field's picker must search the real, tenant-scoped API — not a
// client-side text box, and not an endpoint outside the secured group.
func TestSDUI_PG_LinkFieldPickerSearchesTheRealTenantScopedAPI(t *testing.T) {
	h := setupIdentityHarnessFor(t, linkFieldDef(), linkFieldDDL, "business_linkcheck", withSDUI(t))
	a := h.tenantA.String()

	status, body := h.do(t, http.MethodGet, h.uiPath("/create"), h.tokenA, a, "")
	require.Equal(t, http.StatusOK, status, body)

	ctl := findControl(t, body, "owner")
	require.NotNil(t, ctl, "the Link field 'owner' must appear in the create form")

	// It must be a selector, not a text input.
	ctlType, _ := ctl["type"].(string)
	assert.NotEqual(t, "input-text", ctlType,
		"a Link field rendered as a text input would accept arbitrary identifiers")
	assert.Equal(t, "select", ctlType, "a Link field should render as a searchable select")
	searchable, _ := ctl["searchable"].(bool)
	assert.True(t, searchable, "a Link picker must support searching related records")

	// Its option source must be the real API.
	src := ctl["source"]
	require.NotNil(t, src, "the Link picker has no option source — nothing to select")
	var srcURL string
	switch x := src.(type) {
	case string:
		srcURL = x
	case map[string]any:
		srcURL, _ = x["url"].(string)
	}
	require.NotEmpty(t, srcURL)
	assert.Contains(t, srcURL, "/api/v1/",
		"the Link picker must search through the real API so results are "+
			"tenant-scoped and permission-filtered by the server, got %q", srcURL)
}

// ── link-field entity ────────────────────────────────────────────────────────

// linkFieldDef declares a FieldTypeLink pointing at platform_tenant, which the
// harness also compiles — so the compiler builds a real CompiledLookup and
// sdui/adapt wires a real DataSource, exactly as it would for any application
// entity linking to another.
func linkFieldDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:        "linkcheck",
		Module:      "business",
		Label:       "Link Check",
		LabelPlural: "Link Checks",
		Fields: []def.FieldDef{
			{Name: "label", Type: def.FieldTypeData, Label: "Label", Required: true, MaxLen: 100},
			{
				Name:       "owner",
				Type:       def.FieldTypeLink,
				Label:      "Owner",
				LinkTarget: "platform_tenant",
			},
		},
		Permissions: def.PermissionSet{
			Create: []string{"business.linkcheck.create"},
			Read:   []string{"business.linkcheck.read"},
			Write:  []string{"business.linkcheck.update"},
			Delete: []string{"business.linkcheck.delete"},
		},
	}
}

const linkFieldDDL = `
CREATE TABLE IF NOT EXISTS business_linkcheck (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid        NOT NULL REFERENCES platform_tenant(id),
    created_at    timestamptz NOT NULL DEFAULT NOW(),
    updated_at    timestamptz NOT NULL DEFAULT NOW(),
    label         varchar(100) NOT NULL,
    owner         uuid        REFERENCES platform_tenant(id),
    custom_fields jsonb       NOT NULL DEFAULT '{}',
    row_version bigint NOT NULL DEFAULT 1
);
ALTER TABLE business_linkcheck ENABLE ROW LEVEL SECURITY;
ALTER TABLE business_linkcheck FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON business_linkcheck
    USING (tenant_id = current_tenant_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON business_linkcheck TO awo_app;
`

package router_test

// Tests for the router's security contract (TECHNICAL_DEBT.md P1-2:
// "Silent RBAC-off footgun in the reusable router API").
//
// Before this contract existed, every security component was optional and
// each nil field silently removed a protection: a nil Authz switched all six
// generated CRUD routes per entity to a variant with no permission check at
// all, and a nil IAM dropped authentication entirely. A framework consumer
// who forgot one field shipped an open API with no startup error, no log line
// and no behavioural hint — the defect was only observable in production.
//
// These tests assert the inverse: incomplete security configuration is a
// hard, descriptive error, and running without protection is possible only by
// saying so explicitly.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/api/router"
	"awo.so/awo/auth"
	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	"awo.so/awo/registry"
)

func TestRegisterOptions_Validate_RejectsMissingSecurityComponents(t *testing.T) {
	// The field values themselves are irrelevant to Validate — only nil-ness
	// is. A completely empty options struct is the realistic accident: a
	// consumer wires Pool and schema, forgets the rest, and used to get a
	// fully open API.
	err := router.RegisterOptions{}.Validate()
	require.Error(t, err, "an options struct with no security components must be refused")

	for _, want := range []string{"IAM", "Tenants", "Authz"} {
		assert.Contains(t, err.Error(), want,
			"the error must name every missing component so one pass fixes the configuration")
	}
	assert.Contains(t, err.Error(), "InsecureDisableSecurity",
		"the error must tell the consumer how to opt in deliberately if that is what they meant")
	assert.Contains(t, strings.ToLower(err.Error()), "unprotected",
		"the error must say plainly what the consequence would have been")
}

// The single-omission case is the dangerous one: two of three present looks
// configured, so nothing draws the eye to the third.
func TestRegisterOptions_Validate_RejectsEachOmissionIndividually(t *testing.T) {
	full := func() router.RegisterOptions {
		return router.RegisterOptions{
			IAM:     &stubSessions{},
			Tenants: stubTenantRepo{},
			Authz:   stubEvaluator{},
		}
	}

	t.Run("missing Authz only", func(t *testing.T) {
		o := full()
		o.Authz = nil
		err := o.Validate()
		require.Error(t, err, "a nil Authz must not silently register permission-free routes")
		assert.Contains(t, err.Error(), "Authz")
		assert.NotContains(t, err.Error(), "IAM (")
	})

	t.Run("missing IAM only", func(t *testing.T) {
		o := full()
		o.IAM = nil
		err := o.Validate()
		require.Error(t, err, "a nil IAM must not silently drop authentication")
		assert.Contains(t, err.Error(), "IAM")
	})

	t.Run("missing Tenants only", func(t *testing.T) {
		o := full()
		o.Tenants = nil
		err := o.Validate()
		require.Error(t, err, "a nil Tenants must not silently drop tenant resolution")
		assert.Contains(t, err.Error(), "Tenants")
	})

	t.Run("all three present", func(t *testing.T) {
		assert.NoError(t, full().Validate(),
			"a fully configured options struct must be accepted")
	})
}

// Authentication and authorization are distinct: supplying one must not
// satisfy the requirement for the other.
func TestRegisterOptions_Validate_DoesNotConfuseAuthenticationWithAuthorization(t *testing.T) {
	authenticatedOnly := router.RegisterOptions{
		IAM:     &stubSessions{},
		Tenants: stubTenantRepo{},
		// Authz omitted: requests would be authenticated but unauthorized —
		// every authenticated caller could perform every operation.
	}
	err := authenticatedOnly.Validate()
	require.Error(t, err, "authentication alone must not satisfy the contract")
	assert.Contains(t, err.Error(), "Authz")
}

// The escape hatch works, and only when stated.
func TestRegisterOptions_Validate_InsecureOptInIsHonouredButMustBeExplicit(t *testing.T) {
	sandbox := router.RegisterOptions{InsecureDisableSecurity: true}
	assert.NoError(t, sandbox.Validate(),
		"an explicitly-declared insecure sandbox is a supported configuration")

	// The same struct without the declaration is refused — proving the opt-in
	// is what permits it, not the absence of the components.
	implicit := router.RegisterOptions{}
	assert.Error(t, implicit.Validate())
}

// Register itself must enforce Validate, not merely expose it: a consumer who
// never calls Validate must still be protected.
func TestRegister_ReturnsErrorAndMountsNothingOnInvalidOptions(t *testing.T) {
	app, schema := minimalAppAndSchema(t)

	err := router.Register(app, schema, router.RegisterOptions{})
	require.Error(t, err, "Register must enforce its own contract")

	// Nothing was mounted: a request to what would have been an entity route
	// gets Fiber's 404, not a handler response.
	status, body := requestStatus(t, app, "/api/v1/business/tenantchecks")
	assert.Equal(t, 404, status,
		"no entity route may be reachable after a refused Register: %s", body)
}

// ── minimal stubs ────────────────────────────────────────────────────────────
//
// Validate inspects only nil-ness, and no test here invokes these, so both
// doubles embed the real interface rather than reimplementing it. That keeps
// the test honest about what it depends on: if either interface gains a
// method, this file keeps compiling, because the dependency is the *type*,
// not the behaviour.

type stubEvaluator struct{ auth.PolicyEvaluator }

type stubTenantRepo struct {
	driver.EntityRepository[*def.EntityRecord]
}

// minimalAppAndSchema builds a real Fiber app and a real compiled schema so
// Register is exercised against genuine inputs, with no database needed.
func minimalAppAndSchema(t *testing.T) (*fiber.App, *compiler.CompiledSchema) {
	t.Helper()
	reg, err := registry.BuildFrom([]def.EntityDefinition{tenantCheckDef()})
	require.NoError(t, err)
	schema, err := compiler.Compile(reg)
	require.NoError(t, err)
	return fiber.New(fiber.Config{DisableStartupMessage: true}), schema
}

func requestStatus(t *testing.T, app *fiber.App, path string) (int, string) {
	t.Helper()
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil), -1)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

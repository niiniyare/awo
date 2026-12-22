package orderdemo_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"awo.so/awo/examples/orderdemo"
	"awo.so/awo/platform/operation"
)

// stubStock satisfies [orderdemo.StockLedger] without reserving anything.
// These are unit tests of steps in isolation; the reserve path against real
// storage is covered by the PostgreSQL integration test.
type stubStock struct{}

func (stubStock) Reserve(context.Context, uuid.UUID, string, string, int64) error { return nil }
func (stubStock) Release(context.Context, uuid.UUID, string) error                { return nil }

func registryWith(t *testing.T, customers orderdemo.Customers) *operation.Registry {
	t.Helper()
	r := operation.NewRegistry()
	if err := orderdemo.Register(r, orderdemo.Deps{
		Customers: customers,
		Stock:     stubStock{},
	}); err != nil {
		t.Fatalf("orderdemo.Register: %v", err)
	}
	if err := r.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return r
}

func TestRegister_ProducesAValidRegistry(t *testing.T) {
	// Sealing runs every startup check: duplicate ids, unknown dependencies,
	// cycles, reserve steps without compensators, controls that continue on
	// error, missing timeouts, fact namespaces.
	registryWith(t, orderdemo.MapCustomers{})
}

func TestRegister_RequiresItsCollaborators(t *testing.T) {
	if err := orderdemo.Register(operation.NewRegistry(), orderdemo.Deps{Stock: stubStock{}}); err == nil {
		t.Error("Register accepted a nil Customers")
	}
	if err := orderdemo.Register(operation.NewRegistry(), orderdemo.Deps{Customers: orderdemo.MapCustomers{}}); err == nil {
		t.Error("Register accepted a nil StockLedger")
	}
}

func TestPlan_WithoutInventory_HasNoReservePhase(t *testing.T) {
	r := registryWith(t, orderdemo.MapCustomers{})

	plan, err := r.Plan(orderdemo.OperationKey, operation.Config{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	want := []string{
		"demo.validate_order",
		"demo.load_customer",
		"demo.credit_limit",
		"demo.price_order",
		"demo.record_order",
		"demo.notify_customer",
	}
	if got := plan.IDs(); !slices.Equal(got, want) {
		t.Fatalf("plan without inventory:\n got %v\nwant %v", got, want)
	}
	if len(plan.InPhase(operation.PhaseReserve)) != 0 {
		t.Error("a tenant without inventory got a reserve phase")
	}
}

func TestPlan_WithInventory_AddsTheReserveStep(t *testing.T) {
	r := registryWith(t, orderdemo.MapCustomers{})

	plan, err := r.Plan(orderdemo.OperationKey, operation.Config{
		Features: map[string]bool{orderdemo.FeatureInventory: true},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	want := []string{
		"demo.validate_order",
		"demo.load_customer",
		"demo.credit_limit",
		"demo.price_order",
		"demo.reserve_stock",
		"demo.record_order",
		"demo.notify_customer",
	}
	if got := plan.IDs(); !slices.Equal(got, want) {
		t.Fatalf("plan with inventory:\n got %v\nwant %v", got, want)
	}
	// The same operation code produced both plans. That is the point of the
	// phase model: enabling a module changed the plan, not the operation.
}

// -------------------------------------------------------------------------
// The credit control, unit-tested in isolation
// -------------------------------------------------------------------------

func creditEnv(t *testing.T, orderMinor int64, availableMinor int64, mode string) operation.Env {
	t.Helper()
	customerID := uuid.New()
	in := orderdemo.Input{
		CustomerID:     customerID,
		SKU:            "WIDGET-1",
		Quantity:       1,
		UnitPriceMinor: orderMinor,
		Currency:       "KES",
	}
	out := operation.NewOutput()
	err := operation.PutFact(out, orderdemo.FactCustomer, orderdemo.Customer{
		ID:          customerID,
		Name:        "Acme",
		CreditLimit: operation.Money{Minor: availableMinor, Currency: "KES"},
		Outstanding: operation.Money{Minor: 0, Currency: "KES"},
	})
	if err != nil {
		t.Fatalf("PutFact: %v", err)
	}
	settings := map[string]string{}
	if mode != "" {
		settings[orderdemo.SettingCreditMode] = mode
	}
	return operation.NewTestEnv("demo.credit_limit", in, out, settings)
}

func creditStep(t *testing.T) operation.Step {
	t.Helper()
	r := registryWith(t, orderdemo.MapCustomers{})
	plan, err := r.Plan(orderdemo.OperationKey, operation.Config{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	for _, s := range plan.InPhase(operation.PhaseCheck) {
		if s.Spec().ID == "demo.credit_limit" {
			return s
		}
	}
	t.Fatal("demo.credit_limit is not in the plan")
	return nil
}

func TestCreditLimit_WithinLimit_Passes(t *testing.T) {
	res, err := creditStep(t).Run(t.Context(), creditEnv(t, 50_000, 75_000, ""))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Outcome != operation.OutcomeOK {
		t.Fatalf("outcome is %s, want ok", res.Outcome)
	}
}

func TestCreditLimit_HardBlockIsTheDefault(t *testing.T) {
	// No setting at all: the control must default to refusing, not to
	// letting the order through.
	res, err := creditStep(t).Run(t.Context(), creditEnv(t, 90_000, 75_000, ""))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Outcome != operation.OutcomeReject || res.Code != "CREDIT_LIMIT_EXCEEDED" {
		t.Fatalf("got %+v, want a CREDIT_LIMIT_EXCEEDED rejection", res)
	}
}

func TestCreditLimit_SoftBlockRequiresADecisionBoundToTheOrder(t *testing.T) {
	env := creditEnv(t, 90_000, 75_000, "soft_block")
	res, err := creditStep(t).Run(t.Context(), env)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Outcome != operation.OutcomeRequire {
		t.Fatalf("outcome is %s, want require", res.Outcome)
	}
	if res.Requirement.ExpiresIn <= 0 {
		t.Error("the requirement has no expiry")
	}

	// Changing the amount must change the digest, so an approval of the old
	// amount does not apply to the new one.
	bigger := creditEnv(t, 95_000, 75_000, "soft_block")
	other, err := creditStep(t).Run(t.Context(), bigger)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if other.Requirement.Digest == res.Requirement.Digest {
		t.Fatal("two different order amounts produced the same approval digest")
	}
}

func TestCreditLimit_WarnLetsTheOrderThroughWithAWarning(t *testing.T) {
	res, err := creditStep(t).Run(t.Context(), creditEnv(t, 90_000, 75_000, "warn"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Outcome != operation.OutcomeOK {
		t.Fatalf("outcome is %s, want ok", res.Outcome)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "CREDIT_LIMIT_EXCEEDED") {
		t.Fatalf("warnings are %v", res.Warnings)
	}
}

func TestCreditLimit_UnknownModeIsAMalfunction_NotAPass(t *testing.T) {
	res, err := creditStep(t).Run(t.Context(), creditEnv(t, 90_000, 75_000, "lenient"))
	if err == nil {
		t.Fatalf("an unknown control mode returned %+v and no error; a misconfigured control must fail closed", res)
	}
}

func TestCreditLimit_MissingCustomerFactIsAMalfunction(t *testing.T) {
	// The enrich step did not run, or produced nothing. The control must not
	// treat an absent credit position as unlimited credit.
	env := operation.NewTestEnv("demo.credit_limit", orderdemo.Input{
		CustomerID: uuid.New(), SKU: "X", Quantity: 1, UnitPriceMinor: 1, Currency: "KES",
	}, nil, nil)

	if _, err := creditStep(t).Run(t.Context(), env); err == nil {
		t.Fatal("the control passed with no customer fact present")
	}
}

func TestCustomer_AvailableRefusesMismatchedCurrencies(t *testing.T) {
	c := orderdemo.Customer{
		CreditLimit: operation.Money{Minor: 100, Currency: "KES"},
		Outstanding: operation.Money{Minor: 10, Currency: "USD"},
	}
	if _, err := c.Available(); err == nil {
		t.Fatal("a credit limit in one currency and an outstanding balance in another were silently subtracted")
	}
}

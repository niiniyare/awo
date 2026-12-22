package orderdemo

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"awo.so/awo/platform/operation"
	"awo.so/awo/tx"
)

// Register declares the operation and every step of this module on r.
//
// A module registers only its own steps and its own operation. It never edits
// another module's code to extend an operation, and it anchors ordering to
// declared dependencies — never to "before step X" hooks, which fail silently
// when X is renamed, disabled, or absent from an operation.
func Register(r *operation.Registry, deps Deps) error {
	if deps.Customers == nil {
		return fmt.Errorf("orderdemo: Customers is required")
	}
	if deps.Stock == nil {
		return fmt.Errorf("orderdemo: StockLedger is required")
	}

	if err := r.RegisterOperation(operation.Definition{
		Key:                   OperationKey,
		SubjectType:           SubjectType,
		ChangesSystemOfRecord: true,
		Description:           "Place a demo sales order.",
	}); err != nil {
		return err
	}

	steps := []operation.Step{
		validateOrder{},
		loadCustomer{customers: deps.Customers},
		creditLimit{},
		priceOrder{},
		reserveStock{stock: deps.Stock},
		recordOrder{},
		notifyCustomer{},
	}
	for _, s := range steps {
		if err := r.RegisterStep(s); err != nil {
			return err
		}
	}
	return nil
}

// Deps are the collaborators the module's steps need.
type Deps struct {
	Customers Customers
	Stock     StockLedger
}

// -------------------------------------------------------------------------
// validate
// -------------------------------------------------------------------------

type validateOrder struct{}

func (validateOrder) Spec() operation.Spec {
	return operation.Spec{
		ID:         "demo.validate_order",
		Version:    1,
		Operations: []operation.OperationKey{OperationKey},
		Phase:      operation.PhaseValidate,
		Timeout:    2 * time.Second,
	}
}

func (validateOrder) Run(_ context.Context, env operation.Env) (operation.Result, error) {
	in, err := operation.DecodeInput[Input](env)
	if err != nil {
		return operation.Result{}, err
	}
	switch {
	case in.CustomerID == uuid.Nil:
		return operation.Reject("CUSTOMER_REQUIRED", "An order must name a customer."), nil
	case strings.TrimSpace(in.SKU) == "":
		return operation.Reject("SKU_REQUIRED", "An order must name a product."), nil
	case in.Quantity <= 0:
		return operation.Reject("QUANTITY_INVALID", "Quantity must be greater than zero."), nil
	case in.UnitPriceMinor < 0:
		return operation.Reject("PRICE_INVALID", "Unit price must not be negative."), nil
	case len(in.Currency) != 3:
		return operation.Reject("CURRENCY_INVALID", "Currency must be a three-letter ISO 4217 code."), nil
	}
	return operation.OK(), nil
}

// -------------------------------------------------------------------------
// enrich
// -------------------------------------------------------------------------

type loadCustomer struct{ customers Customers }

func (loadCustomer) Spec() operation.Spec {
	return operation.Spec{
		ID:         "demo.load_customer",
		Version:    1,
		Operations: []operation.OperationKey{OperationKey},
		Phase:      operation.PhaseEnrich,
		Needs:      []string{"demo.validate_order"},
		Timeout:    5 * time.Second,
		Produces: []operation.FactSpec{
			{Name: string(FactCustomer), Kind: operation.KindObject},
		},
	}
}

func (s loadCustomer) Run(ctx context.Context, env operation.Env) (operation.Result, error) {
	in, err := operation.DecodeInput[Input](env)
	if err != nil {
		return operation.Result{}, err
	}
	// The tenant comes from the execution context, which the executor took
	// from authentication — never from the input payload.
	cust, err := s.customers.Load(ctx, env.TenantID, in.CustomerID)
	if err != nil {
		return operation.Result{}, fmt.Errorf("load customer %s: %w", in.CustomerID, err)
	}

	out := operation.NewOutput()
	if err := operation.PutFact(out, FactCustomer, cust); err != nil {
		return operation.Result{}, err
	}
	return operation.OKWith(out), nil
}

// -------------------------------------------------------------------------
// check (control)
// -------------------------------------------------------------------------

type creditLimit struct{}

func (creditLimit) Spec() operation.Spec {
	return operation.Spec{
		ID:         "demo.credit_limit",
		Version:    1,
		Operations: []operation.OperationKey{OperationKey},
		Phase:      operation.PhaseCheck,
		Needs:      []string{"demo.load_customer"},
		Control:    true,
		// OnError is deliberately left at its zero value, Abort. A control
		// that continues on error is refused at registration anyway (I5).
		Timeout: 3 * time.Second,
	}
}

func (creditLimit) Run(_ context.Context, env operation.Env) (operation.Result, error) {
	in, err := operation.DecodeInput[Input](env)
	if err != nil {
		return operation.Result{}, err
	}
	cust, err := operation.GetFact(env.Facts, FactCustomer)
	if err != nil {
		// Fails closed: a control that cannot read its input has not passed.
		return operation.Result{}, err
	}
	available, err := cust.Available()
	if err != nil {
		return operation.Result{}, err
	}
	total := in.Quantity * in.UnitPriceMinor
	if available.Currency != in.Currency {
		return operation.Result{}, fmt.Errorf(
			"credit currency %s does not match order currency %s", available.Currency, in.Currency,
		)
	}
	if total <= available.Minor {
		return operation.OK(), nil
	}

	switch mode := env.Setting(SettingCreditMode, "hard_block"); mode {
	case "warn":
		return operation.Warn("CREDIT_LIMIT_EXCEEDED", "Order exceeds available credit."), nil

	case "soft_block":
		digest, err := operation.Digest(struct {
			Customer uuid.UUID `json:"customer"`
			SKU      string    `json:"sku"`
			Quantity int64     `json:"quantity"`
			Total    int64     `json:"total_minor"`
			Currency string    `json:"currency"`
		}{in.CustomerID, in.SKU, in.Quantity, total, in.Currency})
		if err != nil {
			return operation.Result{}, err
		}
		return operation.Require(operation.Requirement{
			ID:        "demo.credit_override",
			Role:      "role:finance.credit_controller",
			Digest:    digest,
			ExpiresIn: 72 * time.Hour,
		}), nil

	case "hard_block":
		return operation.Reject("CREDIT_LIMIT_EXCEEDED", "Order exceeds available credit."), nil

	default:
		// An unknown mode is a misconfiguration, not a pass.
		return operation.Result{}, fmt.Errorf("unknown %s value %q", SettingCreditMode, mode)
	}
}

// -------------------------------------------------------------------------
// compute
// -------------------------------------------------------------------------

type priceOrder struct{}

func (priceOrder) Spec() operation.Spec {
	return operation.Spec{
		ID:         "demo.price_order",
		Version:    1,
		Operations: []operation.OperationKey{OperationKey},
		Phase:      operation.PhaseCompute,
		Needs:      []string{"demo.load_customer"},
		Timeout:    2 * time.Second,
		Produces: []operation.FactSpec{
			{Name: string(FactTotal), Kind: operation.KindObject},
			{Name: string(FactReference), Kind: operation.KindString},
		},
	}
}

func (priceOrder) Run(_ context.Context, env operation.Env) (operation.Result, error) {
	in, err := operation.DecodeInput[Input](env)
	if err != nil {
		return operation.Result{}, err
	}
	out := operation.NewOutput()
	if err := operation.PutFact(out, FactTotal, operation.Money{
		Minor:    in.Quantity * in.UnitPriceMinor,
		Currency: in.Currency,
	}); err != nil {
		return operation.Result{}, err
	}
	// Derived from the operation id, so it is stable across every attempt
	// and every recovery of this instance.
	ref := "SO-" + strings.ToUpper(env.OperationID.String()[:8])
	if err := operation.PutFact(out, FactReference, ref); err != nil {
		return operation.Result{}, err
	}
	return operation.OKWith(out), nil
}

// -------------------------------------------------------------------------
// reserve (compensatable)
// -------------------------------------------------------------------------

type reserveStock struct{ stock StockLedger }

func (reserveStock) Spec() operation.Spec {
	return operation.Spec{
		ID:         "demo.reserve_stock",
		Version:    1,
		Operations: []operation.OperationKey{OperationKey},
		Phase:      operation.PhaseReserve,
		Feature:    FeatureInventory,
		Needs:      []string{"demo.price_order"},
		Timeout:    10 * time.Second,
		Produces: []operation.FactSpec{
			{Name: string(FactReserved), Kind: operation.KindString},
		},
	}
}

func (s reserveStock) Run(ctx context.Context, env operation.Env) (operation.Result, error) {
	in, err := operation.DecodeInput[Input](env)
	if err != nil {
		return operation.Result{}, err
	}
	// EffectKey is stable across attempts, so a retry of a call that already
	// succeeded reserves nothing twice.
	if err := s.stock.Reserve(ctx, env.TenantID, env.EffectKey, in.SKU, in.Quantity); err != nil {
		return operation.Result{}, fmt.Errorf("reserve stock: %w", err)
	}
	out := operation.NewOutput()
	if err := operation.PutFact(out, FactReserved, env.EffectKey); err != nil {
		return operation.Result{}, err
	}
	return operation.OKWith(out), nil
}

// Compensate releases the reservation. It is keyed on the effect key and
// deletes nothing when no reservation exists, so it is safe to run against an
// attempt whose outcome was never recorded.
func (s reserveStock) Compensate(ctx context.Context, env operation.Env) error {
	return s.stock.Release(ctx, env.TenantID, env.EffectKey)
}

// -------------------------------------------------------------------------
// commit
// -------------------------------------------------------------------------

type recordOrder struct{}

func (recordOrder) Spec() operation.Spec {
	return operation.Spec{
		ID:         "demo.record_order",
		Version:    1,
		Operations: []operation.OperationKey{OperationKey},
		Phase:      operation.PhaseCommit,
		Needs:      []string{"demo.price_order"},
		Timeout:    15 * time.Second,
		Produces: []operation.FactSpec{
			{Name: string(FactOrderID), Kind: operation.KindString},
		},
	}
}

// Run writes the order through the transaction the executor opened.
//
// It uses tx.QuerierFromContext — Awo's existing transaction boundary — so
// the insert, the operation's state change and the dispatch task all land in
// one transaction. It does not open a transaction of its own.
func (recordOrder) Run(ctx context.Context, env operation.Env) (operation.Result, error) {
	if !env.InTx() {
		return operation.Result{}, fmt.Errorf("demo.record_order ran outside the commit transaction")
	}
	q, ok := tx.QuerierFromContext(ctx)
	if !ok {
		return operation.Result{}, fmt.Errorf("demo.record_order: no transacted connection in context")
	}

	in, err := operation.DecodeInput[Input](env)
	if err != nil {
		return operation.Result{}, err
	}
	total, err := operation.GetFact(env.Facts, FactTotal)
	if err != nil {
		return operation.Result{}, err
	}
	reference, err := operation.GetFact(env.Facts, FactReference)
	if err != nil {
		return operation.Result{}, err
	}

	// The subject id is assigned by the caller at submission, so the order
	// row and the operation instance agree on which record was acted upon.
	orderID := env.Subject.ID
	if _, err := q.ExecSQL(ctx, `
INSERT INTO demo_order (
    id, tenant_id, reference, customer_id, sku, quantity, total_minor, currency, operation_id
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		orderID, env.TenantID, reference, in.CustomerID, in.SKU,
		in.Quantity, total.Minor, total.Currency, env.OperationID,
	); err != nil {
		return operation.Result{}, fmt.Errorf("insert order: %w", err)
	}

	out := operation.NewOutput()
	if err := operation.PutFact(out, FactOrderID, orderID); err != nil {
		return operation.Result{}, err
	}
	return operation.OKWith(out), nil
}

// -------------------------------------------------------------------------
// dispatch
// -------------------------------------------------------------------------

type notifyCustomer struct{}

func (notifyCustomer) Spec() operation.Spec {
	return operation.Spec{
		ID:         "demo.notify_customer",
		Version:    1,
		Operations: []operation.OperationKey{OperationKey},
		Phase:      operation.PhaseDispatch,
		Timeout:    30 * time.Second,
	}
}

// Run is the handler an outbox consumer will call when it delivers this
// step's task.
//
// The executor never calls it: a dispatch step is ENQUEUED with the commit,
// not run inside it. No consumer for operation.EventOperationDispatch is
// wired yet, so in the current phase this method does not execute in
// production at all — the durable task is the deliverable.
func (notifyCustomer) Run(_ context.Context, env operation.Env) (operation.Result, error) {
	if _, err := operation.GetFact(env.Facts, FactReference); err != nil {
		return operation.Result{}, err
	}
	return operation.OK(), nil
}

package orderdemo

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"awo.so/awo/platform/operation"
)

// OperationKey is the operation this module owns.
const OperationKey = operation.OperationKey("demo.order.place")

// SubjectType is the entity name of the record the operation acts upon.
const SubjectType = "demo_order"

// FeatureInventory gates the stock reservation step. A tenant without it
// gets a plan with no reserve phase at all.
const FeatureInventory = "inventory"

// SettingCreditMode selects how the credit control behaves. Values:
// "hard_block" (default), "soft_block", "warn".
const SettingCreditMode = "demo.credit_control_mode"

// Input is the operation's request payload.
type Input struct {
	CustomerID uuid.UUID `json:"customer_id"`
	SKU        string    `json:"sku"`
	Quantity   int64     `json:"quantity"`

	// UnitPriceMinor is in the currency's minor units. Money never passes
	// through binary floating point.
	UnitPriceMinor int64  `json:"unit_price_minor"`
	Currency       string `json:"currency"`
}

// Customer is the enriched customer record, published as a fact.
type Customer struct {
	ID          uuid.UUID       `json:"id"`
	Name        string          `json:"name"`
	CreditLimit operation.Money `json:"credit_limit"`
	Outstanding operation.Money `json:"outstanding"`
}

// Available returns the remaining credit. It returns an error rather than a
// zero value when the currencies disagree: a control that silently compared
// cents to pence would be a control that passes the wrong orders.
func (c Customer) Available() (operation.Money, error) {
	if c.CreditLimit.Currency != c.Outstanding.Currency {
		return operation.Money{}, fmt.Errorf(
			"orderdemo: customer %s credit limit is %s but outstanding is %s",
			c.ID, c.CreditLimit.Currency, c.Outstanding.Currency,
		)
	}
	return operation.Money{
		Minor:    c.CreditLimit.Minor - c.Outstanding.Minor,
		Currency: c.CreditLimit.Currency,
	}, nil
}

// Facts published by this module. Declaring them as typed keys is what makes
// a producer/consumer mismatch an error naming the fact rather than a panic
// on resume.
const (
	FactCustomer  = operation.Key[Customer]("demo.load_customer.customer")
	FactTotal     = operation.Key[operation.Money]("demo.price_order.total")
	FactReference = operation.Key[string]("demo.price_order.reference")
	FactReserved  = operation.Key[string]("demo.reserve_stock.effect_key")
	FactOrderID   = operation.Key[uuid.UUID]("demo.record_order.order_id")
)

// Customers is the port the enrich step reads through. It is an interface so
// the step can be unit-tested with [MapCustomers] and run against PostgreSQL
// in an integration test, without the step itself knowing which.
type Customers interface {
	Load(ctx context.Context, tenantID, customerID uuid.UUID) (Customer, error)
}

// MapCustomers is an in-memory [Customers] for unit tests.
type MapCustomers map[uuid.UUID]Customer

// Load implements Customers.
func (m MapCustomers) Load(_ context.Context, _ uuid.UUID, id uuid.UUID) (Customer, error) {
	c, ok := m[id]
	if !ok {
		return Customer{}, fmt.Errorf("orderdemo: no customer %s", id)
	}
	return c, nil
}

// StockLedger is the port the reserve step holds stock through.
//
// Reserve and Release are keyed on the effect key, which is stable across
// attempts and recovery. Release MUST be idempotent and MUST succeed when the
// matching Reserve never happened — the executor compensates attempts whose
// outcome is unknown, not only those known to have succeeded.
type StockLedger interface {
	Reserve(ctx context.Context, tenantID uuid.UUID, effectKey, sku string, quantity int64) error
	Release(ctx context.Context, tenantID uuid.UUID, effectKey string) error
}

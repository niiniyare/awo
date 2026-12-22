// Package orderdemo is a worked example of a business module contributing
// steps to the Operation Pipeline (platform/operation).
//
// It exists to demonstrate and test the pipeline end to end without coupling
// the engine to an unfinished accounting or procurement module. Nothing here
// is production business logic; the shapes, however, are the real ones a
// finance module would use.
//
// The operation is "demo.order.place":
//
//	phase     step                    notes
//	--------  ----------------------  -----------------------------------------
//	validate  demo.validate_order     shape and invariants of the input
//	enrich    demo.load_customer      loads the customer, produces facts
//	check     demo.credit_limit       CONTROL: rejects, warns or requires a
//	                                  decision depending on tenant setting
//	compute   demo.price_order        derives the order total and reference
//	reserve   demo.reserve_stock      feature "inventory"; compensatable
//	commit    demo.record_order       writes the order in the caller's tx
//	dispatch  demo.notify_customer    enqueued to the existing outbox
//
// Two things in that table are the point of the example:
//
//   - demo.reserve_stock is behind a feature flag, so a tenant without
//     inventory gets a six-step plan and a tenant with it gets seven — from
//     the same operation code.
//   - demo.credit_limit is a control. Its mode is tenant configuration, but
//     a hard limit is a reject, so no on_error setting can weaken it, and an
//     error reading the credit position fails the operation closed.
//
// The module registers into a caller-supplied [operation.Registry] rather
// than the process-wide default, because a test that mutates global state is
// a test that cannot run beside another. A real module would call
// operation.MustRegisterStep from init().
package orderdemo

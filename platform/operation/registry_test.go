package operation_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"awo.so/awo/platform/operation"
)

// fakeStep is a configurable Step used throughout these tests. It is declared
// without a Compensate method so that a reserve step built from it is
// correctly rejected; compensatingStep adds one.
type fakeStep struct {
	spec operation.Spec
	run  func(ctx context.Context, env operation.Env) (operation.Result, error)
}

func (f fakeStep) Spec() operation.Spec { return f.spec }

func (f fakeStep) Run(ctx context.Context, env operation.Env) (operation.Result, error) {
	if f.run == nil {
		return operation.OK(), nil
	}
	return f.run(ctx, env)
}

type compensatingStep struct {
	fakeStep
	compensate func(ctx context.Context, env operation.Env) error
}

func (c compensatingStep) Compensate(ctx context.Context, env operation.Env) error {
	if c.compensate == nil {
		return nil
	}
	return c.compensate(ctx, env)
}

const testOp = operation.OperationKey("demo.thing.act")

func spec(id string, phase operation.Phase) operation.Spec {
	return operation.Spec{
		ID:         id,
		Version:    1,
		Operations: []operation.OperationKey{testOp},
		Phase:      phase,
		Timeout:    time.Second,
	}
}

func newRegistry(t *testing.T, changesSystemOfRecord bool) *operation.Registry {
	t.Helper()
	r := operation.NewRegistry()
	if err := r.RegisterOperation(operation.Definition{
		Key:                   testOp,
		SubjectType:           "demo_thing",
		ChangesSystemOfRecord: changesSystemOfRecord,
	}); err != nil {
		t.Fatalf("RegisterOperation: %v", err)
	}
	return r
}

func TestRegisterStep_DuplicateID_IsRefused(t *testing.T) {
	r := newRegistry(t, false)
	first := fakeStep{spec: spec("demo.one", operation.PhaseValidate)}
	if err := r.RegisterStep(first); err != nil {
		t.Fatalf("first registration: %v", err)
	}

	second := fakeStep{spec: spec("demo.one", operation.PhaseCheck)}
	err := r.RegisterStep(second)
	if err == nil {
		t.Fatal("registering a duplicate step id succeeded; it must be refused")
	}
	if !strings.Contains(err.Error(), "duplicate step id") {
		t.Fatalf("error does not name the problem: %v", err)
	}
}

func TestRegisterStep_MissingTimeout_IsRefused(t *testing.T) {
	r := newRegistry(t, false)
	s := fakeStep{spec: operation.Spec{
		ID:         "demo.untimed",
		Version:    1,
		Operations: []operation.OperationKey{testOp},
		Phase:      operation.PhaseCheck,
	}}
	err := r.RegisterStep(s)
	if err == nil || !strings.Contains(err.Error(), "Timeout is required") {
		t.Fatalf("want a timeout error, got %v", err)
	}
}

func TestRegisterStep_ControlWithOnErrorContinue_IsRefused(t *testing.T) {
	r := newRegistry(t, false)
	sp := spec("demo.weak_control", operation.PhaseCheck)
	sp.Control = true
	sp.OnError = operation.Continue

	err := r.RegisterStep(fakeStep{spec: sp})
	if err == nil {
		t.Fatal("a control with on_error=continue was accepted; it can be bypassed by an error (I5)")
	}
	if !strings.Contains(err.Error(), "must use on_error=abort") {
		t.Fatalf("error does not name the problem: %v", err)
	}
}

func TestRegisterStep_CommitWithOnErrorContinue_IsRefused(t *testing.T) {
	r := newRegistry(t, false)
	sp := spec("demo.partial_commit", operation.PhaseCommit)
	sp.OnError = operation.Continue

	err := r.RegisterStep(fakeStep{spec: sp})
	if err == nil || !strings.Contains(err.Error(), "must abort on error") {
		t.Fatalf("want a commit abort error, got %v", err)
	}
}

func TestRegisterStep_ReserveWithoutCompensator_IsRefused(t *testing.T) {
	r := newRegistry(t, false)
	err := r.RegisterStep(fakeStep{spec: spec("demo.hold", operation.PhaseReserve)})
	if err == nil {
		t.Fatal("a reserve step with no compensator was accepted; nothing could release what it holds")
	}
	if !strings.Contains(err.Error(), "must implement Compensator") {
		t.Fatalf("error does not name the problem: %v", err)
	}
}

func TestRegisterStep_ReserveWithCompensator_IsAccepted(t *testing.T) {
	r := newRegistry(t, false)
	s := compensatingStep{fakeStep: fakeStep{spec: spec("demo.hold", operation.PhaseReserve)}}
	if err := r.RegisterStep(s); err != nil {
		t.Fatalf("a reserve step with a compensator must be accepted: %v", err)
	}
}

func TestRegisterStep_MalformedID_IsRefused(t *testing.T) {
	r := newRegistry(t, false)
	for _, id := range []string{"nomodule", "a.b.c", "Demo.Step", "demo.", ".step"} {
		if err := r.RegisterStep(fakeStep{spec: spec(id, operation.PhaseValidate)}); err == nil {
			t.Errorf("step id %q was accepted; it is not {module}.{name}", id)
		}
	}
}

func TestRegisterStep_FactOutsideOwnNamespace_IsRefused(t *testing.T) {
	r := newRegistry(t, false)
	sp := spec("demo.producer", operation.PhaseCompute)
	sp.Produces = []operation.FactSpec{
		{Name: "other.module.total", Kind: operation.KindObject},
	}
	err := r.RegisterStep(fakeStep{spec: sp})
	if err == nil || !strings.Contains(err.Error(), "outside its own namespace") {
		t.Fatalf("want a namespace error, got %v", err)
	}
}

func TestValidate_UnknownDependency_IsReported(t *testing.T) {
	r := newRegistry(t, false)
	sp := spec("demo.dependent", operation.PhaseCheck)
	sp.Needs = []string{"demo.absent"}
	if err := r.RegisterStep(fakeStep{spec: sp}); err != nil {
		t.Fatalf("RegisterStep: %v", err)
	}

	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), `references unknown step "demo.absent"`) {
		t.Fatalf("want an unknown-dependency error, got %v", err)
	}
}

func TestValidate_DependencyOnLaterPhase_IsReported(t *testing.T) {
	r := newRegistry(t, false)
	early := spec("demo.early", operation.PhaseValidate)
	early.Needs = []string{"demo.late"}
	if err := r.RegisterStep(fakeStep{spec: early}); err != nil {
		t.Fatalf("RegisterStep: %v", err)
	}
	if err := r.RegisterStep(fakeStep{spec: spec("demo.late", operation.PhaseCompute)}); err != nil {
		t.Fatalf("RegisterStep: %v", err)
	}

	err := r.Validate()
	if err == nil || !strings.Contains(err.Error(), "later phase compute") {
		t.Fatalf("want a phase-direction error, got %v", err)
	}
}

func TestValidate_DependencyCycle_IsReported(t *testing.T) {
	r := newRegistry(t, false)
	a := spec("demo.a", operation.PhaseCheck)
	a.Needs = []string{"demo.b"}
	b := spec("demo.b", operation.PhaseCheck)
	b.Needs = []string{"demo.a"}
	for _, sp := range []operation.Spec{a, b} {
		if err := r.RegisterStep(fakeStep{spec: sp}); err != nil {
			t.Fatalf("RegisterStep %s: %v", sp.ID, err)
		}
	}

	err := r.Validate()
	if err == nil {
		t.Fatal("a dependency cycle was not reported")
	}
	var cyc *operation.CycleError
	if !errors.As(err, &cyc) {
		t.Fatalf("want a *CycleError, got %T: %v", err, err)
	}
	if cyc.Phase != operation.PhaseCheck {
		t.Errorf("cycle reported in phase %s, want check", cyc.Phase)
	}
}

func TestValidate_SelfDependency_IsReported(t *testing.T) {
	r := newRegistry(t, false)
	sp := spec("demo.loop", operation.PhaseCheck)
	sp.Needs = []string{"demo.loop"}
	if err := r.RegisterStep(fakeStep{spec: sp}); err != nil {
		t.Fatalf("RegisterStep: %v", err)
	}
	if err := r.Validate(); err == nil || !strings.Contains(err.Error(), "depends on itself") {
		t.Fatalf("want a self-dependency error, got %v", err)
	}
}

func TestValidate_ReportsEveryProblemAtOnce(t *testing.T) {
	r := newRegistry(t, false)
	a := spec("demo.a", operation.PhaseCheck)
	a.Needs = []string{"demo.missing_one"}
	b := spec("demo.b", operation.PhaseCheck)
	b.Needs = []string{"demo.missing_two"}
	for _, sp := range []operation.Spec{a, b} {
		if err := r.RegisterStep(fakeStep{spec: sp}); err != nil {
			t.Fatalf("RegisterStep: %v", err)
		}
	}

	err := r.Validate()
	if err == nil {
		t.Fatal("want errors")
	}
	for _, want := range []string{"demo.missing_one", "demo.missing_two"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("joined error does not mention %q: %v", want, err)
		}
	}
}

func TestSeal_ClosesRegistration(t *testing.T) {
	r := newRegistry(t, false)
	if err := r.RegisterStep(fakeStep{spec: spec("demo.one", operation.PhaseValidate)}); err != nil {
		t.Fatalf("RegisterStep: %v", err)
	}
	if err := r.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !r.Sealed() {
		t.Fatal("registry does not report itself sealed")
	}
	if err := r.RegisterStep(fakeStep{spec: spec("demo.two", operation.PhaseValidate)}); !errors.Is(err, operation.ErrSealed) {
		t.Fatalf("want ErrSealed after Seal, got %v", err)
	}
}

func TestSeal_RefusesWhenValidationFails(t *testing.T) {
	r := newRegistry(t, false)
	sp := spec("demo.dependent", operation.PhaseCheck)
	sp.Needs = []string{"demo.absent"}
	if err := r.RegisterStep(fakeStep{spec: sp}); err != nil {
		t.Fatalf("RegisterStep: %v", err)
	}
	if err := r.Seal(); err == nil {
		t.Fatal("Seal accepted an invalid registry")
	}
	if r.Sealed() {
		t.Fatal("registry sealed despite failing validation")
	}
}

func TestOperationKey_Validate(t *testing.T) {
	valid := []operation.OperationKey{"payables.invoice.process", "demo.order.place"}
	for _, k := range valid {
		if err := k.Validate(); err != nil {
			t.Errorf("key %q should be valid: %v", k, err)
		}
	}
	invalid := []operation.OperationKey{"", "two.segments", "a.b.c.d", "Payables.Invoice.Process", "payables..process"}
	for _, k := range invalid {
		if err := k.Validate(); err == nil {
			t.Errorf("key %q should be invalid", k)
		}
	}
}

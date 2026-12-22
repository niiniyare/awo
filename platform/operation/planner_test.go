package operation_test

import (
	"slices"
	"strings"
	"testing"

	"awo.so/awo/platform/operation"
)

// registerAll is a helper that fails the test on the first registration error.
func registerAll(t *testing.T, r *operation.Registry, steps ...operation.Step) {
	t.Helper()
	for _, s := range steps {
		if err := r.RegisterStep(s); err != nil {
			t.Fatalf("RegisterStep %s: %v", s.Spec().ID, err)
		}
	}
}

func TestPlan_OrdersByPhaseThenDependencyThenID(t *testing.T) {
	r := newRegistry(t, false)

	// Registered in deliberately scrambled order, and the ids are chosen so
	// that alphabetical order alone would NOT produce the expected result:
	// demo.zeta is in an earlier phase than demo.alpha.
	beta := spec("demo.beta", operation.PhaseCompute)
	beta.Needs = []string{"demo.gamma"}
	gamma := spec("demo.gamma", operation.PhaseCompute)

	registerAll(t, r,
		fakeStep{spec: spec("demo.alpha", operation.PhaseCheck)},
		fakeStep{spec: beta},
		fakeStep{spec: gamma},
		fakeStep{spec: spec("demo.zeta", operation.PhaseValidate)},
	)

	plan, err := r.Plan(testOp, operation.Config{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	want := []string{"demo.zeta", "demo.alpha", "demo.gamma", "demo.beta"}
	if got := plan.IDs(); !slices.Equal(got, want) {
		t.Fatalf("plan order:\n got %v\nwant %v", got, want)
	}
}

func TestPlan_TiesBreakByStepID(t *testing.T) {
	r := newRegistry(t, false)
	// Three independent steps in one phase. Registration order is reversed
	// relative to id order; the plan must still be id-ascending.
	registerAll(t, r,
		fakeStep{spec: spec("demo.c", operation.PhaseCheck)},
		fakeStep{spec: spec("demo.a", operation.PhaseCheck)},
		fakeStep{spec: spec("demo.b", operation.PhaseCheck)},
	)

	plan, err := r.Plan(testOp, operation.Config{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	want := []string{"demo.a", "demo.b", "demo.c"}
	if got := plan.IDs(); !slices.Equal(got, want) {
		t.Fatalf("tie-break order:\n got %v\nwant %v", got, want)
	}
}

func TestPlan_IsDeterministicAcrossManyRuns(t *testing.T) {
	r := newRegistry(t, false)
	d := spec("demo.d", operation.PhaseCompute)
	d.After = []string{"demo.c"}
	c := spec("demo.c", operation.PhaseCompute)
	c.Needs = []string{"demo.b"}
	registerAll(t, r,
		fakeStep{spec: spec("demo.a", operation.PhaseEnrich)},
		fakeStep{spec: spec("demo.b", operation.PhaseEnrich)},
		fakeStep{spec: c},
		fakeStep{spec: d},
		fakeStep{spec: spec("demo.e", operation.PhaseCheck)},
	)

	first, err := r.Plan(testOp, operation.Config{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// Go randomises map iteration, so repeating the plan is a real test of
	// determinism rather than a formality.
	for i := 0; i < 200; i++ {
		again, err := r.Plan(testOp, operation.Config{})
		if err != nil {
			t.Fatalf("Plan (run %d): %v", i, err)
		}
		if !slices.Equal(again.IDs(), first.IDs()) {
			t.Fatalf("plan order changed between runs:\n run 0: %v\n run %d: %v",
				first.IDs(), i, again.IDs())
		}
	}
}

func TestPlan_FeatureFlagSelectsSteps(t *testing.T) {
	r := newRegistry(t, false)
	optional := spec("demo.optional", operation.PhaseCheck)
	optional.Feature = "extras"
	registerAll(t, r,
		fakeStep{spec: spec("demo.always", operation.PhaseCheck)},
		fakeStep{spec: optional},
	)

	off, err := r.Plan(testOp, operation.Config{})
	if err != nil {
		t.Fatalf("Plan (feature off): %v", err)
	}
	if off.Has("demo.optional") {
		t.Error("a step whose feature is off was planned")
	}

	on, err := r.Plan(testOp, operation.Config{Features: map[string]bool{"extras": true}})
	if err != nil {
		t.Fatalf("Plan (feature on): %v", err)
	}
	if !on.Has("demo.optional") {
		t.Error("a step whose feature is on was not planned")
	}
	if on.Len() != off.Len()+1 {
		t.Errorf("enabling one feature changed the plan length from %d to %d", off.Len(), on.Len())
	}
}

func TestPlan_NeedsAnUnplannedStep_Fails(t *testing.T) {
	r := newRegistry(t, false)
	optional := spec("demo.optional", operation.PhaseEnrich)
	optional.Feature = "extras"
	dependent := spec("demo.dependent", operation.PhaseCheck)
	dependent.Needs = []string{"demo.optional"}
	registerAll(t, r, fakeStep{spec: optional}, fakeStep{spec: dependent})

	// Needs is a hard dependency: with the feature off the operation cannot
	// be planned at all, rather than quietly running without the dependency.
	_, err := r.Plan(testOp, operation.Config{})
	if err == nil || !strings.Contains(err.Error(), "which is not planned") {
		t.Fatalf("want a needs-unplanned error, got %v", err)
	}
}

func TestPlan_AfterAnUnplannedStep_IsNotAnError(t *testing.T) {
	r := newRegistry(t, false)
	optional := spec("demo.optional", operation.PhaseEnrich)
	optional.Feature = "extras"
	dependent := spec("demo.dependent", operation.PhaseCheck)
	dependent.After = []string{"demo.optional"}
	registerAll(t, r, fakeStep{spec: optional}, fakeStep{spec: dependent})

	// After is a preference, not a requirement: expressing an ordering about
	// a module that may not be installed must stay safe.
	plan, err := r.Plan(testOp, operation.Config{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if !slices.Equal(plan.IDs(), []string{"demo.dependent"}) {
		t.Fatalf("plan: %v", plan.IDs())
	}
}

func TestPlan_OperationRequiringCommit_WithoutCommitStep_Fails(t *testing.T) {
	r := newRegistry(t, true) // ChangesSystemOfRecord
	registerAll(t, r, fakeStep{spec: spec("demo.only_check", operation.PhaseCheck)})

	_, err := r.Plan(testOp, operation.Config{})
	if err == nil || !strings.Contains(err.Error(), "no commit step is planned") {
		t.Fatalf("want a missing-commit error, got %v", err)
	}
}

func TestPlan_UnknownOperation_Fails(t *testing.T) {
	r := operation.NewRegistry()
	if _, err := r.Plan("demo.nothing.here", operation.Config{}); err == nil {
		t.Fatal("planning an unregistered operation succeeded")
	}
}

func TestPlan_OnlyIncludesStepsJoiningThisOperation(t *testing.T) {
	r := newRegistry(t, false)
	other := spec("demo.elsewhere", operation.PhaseCheck)
	other.Operations = []operation.OperationKey{"demo.other.act"}
	registerAll(t, r,
		fakeStep{spec: spec("demo.mine", operation.PhaseCheck)},
		fakeStep{spec: other},
	)

	plan, err := r.Plan(testOp, operation.Config{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if plan.Has("demo.elsewhere") {
		t.Error("a step that does not join this operation was planned")
	}
}

func TestPlan_InPhaseReturnsOnlyThatPhaseInOrder(t *testing.T) {
	r := newRegistry(t, false)
	registerAll(t, r,
		fakeStep{spec: spec("demo.v", operation.PhaseValidate)},
		fakeStep{spec: spec("demo.c1", operation.PhaseCheck)},
		fakeStep{spec: spec("demo.c2", operation.PhaseCheck)},
	)
	plan, err := r.Plan(testOp, operation.Config{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	checks := plan.InPhase(operation.PhaseCheck)
	if len(checks) != 2 {
		t.Fatalf("want 2 check steps, got %d", len(checks))
	}
	if checks[0].Spec().ID != "demo.c1" || checks[1].Spec().ID != "demo.c2" {
		t.Fatalf("check phase order: %s, %s", checks[0].Spec().ID, checks[1].Spec().ID)
	}
}

func TestPhase_EffectFreeBoundary(t *testing.T) {
	for _, p := range []operation.Phase{
		operation.PhaseValidate, operation.PhaseEnrich, operation.PhaseCheck,
		operation.PhaseCompute, operation.PhaseGate,
	} {
		if !p.EffectFree() {
			t.Errorf("phase %s must be effect-free (I1)", p)
		}
		if !p.Suspendable() {
			t.Errorf("phase %s must be suspendable (I2)", p)
		}
	}
	for _, p := range []operation.Phase{
		operation.PhaseReserve, operation.PhaseCommit, operation.PhaseDispatch,
	} {
		if p.EffectFree() {
			t.Errorf("phase %s must not be effect-free", p)
		}
		if p.Suspendable() {
			t.Errorf("phase %s must not be suspendable (I2)", p)
		}
	}
}

func TestPhase_NamesRoundTrip(t *testing.T) {
	for _, p := range operation.PhaseOrder {
		parsed, err := operation.ParsePhase(p.String())
		if err != nil {
			t.Fatalf("ParsePhase(%q): %v", p.String(), err)
		}
		if parsed != p {
			t.Errorf("phase %s round-tripped to %s", p, parsed)
		}
	}
	if _, err := operation.ParsePhase("transmogrify"); err == nil {
		t.Error("an unknown phase name was accepted")
	}
}

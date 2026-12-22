package operation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"awo.so/awo/auth"
	"awo.so/awo/platform/operation"
	"awo.so/awo/runtime/tenant"
)

// -------------------------------------------------------------------------
// Harness
// -------------------------------------------------------------------------

type harness struct {
	registry *operation.Registry
	store    *operation.MemoryStore
	dispatch *operation.RecordingDispatch
	exec     *operation.Executor
	tenantID uuid.UUID
	userID   uuid.UUID
}

func newHarness(t *testing.T, changesSystemOfRecord bool, steps ...operation.Step) *harness {
	t.Helper()
	r := newRegistry(t, changesSystemOfRecord)
	registerAll(t, r, steps...)
	if err := r.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	store := operation.NewMemoryStore()
	dispatch := operation.NewRecordingDispatch()
	exec, err := operation.NewExecutor(r, store, operation.DirectTransactor{},
		operation.WithDispatchSink(dispatch))
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	return &harness{
		registry: r, store: store, dispatch: dispatch, exec: exec,
		tenantID: uuid.New(), userID: uuid.New(),
	}
}

// ctx returns an authenticated execution context: a tenant context as the
// tenant-resolution middleware would leave it, and a viewer as the session
// middleware would. The executor reads identity from exactly these and from
// nothing in the request payload.
func (h *harness) ctx(t *testing.T) context.Context {
	t.Helper()
	ctx := tenant.WithContext(t.Context(), tenant.TenantContext{
		TenantID:   h.tenantID,
		TenantSlug: "acme",
		Currency:   "KES",
	})
	return auth.WithViewer(ctx, auth.NewViewer(&auth.Session{
		TenantID: h.tenantID,
		UserID:   h.userID,
		Roles:    []string{"role:tenant.user"},
	}))
}

func (h *harness) request() operation.Request {
	return operation.Request{
		Key:     testOp,
		Subject: operation.Subject{Type: "demo_thing", ID: uuid.New(), Version: 1},
		Input:   json.RawMessage(`{"amount":10}`),
	}
}

// recorder tracks whether a step ran. Used to prove that a step did NOT run.
type recorder struct{ calls atomic.Int32 }

func (r *recorder) ran() bool { return r.calls.Load() > 0 }

func okStep(id string, phase operation.Phase, rec *recorder) operation.Step {
	return fakeStep{
		spec: spec(id, phase),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			if rec != nil {
				rec.calls.Add(1)
			}
			return operation.OK(), nil
		},
	}
}

func journalEvents(t *testing.T, h *harness, id uuid.UUID) []string {
	t.Helper()
	var out []string
	for _, a := range h.store.Attempts(id) {
		out = append(out, a.StepID+":"+string(a.Event))
	}
	return out
}

// -------------------------------------------------------------------------
// Happy path
// -------------------------------------------------------------------------

func TestExecute_RunsEveryPhaseAndCommits(t *testing.T) {
	var validated, enriched, checked, committed recorder

	produce := fakeStep{
		spec: func() operation.Spec {
			sp := spec("demo.compute", operation.PhaseCompute)
			sp.Produces = []operation.FactSpec{
				{Name: "demo.compute.total", Kind: operation.KindObject},
			}
			return sp
		}(),
		run: func(_ context.Context, env operation.Env) (operation.Result, error) {
			out := operation.NewOutput()
			err := operation.PutFact(out, operation.Key[operation.Money]("demo.compute.total"),
				operation.Money{Minor: 1000, Currency: "KES"})
			if err != nil {
				return operation.Result{}, err
			}
			return operation.OKWith(out), nil
		},
	}

	h := newHarness(t, true,
		okStep("demo.validate", operation.PhaseValidate, &validated),
		okStep("demo.enrich", operation.PhaseEnrich, &enriched),
		okStep("demo.check", operation.PhaseCheck, &checked),
		produce,
		okStep("demo.commit", operation.PhaseCommit, &committed),
	)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// No dispatch steps, so there is no outstanding follow-up work and the
	// operation is finished the moment it commits.
	if res.State != operation.StateSucceeded {
		t.Fatalf("state is %s, want succeeded", res.State)
	}
	for name, rec := range map[string]*recorder{
		"validate": &validated, "enrich": &enriched,
		"check": &checked, "commit": &committed,
	} {
		if !rec.ran() {
			t.Errorf("%s step did not run", name)
		}
	}

	total, err := operation.GetFact(res.Facts, operation.Key[operation.Money]("demo.compute.total"))
	if err != nil {
		t.Fatalf("committed facts do not carry the computed total: %v", err)
	}
	if total.Minor != 1000 {
		t.Errorf("total = %d, want 1000", total.Minor)
	}

	inst, ok := h.store.Instance(res.OperationID)
	if !ok {
		t.Fatal("no durable instance was recorded")
	}
	if inst.State != operation.StateSucceeded {
		t.Errorf("stored state is %s, want succeeded", inst.State)
	}
	if inst.TenantID != h.tenantID || inst.InitiatorID != h.userID {
		t.Errorf("stored identity is (%s, %s), want (%s, %s)",
			inst.TenantID, inst.InitiatorID, h.tenantID, h.userID)
	}
}

func TestExecute_DispatchStepsBecomeTasksWithStableEffectKeys(t *testing.T) {
	h := newHarness(t, true,
		okStep("demo.commit", operation.PhaseCommit, nil),
		okStep("demo.notify", operation.PhaseDispatch, nil),
		okStep("demo.archive", operation.PhaseDispatch, nil),
	)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// Dispatch work is outstanding, so the operation is `committed`, not
	// `succeeded`: the business change has happened and the relay owns the
	// rest. A client must never resubmit it.
	if res.State != operation.StateCommitted {
		t.Fatalf("state is %s, want committed", res.State)
	}
	if len(res.DispatchTasks) != 2 {
		t.Fatalf("got %d dispatch tasks, want 2", len(res.DispatchTasks))
	}

	for _, task := range res.DispatchTasks {
		want := res.OperationID.String() + "/" + task.StepID
		if task.EffectKey != want {
			t.Errorf("effect key for %s is %q, want %q", task.StepID, task.EffectKey, want)
		}
		if task.TenantID != h.tenantID {
			t.Errorf("task %s carries tenant %s, want %s", task.StepID, task.TenantID, h.tenantID)
		}
	}

	if got := len(h.dispatch.Tasks()); got != 2 {
		t.Errorf("sink received %d tasks, want 2", got)
	}
}

func TestExecute_RefusesWhenDispatchStepsHaveNoSink(t *testing.T) {
	r := newRegistry(t, true)
	registerAll(t, r,
		okStep("demo.commit", operation.PhaseCommit, nil),
		okStep("demo.notify", operation.PhaseDispatch, nil),
	)
	exec, err := operation.NewExecutor(r, operation.NewMemoryStore(), operation.DirectTransactor{})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	h := &harness{tenantID: uuid.New(), userID: uuid.New()}
	_, err = exec.Execute(h.ctx(t), h.request())
	if err == nil || !strings.Contains(err.Error(), "no DispatchSink") {
		t.Fatalf("want a missing-sink error rather than silently dropped effects, got %v", err)
	}
}

// -------------------------------------------------------------------------
// Controls: rejection and failing closed
// -------------------------------------------------------------------------

func TestExecute_ControlRejection_PreventsCommit(t *testing.T) {
	var committed, dispatched recorder

	control := fakeStep{
		spec: func() operation.Spec {
			sp := spec("demo.control", operation.PhaseCheck)
			sp.Control = true
			return sp
		}(),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			return operation.Reject("CREDIT_LIMIT_EXCEEDED", "Over the limit."), nil
		},
	}

	h := newHarness(t, true,
		control,
		okStep("demo.commit", operation.PhaseCommit, &committed),
		okStep("demo.notify", operation.PhaseDispatch, &dispatched),
	)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("a business rejection must not be returned as an error: %v", err)
	}
	if res.State != operation.StateRejected {
		t.Fatalf("state is %s, want rejected", res.State)
	}
	if res.Code != "CREDIT_LIMIT_EXCEEDED" {
		t.Errorf("code is %q, want CREDIT_LIMIT_EXCEEDED", res.Code)
	}
	if res.RejectedBy != "demo.control" {
		t.Errorf("RejectedBy is %q, want demo.control", res.RejectedBy)
	}
	if committed.ran() {
		t.Error("the commit step ran after a control rejected the operation")
	}
	if dispatched.ran() {
		t.Error("a dispatch step ran after a control rejected the operation")
	}
	if n := len(h.dispatch.Tasks()); n != 0 {
		t.Errorf("%d dispatch task(s) were enqueued for a rejected operation", n)
	}

	inst, _ := h.store.Instance(res.OperationID)
	if inst.State != operation.StateRejected {
		t.Errorf("stored state is %s, want rejected", inst.State)
	}
	if inst.ErrorCode != "CREDIT_LIMIT_EXCEEDED" {
		t.Errorf("stored error code is %q", inst.ErrorCode)
	}

	events := journalEvents(t, h, res.OperationID)
	if !slices.Contains(events, "demo.control:reject") {
		t.Errorf("the journal does not record the rejection: %v", events)
	}
}

func TestExecute_ControlError_FailsClosed(t *testing.T) {
	var committed recorder

	control := fakeStep{
		spec: func() operation.Spec {
			sp := spec("demo.control", operation.PhaseCheck)
			sp.Control = true
			return sp
		}(),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			// Could not read the budget: this is a malfunction, and I5 says
			// it must never be treated as passed.
			return operation.Result{}, errors.New("budget service unavailable")
		},
	}

	h := newHarness(t, true, control, okStep("demo.commit", operation.PhaseCommit, &committed))

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil {
		t.Fatal("a control that malfunctioned returned no error")
	}
	if res == nil || res.State != operation.StateFailed {
		t.Fatalf("state is %v, want failed", res)
	}
	if committed.ran() {
		t.Error("the commit step ran after a control malfunctioned (control bypassed through an error)")
	}
}

func TestExecute_ControlTimeout_FailsClosed(t *testing.T) {
	var committed recorder

	control := fakeStep{
		spec: func() operation.Spec {
			sp := spec("demo.slow_control", operation.PhaseCheck)
			sp.Control = true
			sp.Timeout = 20 * time.Millisecond
			return sp
		}(),
		run: func(ctx context.Context, _ operation.Env) (operation.Result, error) {
			<-ctx.Done()
			// A real step that ignores its deadline and reports success:
			// the executor must not accept the answer.
			return operation.OK(), nil
		},
	}

	h := newHarness(t, true, control, okStep("demo.commit", operation.PhaseCommit, &committed))

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want a timeout error, got %v", err)
	}
	if res.State != operation.StateFailed {
		t.Errorf("state is %s, want failed", res.State)
	}
	if committed.ran() {
		t.Error("the commit step ran after a control timed out")
	}
}

func TestExecute_ZeroResultIsNotAPass(t *testing.T) {
	var committed recorder
	silent := fakeStep{
		spec: spec("demo.silent", operation.PhaseCheck),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			return operation.Result{}, nil // forgot to set an outcome
		},
	}
	h := newHarness(t, true, silent, okStep("demo.commit", operation.PhaseCommit, &committed))

	_, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil || !strings.Contains(err.Error(), "returned no outcome") {
		t.Fatalf("want a no-outcome error, got %v", err)
	}
	if committed.ran() {
		t.Error("a step returning a zero Result was treated as a pass")
	}
}

func TestExecute_PanickingStepFailsTheOperation(t *testing.T) {
	var committed recorder
	boom := fakeStep{
		spec: spec("demo.boom", operation.PhaseCheck),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			panic("nil map write")
		},
	}
	h := newHarness(t, true, boom, okStep("demo.commit", operation.PhaseCommit, &committed))

	_, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("want a panic error, got %v", err)
	}
	if committed.ran() {
		t.Error("the commit ran after a step panicked")
	}
}

func TestExecute_OnErrorContinue_SkipsOnlyTheMalfunctioningStep(t *testing.T) {
	var committed recorder
	tolerant := fakeStep{
		spec: func() operation.Spec {
			sp := spec("demo.optional_enrich", operation.PhaseEnrich)
			sp.OnError = operation.Continue
			return sp
		}(),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			return operation.Result{}, errors.New("cache unreachable")
		},
	}
	h := newHarness(t, true, tolerant, okStep("demo.commit", operation.PhaseCommit, &committed))

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("on_error=continue should not fail the operation: %v", err)
	}
	if !committed.ran() {
		t.Error("the commit did not run after a tolerated malfunction")
	}
	if len(res.Warnings) == 0 {
		t.Error("the tolerated malfunction left no warning")
	}
	if _, skipped := res.Skipped["demo.optional_enrich"]; !skipped {
		t.Error("the tolerated malfunction is not recorded as skipped")
	}
}

// -------------------------------------------------------------------------
// Fact enforcement at the executor boundary
// -------------------------------------------------------------------------

func TestExecute_FactOutsideStepNamespace_IsRefused(t *testing.T) {
	var committed recorder
	trespasser := fakeStep{
		spec: spec("demo.trespasser", operation.PhaseCompute),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			out := operation.NewOutput()
			// Writing into another step's namespace.
			if err := operation.PutFact(out, operation.Key[string]("demo.victim.total"), "x"); err != nil {
				return operation.Result{}, err
			}
			return operation.OKWith(out), nil
		},
	}
	h := newHarness(t, true, trespasser, okStep("demo.commit", operation.PhaseCommit, &committed))

	_, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil || !strings.Contains(err.Error(), "outside its own namespace") {
		t.Fatalf("want a namespace error, got %v", err)
	}
	if committed.ran() {
		t.Error("the commit ran after a namespace violation")
	}
}

func TestExecute_UndeclaredFact_IsRefused(t *testing.T) {
	declarer := fakeStep{
		spec: func() operation.Spec {
			sp := spec("demo.declarer", operation.PhaseCompute)
			sp.Produces = []operation.FactSpec{
				{Name: "demo.declarer.total", Kind: operation.KindNumber},
			}
			return sp
		}(),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			out := operation.NewOutput()
			// A typo: "totals", not "total".
			if err := operation.PutFact(out, operation.Key[int]("demo.declarer.totals"), 1); err != nil {
				return operation.Result{}, err
			}
			return operation.OKWith(out), nil
		},
	}
	h := newHarness(t, false, declarer)

	_, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil || !strings.Contains(err.Error(), "undeclared fact") {
		t.Fatalf("want an undeclared-fact error, got %v", err)
	}
}

func TestExecute_FactOfWrongDeclaredKind_IsRefused(t *testing.T) {
	declarer := fakeStep{
		spec: func() operation.Spec {
			sp := spec("demo.declarer", operation.PhaseCompute)
			sp.Produces = []operation.FactSpec{
				{Name: "demo.declarer.total", Kind: operation.KindObject},
			}
			return sp
		}(),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			out := operation.NewOutput()
			if err := operation.PutFact(out, operation.Key[string]("demo.declarer.total"), "ten"); err != nil {
				return operation.Result{}, err
			}
			return operation.OKWith(out), nil
		},
	}
	h := newHarness(t, false, declarer)

	_, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil || !strings.Contains(err.Error(), "declared object") {
		t.Fatalf("want a fact-kind error, got %v", err)
	}
}

// -------------------------------------------------------------------------
// Suspension
// -------------------------------------------------------------------------

func requiringControl(id string, phase operation.Phase, expiresIn time.Duration) operation.Step {
	return fakeStep{
		spec: func() operation.Spec {
			sp := spec(id, phase)
			sp.Control = true
			return sp
		}(),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			digest, err := operation.Digest(map[string]int{"amount": 10})
			if err != nil {
				return operation.Result{}, err
			}
			return operation.Require(operation.Requirement{
				ID:        id + ".approval",
				Role:      "role:finance.controller",
				Digest:    digest,
				ExpiresIn: expiresIn,
			}), nil
		},
	}
}

func TestExecute_RequirementSuspendsBeforeAnyEffect(t *testing.T) {
	var reserved, committed recorder
	reserve := compensatingStep{
		fakeStep: fakeStep{
			spec: spec("demo.reserve", operation.PhaseReserve),
			run: func(context.Context, operation.Env) (operation.Result, error) {
				reserved.calls.Add(1)
				return operation.OK(), nil
			},
		},
	}

	h := newHarness(t, true,
		requiringControl("demo.approval", operation.PhaseGate, 72*time.Hour),
		reserve,
		okStep("demo.commit", operation.PhaseCommit, &committed),
	)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.State != operation.StateSuspended {
		t.Fatalf("state is %s, want suspended", res.State)
	}
	if reserved.ran() {
		t.Error("a reserve step ran before the decision (I2: a waiting operation must hold nothing)")
	}
	if committed.ran() {
		t.Error("the commit ran while the operation was waiting for a decision")
	}
	if len(res.Requirements) != 1 {
		t.Fatalf("got %d requirements, want 1", len(res.Requirements))
	}

	saved := h.store.Requirements(res.OperationID)
	if len(saved) != 1 {
		t.Fatalf("%d requirements were persisted, want 1", len(saved))
	}
	if saved[0].ExpiresAt.IsZero() {
		t.Error("the persisted requirement has no expiry")
	}
	if saved[0].Digest != res.Requirements[0].Digest {
		t.Error("the persisted digest does not match the one returned")
	}
}

func TestExecute_AllRequirementsCollectedBeforeSuspending(t *testing.T) {
	h := newHarness(t, false,
		requiringControl("demo.first", operation.PhaseCheck, time.Hour),
		requiringControl("demo.second", operation.PhaseGate, time.Hour),
	)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// Approvers should see the full picture at once, not a series of
	// surprises across repeated suspensions.
	if len(res.Requirements) != 2 {
		t.Fatalf("got %d requirements, want both collected before suspending", len(res.Requirements))
	}
}

func TestExecute_RequirementWithoutExpiry_IsRefused(t *testing.T) {
	h := newHarness(t, false, requiringControl("demo.forever", operation.PhaseGate, 0))

	_, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil || !strings.Contains(err.Error(), "no expiry") {
		t.Fatalf("want a missing-expiry error, got %v", err)
	}
}

func TestExecute_RequireOutsideCheckOrGate_IsRefused(t *testing.T) {
	h := newHarness(t, false, requiringControl("demo.misplaced", operation.PhaseCompute, time.Hour))

	_, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil || !strings.Contains(err.Error(), "valid only in check and gate") {
		t.Fatalf("want a phase error for require, got %v", err)
	}
}

// -------------------------------------------------------------------------
// Reserve and compensation
// -------------------------------------------------------------------------

type releaseLog struct {
	order []string
}

func reserveStep(id string, log *releaseLog, run func() (operation.Result, error), compErr error) operation.Step {
	return compensatingStep{
		fakeStep: fakeStep{
			spec: func() operation.Spec {
				sp := spec(id, operation.PhaseReserve)
				return sp
			}(),
			run: func(context.Context, operation.Env) (operation.Result, error) {
				if run == nil {
					return operation.OK(), nil
				}
				return run()
			},
		},
		compensate: func(_ context.Context, env operation.Env) error {
			log.order = append(log.order, env.StepID)
			return compErr
		},
	}
}

func TestExecute_ReserveFailure_CompensatesInReverseOrder(t *testing.T) {
	log := &releaseLog{}
	var committed recorder

	h := newHarness(t, true,
		reserveStep("demo.a_reserve", log, nil, nil),
		reserveStep("demo.b_reserve", log, nil, nil),
		reserveStep("demo.c_reserve", log, func() (operation.Result, error) {
			return operation.Result{}, errors.New("stock service down")
		}, nil),
		okStep("demo.commit", operation.PhaseCommit, &committed),
	)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil {
		t.Fatal("a failing reserve step returned no error")
	}
	if res.State != operation.StateFailed {
		t.Fatalf("state is %s, want failed", res.State)
	}
	if committed.ran() {
		t.Error("the commit ran after a reservation failed")
	}

	// Reverse order, and the failing step is compensated too: a reserve call
	// that errored may still have taken effect on the far side.
	want := []string{"demo.c_reserve", "demo.b_reserve", "demo.a_reserve"}
	if !slices.Equal(log.order, want) {
		t.Fatalf("compensation order:\n got %v\nwant %v", log.order, want)
	}
}

func TestExecute_CommitFailure_ReleasesEveryReservation(t *testing.T) {
	log := &releaseLog{}
	failing := fakeStep{
		spec: spec("demo.commit", operation.PhaseCommit),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			return operation.Result{}, errors.New("constraint violation")
		},
	}

	h := newHarness(t, true,
		reserveStep("demo.a_reserve", log, nil, nil),
		reserveStep("demo.b_reserve", log, nil, nil),
		failing,
	)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err == nil {
		t.Fatal("a failing commit returned no error")
	}
	if res.State != operation.StateFailed {
		t.Errorf("state is %s, want failed", res.State)
	}
	want := []string{"demo.b_reserve", "demo.a_reserve"}
	if !slices.Equal(log.order, want) {
		t.Fatalf("compensation order after a failed commit:\n got %v\nwant %v", log.order, want)
	}
	if n := len(h.dispatch.Tasks()); n != 0 {
		t.Errorf("%d dispatch task(s) survived a failed commit", n)
	}
}

func TestExecute_FailedCompensation_EndsInNeedsIntervention(t *testing.T) {
	log := &releaseLog{}
	h := newHarness(t, true,
		reserveStep("demo.a_reserve", log, nil, errors.New("release refused")),
		reserveStep("demo.b_reserve", log, nil, nil),
		fakeStep{
			spec: spec("demo.commit", operation.PhaseCommit),
			run: func(context.Context, operation.Env) (operation.Result, error) {
				return operation.Result{}, errors.New("commit failed")
			},
		},
	)

	res, _ := h.exec.Execute(h.ctx(t), h.request())
	if res.State != operation.StateNeedsIntervention {
		t.Fatalf("state is %s, want needs_intervention", res.State)
	}
	// One failed compensation must not stop the others.
	if !slices.Contains(log.order, "demo.b_reserve") || !slices.Contains(log.order, "demo.a_reserve") {
		t.Errorf("not every compensator was attempted: %v", log.order)
	}
}

func TestExecute_ReserveRejection_EndsAsRejectedAfterCompensating(t *testing.T) {
	log := &releaseLog{}
	h := newHarness(t, true,
		reserveStep("demo.a_reserve", log, nil, nil),
		reserveStep("demo.b_reserve", log, func() (operation.Result, error) {
			return operation.Reject("OUT_OF_STOCK", "No stock available."), nil
		}, nil),
		okStep("demo.commit", operation.PhaseCommit, nil),
	)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("a business rejection in reserve must not be an error: %v", err)
	}
	if res.State != operation.StateRejected {
		t.Fatalf("state is %s, want rejected", res.State)
	}
	if res.Code != "OUT_OF_STOCK" {
		t.Errorf("code is %q, want OUT_OF_STOCK", res.Code)
	}
	if !slices.Contains(log.order, "demo.a_reserve") {
		t.Error("the earlier reservation was not released")
	}
}

func TestExecute_ReserveStartIsJournalledBeforeTheCall(t *testing.T) {
	log := &releaseLog{}
	h := newHarness(t, false,
		reserveStep("demo.a_reserve", log, nil, nil),
	)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	events := journalEvents(t, h, res.OperationID)
	wantPrefix := []string{"demo.a_reserve:started", "demo.a_reserve:ok"}
	if len(events) < 2 || !slices.Equal(events[:2], wantPrefix) {
		t.Fatalf("journal does not record the start before the result: %v", events)
	}
}

// -------------------------------------------------------------------------
// Identity
// -------------------------------------------------------------------------

func TestExecute_WithoutTenantContext_IsRefused(t *testing.T) {
	h := newHarness(t, false, okStep("demo.check", operation.PhaseCheck, nil))

	ctx := auth.WithViewer(t.Context(), auth.NewViewer(&auth.Session{
		TenantID: h.tenantID, UserID: h.userID,
	}))
	_, err := h.exec.Execute(ctx, h.request())
	if err == nil || !strings.Contains(err.Error(), "TenantContext") {
		t.Fatalf("want a missing-tenant error, got %v", err)
	}
}

func TestExecute_WithoutViewer_IsRefused(t *testing.T) {
	h := newHarness(t, false, okStep("demo.check", operation.PhaseCheck, nil))

	ctx := tenant.WithContext(t.Context(), tenant.TenantContext{TenantID: h.tenantID})
	_, err := h.exec.Execute(ctx, h.request())
	if err == nil || !strings.Contains(err.Error(), "ViewerContext") {
		t.Fatalf("want a missing-viewer error, got %v", err)
	}
}

func TestExecute_ViewerFromAnotherTenant_IsRefused(t *testing.T) {
	h := newHarness(t, false, okStep("demo.check", operation.PhaseCheck, nil))

	other := uuid.New()
	ctx := tenant.WithContext(t.Context(), tenant.TenantContext{TenantID: h.tenantID})
	ctx = auth.WithViewer(ctx, auth.NewViewer(&auth.Session{
		TenantID: other, UserID: h.userID,
	}))

	_, err := h.exec.Execute(ctx, h.request())
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("want a tenant-mismatch error, got %v", err)
	}
}

func TestExecute_TenantInThePayloadIsIgnored(t *testing.T) {
	var seen uuid.UUID
	observer := fakeStep{
		spec: spec("demo.observe", operation.PhaseCheck),
		run: func(_ context.Context, env operation.Env) (operation.Result, error) {
			seen = env.TenantID
			return operation.OK(), nil
		},
	}
	h := newHarness(t, false, observer)

	attacker := uuid.New()
	req := h.request()
	req.Input = json.RawMessage(fmt.Sprintf(`{"tenant_id":%q,"amount":10}`, attacker))

	res, err := h.exec.Execute(h.ctx(t), req)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if seen != h.tenantID {
		t.Fatalf("the step saw tenant %s; the payload's %s must never be used", seen, attacker)
	}
	inst, _ := h.store.Instance(res.OperationID)
	if inst.TenantID != h.tenantID {
		t.Fatalf("the instance was stored under tenant %s, want %s", inst.TenantID, h.tenantID)
	}
}

func TestExecute_NilTenantIsRefused(t *testing.T) {
	h := newHarness(t, false, okStep("demo.check", operation.PhaseCheck, nil))

	ctx := tenant.WithContext(t.Context(), tenant.TenantContext{TenantID: uuid.Nil})
	ctx = auth.WithViewer(ctx, auth.NewViewer(&auth.Session{UserID: h.userID}))
	_, err := h.exec.Execute(ctx, h.request())
	if err == nil || !strings.Contains(err.Error(), "nil tenant") {
		t.Fatalf("want a nil-tenant error, got %v", err)
	}
}

// -------------------------------------------------------------------------
// Submission checks
// -------------------------------------------------------------------------

func TestExecute_SubjectTypeMustMatchTheDefinition(t *testing.T) {
	h := newHarness(t, false, okStep("demo.check", operation.PhaseCheck, nil))

	req := h.request()
	req.Subject.Type = "something_else"
	_, err := h.exec.Execute(h.ctx(t), req)
	if err == nil || !strings.Contains(err.Error(), "subject type") {
		t.Fatalf("want a subject-type error, got %v", err)
	}
}

func TestExecute_UnknownOperationIsRefused(t *testing.T) {
	h := newHarness(t, false, okStep("demo.check", operation.PhaseCheck, nil))

	req := h.request()
	req.Key = "demo.unknown.act"
	if _, err := h.exec.Execute(h.ctx(t), req); err == nil {
		t.Fatal("an unregistered operation key was accepted")
	}
}

func TestExecute_IdempotencyKeyIsClaimedAtAcceptance(t *testing.T) {
	h := newHarness(t, false, okStep("demo.check", operation.PhaseCheck, nil))

	req := h.request()
	req.IdempotencyKey = "client-key-1"
	if _, err := h.exec.Execute(h.ctx(t), req); err != nil {
		t.Fatalf("first submission: %v", err)
	}

	// The store claims the key with the insert; a second submission under
	// the same key cannot produce a second instance.
	second := h.request()
	second.IdempotencyKey = "client-key-1"
	if _, err := h.exec.Execute(h.ctx(t), second); err == nil {
		t.Fatal("a reused idempotency key produced a second instance")
	}
}

func TestExecute_InstanceIsDurableBeforeAnyStepRuns(t *testing.T) {
	var observedState operation.State
	var observedID uuid.UUID
	var store *operation.MemoryStore

	observer := fakeStep{
		spec: spec("demo.observe", operation.PhaseValidate),
		run: func(_ context.Context, env operation.Env) (operation.Result, error) {
			inst, ok := store.Instance(env.OperationID)
			if !ok {
				return operation.Result{}, errors.New("instance is not durable yet")
			}
			observedState, observedID = inst.State, inst.ID
			return operation.OK(), nil
		},
	}

	h := newHarness(t, false, observer)
	store = h.store

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if observedID != res.OperationID {
		t.Errorf("the step saw instance %s, the result reports %s", observedID, res.OperationID)
	}
	// I6: the transition to running is durable before the first step runs.
	if observedState != operation.StateRunning {
		t.Errorf("the first step observed state %s, want running", observedState)
	}
}

func TestExecute_StoreFencesAStaleTransition(t *testing.T) {
	h := newHarness(t, false, okStep("demo.check", operation.PhaseCheck, nil))
	// Transitioning from a version nobody holds must be refused, not applied.
	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	_, err = h.store.Transition(t.Context(), operation.StateTransition{
		OperationID: res.OperationID,
		TenantID:    h.tenantID,
		FromVersion: 1, // stale: the instance has advanced
		To:          operation.StateCancelled,
	})
	if !errors.Is(err, operation.ErrFenced) {
		t.Fatalf("want ErrFenced for a stale version, got %v", err)
	}
	inst, _ := h.store.Instance(res.OperationID)
	if inst.State == operation.StateCancelled {
		t.Fatal("a fenced write was applied anyway")
	}
}

func TestExecute_SkippedStepRecordsItsReason(t *testing.T) {
	skipper := fakeStep{
		spec: spec("demo.skipper", operation.PhaseCheck),
		run: func(context.Context, operation.Env) (operation.Result, error) {
			return operation.Skip("no purchase order on this invoice"), nil
		},
	}
	h := newHarness(t, false, skipper)

	res, err := h.exec.Execute(h.ctx(t), h.request())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := res.Skipped["demo.skipper"]; got != "no purchase order on this invoice" {
		t.Fatalf("skip reason is %q", got)
	}
	// An operator asking "why did this step not run?" reads the journal.
	for _, a := range h.store.Attempts(res.OperationID) {
		if a.StepID == "demo.skipper" && a.Event == operation.EventSkip {
			if a.Detail["reason"] != "no purchase order on this invoice" {
				t.Errorf("the journal does not carry the skip reason: %v", a.Detail)
			}
			return
		}
	}
	t.Error("the journal has no skip entry for demo.skipper")
}

func TestNewExecutor_RequiresItsCollaborators(t *testing.T) {
	r := operation.NewRegistry()
	store := operation.NewMemoryStore()

	if _, err := operation.NewExecutor(nil, store, operation.DirectTransactor{}); err == nil {
		t.Error("a nil registry was accepted")
	}
	if _, err := operation.NewExecutor(r, nil, operation.DirectTransactor{}); err == nil {
		t.Error("a nil store was accepted; there would be no journal and no durable state")
	}
	if _, err := operation.NewExecutor(r, store, nil); err == nil {
		t.Error("a nil transactor was accepted")
	}
}

func TestDispatchEventID_IsStableForAnEffectKey(t *testing.T) {
	key := "0198f0c2-7b1e-7c3a-9d52-1f0a6c9e4b11/demo.notify"
	first := operation.DispatchEventID(key)
	if first != operation.DispatchEventID(key) {
		t.Fatal("the same effect key produced two different outbox ids")
	}
	if first == operation.DispatchEventID(key+"x") {
		t.Fatal("two different effect keys produced the same outbox id")
	}
	if first == uuid.Nil {
		t.Fatal("the derived outbox id is the nil UUID")
	}
}

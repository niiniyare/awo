package operation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"awo.so/awo/auth"
	"awo.so/awo/runtime/tenant"
)

// Request is one submission of an operation.
//
// Note what is NOT here: tenant and initiator. Those come from the
// authenticated execution context and are never accepted from the caller's
// payload — a request that could name its own tenant is a cross-tenant write
// waiting to happen.
type Request struct {
	// Key is the operation to execute.
	Key OperationKey

	// Subject is the record acted upon.
	Subject Subject

	// Input is the request payload, serialisable and schema-versioned by the
	// operation's own convention.
	Input json.RawMessage

	// Config is the tenant configuration to plan against. The caller
	// resolves it (from platform/flags and platform/settings in production)
	// and the executor freezes it with the instance.
	Config Config

	// IdempotencyKey is the client-supplied request key, scoped to tenant
	// and operation. Optional in this phase.
	IdempotencyKey string
}

// ExecutorOption configures an [Executor].
type ExecutorOption func(*Executor)

// WithClock replaces the executor's clock. For tests.
func WithClock(now func() time.Time) ExecutorOption {
	return func(e *Executor) { e.now = now }
}

// WithDispatchSink sets where dispatch tasks are enqueued inside the commit
// transaction. Without one, an operation whose plan contains dispatch steps
// is refused at execution time rather than silently dropping its effects.
func WithDispatchSink(sink DispatchSink) ExecutorOption {
	return func(e *Executor) { e.dispatch = sink }
}

// Executor runs one operation instance to the furthest point it can reach.
//
// # What it enforces
//
//   - I1: steps before RESERVE run with no transaction and no dispatch sink.
//   - I2: requirements are collected across CHECK and GATE and suspend the
//     operation once, at the end of GATE, before anything is reserved.
//   - I3: every COMMIT step, the dispatch tasks and the state change share
//     one transaction.
//   - I4: after the commit transaction returns, nothing is compensated.
//   - I5: a step error, a timeout, or a zero Result fails the operation; a
//     control may never use on_error=continue (refused at registration).
//   - I6: the instance, each state change and each attempt are durable
//     before execution proceeds past them.
//   - I7: each step's effect key is `{operation_id}/{step_id}`, stable across
//     attempts.
//
// # What it does NOT do
//
// This is a complete single-pass executor, not a durable one. Specifically
// NOT implemented, and not to be described as working:
//
//   - leases: nothing prevents two workers advancing one instance
//     concurrently beyond the version fence on each write;
//   - recovery: no worker scans for expired leases or unknown outcomes, so a
//     process killed mid-operation leaves the instance where it was;
//   - resumption: requirements and the transition to suspended are durable,
//     but there is no decision intake and no resume path;
//   - retry: a step attempt runs once; there is no backoff schedule and no
//     transient/permanent classification;
//   - preview: [Previewer] is declared, nothing calls it;
//   - concurrent steps within a phase: steps run sequentially.
type Executor struct {
	registry *Registry
	store    Store
	tx       Transactor
	dispatch DispatchSink
	now      func() time.Time
}

// NewExecutor builds an Executor.
//
// registry, store and transactor are all required: without persistence there
// is no journal and no durable state, and an executor that silently ran
// without them would be exactly the "fire and forget" design the journal
// exists to replace.
func NewExecutor(registry *Registry, store Store, transactor Transactor, opts ...ExecutorOption) (*Executor, error) {
	if registry == nil {
		return nil, errors.New("operation: NewExecutor: registry is required")
	}
	if store == nil {
		return nil, errors.New("operation: NewExecutor: store is required")
	}
	if transactor == nil {
		return nil, errors.New("operation: NewExecutor: transactor is required")
	}
	e := &Executor{registry: registry, store: store, tx: transactor, now: time.Now}
	for _, opt := range opts {
		opt(e)
	}
	return e, nil
}

// identity is the authenticated tenant and initiator for one execution.
type identity struct {
	tenantID    uuid.UUID
	initiatorID uuid.UUID
}

// resolveIdentity reads tenant and initiator from the authenticated execution
// context and fails closed.
//
// This is the single place the pipeline learns who it is acting for. It reads
// runtime/tenant.TenantContext (established by the tenant-resolution
// middleware and reconciled against the session by RequireTenantMatch) and
// auth.ViewerContext (established by the session middleware). Neither is
// derivable from Request, by design.
func resolveIdentity(ctx context.Context) (identity, error) {
	tc, ok := tenant.TryFromContext(ctx)
	if !ok {
		return identity{}, errors.New("operation: no TenantContext in context; the pipeline will not execute without an authenticated tenant")
	}
	if tc.TenantID == uuid.Nil {
		return identity{}, errors.New("operation: TenantContext carries the nil tenant; refusing to execute")
	}

	viewer, ok := auth.TryViewerFromContext(ctx)
	if !ok {
		return identity{}, errors.New("operation: no ViewerContext in context; the pipeline will not execute without an authenticated initiator")
	}
	if viewer.TenantID() != tc.TenantID {
		// Defence in depth. api/middleware.RequireTenantMatch should already
		// have rejected this, but the pipeline is reachable from background
		// jobs and future entrypoints that do not pass through that chain.
		return identity{}, fmt.Errorf(
			"operation: viewer tenant %s does not match request tenant %s",
			viewer.TenantID(), tc.TenantID,
		)
	}

	initiator := viewer.UserID()
	if initiator == uuid.Nil {
		initiator = viewer.ServiceAccountID()
	}
	if initiator == uuid.Nil {
		return identity{}, errors.New("operation: viewer has neither a user nor a service-account identity")
	}
	return identity{tenantID: tc.TenantID, initiatorID: initiator}, nil
}

// Execute plans, durably accepts and runs one operation.
//
// The returned error is a malfunction of the pipeline or of a step. A business
// refusal is NOT an error: it comes back as a result whose State is
// [StateRejected], with the refusing step and its code. Callers must check
// the state, not just the error.
func (e *Executor) Execute(ctx context.Context, req Request) (*ExecutionResult, error) {
	id, err := resolveIdentity(ctx)
	if err != nil {
		return nil, err
	}

	def, ok := e.registry.Operation(req.Key)
	if !ok {
		return nil, fmt.Errorf("operation: no definition registered for %q", req.Key)
	}
	if req.Subject.Type != def.SubjectType {
		return nil, fmt.Errorf(
			"operation: %q acts on subject type %q, request names %q",
			req.Key, def.SubjectType, req.Subject.Type,
		)
	}

	plan, err := e.registry.Plan(req.Key, req.Config)
	if err != nil {
		return nil, err
	}
	if e.dispatch == nil && len(plan.InPhase(PhaseDispatch)) > 0 {
		return nil, fmt.Errorf(
			"operation: %q plans %d dispatch step(s) but the executor has no DispatchSink",
			req.Key, len(plan.InPhase(PhaseDispatch)),
		)
	}

	fingerprint, err := Digest(struct {
		Key     OperationKey `json:"key"`
		Subject Subject      `json:"subject"`
		Input   any          `json:"input"`
	}{req.Key, req.Subject, json.RawMessage(req.Input)})
	if err != nil {
		return nil, err
	}

	now := e.now().UTC()
	inst := &Instance{
		ID:             uuid.New(),
		TenantID:       id.tenantID,
		InitiatorID:    id.initiatorID,
		Key:            req.Key,
		Subject:        req.Subject,
		Input:          req.Input,
		Plan:           plan,
		Config:         req.Config,
		State:          StateAccepted,
		Version:        1,
		IdempotencyKey: req.IdempotencyKey,
		Fingerprint:    fingerprint,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	// I6: durable before anything executes.
	if err := e.tx.WithTx(ctx, func(txCtx context.Context) error {
		return e.store.CreateInstance(txCtx, inst)
	}); err != nil {
		return nil, fmt.Errorf("operation: accept %s: %w", req.Key, err)
	}

	run := &execution{
		exec:  e,
		inst:  inst,
		plan:  plan,
		facts: Facts{},
		result: &ExecutionResult{
			OperationID: inst.ID,
			Plan:        plan,
			Skipped:     map[string]string{},
		},
	}

	if err := run.transition(ctx, StateRunning, ""); err != nil {
		return nil, err
	}
	return run.advance(ctx)
}

// execution is the per-instance mutable state of one Execute call. It is
// confined to a single goroutine and is never shared with a step: a step sees
// only an [Env] value.
type execution struct {
	exec   *Executor
	inst   *Instance
	plan   *Plan
	facts  Facts
	seq    int64
	result *ExecutionResult

	// reserved records, in execution order, the reserve steps whose attempt
	// was journalled as started. Compensation walks it in reverse and
	// includes steps that failed or whose outcome is unknown, not only those
	// that succeeded.
	reserved []Step
}

func (x *execution) advance(ctx context.Context) (*ExecutionResult, error) {
	// --- Phases with no effects: VALIDATE .. GATE -------------------------
	var requirements []Requirement

	for _, phase := range effectFreePhases {
		for _, step := range x.plan.InPhase(phase) {
			res, err := x.attempt(ctx, step, attemptOptions{})
			if err != nil {
				return x.failPreCommit(ctx, step, err)
			}

			switch res.Outcome {
			case OutcomeReject:
				return x.reject(ctx, step, res)

			case OutcomeRequire:
				// I2: collect, do not suspend yet. Approvers should see the
				// full picture at once, not a series of surprises.
				requirements = append(requirements, *res.Requirement)

			case OutcomeSkip:
				x.result.Skipped[step.Spec().ID] = res.Message

			case OutcomeOK:
				x.facts = x.facts.With(res.Facts)
			}
			x.result.Warnings = append(x.result.Warnings, res.Warnings...)
		}
	}

	if len(requirements) > 0 {
		return x.suspend(ctx, requirements)
	}

	// --- RESERVE: compensatable effects ----------------------------------
	for _, step := range x.plan.InPhase(PhaseReserve) {
		// Journalled as started BEFORE the call, so that an attempt which
		// never records a result is detectable as an unknown outcome.
		x.reserved = append(x.reserved, step)
		res, err := x.attempt(ctx, step, attemptOptions{journalStart: true})
		if err != nil {
			return x.compensate(ctx, step, "", err)
		}
		switch res.Outcome {
		case OutcomeReject:
			return x.compensate(ctx, step, res.Code, nil)
		case OutcomeSkip:
			x.result.Skipped[step.Spec().ID] = res.Message
		case OutcomeOK:
			x.facts = x.facts.With(res.Facts)
		case OutcomeRequire:
			// I2 again: a reserve step cannot ask for a decision, because
			// suspending here would hold a reservation for days.
			return x.compensate(ctx, step, "", fmt.Errorf(
				"operation: step %q requested a decision in the reserve phase", step.Spec().ID,
			))
		}
		x.result.Warnings = append(x.result.Warnings, res.Warnings...)
	}

	// --- COMMIT: one atomic transaction ----------------------------------
	return x.commit(ctx)
}

// commit runs every COMMIT step, enqueues the dispatch tasks and writes the
// state change in ONE transaction (I3). On any failure the transaction rolls
// back and the reservations are released; once it has returned successfully
// nothing is ever compensated (I4).
func (x *execution) commit(ctx context.Context) (*ExecutionResult, error) {
	commitSteps := x.plan.InPhase(PhaseCommit)
	dispatchSteps := x.plan.InPhase(PhaseDispatch)

	// With no dispatch work outstanding the operation is finished the moment
	// it commits; with dispatch tasks it is `committed` and the relay owns the
	// transition to `succeeded`.
	finalState := StateSucceeded
	if len(dispatchSteps) > 0 {
		finalState = StateCommitted
	}

	committedFacts := x.facts
	var tasks []DispatchTask
	var journal []Attempt

	txErr := x.exec.tx.WithTx(ctx, func(txCtx context.Context) error {
		// Work on a local copy: if the transaction rolls back, the facts a
		// commit step produced must not survive into the compensation path.
		facts := x.facts
		tasks = tasks[:0]
		journal = journal[:0]

		for _, step := range commitSteps {
			sp := step.Spec()
			env := x.env(sp, true)
			started := x.newAttempt(sp, EventStarted, nil)
			if err := x.exec.store.AppendAttempt(txCtx, started); err != nil {
				return fmt.Errorf("journal commit start for %q: %w", sp.ID, err)
			}

			res, err := runStep(txCtx, step, env)
			if err != nil {
				// A commit step always aborts (enforced at registration).
				return fmt.Errorf("commit step %q: %w", sp.ID, err)
			}
			switch res.Outcome {
			case OutcomeOK:
			case OutcomeSkip:
				// Legitimate: a commit participant that does not apply to
				// this input. Recorded, not silently dropped.
			default:
				return fmt.Errorf(
					"commit step %q returned outcome %s; only ok and skip are valid in the commit phase",
					sp.ID, res.Outcome,
				)
			}
			if err := validateOutput(sp, res.Facts); err != nil {
				return err
			}
			facts = facts.With(res.Facts)

			ev := EventOK
			if res.Outcome == OutcomeSkip {
				ev = EventSkip
			}
			if err := x.exec.store.AppendAttempt(txCtx, x.newAttempt(sp, ev, resultDetail(res))); err != nil {
				return fmt.Errorf("journal commit result for %q: %w", sp.ID, err)
			}
			journal = append(journal, started)
		}

		// Dispatch tasks are written with the commit, so a crash immediately
		// afterwards loses nothing: the relay finds them already durable.
		for _, step := range dispatchSteps {
			sp := step.Spec()
			payload, err := json.Marshal(dispatchPayload{
				OperationKey: x.inst.Key,
				StepID:       sp.ID,
				StepVersion:  sp.Version,
				Subject:      x.inst.Subject,
				Facts:        facts.Snapshot(),
			})
			if err != nil {
				return fmt.Errorf("encode dispatch payload for %q: %w", sp.ID, err)
			}
			task := DispatchTask{
				EffectKey:   effectKey(x.inst.ID, sp.ID),
				OperationID: x.inst.ID,
				TenantID:    x.inst.TenantID,
				StepID:      sp.ID,
				Subject:     x.inst.Subject,
				Payload:     payload,
			}
			if err := x.exec.dispatch.Enqueue(txCtx, task); err != nil {
				return fmt.Errorf("enqueue dispatch task %q: %w", task.EffectKey, err)
			}
			tasks = append(tasks, task)
		}

		// Fenced: refuses if anything advanced this instance meanwhile.
		version, err := x.exec.store.Transition(txCtx, StateTransition{
			OperationID: x.inst.ID,
			TenantID:    x.inst.TenantID,
			FromVersion: x.inst.Version,
			To:          finalState,
		})
		if err != nil {
			return err
		}
		x.inst.Version = version
		x.inst.State = finalState
		committedFacts = facts
		return nil
	})

	if txErr != nil {
		// Nothing was committed: the transaction rolled back as one unit.
		// Release the reservations.
		return x.compensate(ctx, nil, "", txErr)
	}

	x.facts = committedFacts
	x.result.State = finalState
	x.result.Facts = committedFacts
	x.result.DispatchTasks = tasks
	return x.result, nil
}

// dispatchPayload is the body of an outbox task. It carries the facts rather
// than a reference to them, so a consumer never has to read back an
// operation's state to act.
type dispatchPayload struct {
	OperationKey OperationKey               `json:"operation_key"`
	StepID       string                     `json:"step_id"`
	StepVersion  int                        `json:"step_version"`
	Subject      Subject                    `json:"subject"`
	Facts        map[string]json.RawMessage `json:"facts"`
}

// -------------------------------------------------------------------------
// Attempts
// -------------------------------------------------------------------------

type attemptOptions struct {
	// journalStart writes a "started" entry before invoking the step. Set
	// for every step that can produce an effect.
	journalStart bool
}

// attempt runs one step attempt and journals its result synchronously.
func (x *execution) attempt(ctx context.Context, step Step, opts attemptOptions) (Result, error) {
	sp := step.Spec()

	if opts.journalStart {
		if err := x.journal(ctx, x.newAttempt(sp, EventStarted, nil)); err != nil {
			return Result{}, err
		}
	}

	res, err := runStep(ctx, step, x.env(sp, false))
	if err != nil {
		jerr := x.journal(ctx, x.newAttempt(sp, EventError, map[string]any{"error": err.Error()}))
		if jerr != nil {
			return Result{}, errors.Join(err, jerr)
		}
		// on_error=continue applies to a malfunction, and only where the
		// registry allowed it — never to a control and never in commit.
		if sp.OnError == Continue {
			x.result.Warnings = append(x.result.Warnings,
				fmt.Sprintf("%s: step malfunctioned and was skipped: %v", sp.ID, err))
			return Skip("step malfunctioned; on_error=continue"), nil
		}
		return Result{}, err
	}

	if err := validateOutput(sp, res.Facts); err != nil {
		if jerr := x.journal(ctx, x.newAttempt(sp, EventError, map[string]any{"error": err.Error()})); jerr != nil {
			return Result{}, errors.Join(err, jerr)
		}
		return Result{}, err
	}

	if res.Outcome == OutcomeRequire {
		if !sp.Phase.Suspendable() || (sp.Phase != PhaseCheck && sp.Phase != PhaseGate) {
			err := fmt.Errorf(
				"operation: step %q returned require in phase %s; require is valid only in check and gate",
				sp.ID, sp.Phase,
			)
			if jerr := x.journal(ctx, x.newAttempt(sp, EventError, map[string]any{"error": err.Error()})); jerr != nil {
				return Result{}, errors.Join(err, jerr)
			}
			return Result{}, err
		}
		if res.Requirement.ExpiresIn <= 0 {
			err := fmt.Errorf(
				"operation: step %q required decision %q with no expiry; every requirement must expire",
				sp.ID, res.Requirement.ID,
			)
			if jerr := x.journal(ctx, x.newAttempt(sp, EventError, map[string]any{"error": err.Error()})); jerr != nil {
				return Result{}, errors.Join(err, jerr)
			}
			return Result{}, err
		}
	}

	if err := x.journal(ctx, x.newAttempt(sp, eventFor(res.Outcome), resultDetail(res))); err != nil {
		return Result{}, err
	}
	return res, nil
}

// runStep invokes a step under its declared timeout and converts a panic into
// an error. A panicking step is a malfunction like any other: it must not take
// the process down, and — crucially — it must not be treated as passed (I5).
func runStep(ctx context.Context, step Step, env Env) (res Result, err error) {
	sp := step.Spec()
	attemptCtx, cancel := context.WithTimeout(ctx, sp.Timeout)
	defer cancel()

	defer func() {
		if r := recover(); r != nil {
			res = Result{}
			err = fmt.Errorf("operation: step %q panicked: %v", sp.ID, r)
		}
	}()

	res, err = step.Run(attemptCtx, env)
	if err != nil {
		return Result{}, err
	}
	if res.Outcome == OutcomeInvalid {
		// A zero Result is not a pass.
		return Result{}, fmt.Errorf("operation: step %q returned no outcome", sp.ID)
	}
	if res.Outcome == OutcomeReject && res.Code == "" {
		return Result{}, fmt.Errorf("operation: step %q rejected with no code", sp.ID)
	}
	if res.Outcome == OutcomeRequire && res.Requirement == nil {
		return Result{}, fmt.Errorf("operation: step %q returned require with no requirement", sp.ID)
	}
	if err := attemptCtx.Err(); err != nil {
		// The step returned, but its deadline had already passed: its result
		// cannot be trusted, least of all a control's.
		return Result{}, fmt.Errorf("operation: step %q exceeded its %s timeout: %w", sp.ID, sp.Timeout, err)
	}
	return res, nil
}

func eventFor(o Outcome) AttemptEvent {
	switch o {
	case OutcomeOK:
		return EventOK
	case OutcomeSkip:
		return EventSkip
	case OutcomeReject:
		return EventReject
	case OutcomeRequire:
		return EventRequire
	default:
		return EventError
	}
}

func resultDetail(res Result) map[string]any {
	d := map[string]any{}
	if res.Code != "" {
		d["code"] = res.Code
	}
	if res.Message != "" {
		if res.Outcome == OutcomeSkip {
			d["reason"] = res.Message
		} else {
			d["message"] = res.Message
		}
	}
	if len(res.Warnings) > 0 {
		d["warnings"] = res.Warnings
	}
	if len(res.Facts) > 0 {
		names := make([]string, 0, len(res.Facts))
		for n := range res.Facts {
			names = append(names, n)
		}
		slices.Sort(names)
		d["facts"] = names
	}
	if res.Requirement != nil {
		d["requirement"] = res.Requirement.ID
		d["digest"] = res.Requirement.Digest.String()
	}
	return d
}

func (x *execution) env(sp Spec, inTx bool) Env {
	return Env{
		OperationID: x.inst.ID,
		TenantID:    x.inst.TenantID,
		InitiatorID: x.inst.InitiatorID,
		Key:         x.inst.Key,
		Subject:     x.inst.Subject,
		Input:       x.inst.Input,
		Facts:       x.facts,
		EffectKey:   effectKey(x.inst.ID, sp.ID),
		StepID:      sp.ID,
		Phase:       sp.Phase,
		inTx:        inTx,
		config:      x.inst.Config,
	}
}

func (x *execution) newAttempt(sp Spec, event AttemptEvent, detail map[string]any) Attempt {
	x.seq++
	if detail == nil {
		detail = map[string]any{}
	}
	return Attempt{
		OperationID: x.inst.ID,
		TenantID:    x.inst.TenantID,
		Seq:         x.seq,
		StepID:      sp.ID,
		StepVersion: sp.Version,
		Phase:       sp.Phase,
		Event:       event,
		Detail:      detail,
		OccurredAt:  x.exec.now().UTC(),
	}
}

// journal writes one entry synchronously, in its own transaction.
func (x *execution) journal(ctx context.Context, a Attempt) error {
	err := x.exec.tx.WithTx(ctx, func(txCtx context.Context) error {
		return x.exec.store.AppendAttempt(txCtx, a)
	})
	if err != nil {
		return fmt.Errorf("operation: journal %s for %q: %w", a.Event, a.StepID, err)
	}
	return nil
}

// -------------------------------------------------------------------------
// Terminal paths
// -------------------------------------------------------------------------

func (x *execution) transition(ctx context.Context, to State, code string) error {
	return x.exec.tx.WithTx(ctx, func(txCtx context.Context) error {
		version, err := x.exec.store.Transition(txCtx, StateTransition{
			OperationID: x.inst.ID,
			TenantID:    x.inst.TenantID,
			FromVersion: x.inst.Version,
			To:          to,
			ErrorCode:   code,
		})
		if err != nil {
			return err
		}
		x.inst.Version = version
		x.inst.State = to
		return nil
	})
}

// reject ends the operation on business grounds. Nothing has been reserved —
// a rejection in an effect-free phase cannot have left anything behind.
func (x *execution) reject(ctx context.Context, step Step, res Result) (*ExecutionResult, error) {
	if err := x.transition(ctx, StateRejected, res.Code); err != nil {
		return nil, err
	}
	x.result.State = StateRejected
	x.result.Code = res.Code
	x.result.Message = res.Message
	x.result.RejectedBy = step.Spec().ID
	x.result.Facts = x.facts
	return x.result, nil
}

// failPreCommit ends the operation after a malfunction before RESERVE. There
// is nothing to compensate, so this is a plain terminal transition.
func (x *execution) failPreCommit(ctx context.Context, step Step, cause error) (*ExecutionResult, error) {
	if err := x.transition(ctx, StateFailed, "STEP_FAILED"); err != nil {
		return nil, errors.Join(cause, err)
	}
	x.result.State = StateFailed
	x.result.Code = "STEP_FAILED"
	x.result.Message = cause.Error()
	x.result.RejectedBy = step.Spec().ID
	x.result.Facts = x.facts
	return x.result, cause
}

// suspend records the requirements and the suspended state in one transaction
// (I2, I6) and returns. Nothing is reserved and nothing is committed.
func (x *execution) suspend(ctx context.Context, reqs []Requirement) (*ExecutionResult, error) {
	now := x.exec.now().UTC()
	persisted := make([]PersistedRequirement, 0, len(reqs))
	for _, r := range reqs {
		persisted = append(persisted, PersistedRequirement{
			Requirement: r,
			ExpiresAt:   now.Add(r.ExpiresIn),
		})
	}

	err := x.exec.tx.WithTx(ctx, func(txCtx context.Context) error {
		if err := x.exec.store.SaveRequirements(txCtx, x.inst.ID, x.inst.TenantID, persisted); err != nil {
			return err
		}
		version, err := x.exec.store.Transition(txCtx, StateTransition{
			OperationID: x.inst.ID,
			TenantID:    x.inst.TenantID,
			FromVersion: x.inst.Version,
			To:          StateSuspended,
		})
		if err != nil {
			return err
		}
		x.inst.Version = version
		x.inst.State = StateSuspended
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("operation: suspend %s: %w", x.inst.ID, err)
	}

	x.result.State = StateSuspended
	x.result.Requirements = reqs
	x.result.Facts = x.facts
	return x.result, nil
}

// compensate releases every reservation whose attempt was journalled as
// started, in reverse order, then ends the operation.
//
// It deliberately includes attempts that failed and attempts whose outcome is
// unknown: a reserve call that timed out may well have succeeded on the far
// side, and leaving that effect behind is how reservations are orphaned.
//
// cause distinguishes a business refusal (ending as rejected) from a
// malfunction (ending as failed). A compensation that cannot complete ends as
// needs_intervention, which requires a person.
func (x *execution) compensate(ctx context.Context, step Step, rejectCode string, cause error) (*ExecutionResult, error) {
	if err := x.transition(ctx, StateCompensating, ""); err != nil {
		return nil, errors.Join(cause, err)
	}

	// Compensation runs under its own deadline, detached from the client
	// request: the client may well have given up, but the reservation still
	// has to be released.
	compCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationBudget)
	defer cancel()

	exhausted := false
	for i := len(x.reserved) - 1; i >= 0; i-- {
		s := x.reserved[i]
		sp := s.Spec()
		c, ok := s.(Compensator)
		if !ok {
			// Unreachable: the registry refuses a reserve step with no
			// compensator. Recorded rather than ignored in case it ever is.
			exhausted = true
			_ = x.journal(ctx, x.newAttempt(sp, EventCompensated, map[string]any{
				"error": "step is not a Compensator",
			}))
			continue
		}

		err := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("compensator panicked: %v", r)
				}
			}()
			stepCtx, stepCancel := context.WithTimeout(compCtx, sp.Timeout)
			defer stepCancel()
			return c.Compensate(stepCtx, x.env(sp, false))
		}()

		detail := map[string]any{"effect_key": effectKey(x.inst.ID, sp.ID)}
		if err != nil {
			// One failed compensation must not stop the others.
			exhausted = true
			detail["error"] = err.Error()
		} else {
			detail["released"] = true
		}
		if jerr := x.journal(ctx, x.newAttempt(sp, EventCompensated, detail)); jerr != nil {
			exhausted = true
		}
	}

	final, code := StateFailed, "STEP_FAILED"
	switch {
	case exhausted:
		final, code = StateNeedsIntervention, "COMPENSATION_EXHAUSTED"
	case rejectCode != "":
		final, code = StateRejected, rejectCode
	}

	if err := x.transition(ctx, final, code); err != nil {
		return nil, errors.Join(cause, err)
	}

	x.result.State = final
	x.result.Code = code
	x.result.Facts = x.facts
	if step != nil {
		x.result.RejectedBy = step.Spec().ID
	}
	if cause != nil {
		x.result.Message = cause.Error()
		return x.result, cause
	}
	return x.result, nil
}

// compensationBudget bounds the whole compensation sweep. Individual
// compensators are additionally bounded by their own step timeout.
const compensationBudget = 2 * time.Minute

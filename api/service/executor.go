package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"awo.so/awo/auth"
	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	"awo.so/awo/idempotency"
	"awo.so/awo/runtime"
	"awo.so/awo/runtime/tenant"
)

// Operation is what the caller is asking the executor to do.
//
// Typed rather than a free string: the executor branches on this to decide
// which checks apply, and a misspelled string would silently take the custom
// path — skipping the lifecycle and field-role checks a real operation needs.
// A custom action carries its name in [Command.Action] instead, where it is
// resolved against the compiled schema and refused if absent.
type Operation string

// maxIdempotencyKeyLen bounds the stored key, matching the column width.
const maxIdempotencyKeyLen = 255

const (
	OpCreate Operation = "create"
	OpUpdate Operation = "update"
	OpDelete Operation = "delete"
	// OpAction invokes a declared custom action, including a lifecycle
	// transition such as submit, cancel or amend. The action's own
	// declaration says which it is; see def.ActionKind.
	OpAction Operation = "action"
)

// Command describes one execution.
//
// Tenant and actor are deliberately NOT fields. They are read from the
// authenticated context inside Execute, because a command struct that can
// carry them is a command struct a caller can forge, and "the executor is
// the single enforcement boundary" would then depend on every caller
// populating it honestly.
type Command struct {
	// Entity is the qualified entity name.
	Entity string

	// Operation is what to do. Required.
	Operation Operation

	// Action is the declared action name, required for OpAction and ignored
	// otherwise.
	Action string

	// ID is the target record. Required for everything but OpCreate.
	ID uuid.UUID

	// Data is the caller's input payload.
	Data map[string]any

	// ExpectedRowVersion is the version the caller believes the record
	// holds. Required for OpUpdate, OpDelete and any OpAction that changes
	// state; nil otherwise. See [runtime.ConflictError].
	ExpectedRowVersion *int64

	// IdempotencyKey, when set, makes a repeat of this command produce one
	// effect (K1-2). Optional.
	IdempotencyKey string

	// Body is the raw request body, used for the idempotency fingerprint of
	// a custom action whose input is not a decoded map. Optional.
	Body []byte
}

// Result is what an execution produced.
type Result struct {
	// Record is the resulting record. Nil for a delete.
	Record *def.EntityRecord

	// ActionResult is the custom handler's own return value, for OpAction.
	ActionResult *def.ActionResult

	// Replayed is true when this result came from a stored idempotency
	// record rather than fresh execution.
	Replayed bool

	// StatusCode is the HTTP status the original execution produced. Set
	// only on a replay, where it has to be reproduced rather than re-derived.
	StatusCode int
}

// Executor is the single enforcement boundary for document mutations.
//
// # Why one executor
//
// Before this, each mutation path enforced its own subset: the HTTP handler
// checked permissions via middleware, EntityService opened the transaction
// and wrote audit and outbox rows, the repository checked row_version, and a
// custom action handler enforced whatever its module remembered to. Nothing
// enforced lifecycle or field roles anywhere. A caller reaching the service
// from a background job, an internal service or a future integration got a
// different set of guarantees than one arriving over HTTP — which is the
// defect, not the duplication.
//
// # What it reuses rather than reimplements
//
// Authorization is auth.PolicyEvaluator, unchanged. Transactions are
// EntityService.WithTx, which is reentrant, so the nested Create/Update/
// Delete join this transaction rather than opening another. Audit and outbox
// writes stay inside EntityService where they already are. Idempotency is
// K1-2's store, called with the same Identity shape. The executor adds the
// checks nothing owned — operation availability, lifecycle, field roles —
// and the ordering that makes the rest reliable.
type Executor struct {
	schema  *compiler.EntitySchema
	svc     *EntityService
	authz   auth.PolicyEvaluator
	idem    idempotency.Store
	actions *ActionContextFactory
}

// NewExecutor builds an executor for one entity.
//
// authz may be nil only where the surrounding router already refused to
// mount an unprotected API (see router.RegisterOptions.Validate); a nil
// evaluator here means authorization is enforced by that refusal rather than
// skipped. idem may be nil, in which case a command carrying an idempotency
// key is refused rather than executed unguarded.
func NewExecutor(schema *compiler.EntitySchema, svc *EntityService) *Executor {
	if schema == nil || svc == nil {
		panic("service.NewExecutor: schema and svc must not be nil")
	}
	return &Executor{schema: schema, svc: svc}
}

// WithAuthz attaches the policy evaluator.
func (x *Executor) WithAuthz(a auth.PolicyEvaluator) *Executor { x.authz = a; return x }

// WithIdempotency attaches the idempotency store.
func (x *Executor) WithIdempotency(s idempotency.Store) *Executor { x.idem = s; return x }

// WithActions attaches the shared ActionContextFactory, which builds the
// runtime a custom handler receives. Reused rather than rebuilt so an action
// can still reach other entities exactly as before.
func (x *Executor) WithActions(f *ActionContextFactory) *Executor { x.actions = f; return x }

// Execute runs the pipeline.
//
// # Ordering, and why
//
// Steps 1-5 run before any transaction opens, because refusing a request
// needs no transaction and holding one open across an authorization check
// costs a connection for no benefit. Everything from 6 onward is inside one
// transaction, so the claim, the mutation, its audit record, its outbox
// event and the stored result commit or roll back together.
//
//  1. Resolve the authenticated actor — from context, never the command.
//  2. Resolve tenant context — likewise.
//  3. Resolve the operation against the compiled schema.
//  4. Check the operation is available for this entity's profile.
//  5. Authorize.
//  6. Begin or join the transaction.
//  7. Claim the idempotency key, if any.
//  8. Load and lock the current record (not for create).
//  9. Check row_version.
//  10. Check lifecycle state against the action's From set.
//  11. Check field roles against the attempted operation.
//  12. Perform the mutation, which runs business validation, hooks, audit
//     and outbox inside this same transaction.
//  13. Apply the state transition, for a lifecycle action.
//  14. Complete the idempotency record.
//  15. Commit.
//
// Steps 9-11 sit after the locked load because each needs the record's
// current state, and before the mutation because each is a refusal: doing
// them afterwards would mean rolling back work that should never have
// started.
func (x *Executor) Execute(ctx context.Context, cmd Command) (*Result, error) {
	// 1-2. Security-sensitive identity comes from the authenticated context.
	actor, err := x.resolveActor(ctx)
	if err != nil {
		return nil, err
	}
	tc, ok := tenant.TryFromContext(ctx)
	if !ok {
		return nil, &runtime.BusinessError{
			Code:    "execution.no_tenant",
			Message: "no tenant context: every mutation is tenant-scoped",
			Status:  500,
		}
	}

	// 3-4. Resolve and check availability.
	action, err := x.resolveOperation(cmd)
	if err != nil {
		return nil, err
	}

	// 5. Authorize, before anything is read or written.
	if err := x.authorize(ctx, cmd, action); err != nil {
		return nil, err
	}

	var result Result
	txErr := x.svc.WithTx(ctx, func(txCtx context.Context) error {
		// 7. Idempotency. Claimed first so a duplicate costs nothing further.
		var (
			claimed bool
			ident   idempotency.Identity
		)
		if cmd.IdempotencyKey != "" {
			outcome, rec, err := x.claim(txCtx, cmd, tc.TenantID, actor)
			if err != nil {
				return err
			}
			switch outcome {
			case idempotency.OutcomeReplay:
				result.Replayed = true
				result.StatusCode = rec.StatusCode
				result.Record = decodeStoredRecord(rec.Result)
				return nil
			case idempotency.OutcomeConflict:
				return &runtime.ConflictError{
					EntityName: x.schema.QualifiedName,
					ID:         cmd.IdempotencyKey,
				}
			case idempotency.OutcomeInProgress:
				return &runtime.BusinessError{
					Code:    "idempotency.in_progress",
					Message: "a request with this key is still being processed; retry shortly",
					Status:  409,
				}
			}
			claimed = true
			ident = x.identity(cmd, tc.TenantID, actor)
		}

		// 8. Load and lock, for everything that targets an existing record.
		var current *def.EntityRecord
		if cmd.Operation != OpCreate {
			current, err = x.svc.repo.Get(txCtx, cmd.ID, driver.WithForUpdate())
			if err != nil {
				return err
			}
		}

		// 9-11. Refusals, each needing the record as it now stands.
		if err := x.checkRowVersion(cmd, action, current); err != nil {
			return err
		}
		if err := x.checkLifecycle(cmd, action, current); err != nil {
			return err
		}
		if err := x.checkFieldRoles(cmd); err != nil {
			return err
		}

		// 12-13. Mutate. EntityService.WithTx is reentrant, so each of these
		// joins this transaction and writes its audit and outbox rows in it.
		if err := x.mutate(txCtx, cmd, action, actor, current, &result); err != nil {
			return err
		}

		// 14. Record the result against the claim.
		if claimed {
			body, err := json.Marshal(resultPayload(&result))
			if err != nil {
				return fmt.Errorf("execution: encode idempotent result: %w", err)
			}
			return x.idem.Complete(txCtx, ident, successStatus(cmd.Operation), body)
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return &result, nil
}

func (x *Executor) resolveActor(ctx context.Context) (*def.Actor, error) {
	viewer, ok := auth.TryViewerFromContext(ctx)
	if !ok || viewer == nil {
		return nil, &runtime.PermissionError{
			Action:     "execute",
			EntityName: x.schema.QualifiedName,
		}
	}
	return &def.Actor{UserID: viewer.UserID(), TenantID: viewer.TenantID()}, nil
}

// resolveOperation returns the declared action for OpAction, or nil for the
// generic operations, and refuses anything this entity does not offer.
func (x *Executor) resolveOperation(cmd Command) (*def.ActionDef, error) {
	switch cmd.Operation {
	case OpCreate, OpUpdate, OpDelete:
		if cmd.Operation != OpCreate && cmd.ID == uuid.Nil {
			return nil, &runtime.InvalidOperationError{
				EntityName: x.schema.QualifiedName,
				Operation:  string(cmd.Operation),
				Reason:     "a record id is required",
			}
		}
		// No profile-specific rule here. The approved K1-1 contract limits
		// initial profile behaviour to Document and Master; an earlier draft
		// refused update and delete on ProfileTransaction, which is a
		// plausible reading of that profile's meaning but not an approved
		// one. All seven profiles are recognised and compile; only Document
		// and Master carry behaviour, and the rest wait for a decision.
		return nil, nil
	case OpAction:
		if cmd.Action == "" {
			return nil, &runtime.InvalidOperationError{
				EntityName: x.schema.QualifiedName,
				Operation:  "action",
				Reason:     "no action name given",
			}
		}
		a, ok := x.schema.ActionsByName[cmd.Action]
		if !ok {
			return nil, &runtime.InvalidOperationError{
				EntityName: x.schema.QualifiedName,
				Operation:  cmd.Action,
				Reason:     "no such action is declared",
			}
		}
		if cmd.ID == uuid.Nil {
			return nil, &runtime.InvalidOperationError{
				EntityName: x.schema.QualifiedName,
				Operation:  cmd.Action,
				Reason:     "a record id is required",
			}
		}
		return &a, nil
	default:
		return nil, &runtime.InvalidOperationError{
			EntityName: x.schema.QualifiedName,
			Operation:  string(cmd.Operation),
			Reason:     "unknown operation",
		}
	}
}

// authorize asks the policy evaluator, using the same object/action pair the
// router's middleware uses, so there is one authorization model rather than
// two that can drift.
func (x *Executor) authorize(ctx context.Context, cmd Command, action *def.ActionDef) error {
	if x.authz == nil {
		return nil // the router refuses to mount without an evaluator
	}
	viewer, ok := auth.TryViewerFromContext(ctx)
	if !ok || viewer == nil {
		return &runtime.PermissionError{Action: string(cmd.Operation), EntityName: x.schema.QualifiedName}
	}
	if viewer.IsPlatformAdmin() {
		return nil
	}

	verb := string(cmd.Operation)
	switch cmd.Operation {
	case OpUpdate:
		verb = "write"
	case OpAction:
		verb = action.Name
	}
	allowed, err := x.authz.CanPerform(ctx, viewer, x.schema.PermissionNamespace, verb)
	if err != nil {
		return err
	}
	if !allowed {
		return &runtime.PermissionError{Action: verb, EntityName: x.schema.QualifiedName}
	}
	return nil
}

func (x *Executor) claim(
	ctx context.Context, cmd Command, tenantID uuid.UUID, actor *def.Actor,
) (idempotency.Outcome, *idempotency.Record, error) {
	if x.idem == nil {
		return idempotency.OutcomeClaimed, nil, &runtime.BusinessError{
			Code:    "idempotency.not_configured",
			Message: "this server cannot honour an idempotency key",
			Status:  501,
		}
	}
	// Bound the key before it reaches the database. The column is
	// VARCHAR(255); an overlong key must come back as a stated limit rather
	// than a driver error the caller cannot act on.
	if len(cmd.IdempotencyKey) > maxIdempotencyKeyLen {
		return idempotency.OutcomeClaimed, nil, &runtime.ValidationError{
			Fields: map[string]string{
				"X-Idempotency-Key": fmt.Sprintf("must be at most %d characters", maxIdempotencyKeyLen),
			},
		}
	}
	hash := idempotency.Fingerprint(cmd.Data)
	if len(cmd.Data) == 0 && len(cmd.Body) > 0 {
		hash = idempotency.FingerprintJSON(cmd.Body)
	}
	return x.idem.Claim(ctx, x.identity(cmd, tenantID, actor), hash, idempotency.DefaultTTL)
}

// identity scopes the key by tenant, actor and operation — see
// idempotency.Identity for why each part is load-bearing. The operation
// includes the action name, so the same key against submit and cancel are
// different requests.
func (x *Executor) identity(cmd Command, tenantID uuid.UUID, actor *def.Actor) idempotency.Identity {
	op := x.schema.QualifiedName + ":" + string(cmd.Operation)
	if cmd.Operation == OpAction {
		op += ":" + cmd.Action
	}
	return idempotency.Identity{
		TenantID:  tenantID,
		ActorID:   actor.UserID,
		Operation: op,
		Key:       cmd.IdempotencyKey,
	}
}

// checkRowVersion requires an expectation for anything that changes an
// existing record.
//
// Fail-closed: a missing expectation is refused rather than treated as "no
// opinion", because defaulting it would silently restore last-write-wins for
// any caller that forgot the field.
func (x *Executor) checkRowVersion(cmd Command, action *def.ActionDef, current *def.EntityRecord) error {
	if cmd.Operation == OpCreate || current == nil {
		return nil
	}
	// An action that declares no transition does not change the record
	// itself, so demanding an expectation from it would refuse every
	// side-effect-only action — sending a document, recalculating a cached
	// total — for a race it cannot lose. A value supplied anyway is still
	// honoured below.
	//
	// This leaves a gap the executor cannot close here: a custom handler
	// that writes through ActionContext.Repo bypasses the expectation,
	// because def.ActionEntityRepo carries none (see action_repo.go).
	// Recorded rather than papered over.
	if action != nil && action.To == "" && cmd.ExpectedRowVersion == nil {
		return nil
	}
	if cmd.ExpectedRowVersion == nil {
		return &runtime.ValidationError{Fields: map[string]string{
			"row_version": "required: send the row_version you read, so a concurrent change is detected",
		}}
	}
	if *cmd.ExpectedRowVersion != current.RowVersion {
		return &runtime.ConflictError{
			EntityName: x.schema.QualifiedName,
			ID:         cmd.ID.String(),
			Expected:   *cmd.ExpectedRowVersion,
			Actual:     current.RowVersion,
		}
	}
	return nil
}

// checkLifecycle refuses an action whose declared From set does not include
// the document's current state.
//
// This is what makes "a submit cannot be applied twice" true without each
// module remembering to check: the declaration says where the action
// applies, and the executor compares it against the row it just locked.
func (x *Executor) checkLifecycle(cmd Command, action *def.ActionDef, current *def.EntityRecord) error {
	if action == nil || len(action.From) == 0 || current == nil {
		return nil
	}
	stateField, ok := x.schema.FieldRoles[def.RoleState]
	if !ok {
		// The compiler refuses a transition on an entity with no state
		// field, so this is unreachable from a compiled schema.
		return nil
	}
	currentState := current.GetString(stateField)
	for _, from := range action.From {
		if from == currentState {
			return nil
		}
	}
	return &runtime.InvalidTransitionError{
		EntityName: x.schema.QualifiedName,
		ID:         cmd.ID.String(),
		Operation:  action.Name,
		From:       currentState,
		Allowed:    action.From,
	}
}

// checkFieldRoles refuses a payload that writes a field its role protects.
func (x *Executor) checkFieldRoles(cmd Command) error {
	if len(cmd.Data) == 0 {
		return nil
	}
	entity := x.schema.QualifiedName

	// State: only a declared transition moves it. A client sending the state
	// as a field value would otherwise bypass every From check — which is
	// exactly how a document gets submitted without passing its gate.
	if field, ok := x.schema.FieldRoles[def.RoleState]; ok {
		if _, writing := cmd.Data[field]; writing {
			return &runtime.FieldRoleError{
				EntityName: entity,
				FieldName:  field,
				Role:       string(def.RoleState),
				Operation:  x.operationLabel(cmd),
				Reason: "lifecycle state changes through a declared action, not by sending the " +
					"field; sending it directly would skip the transition's own checks",
			}
		}
	}

	// Number: a generated identifier is set once. An externally supplied one
	// is legitimate at creation — an imported document already carrying its
	// number — but renumbering an existing document breaks every reference
	// to it, inside the system and outside.
	if field, ok := x.schema.FieldRoles[def.RoleNumber]; ok {
		if _, writing := cmd.Data[field]; writing && cmd.Operation != OpCreate {
			return &runtime.FieldRoleError{
				EntityName: entity,
				FieldName:  field,
				Role:       string(def.RoleNumber),
				Operation:  x.operationLabel(cmd),
				Reason: "a document's identifier is assigned once; renumbering it would break " +
					"every reference to it",
			}
		}
	}

	return nil
}

func (x *Executor) operationLabel(cmd Command) string {
	if cmd.Operation == OpAction {
		return cmd.Action
	}
	return string(cmd.Operation)
}

// mutate performs the write. Each branch calls through EntityService, so
// validation, hooks, the audit record and the outbox event all happen where
// they already did — inside this transaction.
func (x *Executor) mutate(
	ctx context.Context, cmd Command, action *def.ActionDef,
	actor *def.Actor, current *def.EntityRecord, result *Result,
) error {
	switch cmd.Operation {
	case OpCreate:
		rec, err := x.svc.Create(ctx, cmd.Data, actor)
		if err != nil {
			return err
		}
		result.Record = rec
		return nil

	case OpUpdate:
		rec, err := x.svc.Update(ctx, cmd.ID, cmd.Data, actor, cmd.ExpectedRowVersion)
		if err != nil {
			return err
		}
		result.Record = rec
		return nil

	case OpDelete:
		return x.svc.Delete(ctx, cmd.ID, actor, cmd.ExpectedRowVersion)

	case OpAction:
		return x.runAction(ctx, cmd, action, actor, current, result)
	}
	return &runtime.InvalidOperationError{
		EntityName: x.schema.QualifiedName,
		Operation:  string(cmd.Operation),
		Reason:     "unknown operation",
	}
}

// runAction performs a declared action: the module's handler first, then the
// state transition the declaration asks for.
//
// The transition goes through EntityService.Update, so it produces an audit
// record and an outbox event exactly as any other change does — a lifecycle
// move is a mutation and must leave the same trail. It is applied after the
// handler so that a handler which refuses leaves the state untouched.
func (x *Executor) runAction(
	ctx context.Context, cmd Command, action *def.ActionDef,
	actor *def.Actor, current *def.EntityRecord, result *Result,
) error {
	if action.HandlerFunc != nil {
		if x.actions == nil {
			return &runtime.BusinessError{
				Code:    "execution.action_runtime_unavailable",
				Message: "no action runtime is configured",
				Status:  500,
			}
		}
		rt, err := x.actions.New(ctx, x.schema.QualifiedName, cmd.ID, actor)
		if err != nil {
			return err
		}
		res, err := action.HandlerFunc(&def.ActionContext{
			Ctx:      ctx,
			RecordID: cmd.ID,
			Actor:    actor,
			Body:     cmd.Body,
			Runtime:  rt,
		})
		if err != nil {
			return err
		}
		result.ActionResult = res
	}

	if action.To == "" {
		result.Record = current
		return nil
	}
	stateField, ok := x.schema.FieldRoles[def.RoleState]
	if !ok {
		return &runtime.InvalidOperationError{
			EntityName: x.schema.QualifiedName,
			Operation:  action.Name,
			Reason:     "the action declares a transition but the entity has no state field",
		}
	}
	// The executor writes the state field itself, under the one context that
	// authorises it. EntityService.Update refuses a state write otherwise —
	// from a caller's payload, from a custom handler writing through
	// ActionContext.Repo, or from any other direct caller — so this
	// declared transition is the only path that sets it.
	rec, err := x.svc.Update(withAuthorizedStateWrite(ctx), cmd.ID,
		map[string]any{stateField: action.To}, actor, cmd.ExpectedRowVersion)
	if err != nil {
		return err
	}
	result.Record = rec
	return nil
}

func successStatus(op Operation) int {
	if op == OpCreate {
		return 201
	}
	return 200
}

func resultPayload(r *Result) any {
	if r.Record == nil {
		return nil
	}
	out := map[string]any{
		"id":          r.Record.ID,
		"tenant_id":   r.Record.TenantID,
		"row_version": r.Record.RowVersion,
	}
	for k, v := range r.Record.Data {
		out[k] = v
	}
	for k, v := range r.Record.CustomFields {
		out[k] = v
	}
	return out
}

// decodeStoredRecord rebuilds enough of a record to answer a replay. It is
// deliberately lossy: a replay reproduces the original RESPONSE, not the
// record's current state, which may since have moved on.
func decodeStoredRecord(stored []byte) *def.EntityRecord {
	if len(stored) == 0 {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(stored, &payload); err != nil {
		return nil
	}
	rec := &def.EntityRecord{Data: map[string]any{}}
	for k, v := range payload {
		switch k {
		case "id":
			if s, ok := v.(string); ok {
				if id, err := uuid.Parse(s); err == nil {
					rec.ID = id
				}
			}
		case "tenant_id":
			if s, ok := v.(string); ok {
				if id, err := uuid.Parse(s); err == nil {
					rec.TenantID = id
				}
			}
		case "row_version":
			if n, ok := v.(float64); ok {
				rec.RowVersion = int64(n)
			}
		default:
			rec.Data[k] = v
		}
	}
	return rec
}

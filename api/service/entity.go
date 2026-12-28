// Package service provides the EntityService — the orchestration layer between
// HTTP handlers and the hook pipeline + repository. It is the canonical
// mutation pipeline for normal entity mutations (PHASE2_ARCHITECTURE_PLAN.md
// §6, ADR-025 §5):
//
//	RunBeforeCreate (validate, before hooks — outside TX)
//	  → repo.WithTx:
//	      PERSIST → RunAuditRecord (audit, ADR-017 policy) → RunAfterCreate
//	      (after hooks) → publishLifecycleEvent (durable outbox write,
//	      unconditional — ADR-025 §6) → publishWorkflowIntents (durable
//	      workflow-start intent(s) for any matching WorkflowTrigger, same
//	      transaction, same publisher — ADR-025 §4.D/§10/§14, Phase 2 Step 6)
//	  → COMMIT
//	  → (independently, after commit) outbox relay → WorkflowTriggerSubscriber
//	    → Temporal
//
// EntityService never calls Temporal directly. A workflow trigger firing is
// represented purely as a durable outbox event, exactly like a lifecycle
// event — there is no separate, non-durable, post-commit dispatch step.
//
// Module authors do not call this package directly. Handlers call it;
// custom actions receive pre-wired repositories via ActionContext.
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"awo.so/awo/audit"
	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	"awo.so/awo/events"
	"awo.so/awo/filter"
	"awo.so/awo/ioport"
	"awo.so/awo/runtime"
)

// EntityService orchestrates the full record lifecycle for one entity type.
type EntityService struct {
	schema       *compiler.EntitySchema
	repo         driver.EntityRepository[*def.EntityRecord]
	pipeline     *runtime.Pipeline
	publisher    events.Publisher         // durable outbox write for lifecycle events and workflow intents
	sanitizer    *audit.Sanitizer         // redacts Sensitive fields from outbox payloads
	linkResolver driver.LinkLabelResolver // resolves "<field>_label" for FieldTypeLink values; nil = raw id only
}

// Compile-time assertion that *EntityService satisfies ioport's own,
// deliberately narrow persistence dependency (Phase 2 Step 5) — ioport does
// not import this package, so this is the one place that would fail to
// build if CreateBatch's signature ever drifted from what ioport.Import
// requires.
var _ ioport.EntityBatchMutator = (*EntityService)(nil)

// NewEntityService creates an EntityService.
// The event publisher defaults to events.NoopPublisher{} (no outbox writes)
// and the sanitizer to audit.NewSanitizer() (compile-time Sensitive-field
// redaction, no runtime DB overrides) — override either via WithPublisher /
// WithSanitizer.
//
// There is no Temporal client parameter (Phase 2 Step 6): EntityService
// never calls Temporal directly — a matching WorkflowTrigger instead causes
// a durable workflow-start intent published through the same publisher
// lifecycle events use. Whatever dispatches those intents to Temporal (the
// outbox relay's WorkflowTriggerSubscriber) is wired independently, at
// process bootstrap, against the relay — not against EntityService.
func NewEntityService(
	schema *compiler.EntitySchema,
	repo driver.EntityRepository[*def.EntityRecord],
	pipeline *runtime.Pipeline,
) *EntityService {
	return &EntityService{
		schema:    schema,
		repo:      repo,
		pipeline:  pipeline,
		publisher: events.NoopPublisher{},
		sanitizer: audit.NewSanitizer(),
	}
}

// WithPublisher sets the transactional-outbox publisher used to emit durable
// domain events for Create/Update/Delete mutations, inside the same
// transaction as the mutation and audit write. A nil argument is ignored
// (the existing publisher, or the NoopPublisher{} default, is kept) so this
// method is always safe to chain.
func (s *EntityService) WithPublisher(pub events.Publisher) *EntityService {
	if pub != nil {
		s.publisher = pub
	}
	return s
}

// WithSanitizer overrides the sanitizer used to redact Sensitive fields from
// outbox event payloads before they are marshaled and published. A nil
// argument is ignored (the existing sanitizer, or the audit.NewSanitizer()
// default, is kept).
func (s *EntityService) WithSanitizer(sz *audit.Sanitizer) *EntityService {
	if sz != nil {
		s.sanitizer = sz
	}
	return s
}

// WithLinkResolver configures the resolver used to upgrade "<field>_label"
// from its raw-id fallback to a real display value for every FieldTypeLink
// field on records returned from Get/Query — see [driver.LinkLabelResolver].
// Get/Query always set "<field>_label" to the stringified id as a baseline
// (so generic UI layers can bind to it unconditionally); a resolver, when
// wired, upgrades that to the linked record's actual label. A nil argument
// is ignored (existing resolver, or none, is kept).
func (s *EntityService) WithLinkResolver(r driver.LinkLabelResolver) *EntityService {
	if r != nil {
		s.linkResolver = r
	}
	return s
}

// Create runs the full create lifecycle:
//  1. RunBeforeCreate (validation, defaults, before hooks)
//  2. repo.WithTx: INSERT + RunAuditRecord + RunAfterCreate + durable outbox
//     lifecycle event + durable workflow intent(s) for any matching
//     WorkflowTrigger, all inside the same transaction (ADR-025 §5, §10, §14
//     — Phase 2 Step 6: no direct Temporal call is ever made from this path)
func (s *EntityService) Create(ctx context.Context, data map[string]any, actor *def.Actor) (*def.EntityRecord, error) {
	var created *def.EntityRecord
	if err := s.repo.WithTx(ctx, func(txCtx context.Context) error {
		pctx := &runtime.CreateContext{
			Ctx:        txCtx,
			EntityName: s.schema.QualifiedName,
			Data:       data,
			Actor:      actor,
		}

		// Runs inside the transaction so that naming-series allocation —
		// which happens in this stage — commits or rolls back with the row it
		// numbers (K0-7). Allocated outside, a failed insert would burn the
		// number and leave a gap in a sequence that auditors read as a
		// deleted document.
		//
		// Before* hooks remain the legacy path in K0; they now run inside
		// this transaction as a consequence, which is strictly safer and
		// changes no hook's own contract.
		record, txErr := s.pipeline.RunBeforeCreate(pctx)
		if txErr != nil {
			return txErr
		}

		created, txErr = s.repo.Create(txCtx, driver.CreateInput{
			Data:         record.Data,
			CustomFields: record.CustomFields,
			Actor:        actor,
		})
		if txErr != nil {
			return txErr
		}
		// contrib/pgx.Repository.Create returns a freshly-scanned record with
		// no Meta populated at all (Phase 2 Step 7b finding) — RunAuditRecord
		// reads record.Meta.Actor to attribute the audit row, so it must be
		// set here, from the same actor already passed into CreateInput
		// above, before the audit write below.
		created.Meta.Actor = actor
		if txErr = s.pipeline.RunAuditRecord(txCtx, created, nil, created.Data); txErr != nil {
			return txErr
		}
		if txErr = s.pipeline.RunAfterCreate(txCtx, created); txErr != nil {
			return txErr
		}
		if txErr = s.publishLifecycleEvent(txCtx, events.EventCreated, created, actor); txErr != nil {
			return txErr
		}
		return s.publishWorkflowIntents(txCtx, def.EventOnCreate, created, actor)
	}); err != nil {
		return nil, err
	}

	return created, nil
}

// Update runs the full update lifecycle:
//  1. Get current record
//  2. RunBeforeUpdate (immutability, validation, before hooks)
//  3. repo.WithTx: UPDATE + RunAuditRecord + RunAfterUpdate + durable outbox
//     lifecycle event + durable workflow intent(s) for any matching
//     WorkflowTrigger, all inside the same transaction (ADR-025 §5, §10, §14)
//
// stateWriteKey marks a context in which writing the lifecycle state field is
// authorised.
//
// # Why the check lives here and not only in the executor
//
// Executor.checkFieldRoles refuses a state write from a caller's payload, but
// it only sees commands that reach the executor. A custom action handler
// writing through ActionContext.Repo calls EntityService.Update directly, and
// def.ActionEntityRepo cannot be widened to carry the check because it sits
// behind the frozen def.ActionRuntime. So a handler could set the state field
// and skip every From check the declaration exists to enforce.
//
// Enforcing it in Update closes that path and every other direct caller —
// background jobs, internal services — rather than only the HTTP one. The
// executor marks the context when it performs a declared transition, which is
// the single legitimate state write.
type stateWriteKey struct{}

// withAuthorizedStateWrite returns a context in which Update may write the
// lifecycle state field. Unexported on purpose: only this package's executor
// can mint it, so authorisation cannot be forged from outside.
func withAuthorizedStateWrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, stateWriteKey{}, true)
}

func stateWriteAuthorized(ctx context.Context) bool {
	v, _ := ctx.Value(stateWriteKey{}).(bool)
	return v
}

// guardStateField refuses a patch that writes the lifecycle state field
// unless this context authorises it.
func (s *EntityService) guardStateField(ctx context.Context, data map[string]any) error {
	if len(data) == 0 || stateWriteAuthorized(ctx) {
		return nil
	}
	field, ok := s.schema.FieldRoles[def.RoleState]
	if !ok {
		return nil // no lifecycle to protect
	}
	if _, writing := data[field]; !writing {
		return nil
	}
	return &runtime.FieldRoleError{
		EntityName: s.schema.QualifiedName,
		FieldName:  field,
		Role:       string(def.RoleState),
		Operation:  "update",
		Reason: "lifecycle state changes through a declared action, not by writing the field; " +
			"this applies to every caller, including a custom action handler writing " +
			"through ActionContext.Repo",
	}
}

func (s *EntityService) Update(
	ctx context.Context, id uuid.UUID, data map[string]any, actor *def.Actor, expectedRowVersion *int64,
) (*def.EntityRecord, error) {
	var updated *def.EntityRecord
	if err := s.repo.WithTx(ctx, func(txCtx context.Context) error {
		// Read the current row inside the transaction, holding a row lock.
		//
		// This used to run before WithTx, on the bare pool, which meant the
		// snapshot the Before hooks validated against and the row the UPDATE
		// then wrote were read in two different transactions — a window in
		// which another writer could change the record between the two. The
		// lock closes the window for writers taking the same path, and
		// ExpectedRowVersion below closes it for everything else.
		current, txErr := s.repo.Get(txCtx, id, driver.WithForUpdate())
		if txErr != nil {
			return txErr
		}

		pctx := &runtime.UpdateContext{
			Ctx:        txCtx,
			EntityName: s.schema.QualifiedName,
			Data:       data,
			Actor:      actor,
		}

		// Before* hooks remain the legacy path in K0 and still run outside
		// any transaction of their own, but they now run inside this one
		// because the surrounding read had to move in. That is strictly
		// safer than before and changes no hook's contract.
		// Field-role guard, before validation or any write.
		if txErr := s.guardStateField(txCtx, data); txErr != nil {
			return txErr
		}
		patched, txErr := s.pipeline.RunBeforeUpdate(pctx, current)
		if txErr != nil {
			return txErr
		}

		updated, txErr = s.repo.Update(txCtx, id, driver.UpdateInput{
			Data:               patched.Data,
			Actor:              actor,
			ExpectedRowVersion: expectedRowVersion,
		})
		if txErr != nil {
			return txErr
		}
		// Same Meta.Actor gap as Create — see its comment above.
		updated.Meta.Actor = actor
		if txErr = s.pipeline.RunAuditRecord(txCtx, updated, current.Data, updated.Data); txErr != nil {
			return txErr
		}
		if txErr = s.pipeline.RunAfterUpdate(txCtx, updated, current); txErr != nil {
			return txErr
		}
		if txErr = s.publishLifecycleEvent(txCtx, events.EventUpdated, updated, actor); txErr != nil {
			return txErr
		}
		return s.publishWorkflowIntents(txCtx, def.EventOnUpdate, updated, actor)
	}); err != nil {
		return nil, err
	}

	return updated, nil
}

// Delete runs the full delete lifecycle:
//  1. Get current record
//  2. RunBeforeDelete
//  3. repo.WithTx: DELETE + RunAuditRecord + RunAfterDelete + durable outbox
//     lifecycle event + durable workflow intent(s) for any matching
//     WorkflowTrigger, all inside the same transaction (ADR-025 §5, §10, §14)
func (s *EntityService) Delete(
	ctx context.Context, id uuid.UUID, actor *def.Actor, expectedRowVersion *int64,
) error {
	return s.repo.WithTx(ctx, func(txCtx context.Context) error {
		// Read and lock inside the transaction, as Update does.
		current, err := s.repo.Get(txCtx, id, driver.WithForUpdate())
		if err != nil {
			return err
		}
		// contrib/pgx.Repository.Get never populates Meta at all — Delete has
		// no repository-returned post-mutation record to attach the actor to
		// (Delete itself returns nothing), so it must be set on the
		// pre-deletion snapshot here, the same one RunAuditRecord consumes.
		current.Meta.Actor = actor

		if err := s.pipeline.RunBeforeDelete(txCtx, current); err != nil {
			return err
		}
		if err := s.repo.Delete(txCtx, id, expectedRowVersion); err != nil {
			return err
		}
		if err := s.pipeline.RunAuditRecord(txCtx, current, current.Data, nil); err != nil {
			return err
		}
		if err := s.pipeline.RunAfterDelete(txCtx, current); err != nil {
			return err
		}
		// current is the last known state — there is no "after" snapshot for
		// a deleted record, matching RunAuditRecord's own before/after=nil
		// convention for Delete above. The same "before" snapshot is what a
		// matching WorkflowTrigger's InputBuilder receives, for the same reason.
		if err := s.publishLifecycleEvent(txCtx, events.EventDeleted, current, actor); err != nil {
			return err
		}
		return s.publishWorkflowIntents(txCtx, def.EventOnDelete, current, actor)
	})
}

// Get delegates to the repository, then resolves "<field>_label" for every
// FieldTypeLink field (see resolveLinkLabels).
func (s *EntityService) Get(ctx context.Context, id uuid.UUID, opts ...driver.QueryOption) (*def.EntityRecord, error) {
	rec, err := s.repo.Get(ctx, id, opts...)
	if err != nil {
		return nil, err
	}
	s.resolveLinkLabels(ctx, []*def.EntityRecord{rec})
	return rec, nil
}

// Query delegates to the repository, then resolves "<field>_label" for every
// FieldTypeLink field across the returned page (see resolveLinkLabels).
func (s *EntityService) Query(ctx context.Context, f *filter.Filter, opts ...driver.QueryOption) ([]*def.EntityRecord, driver.PageInfo, error) {
	records, info, err := s.repo.Query(ctx, f, opts...)
	if err != nil {
		return nil, info, err
	}
	s.resolveLinkLabels(ctx, records)
	return records, info, nil
}

// resolveLinkLabels populates "<field>_label" on each record for every
// FieldTypeLink field the entity declares (s.schema.FieldLookups).
//
// Every such field always gets a "_label" value, defaulting to the raw id
// string — this lets generic UI layers (the SDUI list/detail generator) bind
// to "<field>_label" unconditionally instead of guessing whether a display
// name is available. When s.linkResolver is set, the default is upgraded to
// the linked record's real label (e.g. "full_name") for ids it can resolve;
// a resolver error, or an id it cannot find (a dangling reference), simply
// leaves the raw-id fallback in place rather than failing the request —
// a missing display name is a degraded UI, not a correctness problem.
func (s *EntityService) resolveLinkLabels(ctx context.Context, records []*def.EntityRecord) {
	if len(s.schema.FieldLookups) == 0 {
		return
	}
	for fieldName, lookup := range s.schema.FieldLookups {
		target := s.schema.LinkTargets[fieldName]
		if target == nil || lookup == nil {
			continue
		}
		labelKey := fieldName + "_label"
		if _, collides := s.schema.FieldsByName[labelKey]; collides {
			// A real, author-declared field already owns this exact name
			// (e.g. an entity with both "manager" (link) and its own
			// "manager_label" field). Never shadow it with the generated
			// display value — leave it alone entirely.
			continue
		}

		idSet := make(map[uuid.UUID]bool)
		for _, rec := range records {
			id, ok := linkFieldUUID(rec.Data[fieldName])
			if !ok || id == uuid.Nil {
				continue
			}
			rec.Data[fieldName+"_label"] = id.String()
			idSet[id] = true
		}
		if len(idSet) == 0 || s.linkResolver == nil || lookup.LabelField == "id" {
			// lookup.LabelField == "id": no better display value than the
			// raw id is known for this target (compiler.buildLookup found no
			// usable field), so the fallback set just above is already the
			// final answer — querying the resolver for it would be a no-op.
			continue
		}

		ids := make([]uuid.UUID, 0, len(idSet))
		for id := range idSet {
			ids = append(ids, id)
		}
		labels, err := s.linkResolver.ResolveLinkLabels(ctx, target.TableName, lookup.LabelField, ids)
		if err != nil {
			slog.WarnContext(ctx, "entity: link label resolution failed; showing raw id",
				"entity", s.schema.QualifiedName, "field", fieldName, "err", err)
			continue
		}
		for _, rec := range records {
			id, ok := linkFieldUUID(rec.Data[fieldName])
			if !ok {
				continue
			}
			if label, found := labels[id]; found && label != "" {
				rec.Data[fieldName+"_label"] = label
			}
		}
	}
}

// linkFieldUUID extracts a uuid.UUID from a FieldTypeLink value as stored in
// EntityRecord.Data. Repository implementations may produce either a
// uuid.UUID directly (contrib/pgx, since the FieldTypeLink scanning fix) or
// a string.
func linkFieldUUID(v any) (uuid.UUID, bool) {
	switch t := v.(type) {
	case uuid.UUID:
		return t, true
	case string:
		id, err := uuid.Parse(t)
		if err != nil {
			return uuid.Nil, false
		}
		return id, true
	default:
		return uuid.Nil, false
	}
}

// Count delegates to the repository. Added alongside Exists/WithTx (Phase 2
// Step 4) so AsActionRepo can expose the full def.ActionEntityRepo surface
// without reaching around EntityService into the raw repository directly.
func (s *EntityService) Count(ctx context.Context, f *filter.Filter) (int64, error) {
	return s.repo.Count(ctx, f)
}

// Exists delegates to the repository.
func (s *EntityService) Exists(ctx context.Context, f *filter.Filter) (bool, error) {
	return s.repo.Exists(ctx, f)
}

// WithTx delegates to the repository's transaction boundary. Exposed so
// runtime.ActionContext's TxFn (Phase 2 Step 4) can open a transaction using
// the exact same mechanism — and, when already inside one (the
// InTx() short-circuit), the exact same transaction — every other mutation
// on this entity uses. This is not a second transaction-ownership
// mechanism; it is the same one, reached through EntityService instead of
// the raw repository.
func (s *EntityService) WithTx(ctx context.Context, fn func(context.Context) error) error {
	return s.repo.WithTx(ctx, fn)
}

// CreateBatch runs the full create lifecycle for multiple records sharing
// ONE flush transaction (Phase 2 Step 5 — bulk import through the canonical
// mutation pipeline; PHASE2_ARCHITECTURE_PLAN.md Step 5; ADR-025 §14). It is
// the sole persistence path ioport.Import uses (via the ioport.
// EntityBatchMutator interface, which *EntityService satisfies
// structurally) — bulk import no longer calls repo.BulkCreate directly and
// unconditionally, bypassing validation, hooks, audit, and the outbox.
//
// Sequence, matching ADR-025 §14 exactly:
//
//  1. RunBeforeCreate for every row, outside any transaction — identical to
//     Create's own pre-persist stage (defaults, validation, before hooks).
//     If skipInvalid is false, the first row that fails aborts the call
//     immediately: no transaction is opened, nothing is persisted, and the
//     returned error is the caller's (ioport's) signal to abort the whole
//     import when ImportOptions.SkipErrors is false. If skipInvalid is
//     true, a failing row is recorded in the result's Skipped list and
//     excluded from the flush; the remaining valid rows still proceed.
//  2. ONE repo.WithTx wraps repo.BulkCreate (the existing fast multi-row
//     INSERT — unchanged, still hookless on its own) for every row that
//     passed step 1, followed by RunAuditRecord + RunAfterCreate +
//     publishLifecycleEvent + publishWorkflowIntents for EACH row
//     BulkCreate returns — one audit record, one lifecycle outbox event,
//     and any matching workflow-intent outbox event(s), per row, not one
//     summary per flush. repo.BulkCreate's own internal WithTx call joins
//     this already-open transaction rather than starting a second one
//     (repo.WithTx is reentrant — verified by contrib/pgx's own
//     nested-transaction tests), so the batch INSERT and every row's
//     audit/after-hook/outbox/workflow-intent write commit or roll back
//     together: per-flush atomicity, matching BulkCreate's own pre-existing
//     "all succeed or all fail" contract, now extended to cover the
//     canonical pipeline stages instead of a raw INSERT with nothing else.
//     No Temporal call is ever made from this method (Phase 2 Step 6) — a
//     workflow trigger firing for an imported row produces a durable outbox
//     event exactly like it does for Create, dispatched later, independently,
//     by the outbox relay. There is deliberately no per-row (or per-batch)
//     external workflow-execution loop here.
//
// Tenant identity is never taken from row data: every row in the batch is
// persisted under the single TenantContext already active in ctx (the same
// mechanism repo.Create/repo.BulkCreate already use — tenant.FromContext,
// enforced again at the database level by RLS), exactly like Create. A
// "tenant_id" column in imported data has no path to influence the
// persisted tenant — repo.BulkCreate never reads it from CreateInput.Data.
func (s *EntityService) CreateBatch(ctx context.Context, rows []map[string]any, actor *def.Actor, skipInvalid bool) (*def.BatchCreateResult, error) {
	if len(rows) == 0 {
		return &def.BatchCreateResult{}, nil
	}

	assembled := make([]*def.EntityRecord, 0, len(rows))
	var skipped []def.BatchRowError
	for i, data := range rows {
		pctx := &runtime.CreateContext{
			Ctx:        ctx,
			EntityName: s.schema.QualifiedName,
			Data:       data,
			Actor:      actor,
			// Validation runs outside the transaction because skipInvalid
			// means "validate every row, drop the bad ones, insert the rest",
			// which needs the whole set assessed before a transaction is
			// worth opening. Allocation does not have to follow it there:
			// deferring means a row this pass rejects has taken no
			// identifier, so dropping fifty invalid rows no longer burns
			// fifty numbers. The surviving rows are numbered inside the flush
			// below.
			DeferNamingSeries: true,
		}
		record, err := s.pipeline.RunBeforeCreate(pctx)
		if err != nil {
			if !skipInvalid {
				return nil, fmt.Errorf("row %d: %w", i+1, err)
			}
			skipped = append(skipped, def.BatchRowError{Index: i, Err: err})
			continue
		}
		assembled = append(assembled, record)
	}

	if len(assembled) == 0 {
		return &def.BatchCreateResult{Skipped: skipped}, nil
	}

	var created []*def.EntityRecord
	if err := s.repo.WithTx(ctx, func(txCtx context.Context) error {
		// Number the surviving rows inside the transaction, now that the set
		// is final. See Pipeline.AllocateNamingSeries for what this does and
		// does not guarantee: the counter is a cache.Counter whose increment
		// does not roll back with the transaction, so numbering is unique and
		// monotonic but may skip if the flush fails. Gap-free numbering needs
		// a database-backed counter (K1).
		for i, rec := range assembled {
			if err := s.pipeline.AllocateNamingSeries(txCtx, rec); err != nil {
				return fmt.Errorf("row %d: %w", i+1, err)
			}
		}

		inputs := make([]driver.CreateInput, len(assembled))
		for i, rec := range assembled {
			inputs[i] = driver.CreateInput{
				Data:         rec.Data,
				CustomFields: rec.CustomFields,
				Actor:        actor,
			}
		}
		var err error
		created, err = s.repo.BulkCreate(txCtx, inputs)
		if err != nil {
			return err
		}
		for _, rec := range created {
			// Same Meta.Actor gap as Create — see its comment above.
			// repo.BulkCreate's returned records have no Meta populated either.
			rec.Meta.Actor = actor
			if err := s.pipeline.RunAuditRecord(txCtx, rec, nil, rec.Data); err != nil {
				return err
			}
			if err := s.pipeline.RunAfterCreate(txCtx, rec); err != nil {
				return err
			}
			if err := s.publishLifecycleEvent(txCtx, events.EventCreated, rec, actor); err != nil {
				return err
			}
			if err := s.publishWorkflowIntents(txCtx, def.EventOnCreate, rec, actor); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return &def.BatchCreateResult{Skipped: skipped}, err
	}

	return &def.BatchCreateResult{Created: created, Skipped: skipped}, nil
}

// publishWorkflowIntents publishes a durable events.EventWorkflowTriggerFired
// event for every WorkflowTrigger on s.schema matching event, through the
// SAME transaction-bound publisher publishLifecycleEvent uses (ADR-025
// §4.D, §10, §14 — Phase 2 Step 6). EntityService never calls Temporal
// directly; a matching trigger's actual dispatch happens independently,
// after commit, via the outbox relay's WorkflowTriggerSubscriber.
//
// Must be called from inside the mutation's own repo.WithTx callback
// (txCtx passed as ctx here), exactly like publishLifecycleEvent — so a
// committed mutation always has its workflow intent(s) durable, and a
// rolled-back mutation never leaves an orphaned intent behind.
//
// Two failure categories are deliberately treated differently:
//
//   - t.InputBuilder returning an error, or the resulting
//     def.ActionWorkflowSpec failing to marshal as JSON, is a
//     misconfigured-trigger problem (a bug in that specific WorkflowTrigger
//     declaration) — not a durability concern. It is logged and that one
//     trigger is skipped; it does NOT fail the mutation. This preserves the
//     pre-Step-6 behavior for this specific failure mode (previously
//     "skip and log", never "fail the Create").
//   - The outbox Publish call itself failing IS a durability concern —
//     exactly the same ADR-025 §6 unconditional-failure policy
//     publishLifecycleEvent already applies. It propagates, failing the
//     whole transaction: mutation, audit, lifecycle event, and every
//     workflow intent in it roll back together.
func (s *EntityService) publishWorkflowIntents(ctx context.Context, event def.EventType, record *def.EntityRecord, actor *def.Actor) error {
	for _, t := range s.schema.WorkflowTriggers {
		if t.On != event {
			continue
		}

		tc := def.TriggerContext{
			TenantID: record.TenantID,
			Actor:    actor,
		}

		// A builder failure fails the mutation (K0-7).
		//
		// This used to log and continue, so a record was committed while the
		// workflow its own definition declares was never started — and
		// nothing downstream could notice: no intent row to retry, no failed
		// event to dead-letter, and a 201 to the caller. For a trigger that
		// starts an approval or a posting run, that leaves a record stuck
		// forever in a state something was supposed to move it out of. A
		// declared trigger is part of what the entity promises, so failing to
		// build its input is a failed mutation, not a skipped step.
		input, err := t.InputBuilder(record, tc)
		if err != nil {
			return fmt.Errorf("entity service: workflow input builder failed (workflow=%s, entity=%s): %w",
				t.WorkflowFn, s.schema.QualifiedName, err)
		}

		spec := def.ActionWorkflowSpec{
			WorkflowFn: t.WorkflowFn,
			TaskQueue:  t.TaskQueue,
			WorkflowID: workflowIDFor(t, record),
			Input:      input,
		}
		// Same reasoning as the builder above: an input that cannot be
		// serialised is a workflow that cannot be started.
		payload, err := json.Marshal(spec)
		if err != nil {
			return fmt.Errorf("entity service: workflow intent input not JSON-serialisable "+
				"(workflow=%s, entity=%s): %w", t.WorkflowFn, s.schema.QualifiedName, err)
		}

		var actorID uuid.UUID
		if actor != nil {
			actorID = actor.UserID
		}
		var correlationID string
		if rc, ok := audit.RequestContextFromContext(ctx); ok {
			correlationID = rc.RequestID
		}

		if err := s.publisher.Publish(ctx, events.DomainEvent{
			TenantID:      record.TenantID,
			Type:          events.EventWorkflowTriggerFired,
			EntityName:    s.schema.QualifiedName,
			RecordID:      record.ID,
			ActorID:       actorID,
			CorrelationID: correlationID,
			Payload:       payload,
		}); err != nil {
			return fmt.Errorf("entity service: publish workflow intent (workflow=%s): %w", t.WorkflowFn, err)
		}
	}
	return nil
}

// publishLifecycleEvent constructs and publishes a durable domain event for a
// successful Create/Update/Delete mutation, called as the last statement
// inside the same repo.WithTx callback as the mutation and audit write
// (PHASE2_ARCHITECTURE_PLAN.md §6, §10; ADR-025 §5, §6).
//
// The payload is record's own field data (Data merged with CustomFields) —
// the persisted state at the point this is called, never the raw request
// body — passed through the sanitizer so Sensitive fields never reach the
// outbox (ADR-025 §7). For Delete, callers pass the pre-deletion record
// (there is no "after" state), matching RunAuditRecord's own convention.
//
// actor is taken directly from Create/Update/Delete's own parameter, not
// from record.Meta.Actor. Since Phase 2 Step 7b, Meta.Actor is also set (by
// Create/Update/Delete/CreateBatch, right before their own RunAuditRecord
// call — contrib/pgx.Repository's Create/Update/Get never populate it
// themselves), so the two would agree here too; this method deliberately
// keeps using its own explicit actor parameter rather than switching to
// record.Meta.Actor, so lifecycle/workflow-intent event publishing has one
// single, explicit, always-correct source of actor identity, never
// dependent on whichever mutation-specific code path happened to run first.
//
// An error here is NOT subject to ADR-017's audit-failure leniency: per
// ADR-025 §6 it always propagates, so returning it from this method's caller
// (the WithTx callback) fails the whole transaction — mutation, audit, and
// outbox roll back together, exactly like any other error already returned
// from that callback. No new rollback mechanism is introduced.
func (s *EntityService) publishLifecycleEvent(ctx context.Context, eventType events.EventType, record *def.EntityRecord, actor *def.Actor) error {
	snapshot := make(map[string]any, len(record.Data)+len(record.CustomFields))
	for k, v := range record.Data {
		snapshot[k] = v
	}
	for k, v := range record.CustomFields {
		snapshot[k] = v
	}
	sanitized := s.sanitizer.Strip(s.schema.QualifiedName, snapshot)

	payload, err := json.Marshal(sanitized)
	if err != nil {
		return fmt.Errorf("entity service: marshal event payload: %w", err)
	}

	var actorID uuid.UUID
	if actor != nil {
		actorID = actor.UserID
	}

	var correlationID string
	if rc, ok := audit.RequestContextFromContext(ctx); ok {
		correlationID = rc.RequestID
	}

	return s.publisher.Publish(ctx, events.DomainEvent{
		TenantID:      record.TenantID,
		Type:          eventType,
		EntityName:    s.schema.QualifiedName,
		RecordID:      record.ID,
		ActorID:       actorID,
		CorrelationID: correlationID,
		Payload:       payload,
	})
}

func workflowIDFor(t def.WorkflowTrigger, record *def.EntityRecord) string {
	if t.WorkflowIDFunc != nil {
		return t.WorkflowIDFunc(record.TenantID, record)
	}
	// Default: {tenant}.{entity}.{record_id}.{event}
	return fmt.Sprintf("%s.%s.%s.%s",
		record.TenantID,
		record.EntityName,
		record.ID,
		t.On,
	)
}

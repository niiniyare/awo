package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"

	"awo.so/awo/audit"
	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/naming"
	"awo.so/awo/runtime/tenant"
)

// Pipeline executes the entity lifecycle hook sequence for a mutation
// operation. It is the authoritative implementation of:
//
//	ASSEMBLE → BeforeValidate → VALIDATE → AUTHORIZE
//	         → BeforeSave / BeforeCreate / BeforeUpdate
//	         → [TX begins]  (delegated to the driver)
//	         → PERSIST      (delegated to the driver)
//	         → AUDIT RECORD (AuditWriter.Write inside same TX)
//	         → AfterSave / AfterCreate / AfterUpdate
//	         → [TX commits] (delegated to the driver)
//	         → Workflow start (outside TX)
//
// The Pipeline does not open database transactions directly. It calls the
// driver's Create/Update/Delete, which manage transactions internally and
// call the audit and after_* hook stages from within the transaction.
type Pipeline struct {
	reg         *RuntimeRegistry
	naming      *naming.NamingSeriesService
	auditWriter audit.AuditWriter
}

// NewPipeline creates a Pipeline bound to the compiled schema via RuntimeRegistry.
//
// auditWriter must not be nil. Callers that do not require audit writes must
// pass [audit.NoopAuditWriter]{}. Passing nil causes a panic at construction
// time — this is intentional to prevent silent audit gaps from misconfigured
// deployments.
func NewPipeline(schema *compiler.CompiledSchema, auditWriter audit.AuditWriter) *Pipeline {
	if auditWriter == nil {
		panic("runtime: NewPipeline: auditWriter must not be nil; pass audit.NoopAuditWriter{} to disable auditing")
	}
	return &Pipeline{reg: NewRuntimeRegistry(schema), auditWriter: auditWriter}
}

// WithNamingService attaches a NamingSeriesService to the Pipeline. When set,
// RunBeforeCreate automatically allocates naming-series values for every
// FieldTypeNamingSeries field that has no value already provided.
func (p *Pipeline) WithNamingService(svc *naming.NamingSeriesService) *Pipeline {
	p.naming = svc
	return p
}

// CreateContext carries all inputs for a Create pipeline run.
type CreateContext struct {
	// Ctx is the request context, carrying TenantContext.
	Ctx context.Context

	// EntityName identifies the entity definition to use.
	EntityName string

	// Data is the raw field values from the API request body.
	Data map[string]any

	// CustomFields is the custom field values from the API request body.
	CustomFields map[string]any

	// Actor is the authenticated principal.
	Actor *def.Actor

	// DeferNamingSeries skips naming-series allocation in this run, leaving
	// it to a later [Pipeline.AllocateNamingSeries] call.
	//
	// It exists for CreateBatch, which must validate every row before
	// deciding what to insert (skipInvalid) and so cannot do its validation
	// pass inside the insert transaction. Without the deferral, a row that
	// validation then rejects has already taken a number, and dropping fifty
	// invalid rows burns fifty identifiers. Single-record Create does not set
	// it: its whole pre-persist stage already runs inside the transaction.
	DeferNamingSeries bool
}

// UpdateContext carries all inputs for an Update pipeline run.
type UpdateContext struct {
	Ctx          context.Context
	EntityName   string
	Data         map[string]any
	CustomFields map[string]any
	Actor        *def.Actor
}

// DeleteContext carries all inputs for a Delete pipeline run.
type DeleteContext struct {
	Ctx        context.Context
	EntityName string
	Actor      *def.Actor
}

// RunBeforeCreate executes the pre-persist stages of the Create pipeline.
// The caller (driver) invokes this before opening the database transaction.
//
// Stages executed:
//  1. ApplyDefaults — populate missing fields from FieldDef.Default
//  2. BeforeValidate hooks
//  3. VALIDATE — field-level and FieldValidator checks
//  4. ImmutableField check (no-op on Create)
//  5. BeforeSave hooks
//  6. BeforeCreate hooks
//
// Returns the assembled EntityRecord. The driver then persists it and calls
// [RunAfterCreate] from within the database transaction.
func (p *Pipeline) RunBeforeCreate(pctx *CreateContext) (*def.EntityRecord, error) {
	es, err := p.lookupSchema(pctx.EntityName)
	if err != nil {
		return nil, err
	}

	// Stage 0: reject client-supplied values for server-managed fields.
	// Checked on the INPUT, before defaults and naming series run, so the
	// framework's own writes to these fields are unaffected — only a caller
	// trying to set one is refused. See rejectReadOnlyWrites.
	if err := rejectReadOnlyWrites(es, pctx.Data); err != nil {
		return nil, err
	}

	record := &def.EntityRecord{
		EntityName:   pctx.EntityName,
		Data:         cloneMap(pctx.Data),
		CustomFields: cloneMap(pctx.CustomFields),
		Meta: def.RecordMeta{
			Actor:         pctx.Actor,
			OperationType: def.OperationCreate,
		},
	}

	// Carry the calling tenant onto the record before any stage reads it.
	//
	// Nothing set it here, and applyNamingSeries returns early on a zero
	// TenantID — so naming-series allocation silently did nothing even once a
	// service was attached, and the record persisted with an empty
	// identifier. Allocation is per-tenant (two tenants must not share a
	// counter), so the tenant has to be on the record, not merely in the
	// context the driver later reads.
	//
	// TryFromContext, not FromContext: a genuinely tenant-less system call
	// must not panic here. Such a call cannot allocate a series — there is no
	// counter to scope — and applyNamingSeries still refuses it below.
	if tc, ok := tenant.TryFromContext(pctx.Ctx); ok {
		record.TenantID = tc.TenantID
	}

	// Stage 1: apply defaults for missing fields.
	p.applyDefaults(record, es)

	// Stage 1b: allocate naming-series values for unset NamingSeries fields.
	// applyNamingSeries decides whether this entity needs an allocation at
	// all, and refuses rather than skips when it needs one it cannot make.
	if !pctx.DeferNamingSeries {
		if err := p.applyNamingSeries(pctx.Ctx, record, es); err != nil {
			return nil, err
		}
	}

	hooks := es.Hooks

	// Stage 2: BeforeValidate
	for _, h := range hooks.BeforeValidate {
		if err := safeCall("before_validate", fmt.Sprintf("%T", h), func() error {
			return h.BeforeValidate(pctx.Ctx, record)
		}); err != nil {
			return nil, fmt.Errorf("before_validate: %w", err)
		}
	}

	// Stage 3: VALIDATE
	if err := p.validateFields(pctx.Ctx, record, es); err != nil {
		return nil, err
	}

	// Stage 5: BeforeSave
	for _, h := range hooks.BeforeSave {
		if err := safeCall("before_save", fmt.Sprintf("%T", h), func() error {
			return h.BeforeSave(pctx.Ctx, record)
		}); err != nil {
			return nil, fmt.Errorf("before_save: %w", err)
		}
	}

	// Stage 6: BeforeCreate
	for _, h := range hooks.BeforeCreate {
		if err := safeCall("before_create", fmt.Sprintf("%T", h), func() error {
			return h.BeforeCreate(pctx.Ctx, record)
		}); err != nil {
			return nil, fmt.Errorf("before_create: %w", err)
		}
	}

	return record, nil
}

// RunAfterCreate executes the post-persist stages of the Create pipeline.
// Called by the driver FROM WITHIN the open database transaction.
//
// If any hook returns an error, the driver must roll back the transaction.
func (p *Pipeline) RunAfterCreate(ctx context.Context, record *def.EntityRecord) error {
	es, err := p.lookupSchema(record.EntityName)
	if err != nil {
		return err
	}
	hooks := es.Hooks

	// Entity-specific hook fires before the cross-cutting AfterSave.
	for _, h := range hooks.AfterCreate {
		if err := safeCall("after_create", fmt.Sprintf("%T", h), func() error {
			return h.AfterCreate(ctx, record)
		}); err != nil {
			return fmt.Errorf("after_create: %w", err)
		}
	}
	for _, h := range hooks.AfterSave {
		if err := safeCall("after_save", fmt.Sprintf("%T", h), func() error {
			return h.AfterSave(ctx, record)
		}); err != nil {
			return fmt.Errorf("after_save: %w", err)
		}
	}
	return nil
}

// RunBeforeUpdate executes the pre-persist stages of the Update pipeline.
// prev is the current record state before the update is applied.
func (p *Pipeline) RunBeforeUpdate(pctx *UpdateContext, current *def.EntityRecord) (*def.EntityRecord, error) {
	es, err := p.lookupSchema(pctx.EntityName)
	if err != nil {
		return nil, err
	}

	// Build the proposed record: current values + patch.
	proposed := &def.EntityRecord{
		ID:           current.ID,
		TenantID:     current.TenantID,
		EntityName:   current.EntityName,
		Data:         mergeMaps(current.Data, pctx.Data),
		CustomFields: mergeMaps(current.CustomFields, pctx.CustomFields),
		CreatedAt:    current.CreatedAt,
		Meta: def.RecordMeta{
			Actor:         pctx.Actor,
			OperationType: def.OperationUpdate,
		},
	}

	// Check immutable and read-only fields together, so a request touching
	// both gets one complete 422 rather than two round trips.
	ve := &ValidationError{}
	for field := range pctx.Data {
		if es.ImmutableFields[field] {
			ve.AddField(field, fmt.Sprintf("%s cannot be changed after creation", field))
		}
		if es.ReadOnlyFields[field] {
			ve.AddField(field, fmt.Sprintf("%s is read-only and cannot be set through the API", field))
		}
	}
	if !ve.IsEmpty() {
		return nil, ve
	}

	hooks := es.Hooks

	for _, h := range hooks.BeforeValidate {
		if err := safeCall("before_validate", fmt.Sprintf("%T", h), func() error {
			return h.BeforeValidate(pctx.Ctx, proposed)
		}); err != nil {
			return nil, fmt.Errorf("before_validate: %w", err)
		}
	}

	if err := p.validateFields(pctx.Ctx, proposed, es); err != nil {
		return nil, err
	}

	for _, h := range hooks.BeforeSave {
		if err := safeCall("before_save", fmt.Sprintf("%T", h), func() error {
			return h.BeforeSave(pctx.Ctx, proposed)
		}); err != nil {
			return nil, fmt.Errorf("before_save: %w", err)
		}
	}

	for _, h := range hooks.BeforeUpdate {
		if err := safeCall("before_update", fmt.Sprintf("%T", h), func() error {
			return h.BeforeUpdate(pctx.Ctx, proposed, current)
		}); err != nil {
			return nil, fmt.Errorf("before_update: %w", err)
		}
	}

	return proposed, nil
}

// RunAfterUpdate executes the post-persist stages of the Update pipeline.
// Called from within the open database transaction.
func (p *Pipeline) RunAfterUpdate(ctx context.Context, record, prev *def.EntityRecord) error {
	es, err := p.lookupSchema(record.EntityName)
	if err != nil {
		return err
	}
	hooks := es.Hooks

	// Entity-specific hook fires before the cross-cutting AfterSave.
	for _, h := range hooks.AfterUpdate {
		if err := safeCall("after_update", fmt.Sprintf("%T", h), func() error {
			return h.AfterUpdate(ctx, record, prev)
		}); err != nil {
			return fmt.Errorf("after_update: %w", err)
		}
	}
	for _, h := range hooks.AfterSave {
		if err := safeCall("after_save", fmt.Sprintf("%T", h), func() error {
			return h.AfterSave(ctx, record)
		}); err != nil {
			return fmt.Errorf("after_save: %w", err)
		}
	}
	return nil
}

// RunBeforeDelete executes the pre-delete stages.
func (p *Pipeline) RunBeforeDelete(ctx context.Context, record *def.EntityRecord) error {
	es, err := p.lookupSchema(record.EntityName)
	if err != nil {
		return err
	}
	hooks := es.Hooks
	for _, h := range hooks.BeforeDelete {
		if err := safeCall("before_delete", fmt.Sprintf("%T", h), func() error {
			return h.BeforeDelete(ctx, record)
		}); err != nil {
			return fmt.Errorf("before_delete: %w", err)
		}
	}
	return nil
}

// RunAfterDelete executes the post-delete stages from within the transaction.
func (p *Pipeline) RunAfterDelete(ctx context.Context, record *def.EntityRecord) error {
	es, err := p.lookupSchema(record.EntityName)
	if err != nil {
		return err
	}
	hooks := es.Hooks
	for _, h := range hooks.AfterDelete {
		if err := safeCall("after_delete", fmt.Sprintf("%T", h), func() error {
			return h.AfterDelete(ctx, record)
		}); err != nil {
			return fmt.Errorf("after_delete: %w", err)
		}
	}
	return nil
}

// RunAuditRecord writes an audit record for the given entity mutation within
// the caller's active database transaction (the txCtx carries the transaction
// set by repo.WithTx). It is called by EntityService between PERSIST and the
// after_save hook stage, always inside the transaction.
//
// before holds the field snapshot before the mutation (nil on Create).
// after holds the field snapshot after the mutation (nil on Delete).
//
// If the entity's audit configuration has Enabled == false, RunAuditRecord
// returns nil immediately without calling the AuditWriter.
//
// Failure policy is applied by [audit.Apply]: ADMIN and SECURITY categories
// propagate the error (causing the transaction to roll back); all other
// categories suppress the error (mutation succeeds, failure is logged).
func (p *Pipeline) RunAuditRecord(ctx context.Context, record *def.EntityRecord, before, after map[string]any) error {
	// No opt-out is consulted here. ADR-027 removed all three that used to
	// stand between a mutation and its audit record — EntitySchema.AllowAudit
	// (compiled from DisableAudit), EntityAuditConfig.Enabled, and the
	// feature.unified_audit.enabled flag inside the writer. ConfigFor still
	// supplies Category, Severity and the compliance flags.
	cfg := audit.ConfigFor(record.EntityName)

	rec := audit.AuditRecord{
		TenantID:      record.TenantID,
		EntityName:    record.EntityName,
		RecordID:      record.ID,
		Operation:     auditOperationFor(before, after),
		EventCategory: cfg.Category,
		Actor:         record.Meta.Actor,
		BeforeData:    before,
		AfterData:     after,
	}

	// Hand the writer's sanitizer the compiled schema's Sensitive set. The
	// sanitizer's own primary source is the process-global def registry,
	// which a programmatically compiled schema need not appear in — see
	// audit.AuditRecord.SensitiveFields.
	if es, err := p.lookupSchema(record.EntityName); err == nil && len(es.SensitiveFields) > 0 {
		rec.SensitiveFields = make([]string, 0, len(es.SensitiveFields))
		for name := range es.SensitiveFields {
			rec.SensitiveFields = append(rec.SensitiveFields, name)
		}
		sort.Strings(rec.SensitiveFields)
	}

	// Populate HTTP correlation fields from the audit.RequestContext injected
	// by RequireAuth. Background operations (Temporal, cron) do not carry a
	// RequestContext; those fields are left as zero values.
	if rc, ok := audit.RequestContextFromContext(ctx); ok {
		rec.RequestID = rc.RequestID
		rec.IPAddress = rc.IPAddress
		rec.SessionID = rc.SessionID
	}

	return audit.Apply(ctx, p.auditWriter, rec)
}

// auditOperationFor derives the audit OperationType from the presence of the
// before/after snapshots. Nil before → Create; nil after → Delete; both set → Update.
func auditOperationFor(before, after map[string]any) audit.OperationType {
	if before == nil {
		return audit.OperationCreate
	}
	if after == nil {
		return audit.OperationDelete
	}
	return audit.OperationUpdate
}

// --- Internal helpers ---

func (p *Pipeline) lookupSchema(entityName string) (*compiler.EntitySchema, error) {
	return p.reg.FindEntity(entityName)
}

func (p *Pipeline) applyDefaults(record *def.EntityRecord, es *compiler.EntitySchema) {
	for name, defaultFn := range es.DefaultValues {
		if _, exists := record.Data[name]; !exists {
			if record.Data == nil {
				record.Data = make(map[string]any)
			}
			record.Data[name] = defaultFn()
		}
	}
}

func (p *Pipeline) validateFields(ctx context.Context, record *def.EntityRecord, es *compiler.EntitySchema) error {
	ve := &ValidationError{}

	for name := range es.RequiredFields {
		val := record.Get(name)
		if val == nil || val == "" {
			ve.AddField(name, "this field is required")
		}
	}

	// Declarative constraints the entity metadata already states: MaxLen,
	// Select/MultiSelect option sets, and numeric Min/Max.
	//
	// These were previously enforced only by the generated DDL — a VARCHAR(n)
	// width and a CHECK constraint. The database is the right backstop and
	// stays in place, but it is the wrong primary gate for a request: an
	// over-length value surfaced as SQLSTATE 22001 and came back as
	// `{"code":"internal_error"}` (HTTP 500), and an out-of-range Select
	// option as `constraint_violation: business_expense_category_check`
	// (HTTP 400) — neither naming the field in a form a client can bind to.
	// Checking here, from the same metadata the DDL was generated from, turns
	// both into a 422 naming the field, on every write path (generated CRUD,
	// actions, batch import), for every driver.
	validateDeclaredConstraints(record, es, ve)

	for fieldName, validators := range es.FieldValidators {
		val := record.Get(fieldName)
		for _, validator := range validators {
			if msg := validator(ctx, val); msg != "" {
				ve.AddField(fieldName, msg)
			}
		}
	}

	if !ve.IsEmpty() {
		return ve
	}
	return nil
}

// validateDeclaredConstraints checks every value present on record against
// the declarative constraints its FieldDef states, appending to ve.
//
// Absent fields are skipped entirely: a PATCH that does not mention a field
// must not be judged on it, and RequiredFields above already covers "must be
// present". A nil value is likewise skipped — "may not be null" is Required's
// job, not MaxLen's.
func validateDeclaredConstraints(record *def.EntityRecord, es *compiler.EntitySchema, ve *ValidationError) {
	for _, f := range es.Fields {
		raw, present := record.Data[f.Name]
		if !present || raw == nil {
			continue
		}

		if f.MaxLen > 0 && isTextFieldType(f.Type) {
			if s, ok := raw.(string); ok && len([]rune(s)) > f.MaxLen {
				ve.AddField(f.Name, fmt.Sprintf(
					"must be at most %d characters (got %d)", f.MaxLen, len([]rune(s))))
				continue
			}
		}

		switch f.Type {
		case def.FieldTypeSelect:
			if len(f.Options) == 0 {
				continue
			}
			if s, ok := raw.(string); ok && !containsOption(f.Options, s) {
				ve.AddField(f.Name, fmt.Sprintf(
					"%q is not a valid option (expected one of: %s)", s, strings.Join(f.Options, ", ")))
			}
		case def.FieldTypeMultiSelect:
			if len(f.Options) == 0 {
				continue
			}
			for _, s := range asStringSlice(raw) {
				if !containsOption(f.Options, s) {
					ve.AddField(f.Name, fmt.Sprintf(
						"%q is not a valid option (expected one of: %s)", s, strings.Join(f.Options, ", ")))
					break
				}
			}
		case def.FieldTypeInt, def.FieldTypeFloat, def.FieldTypeCurrency:
			if f.Min == nil && f.Max == nil {
				continue
			}
			n, ok := asFloat(raw)
			if !ok {
				continue
			}
			if f.Min != nil && n < *f.Min {
				ve.AddField(f.Name, fmt.Sprintf("must be at least %v", *f.Min))
			} else if f.Max != nil && n > *f.Max {
				ve.AddField(f.Name, fmt.Sprintf("must be at most %v", *f.Max))
			}
		}
	}
}

// isTextFieldType reports whether MaxLen is meaningful for t — the field
// types whose generated column is a bounded VARCHAR.
func isTextFieldType(t def.FieldType) bool {
	switch t {
	case def.FieldTypeData, def.FieldTypeSmallText, def.FieldTypeLongText,
		def.FieldTypeNamingSeries:
		return true
	}
	return false
}

func containsOption(options []string, v string) bool {
	for _, o := range options {
		if o == v {
			return true
		}
	}
	return false
}

// asStringSlice normalises a multi-select value to a string slice. JSON
// decoding yields []any; a Go caller may pass []string directly.
func asStringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// asFloat normalises a numeric value for Min/Max comparison. encoding/json
// decodes every number as float64; Go callers may pass native integer types.
// A value of some other shape (a string, say) is left to the database's own
// type check rather than silently coerced here.
func asFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case float32:
		return float64(t), true
	case int:
		return float64(t), true
	case int32:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	}
	return 0, false
}

// namingSeriesUnavailable reports an error naming the first NamingSeries
// field that still needs a value, or nil when none does.
//
// The distinction matters: a process with no allocator is a problem only for
// entities that actually declare a series, and only for a create that did not
// supply the value itself. Erroring unconditionally would refuse writes to
// every entity in a deployment that has no series anywhere.
func namingSeriesUnavailable(es *compiler.EntitySchema, record *def.EntityRecord, reason string) error {
	for _, f := range es.Fields {
		if f.Type != def.FieldTypeNamingSeries || f.Series == "" {
			continue
		}
		if record.GetString(f.Name) != "" {
			continue // caller supplied it; no allocation needed
		}
		return fmt.Errorf("naming_series %q: cannot allocate (%s)", f.Name, reason)
	}
	return nil
}

// AllocateNamingSeries allocates naming-series values for record, for a
// caller that deferred them with [CreateContext.DeferNamingSeries].
//
// Call it inside the insert transaction, immediately before the write, so a
// row that never reaches the database has not taken an identifier.
//
// Note what this does and does not guarantee. The allocation CALL moves
// inside the transaction, so a number is taken only for a row the caller is
// actually about to insert. The counter itself is a cache.Counter — Redis in
// production — whose increment does not participate in the PostgreSQL
// transaction and therefore does not roll back if the insert then fails.
// Gap-free numbering requires a database-backed counter, which is a K1
// change; until then numbering is monotonic and unique but may skip.
func (p *Pipeline) AllocateNamingSeries(ctx context.Context, record *def.EntityRecord) error {
	es, err := p.lookupSchema(record.EntityName)
	if err != nil {
		return err
	}
	return p.applyNamingSeries(ctx, record, es)
}

func (p *Pipeline) applyNamingSeries(ctx context.Context, record *def.EntityRecord, es *compiler.EntitySchema) error {
	// No allocator wired. Returning nil here is what made the whole feature
	// dead: WithNamingService had no callers, so every entity declaring a
	// series persisted an empty identifier with no error and no log line.
	// Refuse instead, and only when a field actually needs a value — an
	// entity with no series fields is unaffected, so a deployment without a
	// counter still runs unless it genuinely depends on one.
	if p.naming == nil {
		return namingSeriesUnavailable(es, record,
			"no naming-series allocator is configured for this process")
	}

	tenantID := record.TenantID
	if tenantID == uuid.Nil {
		// No tenant: nothing to scope a counter to. RunBeforeCreate puts the
		// context tenant on the record, so reaching this means a genuinely
		// tenant-less call.
		return namingSeriesUnavailable(es, record, "no tenant context")
	}
	for _, f := range es.Fields {
		if f.Type != def.FieldTypeNamingSeries {
			continue
		}
		// Allow manual override: if a value is already set, keep it.
		if v := record.GetString(f.Name); v != "" {
			continue
		}
		if f.Series == "" {
			continue
		}
		orgCode := record.GetString("organization_code")
		if orgCode == "" {
			orgCode = record.GetString("org_code")
		}
		id, err := p.naming.AllocateForRecord(ctx, naming.NamingFieldContext{
			FieldName: f.Name,
			Pattern:   f.Series,
			TenantID:  tenantID,
			OrgCode:   orgCode,
		})
		if err != nil {
			return fmt.Errorf("naming_series %q: %w", f.Name, err)
		}
		record.Set(f.Name, id)
	}
	return nil
}

// safeCall invokes fn and recovers any panic, converting it to a
// *HookPanicError so the pipeline can propagate a clean error instead of
// crashing the server.
//
// Parameters:
//   - stage: hook stage name for diagnostic messages (e.g. "before_create")
//   - hookName: human-readable hook type name (fmt.Sprintf("%T", impl))
//   - fn: the hook call to execute
func safeCall(stage, hookName string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &HookPanicError{Stage: stage, HookName: hookName, Panic: r}
		}
	}()
	return fn()
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// mergeMaps returns a new map with base values overlaid by patch.
func mergeMaps(base, patch map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(patch))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range patch {
		out[k] = v
	}
	return out
}

// rejectReadOnlyWrites refuses a mutation that supplies a value for any field
// declared ReadOnly in the entity metadata.
//
// # Why this is enforced here
//
// FieldDef.ReadOnly was previously a presentation-only hint: it made the SDUI
// generator render the field as read-only, and nothing else. A client that
// ignored the generated form — any direct HTTP caller — could set the field
// freely. An independent review classified that as a real gap: a field a
// developer believes is protected ("read-only") was writable by anyone who
// bypassed the UI.
//
// The check lives in the pipeline rather than in an HTTP handler because the
// pipeline is the single choke point every mutation passes through: generated
// CRUD, batch operations, action handlers and any future transport all reach
// it. Enforcing in a handler would protect only the routes that remembered.
//
// # Policy: reject, do not silently ignore
//
// This follows the existing ImmutableFields precedent — a 422 naming the
// field — rather than quietly dropping the value. Silently ignoring a
// rejected field is how ReadOnly came to look enforced while doing nothing:
// the caller gets a success response and believes the write landed. An
// explicit error is observable to the client, to logs, and to tests.
//
// Framework-managed writes to these fields are unaffected: defaults, naming
// series, hooks and action handlers operate on the record after this point,
// not on the caller's input.
// frameworkRowVersionField is the optimistic-concurrency column's name,
// duplicated here rather than imported from dbschema: runtime must not
// depend on the schema-generation package (see the package dependency map).
const frameworkRowVersionField = "row_version"

func rejectReadOnlyWrites(es *compiler.EntitySchema, data map[string]any) error {
	if len(data) == 0 {
		return nil
	}
	ve := &ValidationError{}
	for field := range data {
		if es.ReadOnlyFields[field] {
			ve.AddField(field, fmt.Sprintf("%s is read-only and cannot be set through the API", field))
		}
		// row_version is framework-managed: the database defaults it and
		// every successful write increments it. Refuse it on the way in, on
		// create as well as update — a caller able to choose the value could
		// forge the expectation it is checked against, which would defeat
		// optimistic concurrency entirely rather than merely corrupt a row.
		if field == frameworkRowVersionField {
			ve.AddField(field, "row_version is managed by the framework and cannot be set; "+
				"send it as the expected value on an update instead")
		}
	}
	if ve.IsEmpty() {
		return nil
	}
	return ve
}

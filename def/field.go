package def

import "context"

// FieldDef describes a single field on an entity. The compiler translates a
// FieldDef into a SQL column definition, an index (if applicable), an amis
// form widget, a PermissionGrant scope key, and a Filter DSL predicate builder.
type FieldDef struct {
	// Name is the stable snake_case identifier for this field. It is used in:
	//   - SQL column name
	//   - API JSON key
	//   - Filter DSL predicates
	//   - Redis cache keys
	//   - PermissionGrant entity identifiers
	// Never rename a field after data has been persisted.
	Name string

	// Type is the semantic field type. See FieldType constants.
	Type FieldType

	// Label is the human-readable display name shown in the SDUI.
	Label string

	// Description is shown as help text in the SDUI form.
	Description string

	// Default is the zero-argument function that returns the field's default
	// value when a Create operation omits the field. Return nil to signal no
	// default. The function is called once per record, not once globally.
	Default func() any

	// DefaultSQL is the DATABASE-level default for this column, as a raw SQL
	// expression ("'draft'", "0", "now()", "'{}'::jsonb").
	//
	// [Default] and DefaultSQL answer different questions and both are needed.
	// Default is a Go function: it can compute anything, it runs in the
	// runtime pipeline, and it cannot be serialised into DDL — so a column
	// whose only default is Default has no database default at all. Any write
	// that bypasses the pipeline (a migration backfill, a maintenance script,
	// a COPY) then produces a NULL where the application guarantees a value.
	// business_expense.status is the live example: the definition declares
	// Default returning "draft", the hand-written migration declares
	// `DEFAULT 'draft'`, and the generator emitted neither — three sources,
	// two of which disagreed.
	//
	// Set DefaultSQL when the database should carry the default. Set Default
	// when the value must be computed per record. Setting both is legitimate
	// and consistent as long as they agree; nothing checks that they do,
	// because nothing can evaluate a Go closure at compile time.
	//
	// The expression is emitted verbatim into generated DDL. It must not
	// reference other columns or tables.
	DefaultSQL string

	// Required causes the compiler to add a NOT NULL constraint (SQL) and a
	// validation error when the field is absent on Create.
	Required bool

	// Unique causes the compiler to add a UNIQUE constraint.
	// Unique adds a uniqueness guarantee for this field.
	//
	// For a tenant-scoped entity the constraint is on (tenant_id, field), not
	// on the field alone. That is the only correct reading in a shared-schema
	// multi-tenant database, and it is what every applied migration already
	// does — iam_user's says so explicitly ("the same email can register in
	// multiple tenants", CONSTRAINT uq_iam_user_tenant_email UNIQUE
	// (tenant_id, email)). A global UNIQUE on such a column would both break
	// that and leak across the tenant boundary: a constraint violation tells
	// tenant A that some other tenant already holds the value.
	//
	// For a [ScopeSystem] entity, which has no tenant_id column, the
	// constraint is on the field alone (platform_tenant.slug).
	//
	// For a composite unique constraint, or a partial one, declare an
	// [IndexDef] with Unique: true instead.
	Unique bool

	// UniqueName overrides the generated name of this field's unique
	// constraint.
	//
	// It exists for entities whose constraint already exists in deployed
	// databases under a name the generator would not choose — iam_user's is
	// "uq_iam_user_tenant_email", platform_tenant's is
	// "uq_platform_tenant_slug". A constraint name is part of the schema:
	// renaming one means dropping and recreating it on every installation, to
	// change nothing. Declaring the existing name is additive and free.
	//
	// Empty uses the convention "uq_<table>_<field>".
	UniqueName string

	// CheckName overrides the generated name of the CHECK constraint derived
	// from this field's Select option set or numeric Min/Max bound.
	//
	// Same purpose as [UniqueName]: platform_organization's depth bound is
	// already deployed as "platform_organization_depth_nonneg", and renaming a
	// live constraint to match a generator convention changes nothing while
	// costing a migration on every installation.
	//
	// Empty uses the convention "<table>_<field>_check".
	CheckName string

	// Immutable marks the field as set-once: updates that include this field
	// produce a BusinessError "immutable_field".
	Immutable bool

	// Sensitive excludes this field from structured logs and standard API
	// responses. It is included only in responses to callers with explicit
	// "read_sensitive" permission.
	Sensitive bool

	// Searchable causes the compiler to create a GIN trigram index on this
	// field. Only effective for FieldTypeData and FieldTypeSmallText.
	Searchable bool

	// MaxLen is the maximum string length. Only effective for FieldTypeData
	// (default 255) and FieldTypeSmallText (default 1024).
	MaxLen int

	// Min and Max constrain numeric field values. Only effective for
	// FieldTypeInt, FieldTypeFloat, and FieldTypeCurrency.
	// IntWidth selects the PostgreSQL integer width for a [FieldTypeInt]
	// field: 32 emits `integer`, 64 emits `bigint`.
	//
	// Zero means 64. That default is deliberate and must not change: bigint is
	// the right width for anything that counts money, rows or sequence
	// positions, and silently narrowing an existing column to `integer` would
	// be a data-loss migration dressed up as a type correction.
	//
	// Declare 32 when the applied column genuinely is `integer` and should
	// stay that way. Three deployed columns are exactly this case —
	// platform_organization.depth, platform_org_type.sort_order and
	// platform_custom_field.sort_order are small ordinals whose tables were
	// written by hand as INTEGER. Before this field existed they were carried
	// as unexplained differences between metadata and the schema; now metadata
	// describes them.
	//
	// Any value other than 0, 32 or 64 is a compile error, as is setting it on
	// a field that is not a FieldTypeInt — a width that silently does nothing
	// is worse than one that is refused.
	IntWidth int

	Min *float64
	Max *float64

	// Options declares the allowed values for FieldTypeSelect and
	// FieldTypeMultiSelect. The compiler generates a SQL CHECK constraint.
	Options []string

	// OptionColors optionally maps an Options value to a semantic color token
	// ("success", "warning", "danger", "info", "default") used when rendering
	// this field as a status badge in list and detail views. Values absent
	// from the map render with the "default" color. Empty means no color
	// annotation — the field renders as a plain select/text value.
	// Example: {"active": "success", "suspended": "warning", "archived": "default"}
	OptionColors map[string]string

	// LinkTarget is the entity name (e.g. "finance_customer") that this
	// FieldTypeLink or FieldTypeLinkList references. The compiler generates a
	// FK constraint.
	LinkTarget string

	// LinkTargets is the set of entities a [FieldTypeDynamicLink] field may
	// point at, as qualified names ("iam_user", "platform_organization").
	//
	// A polymorphic reference has no single target, so [LinkTarget] cannot
	// describe one — which is why dynamic links were unusable before this
	// field existed. Every name must resolve to a registered entity; a
	// dynamic-link field declaring none is a compile error, because a
	// reference whose permitted targets are unknown cannot be validated at
	// all, and an unvalidatable reference is worse than an absent feature.
	//
	// Storage is two columns: the field's own name holds the target id, and
	// "<field>_type" holds the target's qualified name, constrained by a
	// CHECK to exactly this set. See [FieldTypeDynamicLink].
	//
	// Ignored for every other field type.
	LinkTargets []string

	// Series is the naming series pattern for FieldTypeNamingSeries fields.
	// Format: "INV-{YYYY}-{SEQ:5}" where:
	//   {YYYY}  → 4-digit year
	//   {MM}    → 2-digit month
	//   {DD}    → 2-digit day
	//   {SEQ:N} → zero-padded sequential integer reset per the ResetPeriod
	Series string

	// TenantOverridable allows tenants to customise the naming series prefix
	// through the Settings module. Only effective for FieldTypeNamingSeries.
	TenantOverridable bool

	// Validators are custom field-level validation functions. They run during
	// the VALIDATE stage of the hook pipeline, before before_save.
	Validators []FieldValidator

	// Hidden removes this field from SDUI list and form views while keeping it
	// fully accessible via the API. Use for internal bookkeeping fields.
	//
	// PRESENTATION ONLY — NOT A SECURITY CONTROL. A hidden field is still
	// returned in API responses and still writable. Hiding something in a
	// server-driven UI makes it very natural to assume the server also
	// withholds it; it does not, and a review found that assumption recorded
	// as fact. To actually withhold a field from responses use [Sensitive];
	// to make it unwritable use [ReadOnly]; to freeze it after creation use
	// [Immutable]. Each of those is enforced server-side. This is not.
	Hidden bool

	// ReadOnly means the field cannot be set through the API — not on create,
	// not on update. It is for server-managed values: timestamps an action
	// writes, state a hook derives, counters the framework allocates.
	//
	// ENFORCED SERVER-SIDE. A request supplying a value for a ReadOnly field
	// is rejected with a 422 naming the field (runtime.rejectReadOnlyWrites,
	// applied in the pipeline so every mutation path is covered — generated
	// CRUD, batch, and action handlers alike). It previously only rendered
	// the field read-only in SDUI edit views, which left it writable by any
	// caller that bypassed the generated form.
	//
	// Framework and application code may still write the field: the check
	// inspects the *caller's input*, so defaults, naming series, hooks and
	// action handlers are unaffected.
	ReadOnly bool

	// ── AMIS expression fields ────────────────────────────────────────────────
	//
	// Expression fields accept AMIS JavaScript expression strings evaluated
	// in the browser. They reference form data via the `data` object.
	// Example: "data.status === 'active'"
	//
	// Expressions are schema-driven — no handwritten JavaScript required.
	// They are passed through to the rendered amis JSON unchanged.
	// Server-side validation is always applied regardless of expression state.

	// VisibleOn is an AMIS expression that controls visibility.
	// When truthy, the field is shown; when falsy, hidden.
	// Empty means always visible (default).
	VisibleOn string

	// HiddenOn is an AMIS expression that hides the field when truthy.
	// Inverse of VisibleOn. Empty means never hidden (default).
	HiddenOn string

	// DisabledOn is an AMIS expression that disables the field when truthy.
	// Takes precedence over ReadOnly when non-empty.
	// Example: "data.status !== 'draft'" (disable once submitted)
	DisabledOn string

	// RequiredOn is an AMIS expression that makes the field required when truthy.
	// Takes precedence over the Required boolean when non-empty.
	// Example: "data.type === 'invoice'" (conditionally required)
	RequiredOn string

	// ── SDUI display hints ────────────────────────────────────────────────────

	// Placeholder is the input placeholder text shown when the field is empty.
	// Displayed inside the input control; not shown when the field has a value.
	// Example: "Enter invoice number", "Search customers…"
	Placeholder string

	// Icon is the semantic icon name for this field.
	// Renderers map icon names to their icon library (e.g. AMIS uses fa-* names,
	// Flutter uses material icon names). Use generic semantic names such as
	// "user", "calendar", "money", "tag", "lock", "search".
	// Empty means no icon.
	Icon string

	// Width is a size hint for the field's input control.
	// Valid values: "xs", "sm", "md", "lg", "xl", "full".
	// Empty means the renderer's default width (typically "md").
	// Ignored when the section declares explicit column spans.
	Width string

	// Computed marks this field as server-computed: its value is always
	// derived from other fields or backend logic. Computed fields render as
	// read-only in forms and automatically refresh when dependent fields change.
	// The field is still included in list and detail views.
	Computed bool

	// ClearOn lists the field names whose value change causes this field to
	// reset to its zero value. Used for cascading selects and dependent lookups.
	// Example: a "product_variant" field clears when "product" changes.
	ClearOn []string
	// Role declares what this field MEANS to the lifecycle, as opposed to
	// what it stores — see [FieldRole]. The zero value is no role, which is
	// the normal case.
	//
	// Roles are explicit metadata and are never inferred from a field's
	// name: a naming convention is one a module can break silently, and the
	// executor reads these to decide whether a state transition is
	// permitted and which facts an approval was granted against.
	Role FieldRole
}

// FieldValidator is a custom validation function for a single field value.
// It receives the field value (typed per FieldType conventions) and returns
// an error message string. Return "" to indicate the value is valid.
//
// FieldValidators run before any database operation, inside the VALIDATE
// stage of the hook pipeline.
type FieldValidator func(ctx context.Context, value any) string

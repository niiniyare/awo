package compiler

import (
	"sort"

	"awo.so/awo/auth"
	"awo.so/awo/def"
	"awo.so/awo/registry"
)

// entityAPIResource derives the plural URL path segment for a local entity name.
// Respects an explicit PluralName override when set.
// "organization" → "organizations", "org_assignment" → "org_assignments", "entry" → "entries".
func entityAPIResource(d def.EntityDefinition, localName string) string {
	if p := d.EntityPluralName(); p != "" {
		return p
	}
	return def.PluralizeLocal(localName)
}

// CompiledSchema is the immutable output of the compilation phase. It is the
// single source of truth for all runtime subsystems. Every subsystem receives
// a *CompiledSchema at startup and uses it for the lifetime of the process.
//
// CompiledSchema is safe for concurrent read access. It is never mutated after
// [Compile] returns.
type CompiledSchema struct {
	// Entities is the ordered list of compiled entity schemas.
	Entities []*EntitySchema

	// ByName provides O(1) lookup of EntitySchema by entity name.
	ByName map[string]*EntitySchema

	// Routes is the flat list of all auto-generated HTTP route descriptors,
	// consumed by the API layer to register Fiber routes.
	Routes []RouteDescriptor

	// PermissionGrants is the engine-agnostic list of capability assertions
	// derived from PermissionSet declarations at compile time. Each grant
	// binds a permission identifier to an entity + action pair. Consumed by
	// the PolicyEvaluator implementation at startup (ADR-011).
	//
	// The type is [auth.PermissionGrant] (not a compiler-local type) so that
	// the auth package is self-contained and extractable without a compiler
	// dependency.
	PermissionGrants []auth.PermissionGrant

	// Graph is the cross-entity dependency graph derived from FieldTypeLink and
	// EdgeDef declarations. Built during compilation after link resolution.
	// Nil if graph construction was skipped due to prior validation errors.
	//
	// Use Graph to: check for circular FKs (already done at compile time),
	// determine migration order (Graph.TopologicalOrder), and find dependents.
	Graph *DependencyGraph

	// Diagnostics contains warnings and informational messages from the
	// compilation phase. Error-severity diagnostics cause Compile to return
	// an error; warnings are preserved here for tooling.
	Diagnostics Diagnostics
}

// EntitySchema is the compiled representation of a single EntityDefinition.
// It is the sole runtime metadata authority for its entity — no runtime code
// should call through to the original EntityDefinition after compilation.
type EntitySchema struct {
	// ── Identity ─────────────────────────────────────────────────────────────

	// QualifiedName is the globally unique identifier: module + "_" + local name.
	// e.g. "platform_organization", "iam_user", "finance_invoice".
	// Used as: DB table name (system entities), Casbin object, metric label.
	QualifiedName string

	// LocalName is the module-local identifier (EntityDefinition.Name without prefix).
	// e.g. "organization", "user", "invoice".
	LocalName string

	// Module is the owning module (EntityDefinition.Module).
	// e.g. "platform", "iam", "finance".
	Module string

	// IsSystem is true for SQL-backed system entities; false for JSONB custom entities.
	IsSystem bool

	// HasUpdatedAt is true when this entity's real table carries an
	// "updated_at" column. Propagated from EntityDefinition.HasUpdatedAt() —
	// see that method's doc comment. contrib/pgx.Repository consults this
	// before referencing the column in generated SQL.
	HasUpdatedAt bool

	// HasCustomFields is true when this entity's real table carries a
	// "custom_fields" JSONB column. Propagated from
	// EntityDefinition.HasCustomFields() — see that method's doc comment.
	HasCustomFields bool

	// Scope is the data isolation boundary for this entity.
	// Propagated from EntityDefinition.EntityScope() at compile time.
	Scope def.Scope

	// Profile is the entity's resolved kind — see [def.Profile]. Empty means
	// unprofiled: a migration state in which the entity's behaviour is
	// unchanged and it is listed by [CompiledSchema.UnprofiledEntities].
	Profile def.Profile

	// FieldRoles maps each declared lifecycle role to the field that carries
	// it, resolved and validated at compile time. A role appears at most
	// once. Empty for an entity that declares no roles.
	FieldRoles map[def.FieldRole]string

	// AllowAudit indicates whether the framework writes audit records for
	// mutations to this entity. Propagated from EntityDefinition.AllowAudit().
	AllowAudit bool

	// ── Display ──────────────────────────────────────────────────────────────

	// Label is the human-readable singular display name (e.g. "Invoice").
	Label string

	// LabelPlural is the human-readable plural display name (e.g. "Invoices").
	LabelPlural string

	// Description is the optional entity description for docs and OpenAPI.
	Description string

	// Icon is the semantic icon name for SDUI navigation menus and list headers.
	// Propagated from EntityDefinition.EntityIcon().
	Icon string

	// ── HTTP / API ───────────────────────────────────────────────────────────

	// APIResource is the plural URL path segment for this entity.
	// e.g. "organizations", "users", "invoices", "org_assignments".
	APIResource string

	// RoutePrefix is the base HTTP path for this entity's CRUD routes.
	// Format: /api/v1/{module}/{plural_local_name}
	// e.g. "/api/v1/platform/organizations", "/api/v1/iam/users".
	RoutePrefix string

	// OpenAPITag is the human-readable OpenAPI tag for this entity's module.
	// e.g. "Platform", "Iam", "Finance".
	OpenAPITag string

	// APISingular is the singular local name used in URL path segments.
	// e.g. "organization", "user", "invoice".
	APISingular string

	// ── Namespace identifiers (all derived once at compile time) ──────────────

	// EventNamespace is the dot-separated namespace for domain events.
	// Format: module + "." + local_name  (e.g. "iam.user", "finance.invoice").
	EventNamespace string

	// WorkflowNamespace is the Temporal namespace prefix for this entity's workflows.
	// Format: module + "." + local_name  (e.g. "iam.user", "finance.invoice").
	WorkflowNamespace string

	// PermissionNamespace is the entity namespace used in PermissionGrant.Entity.
	// Equals QualifiedName  (e.g. "iam_user", "finance_invoice").
	PermissionNamespace string

	// MetricNamespace is the Prometheus metric label prefix.
	// Format: module + "_" + local_name  (equals QualifiedName).
	// e.g. "iam_user", "finance_invoice".
	MetricNamespace string

	// CacheNamespace is the Redis key namespace prefix.
	// Format: module + ":" + local_name  (e.g. "iam:user", "finance:invoice").
	CacheNamespace string

	// TableName is the PostgreSQL table name (equals QualifiedName for system
	// entities; "custom_entity_records" for custom entities with entity_type filter).
	TableName string

	// ── Structural metadata (ordered slices for deterministic iteration) ──────

	// Fields is the ordered list of field definitions, mirroring EntityDefinition.Fields.
	Fields []def.FieldDef

	// Edges is the ordered list of edge definitions, mirroring EntityDefinition.Edges.
	Edges []def.EdgeDef

	// Actions is the ordered list of custom action definitions.
	Actions []def.ActionDef

	// Permissions is the RBAC permission set for this entity.
	Permissions def.PermissionSet

	// ── O(1) lookup maps ─────────────────────────────────────────────────────

	// FieldsByName provides O(1) lookup of FieldDef by name.
	FieldsByName map[string]def.FieldDef

	// EdgesByName provides O(1) lookup of EdgeDef by name.
	EdgesByName map[string]def.EdgeDef

	// ActionsByName provides O(1) lookup of ActionDef by name.
	ActionsByName map[string]def.ActionDef

	// DefaultValues maps field names to their resolved default value functions.
	// Nil entry means no default — field is zero-valued on omission.
	DefaultValues map[string]func() any

	// ── Field constraint sets (boolean index maps) ────────────────────────────

	// RequiredFields is the set of field names that are Required: true.
	RequiredFields map[string]bool

	// ImmutableFields is the set of field names that are Immutable: true.
	ImmutableFields map[string]bool

	// SensitiveFields is the set of field names that are Sensitive: true.
	// These are stripped from API responses and from audit snapshots — see
	// [def.FieldDef.Sensitive].
	SensitiveFields map[string]bool

	// ReadOnlyFields is the set of field names that are ReadOnly: true —
	// fields a client may never write through the API, on create or update.
	// Enforced centrally by the runtime pipeline, not per handler, so action
	// and batch paths are covered as well as generated CRUD.
	ReadOnlyFields map[string]bool

	// Indexes are the entity's declared composite / partial / non-unique
	// index declarations, in declaration order. Consumed by the PostgreSQL
	// schema generator; see [def.IndexDef].
	Indexes []def.IndexDef

	// Checks are the entity's declared table-level CHECK constraints.
	Checks []def.CheckDef

	// ExternalSchema is true when this entity's table is maintained by a
	// hand-written migration rather than generated from its definition —
	// see [def.SystemDefinition.ExternalSchema]. Schema generation and drift
	// comparison skip it; the column contract does not.
	ExternalSchema bool

	// SearchableFields is the set of field names that are Searchable: true.
	SearchableFields map[string]bool

	// SearchFields is the ordered list of field names a free-text search
	// (`GET {RoutePrefix}?q=<term>`) matches against, in entity declaration
	// order so the generated SQL is deterministic.
	//
	// Membership is derived entirely from metadata: a field qualifies when it
	// is a text type (Data, SmallText, LongText, NamingSeries), is NOT
	// Sensitive, and is either declared Searchable or is this entity's
	// [DisplayField]. The DisplayField is included because it is by
	// definition the entity's human-readable name, and a Link picker that
	// cannot search the name it displays is not a picker.
	//
	// Sensitive fields are excluded deliberately: a substring search over a
	// withheld value is a read of that value one character at a time.
	//
	// Empty means this entity supports no free-text search; `?q=` is then a
	// client error rather than a silently ignored parameter.
	SearchFields []string

	// DisplayField is the field that best names a record of this entity to a
	// human — the value a Link picker shows instead of a UUID.
	//
	// Resolved at compile time from a fixed priority list (name, code, title,
	// label, full_name, account_name), falling back to the first Searchable
	// text field in declaration order, and finally to "id" when the entity
	// declares nothing better. Deterministic: never derived from map
	// iteration order.
	DisplayField string

	// FieldValidators maps field names to their custom validator functions.
	// Extracted once at compile time from FieldDef.Validators.
	// Runtime validation iterates this map instead of ranging over Fields.
	FieldValidators map[string][]def.FieldValidator

	// LinkTargets maps FieldTypeLink field names to their target EntitySchema.
	// Resolved at compile time; all link targets are guaranteed to exist.
	LinkTargets map[string]*EntitySchema

	// EdgeTargets maps EdgeDef names to their target EntitySchema.
	// Resolved at compile time; populated after Phase 1 stub building.
	// Nil entry means the target was not found (defensive; should not happen
	// after validation).
	EdgeTargets map[string]*EntitySchema

	// FieldLookups maps FieldTypeLink / FieldTypeLinkList field names to their
	// compiled lookup metadata. Consumed by the SDUI generator to emit amis
	// select controls with server-side search. Populated in Phase 2.5.
	FieldLookups map[string]*CompiledLookup

	// DynamicLookups maps FieldTypeDynamicLink field names to their compiled
	// polymorphic lookup metadata. Populated in Phase 2.6.
	DynamicLookups map[string]*CompiledDynamicLookup

	// ── Runtime lifecycle data ────────────────────────────────────────────────

	// Hooks is the lifecycle hook set, extracted from EntityDefinition at
	// compile time. Runtime code reads this directly — never call through def.
	Hooks def.HookSet

	// WorkflowTriggers is the list of Temporal workflow bindings.
	// Extracted once at compile time. Use directly in the runtime; never call
	// es.def.EntityWorkflowTriggers() after startup.
	WorkflowTriggers []def.WorkflowTrigger

	// PageBuilders holds optional SDUI page builder overrides. When a builder
	// is set for a view kind, it replaces the auto-generated schema for that view.
	PageBuilders def.PageBuilderSet

	// Layout is the SDUI layout declaration for form and detail views.
	// Zero value (LayoutDef{}) produces a flat field list (the default).
	// When set, the SDUI generator arranges fields into tabs, sections, and
	// multi-column rows as declared.
	Layout def.LayoutDef

	// ── Compile-time reference (not for runtime use) ──────────────────────────

	// def is the original EntityDefinition, retained for compile-phase link
	// resolution only. Runtime subsystems must use the promoted fields above.
	// Accessing def after Compile returns is an architectural violation.
	def def.EntityDefinition
}

// SearchQueryParam is the single query parameter name the generated list API
// accepts for free-text search: `GET {RoutePrefix}?q=<term>`. Declared here,
// next to the lookup metadata that references it, so the compiler, the HTTP
// handler and the SDUI adapter all name the same contract.
const SearchQueryParam = "q"

// CompiledLookup carries all metadata the SDUI generator needs to render a
// FieldTypeLink field as an amis select control with server-side search.
// It is derived entirely from compile-time information; no runtime entity
// knowledge is hard-coded.
type CompiledLookup struct {
	// TargetQualifiedName is the fully-qualified name of the linked entity
	// (e.g. "finance_currency", "iam_user").
	TargetQualifiedName string

	// TargetLabel is the human-readable singular label of the target entity.
	TargetLabel string

	// SearchURL is the real, authenticated API endpoint a picker loads its
	// options from: the target entity's own list route
	// (/api/v1/{module}/{resource}), with no query string.
	//
	// It carries no tenant parameter by design. Tenant scope comes from the
	// authenticated session (middleware.RequireTenantMatch plus PostgreSQL
	// RLS); a client-supplied tenant in this URL would at best be ignored and
	// at worst read as authoritative, which is exactly the class of bug
	// Sprint 1 closed. See docs/audit/MVP_CAPABILITY_BASELINE.md §1.
	SearchURL string

	// SearchParam is the query parameter name a picker appends to [SearchURL]
	// to filter options by what the user typed — always "q" when set, which
	// is the one free-text search contract the generated list API implements
	// (see [EntitySchema.SearchFields]).
	//
	// Empty when the target entity declares no searchable text field. A
	// picker must then not offer server-side search at all: sending ?q= to an
	// entity with no SearchFields is a 400, so emitting the parameter anyway
	// would turn typing into an error instead of a filter.
	SearchParam string

	// ValueField is the field name to use as the option value (always "id").
	ValueField string

	// LabelField is the field name to display as the option label.
	// Derived from the target entity's first Searchable or Data field named
	// "name", "code", or "title". Falls back to "id" when none are found.
	LabelField string

	// Multiple is true when the source field type is FieldTypeLinkList,
	// producing a multi-select control.
	Multiple bool
}

// CompiledDynamicLookup carries everything a polymorphic reference needs at
// runtime and in the UI: which entities it may point at, and for each of them
// the table to validate an id against and the route a picker searches.
//
// It exists because a dynamic link has no single target, so [CompiledLookup]
// cannot describe one. The crucial property is that TargetsByName is keyed by
// the SAME string stored in the "<field>_type" column — so resolving a stored
// or submitted type to a table is a lookup in compiled metadata, never an
// interpolation of client input into SQL.
type CompiledDynamicLookup struct {
	// Field is the value column's name; TypeColumn is its companion.
	Field      string
	TypeColumn string

	// Targets are the permitted targets in a deterministic order (sorted by
	// qualified name), so generated UI and generated DDL list them the same
	// way every time.
	Targets []*DynamicLinkTarget

	// TargetsByName indexes Targets by qualified name — the value stored in
	// TypeColumn. A name absent from this map is not a permitted target.
	TargetsByName map[string]*DynamicLinkTarget
}

// TargetNames returns the permitted target names in deterministic order, for
// error messages and generated option lists.
func (d *CompiledDynamicLookup) TargetNames() []string {
	out := make([]string, 0, len(d.Targets))
	for _, t := range d.Targets {
		out = append(out, t.QualifiedName)
	}
	return out
}

// DynamicLinkTarget is one permitted target of a polymorphic reference.
type DynamicLinkTarget struct {
	// QualifiedName is the entity name, and the exact value stored in the
	// companion type column.
	QualifiedName string

	// TableName is the table an id is validated against. Taken from compiled
	// metadata, never from request input.
	TableName string

	// Label is the target entity's human-readable singular label.
	Label string

	// RoutePrefix is the target's real list route, which a picker searches.
	RoutePrefix string

	// DisplayField and SearchParam mirror [CompiledLookup]'s fields for this
	// target: what a picker shows, and whether it can search server-side.
	DisplayField string
	SearchParam  string
}

// RouteDescriptor describes a single HTTP route generated from an EntityDefinition.
// The API layer uses this to register Fiber route handlers.
type RouteDescriptor struct {
	// Method is the HTTP method (GET, POST, PATCH, DELETE).
	Method string

	// Path is the Fiber route path.
	// Format: /api/v1/{module}/{plural_local_name}[/:id][/{action}]
	// e.g. "/api/v1/finance/invoices/:id".
	Path string

	// EntityQualifiedName is the globally-unique entity identifier.
	// e.g. "finance_invoice". Use this to look up the EntitySchema via
	// CompiledSchema.ByName.
	EntityQualifiedName string

	// Module is the entity's owning module. e.g. "finance", "iam".
	Module string

	// Resource is the plural URL path segment. e.g. "invoices", "users".
	Resource string

	// Operation identifies the semantic operation (list, get, create, update,
	// delete, action).
	Operation string

	// ActionName is non-empty for custom action routes.
	ActionName string

	// RequiredPermission is the Casbin action string checked before executing
	// the route handler (e.g. "read", "write", "create", "delete", "submit").
	RequiredPermission string
}

// Compile transforms the sealed registry into a CompiledSchema.
// Returns an error if semantic analysis finds issues not caught by the registry
// validator (e.g. circular edge references, impossible default values).
//
// On non-recoverable errors the caller should treat the error as fatal.
func Compile(reg *registry.Registry) (*CompiledSchema, error) {
	c := &compiler{reg: reg}
	return c.compile()
}

type compiler struct {
	reg *registry.Registry
}

func (c *compiler) compile() (*CompiledSchema, error) {
	// Validate before building schema structures.
	ds := Validate(c.reg)
	if ds.HasErrors() {
		return nil, ds.AsError()
	}

	defs := c.reg.All()

	schema := &CompiledSchema{
		Entities:    make([]*EntitySchema, 0, len(defs)),
		ByName:      make(map[string]*EntitySchema, len(defs)),
		Diagnostics: ds,
	}

	// Phase 1: build EntitySchema stubs (without link resolution).
	for _, d := range defs {
		es := buildEntitySchema(d)
		schema.Entities = append(schema.Entities, es)
		schema.ByName[es.QualifiedName] = es
	}

	// Phase 2: resolve link targets (LinkTarget is always a QualifiedName).
	for _, es := range schema.Entities {
		for _, f := range es.Fields {
			if f.Type == def.FieldTypeLink || f.Type == def.FieldTypeLinkList {
				target, ok := schema.ByName[f.LinkTarget]
				if !ok {
					// Already validated by registry; should not happen.
					continue
				}
				es.LinkTargets[f.Name] = target
			}
		}
		// Phase 2b: resolve edge targets.
		for _, e := range es.Edges {
			target, ok := schema.ByName[e.Target]
			if !ok {
				continue
			}
			es.EdgeTargets[e.Name] = target
		}
	}

	// Phase 2.5: build CompiledLookup for every Link / LinkList field.
	for _, es := range schema.Entities {
		for _, f := range es.Fields {
			if f.Type != def.FieldTypeLink && f.Type != def.FieldTypeLinkList {
				continue
			}
			target, ok := schema.ByName[f.LinkTarget]
			if !ok {
				continue
			}
			es.FieldLookups[f.Name] = buildLookup(target, f.Type == def.FieldTypeLinkList)
		}
	}

	// Phase 2.6: build CompiledDynamicLookup for every DynamicLink field.
	// registry.BuildFrom has already rejected an empty or unregistered target
	// set, so every name here resolves.
	for _, es := range schema.Entities {
		for _, f := range es.Fields {
			if f.Type != def.FieldTypeDynamicLink {
				continue
			}
			dl := buildDynamicLookup(schema, f)
			if dl != nil {
				es.DynamicLookups[f.Name] = dl
			}
		}
	}

	// Phase 2.65: resolve and validate each entity's profile and field roles.
	// Runs before the dependency graph so a bad declaration is reported with
	// the other metadata errors rather than after a graph failure hides it.
	for _, es := range schema.Entities {
		schema.Diagnostics = append(schema.Diagnostics, resolveProfileAndRoles(es)...)
	}
	if schema.Diagnostics.HasErrors() {
		return nil, schema.Diagnostics.AsError()
	}

	// Phase 2.7: build dependency graph and check for circular FKs / orphaned links.
	qualifiedNames := make(map[string]bool, len(schema.Entities))
	for _, es := range schema.Entities {
		qualifiedNames[es.QualifiedName] = true
	}
	graph, graphDS := buildDependencyGraph(schema.Entities, qualifiedNames)
	schema.Graph = graph
	schema.Diagnostics = append(schema.Diagnostics, graphDS...)
	if graphDS.HasErrors() {
		return nil, schema.Diagnostics.AsError()
	}

	// Phase 3: emit routes.
	for _, es := range schema.Entities {
		schema.Routes = append(schema.Routes, emitRoutes(es)...)
	}

	// Phase 4: emit PermissionGrants from PermissionSet permission identifiers.
	for _, es := range schema.Entities {
		schema.PermissionGrants = append(schema.PermissionGrants, emitPermissionGrants(es)...)
	}

	return schema, nil
}

func buildEntitySchema(d def.EntityDefinition) *EntitySchema {
	qname := def.QualifiedName(d)
	local := def.LocalName(d)
	module := d.EntityModule()
	resource := entityAPIResource(d, local)
	dotNS := module + "." + local

	es := &EntitySchema{
		def:                 d,
		QualifiedName:       qname,
		LocalName:           local,
		Module:              module,
		IsSystem:            d.IsSystem(),
		HasUpdatedAt:        d.HasUpdatedAt(),
		HasCustomFields:     d.HasCustomFields(),
		Scope:               d.EntityScope(),
		AllowAudit:          d.AllowAudit(),
		Label:               d.EntityLabel(),
		LabelPlural:         d.EntityLabelPlural(),
		Description:         d.EntityDescription(),
		Icon:                d.EntityIcon(),
		APIResource:         resource,
		APISingular:         local,
		RoutePrefix:         "/api/v1/" + module + "/" + resource,
		OpenAPITag:          def.OpenAPITag(module),
		EventNamespace:      dotNS,
		WorkflowNamespace:   dotNS,
		PermissionNamespace: qname,
		MetricNamespace:     qname,
		CacheNamespace:      module + ":" + local,
		Fields:              d.EntityFields(),
		Edges:               d.EntityEdges(),
		Actions:             d.EntityActions(),
		Indexes:             d.EntityIndexes(),
		Checks:              d.EntityChecks(),
		ExternalSchema:      d.HasExternalSchema(),
		Permissions:         d.EntityPermissions(),
		// Raw, not yet validated — Phase 2.65 validates and clears it if the
		// profile is not one of the seven.
		Profile:          def.ProfileOf(d),
		Hooks:            d.EntityHooks(),
		WorkflowTriggers: d.EntityWorkflowTriggers(),
		PageBuilders:     d.EntityPageBuilders(),
		Layout:           d.EntityLayout(),
		FieldsByName:     make(map[string]def.FieldDef),
		EdgesByName:      make(map[string]def.EdgeDef),
		ActionsByName:    make(map[string]def.ActionDef),
		FieldValidators:  make(map[string][]def.FieldValidator),
		DefaultValues:    make(map[string]func() any),
		RequiredFields:   make(map[string]bool),
		ImmutableFields:  make(map[string]bool),
		SensitiveFields:  make(map[string]bool),
		ReadOnlyFields:   make(map[string]bool),
		SearchableFields: make(map[string]bool),
		LinkTargets:      make(map[string]*EntitySchema),
		FieldLookups:     make(map[string]*CompiledLookup),
		DynamicLookups:   make(map[string]*CompiledDynamicLookup),
		EdgeTargets:      make(map[string]*EntitySchema),
	}

	// Table name: system entities use QualifiedName as table name;
	// custom entities share "custom_entity_records" filtered by entity_type.
	if d.IsSystem() {
		es.TableName = qname
	} else {
		es.TableName = "custom_entity_records"
	}

	for _, f := range es.Fields {
		es.FieldsByName[f.Name] = f
		if f.Required {
			es.RequiredFields[f.Name] = true
		}
		if f.Immutable {
			es.ImmutableFields[f.Name] = true
		}
		if f.ReadOnly {
			es.ReadOnlyFields[f.Name] = true
		}
		if f.Sensitive {
			es.SensitiveFields[f.Name] = true
		}
		if f.Searchable {
			es.SearchableFields[f.Name] = true
		}
		if f.Default != nil {
			es.DefaultValues[f.Name] = f.Default
		}
		if len(f.Validators) > 0 {
			es.FieldValidators[f.Name] = f.Validators
		}
	}

	es.DisplayField = deriveDisplayField(es)
	es.SearchFields = deriveSearchFields(es)

	for _, e := range es.Edges {
		es.EdgesByName[e.Name] = e
	}

	for _, a := range es.Actions {
		es.ActionsByName[a.Name] = a
	}

	return es
}

// displayFieldPriority is the fixed preference order for [EntitySchema.DisplayField]:
// the conventional "this is the record's name" column names, best first.
var displayFieldPriority = []string{"name", "code", "title", "label", "full_name", "account_name"}

// isSearchableTextType reports whether a field type can participate in a
// free-text `?q=` search. Only string-shaped columns qualify — a substring
// match against a uuid, numeric, boolean or jsonb column is either a type
// error or a full-table cast, never what the user meant.
func isSearchableTextType(t def.FieldType) bool {
	switch t {
	case def.FieldTypeData, def.FieldTypeSmallText, def.FieldTypeLongText, def.FieldTypeNamingSeries:
		return true
	}
	return false
}

// deriveDisplayField resolves the field that names a record to a human.
// Deterministic by construction: the priority list is fixed, and the
// Searchable fallback walks es.Fields in declaration order rather than
// iterating the SearchableFields map (whose order Go randomises, which made
// both the generated picker label and the SDUI cache fingerprint vary
// between runs for any entity with two or more searchable fields).
func deriveDisplayField(es *EntitySchema) string {
	for _, candidate := range displayFieldPriority {
		if f, ok := es.FieldsByName[candidate]; ok && !f.Sensitive {
			return candidate
		}
	}
	for _, f := range es.Fields {
		if f.Searchable && !f.Sensitive && isSearchableTextType(f.Type) {
			return f.Name
		}
	}
	return "id"
}

// deriveSearchFields resolves the ordered set of columns `?q=` matches.
// See [EntitySchema.SearchFields] for the contract this implements.
func deriveSearchFields(es *EntitySchema) []string {
	var out []string
	for _, f := range es.Fields {
		if f.Sensitive || !isSearchableTextType(f.Type) {
			continue
		}
		if f.Searchable || f.Name == es.DisplayField {
			out = append(out, f.Name)
		}
	}
	return out
}

// buildDynamicLookup constructs a CompiledDynamicLookup for a DynamicLink
// field. Returns nil when no declared target resolves, which registry
// validation already prevents.
func buildDynamicLookup(schema *CompiledSchema, f def.FieldDef) *CompiledDynamicLookup {
	names := append([]string(nil), f.LinkTargets...)
	sort.Strings(names)

	dl := &CompiledDynamicLookup{
		Field:         f.Name,
		TypeColumn:    f.Name + "_type",
		TargetsByName: make(map[string]*DynamicLinkTarget, len(names)),
	}
	for _, name := range names {
		target, ok := schema.ByName[name]
		if !ok {
			continue
		}
		searchParam := ""
		if len(target.SearchFields) > 0 {
			searchParam = SearchQueryParam
		}
		t := &DynamicLinkTarget{
			QualifiedName: target.QualifiedName,
			TableName:     target.TableName,
			Label:         target.Label,
			RoutePrefix:   target.RoutePrefix,
			DisplayField:  target.DisplayField,
			SearchParam:   searchParam,
		}
		dl.Targets = append(dl.Targets, t)
		dl.TargetsByName[t.QualifiedName] = t
	}
	if len(dl.Targets) == 0 {
		return nil
	}
	return dl
}

// buildLookup constructs a CompiledLookup for a Link field targeting target.
func buildLookup(target *EntitySchema, multiple bool) *CompiledLookup {
	// Server-side search is offered only when the target can actually serve
	// it; see CompiledLookup.SearchParam.
	searchParam := ""
	if len(target.SearchFields) > 0 {
		searchParam = SearchQueryParam
	}

	return &CompiledLookup{
		TargetQualifiedName: target.QualifiedName,
		TargetLabel:         target.Label,
		SearchURL:           target.RoutePrefix,
		SearchParam:         searchParam,
		ValueField:          "id",
		LabelField:          target.DisplayField,
		Multiple:            multiple,
	}
}

func emitRoutes(es *EntitySchema) []RouteDescriptor {
	qname := es.QualifiedName
	base := es.RoutePrefix

	routes := []RouteDescriptor{
		{Method: "GET", Path: base, EntityQualifiedName: qname, Module: es.Module, Resource: es.APIResource, Operation: "list", RequiredPermission: "read"},
		{Method: "GET", Path: base + "/:id", EntityQualifiedName: qname, Module: es.Module, Resource: es.APIResource, Operation: "get", RequiredPermission: "read"},
		{Method: "POST", Path: base, EntityQualifiedName: qname, Module: es.Module, Resource: es.APIResource, Operation: "create", RequiredPermission: "create"},
		{Method: "PATCH", Path: base + "/:id", EntityQualifiedName: qname, Module: es.Module, Resource: es.APIResource, Operation: "update", RequiredPermission: "write"},
		{Method: "DELETE", Path: base + "/:id", EntityQualifiedName: qname, Module: es.Module, Resource: es.APIResource, Operation: "delete", RequiredPermission: "delete"},
	}

	for _, action := range es.Actions {
		method := string(action.Method)
		if method == "" {
			method = "POST"
		}
		perm := action.Permission
		if perm == "" {
			perm = "write"
		}
		routes = append(routes, RouteDescriptor{
			Method:              method,
			Path:                base + "/:id/" + action.Name,
			EntityQualifiedName: qname,
			Module:              es.Module,
			Resource:            es.APIResource,
			Operation:           "action",
			ActionName:          action.Name,
			RequiredPermission:  perm,
		})
	}

	return routes
}

// emitPermissionGrants converts a compiled EntitySchema's PermissionSet into
// a flat list of PermissionGrant records. Each permission identifier in the
// PermissionSet produces exactly one PermissionGrant binding that identifier
// to the entity and operation it controls.
//
// The resulting grants are loaded by the PolicyEvaluator at startup. The
// evaluator pairs them with a separate role-to-permission mapping (managed by
// the IAM module) to resolve authorization decisions. No role names appear here.
func emitPermissionGrants(es *EntitySchema) []auth.PermissionGrant {
	perms := es.Permissions
	entity := es.QualifiedName

	var grants []auth.PermissionGrant
	for _, perm := range perms.Create {
		grants = append(grants, auth.PermissionGrant{Permission: perm, Entity: entity, Action: "create"})
	}
	for _, perm := range perms.Read {
		grants = append(grants, auth.PermissionGrant{Permission: perm, Entity: entity, Action: "read"})
	}
	for _, perm := range perms.Write {
		grants = append(grants, auth.PermissionGrant{Permission: perm, Entity: entity, Action: "write"})
	}
	for _, perm := range perms.Delete {
		grants = append(grants, auth.PermissionGrant{Permission: perm, Entity: entity, Action: "delete"})
	}
	for actionName, actionPerms := range perms.Actions {
		for _, perm := range actionPerms {
			grants = append(grants, auth.PermissionGrant{Permission: perm, Entity: entity, Action: actionName})
		}
	}

	// ActionDef.Permission is the authoritative declaration for a custom
	// action; PermissionSet.Actions is the older, map-shaped way of saying
	// the same thing and both are honoured.
	//
	// Only the map used to be read. An entity declaring Permission on the
	// ActionDef and nothing in the map produced no grant, while the router
	// still mounted the route behind a permission check — so the action was
	// unreachable for every caller, including one holding exactly the
	// permission declared. Fail-closed, but a declared permission silently
	// ignored. PermissionSet.Actions' own doc comment already described
	// ActionDef.Permission as the thing being checked.
	//
	// An empty Permission inherits the entity's Write permissions, matching
	// ActionDef.Permission's documented default and the "write" fallback in
	// the route descriptor.
	seen := make(map[string]struct{}, len(grants))
	for _, g := range grants {
		seen[g.Permission+"\x00"+g.Action] = struct{}{}
	}
	addGrant := func(perm, actionName string) {
		key := perm + "\x00" + actionName
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		grants = append(grants, auth.PermissionGrant{Permission: perm, Entity: entity, Action: actionName})
	}
	for _, action := range es.Actions {
		if action.Permission != "" {
			addGrant(action.Permission, action.Name)
			continue
		}
		for _, perm := range perms.Write {
			addGrant(perm, action.Name)
		}
	}

	return grants
}

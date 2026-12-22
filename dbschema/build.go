package dbschema

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"awo.so/awo/compiler"
	"awo.so/awo/def"
)

// Build derives the complete desired PostgreSQL schema from a compiled schema.
//
// Only system entities produce tables. Two kinds are skipped:
//
//   - Custom (JSONB) entities deliberately share the single
//     `custom_entity_records` table, infrastructure owned by a bootstrap
//     migration rather than generated per entity — see
//     [compiler.EntitySchema.TableName].
//   - Entities marked [def.SystemDefinition.ExternalSchema], whose isolation
//     model the generator has no vocabulary for and whose table is therefore
//     hand-maintained.
//
// Tables are returned in name order. Callers needing dependency order for DDL
// emission use [Schema.CreateOrder].
func Build(cs *compiler.CompiledSchema, opts Options) (*Schema, error) {
	opts = opts.withDefaults()

	out := &Schema{}
	for _, es := range cs.Entities {
		if !es.IsSystem || es.ExternalSchema {
			continue
		}
		t, err := BuildTable(es, opts)
		if err != nil {
			return nil, err
		}
		out.Tables = append(out.Tables, t)
	}
	out.sortTables()
	return out, nil
}

// Options configures schema generation.
type Options struct {
	// ServingRole is the restricted role granted DML on every generated
	// table. Empty uses [DefaultServingRole]; "-" emits no grants at all.
	ServingRole string
}

func (o Options) withDefaults() Options {
	if o.ServingRole == "" {
		o.ServingRole = DefaultServingRole
	}
	return o
}

func (o Options) grants() []Grant {
	if o.ServingRole == "-" {
		return nil
	}
	return []Grant{{
		Role:       o.ServingRole,
		Privileges: []string{"SELECT", "INSERT", "UPDATE", "DELETE"},
	}}
}

// Constraint naming follows PostgreSQL's own defaults wherever a hand-written
// migration could have produced the object inline:
//
//	primary key      <table>_pkey
//	foreign key      <table>_<column>_fkey
//	check            <table>_<column>_check
//
// That is not cosmetic. Every applied migration in this repository writes its
// foreign keys and option checks inline on the column, so PostgreSQL named
// them, and a generator using its own prefixes would report every existing
// database as drifted and propose dropping and recreating constraints that are
// already correct. Where no inline form exists — a tenant-scoped composite
// UNIQUE cannot be written inline — the generator uses "uq_<table>_<column>",
// and [def.FieldDef.UniqueName] exists so an entity whose constraint was
// already named something else can say so instead of being renamed.
//
// BuildTable derives one table from one compiled entity.
//
// This function is the single place that decides what entity metadata means in
// PostgreSQL. Everything else — DDL rendering, diffing, parity checking —
// consumes its output, so a mapping decision cannot be made twice and
// disagree with itself.
func BuildTable(es *compiler.EntitySchema, opts Options) (*Table, error) {
	opts = opts.withDefaults()

	if !es.IsSystem {
		return nil, &UnsupportedError{
			Entity: es.QualifiedName,
			Reason: "custom (JSONB) entities share the custom_entity_records table and have no generated table of their own",
		}
	}

	tenantScoped, err := scopeIsTenantScoped(es)
	if err != nil {
		return nil, err
	}

	t := &Table{
		Name:       es.QualifiedName,
		Comment:    es.Description,
		Entity:     es.QualifiedName,
		PrimaryKey: []string{ColID},
		Grants:     opts.grants(),
	}

	// ── Framework-managed columns ────────────────────────────────────────────
	//
	// This set is not a convention the generator chose — it is the column
	// contract contrib/pgx.Repository.systemColumnsAndScanner reads. A
	// generated table missing any of these produces "column does not exist"
	// on every query of the entity, which is exactly what the previous
	// generator did by omitting custom_fields.
	t.Columns = append(t.Columns, Column{
		Name:    ColID,
		Type:    CanonicalType("uuid"),
		NotNull: true,
		Default: "gen_random_uuid()",
	})
	if tenantScoped {
		t.Columns = append(t.Columns, Column{
			Name:    ColTenantID,
			Type:    CanonicalType("uuid"),
			NotNull: true,
		})
		t.ForeignKeys = append(t.ForeignKeys, ForeignKey{
			Name:       constraintName(es.QualifiedName, ColTenantID, "fkey"),
			Columns:    []string{ColTenantID},
			RefTable:   TenantTable,
			RefColumns: []string{ColID},
		})
	}
	t.Columns = append(t.Columns, Column{
		Name:    ColCreatedAt,
		Type:    CanonicalType("timestamptz"),
		NotNull: true,
		Default: "now()",
	})
	// Every entity table carries the optimistic-concurrency token, including
	// entities with no updated_at: immutability of a column is not the same
	// claim as "no concurrent writer can race a delete".
	t.Columns = append(t.Columns, Column{
		Name:    ColRowVersion,
		Type:    CanonicalType("bigint"),
		NotNull: true,
		Default: "1",
	})
	if es.HasUpdatedAt {
		t.Columns = append(t.Columns, Column{
			Name:    ColUpdatedAt,
			Type:    CanonicalType("timestamptz"),
			NotNull: true,
			Default: "now()",
		})
		t.Triggers = append(t.Triggers, Trigger{
			Name:     TriggerSetUpdatedAt,
			Timing:   "BEFORE",
			Events:   []string{"UPDATE"},
			ForEach:  "ROW",
			Function: FuncSetUpdatedAt,
		})
	}

	// ── Declared fields ──────────────────────────────────────────────────────
	for _, f := range es.Fields {
		if err := appendField(t, es, f, tenantScoped); err != nil {
			return nil, err
		}
	}

	if es.HasCustomFields {
		t.Columns = append(t.Columns, Column{
			Name:    ColCustomFields,
			Type:    CanonicalType("jsonb"),
			NotNull: true,
			Default: CanonicalDefault("'{}'::jsonb"),
			Comment: "tenant-defined custom field values",
		})
	}

	// ── Declared table-level checks ──────────────────────────────────────────
	for _, c := range es.Checks {
		if c.Name == "" || c.Expr == "" {
			return nil, &UnsupportedError{Entity: es.QualifiedName,
				Reason: "a CheckDef requires both Name and Expr"}
		}
		t.Checks = append(t.Checks, Check{Name: c.Name, Expr: c.Expr})
	}

	// ── Declared indexes ─────────────────────────────────────────────────────
	if err := appendDeclaredIndexes(t, es); err != nil {
		return nil, err
	}

	// ── Framework indexes ────────────────────────────────────────────────────
	//
	// A tenant_id index is not redundant with the tenant-scoped unique
	// constraints above: RLS appends `tenant_id = current_tenant_id()` to
	// every single query against the table, so it is the one predicate
	// guaranteed to be present.
	// Skipped when a declared index already leads with tenant_id: a composite
	// (tenant_id, status) index serves a tenant_id-only lookup through its
	// leftmost prefix, so emitting a second single-column index would be
	// redundant storage and write cost for no query it can answer better.
	derivedTenantIdx := constraintName("idx", es.QualifiedName, ColTenantID)
	if tenantScoped && !leadsDeclaredIndex(es, ColTenantID) && !declaresIndexNamed(es, derivedTenantIdx) {
		t.Indexes = append(t.Indexes, Index{Name: derivedTenantIdx, Columns: []string{ColTenantID}})
	}

	// ── Row-level security ───────────────────────────────────────────────────
	if tenantScoped {
		t.RLS = &RLS{
			Enabled: true,
			Forced:  true,
			Policies: []Policy{{
				Name:    PolicyTenantIsolation,
				Command: "ALL",
				Using:   ColTenantID + " = " + FuncCurrentTenantID + "()",
			}},
		}
	}

	dedupeDerivedIndexes(t, es)
	normalizeTable(t)
	return t, nil
}

// dedupeDerivedIndexes drops a generator-derived index whose name collides
// with one the entity declared.
//
// The collision is not hypothetical: the derived FK index for iam_login_audit's
// user_id is named "idx_iam_login_audit_user_id" by convention, and the applied
// schema has an index of exactly that name over (tenant_id, user_id) with a
// partial predicate. Declaring the real one left both in the desired schema,
// and the differ then reported the same index as mismatched twice. The
// declared one is authoritative: it describes a real object, name included.
func dedupeDerivedIndexes(t *Table, es *compiler.EntitySchema) {
	declared := make(map[string]bool, len(es.Indexes))
	for _, idx := range es.Indexes {
		declared[idx.Name] = true
	}
	if len(declared) == 0 {
		return
	}
	seen := make(map[string]bool, len(t.Indexes))
	out := t.Indexes[:0]
	for _, idx := range t.Indexes {
		if seen[idx.Name] {
			continue
		}
		seen[idx.Name] = true
		out = append(out, idx)
	}
	t.Indexes = out

	// Same for unique constraints: a declared composite unique and a
	// field-derived one can share a name when UniqueName points at it.
	useen := make(map[string]bool, len(t.Uniques))
	uout := t.Uniques[:0]
	for _, u := range t.Uniques {
		if useen[u.Name] {
			continue
		}
		useen[u.Name] = true
		uout = append(uout, u)
	}
	t.Uniques = uout
}

// scopeIsTenantScoped reports whether the entity carries a tenant_id column
// and RLS, and rejects scopes the generator cannot express.
//
// ScopeOrganization, ScopeOrganizationTree and ScopeUser are refused rather
// than approximated. The previous generator emitted, for organisation scopes,
// an RLS policy referencing an `org_id` column it never created — while
// def/scope.go documents the column as `organization_id`. No registered entity
// uses those scopes, so the branch had never run; emitting DDL that references
// a column that does not exist is a worse failure than refusing to generate,
// because it fails at migration time with a message about SQL rather than
// about metadata.
func scopeIsTenantScoped(es *compiler.EntitySchema) (bool, error) {
	switch es.Scope {
	case def.ScopeSystem:
		return false, nil
	case def.ScopeTenant, "":
		return true, nil
	default:
		return false, &UnsupportedError{
			Entity: es.QualifiedName,
			Reason: fmt.Sprintf("scope %q has no schema mapping: it requires an isolation "+
				"column (def/scope.go names it organization_id) and a RESTRICTIVE policy "+
				"that no part of the framework emits or enforces yet. Declare the entity "+
				"as %q and enforce the narrower scope in the runtime, or implement the "+
				"scope end to end before using it", es.Scope, def.ScopeTenant),
		}
	}
}

// appendField maps one FieldDef onto columns, constraints and indexes.
func appendField(t *Table, es *compiler.EntitySchema, f def.FieldDef, tenantScoped bool) error {
	colType, err := columnType(es, f)
	if err != nil {
		return err
	}

	col := Column{
		Name:    f.Name,
		Type:    colType,
		NotNull: f.Required,
		Default: CanonicalDefault(f.DefaultSQL),
		Comment: f.Description,
	}

	t.Columns = append(t.Columns, col)

	// Uniqueness. Tenant-scoped entities get (tenant_id, field); see
	// def.FieldDef.Unique for why a global unique would be both wrong and a
	// cross-tenant existence oracle.
	if f.Unique {
		cols := []string{f.Name}
		if tenantScoped {
			cols = []string{ColTenantID, f.Name}
		}
		name := f.UniqueName
		if name == "" {
			name = constraintName("uq", es.QualifiedName, f.Name)
		}
		t.Uniques = append(t.Uniques, Unique{Name: name, Columns: cols})
	}

	// Select option sets become CHECK constraints: the database, not only the
	// runtime, rejects a value outside the declared set.
	if f.Type == def.FieldTypeSelect && len(f.Options) > 0 {
		quoted := make([]string, len(f.Options))
		for i, o := range f.Options {
			quoted[i] = QuoteLiteral(o)
		}
		t.Checks = append(t.Checks, Check{
			Name: constraintName(es.QualifiedName, f.Name, "check"),
			Expr: fmt.Sprintf("%s IN (%s)", QuoteIdent(f.Name), strings.Join(quoted, ", ")),
		})
	}

	// Numeric bounds become a CHECK, so Min/Max is enforced by the database
	// and not only by the runtime pipeline. The applied schema already has
	// two of these by hand (platform_feature_flag's 0..100 rollout, and
	// platform_organization's depth >= 0), which is the evidence that the
	// bound belongs in the table rather than only in Go.
	if (f.Min != nil || f.Max != nil) && isNumericFieldType(f.Type) {
		var bounds []string
		if f.Min != nil {
			bounds = append(bounds, fmt.Sprintf("%s >= %s", QuoteIdent(f.Name), formatBound(*f.Min)))
		}
		if f.Max != nil {
			bounds = append(bounds, fmt.Sprintf("%s <= %s", QuoteIdent(f.Name), formatBound(*f.Max)))
		}
		name := f.CheckName
		if name == "" {
			name = constraintName(es.QualifiedName, f.Name, "check")
		}
		t.Checks = append(t.Checks, Check{Name: name, Expr: strings.Join(bounds, " AND ")})
	}

	switch f.Type {
	case def.FieldTypeLink:
		if f.LinkTarget == "" {
			return &UnsupportedError{Entity: es.QualifiedName, Field: f.Name,
				Reason: "FieldTypeLink requires LinkTarget"}
		}
		target := es.LinkTargets[f.Name]
		refTable := f.LinkTarget
		if target != nil {
			refTable = target.TableName
		}
		t.ForeignKeys = append(t.ForeignKeys, ForeignKey{
			Name:       constraintName(es.QualifiedName, f.Name, "fkey"),
			Columns:    []string{f.Name},
			RefTable:   refTable,
			RefColumns: []string{ColID},
		})
		// An unindexed FK makes every delete of a referenced row scan this
		// table, and every join through the reference a sequential scan.
		// Skipped when a declared index already leads with the column: its
		// leftmost prefix serves the same lookups, and a second
		// single-column index would be redundant write cost.
		derived := constraintName("idx", es.QualifiedName, f.Name)
		if !indexAlreadyServes(es, f.Name, tenantScoped) && !declaresIndexNamed(es, derived) {
			t.Indexes = append(t.Indexes, Index{Name: derived, Columns: []string{f.Name}})
		}

	case def.FieldTypeDynamicLink:
		if err := appendDynamicLink(t, es, f); err != nil {
			return err
		}
	}

	// Trigram index for declared free-text search. Only the bounded text types
	// get one: `?q=` matches with ILIKE '%term%', which can only use a GIN
	// trigram index, and only these types are in EntitySchema.SearchFields.
	if f.Searchable && (f.Type == def.FieldTypeData || f.Type == def.FieldTypeSmallText) &&
		!declaresTrigramIndex(es, f.Name) {
		t.Indexes = append(t.Indexes, Index{
			Name:    constraintName("idx", es.QualifiedName, f.Name, "trgm"),
			Columns: []string{QuoteIdent(f.Name) + " gin_trgm_ops"},
			Method:  "gin",
		})
	}

	return nil
}

// DynamicLinkTypeColumn returns the companion column holding a dynamic link's
// target entity name. Exported because the compiler, the repository and the
// SDUI adapter all need to agree on it.
func DynamicLinkTypeColumn(field string) string { return field + "_type" }

// appendDynamicLink emits the two-column storage for a polymorphic reference,
// plus the constraints that make the pair meaningful.
//
// The value column keeps the field's own name and the companion column is
// "<field>_type". The alternative spelling — "<field>_id" for the value and
// "<field>_type" for the type — was considered and rejected: every other part
// of the framework maps a declared field name to a column of the same name
// (contrib/pgx.Repository.systemColumnsAndScanner builds its SELECT list that
// way), so "<field>_id" would require introducing a field-name→column-name
// indirection into the repository's column contract for no gain. The pair is
// equally self-describing either way.
func appendDynamicLink(t *Table, es *compiler.EntitySchema, f def.FieldDef) error {
	if len(f.LinkTargets) == 0 {
		return &UnsupportedError{Entity: es.QualifiedName, Field: f.Name,
			Reason: "FieldTypeDynamicLink requires LinkTargets: a polymorphic " +
				"reference whose permitted target entities are undeclared cannot be " +
				"validated against anything"}
	}

	typeCol := DynamicLinkTypeColumn(f.Name)
	t.Columns = append(t.Columns, Column{
		Name:    typeCol,
		Type:    CanonicalType("text"),
		NotNull: f.Required,
		Comment: "target entity of the " + f.Name + " polymorphic reference",
	})

	// The permitted target set, enforced by the database and not only by the
	// runtime. Sorted so the constraint text is identical for identical
	// metadata regardless of declaration order.
	targets := append([]string(nil), f.LinkTargets...)
	sort.Strings(targets)
	quoted := make([]string, len(targets))
	for i, name := range targets {
		quoted[i] = QuoteLiteral(name)
	}
	t.Checks = append(t.Checks, Check{
		Name: constraintName(es.QualifiedName, typeCol, "check"),
		Expr: fmt.Sprintf("%s IN (%s)", QuoteIdent(typeCol), strings.Join(quoted, ", ")),
	})

	// Both columns or neither. Without this a row can carry an id with no
	// type — an identifier that does not reliably identify its target, which
	// is precisely the partial implementation that must not ship.
	t.Checks = append(t.Checks, Check{
		Name: constraintName(es.QualifiedName, f.Name, "pair", "check"),
		Expr: fmt.Sprintf("(%s IS NULL) = (%s IS NULL)",
			QuoteIdent(f.Name), QuoteIdent(typeCol)),
	})

	// A polymorphic reference cannot have a foreign key — a column cannot
	// reference several tables — so the index on (type, id) is what makes
	// "find the rows pointing at this record" answerable at all, and the
	// runtime existence check is what replaces referential integrity
	// (contrib/pgx/link_references.go).
	t.Indexes = append(t.Indexes, Index{
		Name:    constraintName("idx", es.QualifiedName, f.Name, "target"),
		Columns: []string{typeCol, f.Name},
	})
	return nil
}

// appendDeclaredIndexes maps def.IndexDef declarations, validating that every
// column named actually exists on the table.
func appendDeclaredIndexes(t *Table, es *compiler.EntitySchema) error {
	seen := make(map[string]bool, len(es.Indexes))
	for _, idx := range es.Indexes {
		if idx.Name == "" {
			return &UnsupportedError{Entity: es.QualifiedName,
				Reason: "an IndexDef with no Name cannot be generated or diffed"}
		}
		if seen[idx.Name] {
			return &UnsupportedError{Entity: es.QualifiedName,
				Reason: fmt.Sprintf("duplicate index name %q", idx.Name)}
		}
		seen[idx.Name] = true
		if len(idx.Columns) == 0 {
			return &UnsupportedError{Entity: es.QualifiedName,
				Reason: fmt.Sprintf("index %q names no columns", idx.Name)}
		}
		for _, c := range idx.Columns {
			// An index key may be an expression rather than a bare column:
			// "path text_pattern_ops" names an operator class, "created_at
			// DESC" a sort direction. Validate the leading identifier, which
			// is the part that must name a real column either way.
			if _, ok := t.Column(indexKeyColumn(c)); !ok {
				return &UnsupportedError{Entity: es.QualifiedName,
					Reason: fmt.Sprintf("index %q references column %q, which this entity does not have",
						idx.Name, indexKeyColumn(c)),
				}
			}
		}

		// A unique declaration without a predicate is a table constraint,
		// which is what shows up in pg_constraint and what a diff of
		// constraints can compare. With a predicate it can only be a partial
		// unique INDEX — PostgreSQL has no partial table constraint.
		if idx.Unique && idx.Where == "" {
			t.Uniques = append(t.Uniques, Unique{Name: idx.Name, Columns: idx.Columns})
			continue
		}
		t.Indexes = append(t.Indexes, Index{
			Name:    idx.Name,
			Columns: idx.Columns,
			Unique:  idx.Unique,
			Method:  idx.Method,
			Where:   idx.Where,
		})
	}
	return nil
}

// columnType maps a field type to its canonical PostgreSQL type.
//
// Unknown types are an error, never a silent fallback: a field the generator
// does not understand must stop generation, not land in the table as something
// plausible.
func columnType(es *compiler.EntitySchema, f def.FieldDef) (string, error) {
	switch f.Type {
	case def.FieldTypeData:
		return CanonicalType(fmt.Sprintf("varchar(%d)", maxLenOr(f.MaxLen, 255))), nil
	case def.FieldTypeSmallText:
		return CanonicalType(fmt.Sprintf("varchar(%d)", maxLenOr(f.MaxLen, 1024))), nil
	case def.FieldTypeLongText:
		return CanonicalType("text"), nil
	case def.FieldTypeInt:
		// Width comes from metadata; 0 means 64. registry.BuildFrom has
		// already refused anything else, so there is no third case to guess at.
		if f.IntWidth == 32 {
			return CanonicalType("integer"), nil
		}
		return CanonicalType("bigint"), nil
	case def.FieldTypeFloat:
		return CanonicalType("double precision"), nil
	case def.FieldTypeCurrency:
		return CanonicalType("numeric(20,4)"), nil
	case def.FieldTypeBool:
		return CanonicalType("boolean"), nil
	case def.FieldTypeDate:
		return CanonicalType("date"), nil
	case def.FieldTypeDateTime:
		return CanonicalType("timestamptz"), nil
	case def.FieldTypeTime:
		return CanonicalType("time"), nil
	case def.FieldTypeSelect:
		// MaxLen is honoured so a declared bound and the column width cannot
		// disagree; the applied business_expense migration uses varchar(20)
		// for its selects while the old generator hardcoded 100.
		return CanonicalType(fmt.Sprintf("varchar(%d)", maxLenOr(f.MaxLen, 100))), nil
	case def.FieldTypeMultiSelect:
		return CanonicalType("text[]"), nil
	case def.FieldTypeNamingSeries:
		return CanonicalType(fmt.Sprintf("varchar(%d)", maxLenOr(f.MaxLen, 100))), nil
	case def.FieldTypeJSON:
		return CanonicalType("jsonb"), nil
	case def.FieldTypeLink, def.FieldTypeDynamicLink:
		return CanonicalType("uuid"), nil
	case def.FieldTypeLinkList:
		return CanonicalType("uuid[]"), nil
	default:
		return "", &UnsupportedError{Entity: es.QualifiedName, Field: f.Name,
			Reason: fmt.Sprintf("field type %q has no PostgreSQL mapping", f.Type)}
	}
}

func maxLenOr(n, fallback int) int {
	if n > 0 {
		return n
	}
	return fallback
}

// normalizeTable sorts every constraint and index collection by name so that
// identical metadata always produces byte-identical output, regardless of the
// order fields happened to be visited in. Columns keep emission order, which
// is cosmetic but readable (framework columns, then declared fields).
func normalizeTable(t *Table) {
	sort.Slice(t.Uniques, func(i, j int) bool { return t.Uniques[i].Name < t.Uniques[j].Name })
	sort.Slice(t.Checks, func(i, j int) bool { return t.Checks[i].Name < t.Checks[j].Name })
	sort.Slice(t.ForeignKeys, func(i, j int) bool { return t.ForeignKeys[i].Name < t.ForeignKeys[j].Name })
	sort.Slice(t.Indexes, func(i, j int) bool { return t.Indexes[i].Name < t.Indexes[j].Name })
	sort.Slice(t.Triggers, func(i, j int) bool { return t.Triggers[i].Name < t.Triggers[j].Name })
	sort.Slice(t.Grants, func(i, j int) bool { return t.Grants[i].Role < t.Grants[j].Role })
	if t.RLS != nil {
		sort.Slice(t.RLS.Policies, func(i, j int) bool { return t.RLS.Policies[i].Name < t.RLS.Policies[j].Name })
	}
}

// CreateOrder returns table names in an order safe for CREATE TABLE: a table
// appears after every table its foreign keys reference.
//
// Self-references and reference cycles are tolerated — the cycle's members are
// emitted in name order and their foreign keys still render, which PostgreSQL
// accepts as long as the whole set is applied in one transaction. The compiler
// already rejects genuine circular FK declarations
// (compiler.Compile phase 2.7), so a cycle here means an external reference
// (platform_tenant) rather than a metadata error.
func (s *Schema) CreateOrder() []string {
	known := make(map[string]*Table, len(s.Tables))
	for _, t := range s.Tables {
		known[t.Name] = t
	}

	var order []string
	placed := make(map[string]bool, len(s.Tables))
	inProgress := make(map[string]bool, len(s.Tables))

	var visit func(name string)
	visit = func(name string) {
		if placed[name] || inProgress[name] {
			return
		}
		t := known[name]
		if t == nil {
			return // external table; not ours to create
		}
		inProgress[name] = true
		deps := make([]string, 0, len(t.ForeignKeys))
		for _, fk := range t.ForeignKeys {
			if fk.RefTable != name {
				deps = append(deps, fk.RefTable)
			}
		}
		sort.Strings(deps)
		for _, d := range deps {
			visit(d)
		}
		inProgress[name] = false
		placed[name] = true
		order = append(order, name)
	}

	for _, name := range s.TableNames() {
		visit(name)
	}
	return order
}

// isNumericFieldType reports whether a numeric range CHECK is meaningful.
func isNumericFieldType(t def.FieldType) bool {
	switch t {
	case def.FieldTypeInt, def.FieldTypeFloat, def.FieldTypeCurrency:
		return true
	}
	return false
}

// formatBound renders a numeric bound without a trailing ".0" for whole
// numbers, so a CHECK generated from Min: 0 reads "depth >= 0" and compares
// equal to the hand-written constraint it replaces.
func formatBound(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// leadsDeclaredIndex reports whether the entity declares an index whose first
// column is col.
//
// A B-tree index on (a, b) answers every lookup an index on (a) alone would,
// through its leftmost prefix. So when metadata already declares such an
// index, the generator's own derived single-column index for that column is
// pure redundancy: more storage, slower writes, no query served better.
func leadsDeclaredIndex(es *compiler.EntitySchema, col string) bool {
	for _, idx := range es.Indexes {
		if len(idx.Columns) > 0 && indexKeyColumn(idx.Columns[0]) == col {
			return true
		}
	}
	return false
}

// indexAlreadyServes reports whether a declared index already covers lookups
// on col, making the generator's derived single-column index redundant.
//
// Leading on col is the obvious case. The second case is specific to a
// tenant-scoped table: row-level security appends
// `tenant_id = current_tenant_id()` to every query against it, so an index on
// (tenant_id, col) is matched by every lookup on col that can ever run, and a
// standalone (col) index adds write cost for queries that do not exist. That
// is why the applied schema indexes its foreign keys as (tenant_id, fk)
// throughout — platform_org_assignment's (tenant_id, user_id) and
// (tenant_id, organization_id) are exactly this, and treating them as not
// covering user_id and organization_id would have the generator propose two
// indexes the table does not need.
//
// Partial indexes do not count: a predicate means the index covers only some
// rows, so it cannot stand in for an unconditional one.
func indexAlreadyServes(es *compiler.EntitySchema, col string, tenantScoped bool) bool {
	if leadsDeclaredIndex(es, col) {
		return true
	}
	if !tenantScoped {
		return false
	}
	for _, idx := range es.Indexes {
		if idx.Where != "" || len(idx.Columns) < 2 {
			continue
		}
		if indexKeyColumn(idx.Columns[0]) == ColTenantID && indexKeyColumn(idx.Columns[1]) == col {
			return true
		}
	}
	return false
}

// indexKeyColumn extracts the column name from an index key, which may carry
// an operator class ("path text_pattern_ops") or a sort direction
// ("created_at DESC") after it.
func indexKeyColumn(key string) string {
	k := strings.TrimSpace(key)
	k = strings.Trim(k, `"`)
	if i := strings.IndexAny(k, ` "(`); i > 0 {
		k = k[:i]
	}
	return strings.Trim(k, `"`)
}

// declaresIndexNamed reports whether the entity declares an index by this name.
func declaresIndexNamed(es *compiler.EntitySchema, name string) bool {
	for _, idx := range es.Indexes {
		if idx.Name == name {
			return true
		}
	}
	return false
}

// declaresTrigramIndex reports whether the entity declares a GIN index whose
// first key mentions col — the hand-named equivalent of the trigram index the
// generator would otherwise derive from Searchable.
func declaresTrigramIndex(es *compiler.EntitySchema, col string) bool {
	for _, idx := range es.Indexes {
		if !strings.EqualFold(idx.Method, "gin") || len(idx.Columns) == 0 {
			continue
		}
		if indexKeyColumn(idx.Columns[0]) == col {
			return true
		}
	}
	return false
}

// ExternalTables returns the table names of entities marked
// [def.SystemDefinition.ExternalSchema] — declared entities whose tables are
// hand-maintained.
//
// Callers comparing metadata against a database need it: such a table has an
// entity but no generated counterpart, so without this it is reported as an
// orphan ("exists in the database but no entity describes it"), which is the
// opposite of true.
func ExternalTables(cs *compiler.CompiledSchema) []string {
	var out []string
	for _, es := range cs.Entities {
		if es.IsSystem && es.ExternalSchema {
			out = append(out, es.TableName)
		}
	}
	sort.Strings(out)
	return out
}

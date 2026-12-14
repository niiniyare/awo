// Package dbschema is the single, authoritative representation of the
// PostgreSQL schema Awo's entity metadata describes.
//
// # Why an intermediate representation
//
// Three things need to talk about "the schema", and before this package they
// could only talk about it as SQL text:
//
//   - the generator, which derives the desired schema from compiled metadata;
//   - introspection, which reads the schema a live database actually has;
//   - the differ, which must decide whether those two agree.
//
// Comparing generated SQL strings cannot answer the third question. `varchar(255)`
// and `character varying(255)` are the same column; `DEFAULT NOW()` and
// `DEFAULT now()` are the same default; a constraint PostgreSQL lists in a
// different order is the same constraint. A text diff reports all three as
// drift, which makes drift detection useless precisely when it matters.
//
// So metadata → [Schema] and database → [Schema] are two independent mappings
// into one comparable model, and SQL is produced from that model rather than
// being the model. There is exactly one place that decides what a field type
// means in PostgreSQL ([BuildTable]), and exactly one place that decides
// whether two schemas agree ([Compare]).
//
// # What this package does NOT own
//
// Shared infrastructure — extensions, `set_tenant_context()`,
// `current_tenant_id()`, `set_updated_at()`, the naming-series counter table —
// belongs to `migration/bootstrap` and is applied before any entity table.
// This package references those objects (a policy calls `current_tenant_id()`,
// a trigger calls `set_updated_at()`) but never redefines them. The previous
// generator shipped its own copies of all of them, which is the "second source
// of schema truth" this package exists to remove.
package dbschema

import (
	"fmt"
	"sort"
	"strings"
)

// ── Identifiers used by the framework contract ───────────────────────────────

const (
	// ColID is the primary-key column present on every entity table.
	ColID = "id"

	// ColTenantID is the tenant-isolation column present on every entity whose
	// scope is not [def.ScopeSystem].
	ColTenantID = "tenant_id"

	// ColCreatedAt and ColUpdatedAt are the framework-managed timestamps.
	ColCreatedAt = "created_at"
	ColUpdatedAt = "updated_at"

	// ColCustomFields is the jsonb column carrying tenant-defined custom field
	// values. Present unless the entity declares NoCustomFields.
	ColCustomFields = "custom_fields"

	// TenantTable is the table every tenant_id column references.
	TenantTable = "platform_tenant"

	// PolicyTenantIsolation is the name of the per-table RLS policy enforcing
	// tenant scope. Unqualified by table, matching every migration already
	// applied in the field — policy names are scoped to their table in
	// PostgreSQL, so a per-table prefix would buy nothing and would make every
	// existing database report drift.
	PolicyTenantIsolation = "tenant_isolation"

	// TriggerSetUpdatedAt is the per-table BEFORE UPDATE trigger name, and
	// FuncSetUpdatedAt the bootstrap-provided function it calls.
	TriggerSetUpdatedAt = "trg_set_updated_at"
	FuncSetUpdatedAt    = "set_updated_at"

	// FuncCurrentTenantID is the bootstrap-provided function the tenant
	// isolation policy calls.
	FuncCurrentTenantID = "current_tenant_id"

	// DefaultServingRole is the restricted role the application serves under.
	// It is never a table owner, so RLS applies to it.
	DefaultServingRole = "awo_app"
)

// ── Model ────────────────────────────────────────────────────────────────────

// Schema is a set of tables. Tables are kept sorted by name so that any
// traversal — rendering, diffing, printing — is deterministic.
type Schema struct {
	Tables []*Table
}

// Table returns the table with the given name, or nil.
func (s *Schema) Table(name string) *Table {
	for _, t := range s.Tables {
		if t.Name == name {
			return t
		}
	}
	return nil
}

// TableNames returns every table name, sorted.
func (s *Schema) TableNames() []string {
	out := make([]string, 0, len(s.Tables))
	for _, t := range s.Tables {
		out = append(out, t.Name)
	}
	sort.Strings(out)
	return out
}

// sortTables orders tables by name. Called after construction so that output
// never depends on map iteration or discovery order.
func (s *Schema) sortTables() {
	sort.Slice(s.Tables, func(i, j int) bool { return s.Tables[i].Name < s.Tables[j].Name })
}

// Table is one PostgreSQL table and everything attached to it.
type Table struct {
	Name    string
	Comment string

	// Columns are in emission order: framework columns first, then declared
	// fields in metadata declaration order, then custom_fields. Column order
	// is cosmetic in PostgreSQL (every read names its columns), so the differ
	// compares columns by name, not position.
	Columns []Column

	PrimaryKey  []string
	Uniques     []Unique
	Checks      []Check
	ForeignKeys []ForeignKey
	Indexes     []Index

	// RLS is nil for a table with no row-level security (system-scoped
	// entities, which carry no tenant_id).
	RLS *RLS

	Triggers []Trigger

	// Grants are the privileges the restricted serving role needs. They are
	// emitted in generated DDL but treated as advisory by [Compare] — see
	// Compare's own documentation for why.
	Grants []Grant

	// Entity is the compiled entity this table was derived from, empty when
	// the table came from database introspection or is infrastructure.
	Entity string
}

// Column returns the named column and whether it exists.
func (t *Table) Column(name string) (Column, bool) {
	for _, c := range t.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return Column{}, false
}

// Column is one table column.
type Column struct {
	Name string

	// Type is the canonical PostgreSQL type — always the form
	// [CanonicalType] produces, on both the generated and the introspected
	// side, so the two are directly comparable.
	Type string

	NotNull bool

	// Default is a raw SQL expression, canonicalised by [CanonicalDefault].
	// Empty means no database default.
	Default string

	Comment string
}

// Unique is a UNIQUE constraint over one or more columns, in order.
type Unique struct {
	Name    string
	Columns []string
}

// Check is a CHECK constraint. Expr is raw SQL.
type Check struct {
	Name string
	Expr string
}

// ForeignKey references another table's primary key.
type ForeignKey struct {
	Name         string
	Columns      []string
	RefTable     string
	RefColumns   []string
	OnDelete     string // "", "RESTRICT", "CASCADE", "SET NULL", "NO ACTION"
	OnUpdate     string
	Deferrable   bool
	InitDeferred bool
}

// Index is a non-constraint index.
type Index struct {
	Name string
	// Columns are column names, or expressions when Method requires them
	// (e.g. "description gin_trgm_ops").
	Columns []string
	Unique  bool
	Method  string // "", "btree", "gin", "gist"
	Where   string // partial-index predicate, raw SQL
}

// RLS describes a table's row-level security configuration.
type RLS struct {
	Enabled  bool
	Forced   bool
	Policies []Policy
}

// Policy is one RLS policy.
type Policy struct {
	Name string
	// Restrictive policies are ANDed against the permissive result; permissive
	// policies are ORed together. Scope narrowing (organisation within tenant)
	// must be RESTRICTIVE or it widens access instead of narrowing it.
	Restrictive bool
	Command     string // "ALL", "SELECT", "INSERT", "UPDATE", "DELETE"
	Using       string
	WithCheck   string
}

// Trigger is a row-level trigger bound to a bootstrap-provided function.
type Trigger struct {
	Name     string
	Timing   string // "BEFORE", "AFTER"
	Events   []string
	ForEach  string // "ROW", "STATEMENT"
	Function string
}

// Grant is a privilege grant to a role.
type Grant struct {
	Role       string
	Privileges []string
}

// ── Canonicalisation ─────────────────────────────────────────────────────────

// typeAliases maps the spellings PostgreSQL reports to the canonical spelling
// this package uses. Both the generator and the introspector run every type
// through [CanonicalType], so `varchar(255)` written by metadata and
// `character varying(255)` reported by pg_catalog compare equal — which is the
// difference between drift detection that is usable and drift detection that
// reports every table as broken.
var typeAliases = map[string]string{
	"character varying":           "varchar",
	"character":                   "char",
	"timestamp with time zone":    "timestamptz",
	"timestamp without time zone": "timestamp",
	"time with time zone":         "timetz",
	"time without time zone":      "time",
	"boolean":                     "boolean",
	"bool":                        "boolean",
	"integer":                     "integer",
	"int4":                        "integer",
	"int8":                        "bigint",
	"float8":                      "double precision",
	"real":                        "real",
	"numeric":                     "numeric",
	"decimal":                     "numeric",
	"json":                        "json",
	"jsonb":                       "jsonb",
	"uuid":                        "uuid",
	"text":                        "text",
}

// CanonicalType normalises a PostgreSQL type name to the single spelling this
// package compares on. It preserves type modifiers (length, precision, scale)
// and array suffixes, because those are semantic: varchar(20) and varchar(100)
// are genuinely different columns.
func CanonicalType(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	if t == "" {
		return ""
	}

	// Array suffix — normalise the element type, keep the suffix.
	if strings.HasSuffix(t, "[]") {
		return CanonicalType(strings.TrimSuffix(t, "[]")) + "[]"
	}

	// Split base type from its modifier, e.g. "character varying(255)".
	base, mod := t, ""
	if i := strings.IndexByte(t, '('); i >= 0 && strings.HasSuffix(t, ")") {
		base = strings.TrimSpace(t[:i])
		mod = strings.TrimSpace(t[i:])
		// Normalise whitespace inside the modifier: "numeric(20, 4)" → "(20,4)".
		mod = strings.ReplaceAll(mod, " ", "")
	}
	if alias, ok := typeAliases[base]; ok {
		base = alias
	}
	return base + mod
}

// CanonicalDefault normalises a column default expression.
//
// PostgreSQL rewrites and annotates defaults on its way into the catalog:
// `DEFAULT 'draft'` comes back as `'draft'::character varying`, `DEFAULT NOW()`
// as `now()`, `DEFAULT '{}'` on a jsonb column as `'{}'::jsonb`. None of those
// is a difference in meaning, so the cast annotation is stripped and the
// function name lower-cased before comparison.
//
// Returns "" for an absent default.
func CanonicalDefault(expr string) string {
	e := strings.TrimSpace(expr)
	if e == "" {
		return ""
	}
	// Strip a trailing ::type cast (possibly repeated, possibly with a
	// modifier): 'draft'::character varying(20) → 'draft'.
	for {
		i := strings.LastIndex(e, "::")
		if i < 0 {
			break
		}
		// Only strip when the cast is a suffix, not part of a larger
		// expression such as "(a::int + b)".
		rest := e[i+2:]
		if strings.ContainsAny(rest, "()") && !isTypeModifierOnly(rest) {
			break
		}
		e = strings.TrimSpace(e[:i])
	}
	// Normalise the handful of nullary functions metadata emits.
	lower := strings.ToLower(e)
	switch lower {
	case "now()", "current_timestamp":
		return "now()"
	case "gen_random_uuid()", "uuid_generate_v4()":
		return lower
	case "true", "false", "null":
		return lower
	}
	return e
}

// isTypeModifierOnly reports whether the text after a :: is just a type name
// with an optional length/precision modifier, e.g. "character varying(20)".
func isTypeModifierOnly(s string) bool {
	i := strings.IndexByte(s, '(')
	if i < 0 {
		return true
	}
	if !strings.HasSuffix(s, ")") {
		return false
	}
	inner := s[i+1 : len(s)-1]
	for _, r := range inner {
		if (r < '0' || r > '9') && r != ',' && r != ' ' {
			return false
		}
	}
	return true
}

// CanonicalExpr normalises a constraint or policy expression for comparison.
//
// PostgreSQL re-renders every stored expression from its parse tree, so what
// comes back is semantically identical to what went in but textually different:
// identifiers acquire quotes, `IN (...)` becomes `= ANY (ARRAY[...])`, literals
// acquire casts, and whitespace is regularised. Rather than attempt to parse
// SQL, this reduces both sides to a comparable skeleton — lower-cased, with
// quotes, casts and redundant whitespace and parentheses removed.
//
// This is deliberately conservative: it can report two equivalent expressions
// as different (a false drift report, which a human then reads), but it will
// not report two different expressions as equal (a missed drift, which nobody
// reads). [Diff] treats expression mismatches as warnings for exactly that
// reason.
func CanonicalExpr(e string) string {
	s := strings.ToLower(strings.TrimSpace(e))
	s = strings.ReplaceAll(s, `"`, "")
	// Drop ::type casts wherever they appear.
	for {
		i := strings.Index(s, "::")
		if i < 0 {
			break
		}
		j := i + 2
		for j < len(s) && (s[j] == ' ' || (s[j] >= 'a' && s[j] <= 'z') || s[j] == '_') {
			j++
		}
		// Include a length modifier if one follows.
		if j < len(s) && s[j] == '(' {
			for j < len(s) && s[j] != ')' {
				j++
			}
			if j < len(s) {
				j++
			}
		}
		s = s[:i] + s[j:]
	}
	// Normalise ANY(ARRAY[...]) back toward IN (...).
	s = strings.ReplaceAll(s, "= any (array[", "in (")
	s = strings.ReplaceAll(s, "= any (array [", "in (")
	s = strings.ReplaceAll(s, "])", ")")
	// Collapse whitespace and drop spaces adjacent to punctuation.
	s = strings.Join(strings.Fields(s), " ")
	for _, p := range []string{"(", ")", ",", "="} {
		s = strings.ReplaceAll(s, " "+p, p)
		s = strings.ReplaceAll(s, p+" ", p)
	}
	// Strip fully-wrapping parentheses, which PostgreSQL adds freely.
	for len(s) > 1 && s[0] == '(' && s[len(s)-1] == ')' && balanced(s[1:len(s)-1]) {
		s = s[1 : len(s)-1]
	}
	return s
}

func balanced(s string) bool {
	depth := 0
	for _, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

// ── Identifier quoting ───────────────────────────────────────────────────────

// QuoteIdent renders a PostgreSQL identifier safely.
//
// Every identifier this package emits originates in compiled metadata, which
// registry.BuildFrom has already validated against a conservative name pattern
// — but quoting is applied unconditionally anyway. Relying on upstream
// validation for injection safety means the safety property lives in a
// different package from the string concatenation, where the next change
// cannot see it.
func QuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// QuoteLiteral renders a string literal safely.
func QuoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// quoteIdents quotes each identifier and joins them with ", ".
func quoteIdents(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = QuoteIdent(n)
	}
	return strings.Join(out, ", ")
}

// constraintName builds a deterministic constraint or index name, truncated to
// PostgreSQL's 63-byte identifier limit.
//
// Truncation is length-only and keeps the suffix, because the suffix is what
// says which kind of object this is. A collision after truncation would be a
// silent schema error, so it is reported rather than resolved — a name long
// enough to collide is a naming problem in the metadata, not something a
// generator should paper over with a hash.
func constraintName(parts ...string) string {
	name := strings.Join(parts, "_")
	if len(name) <= 63 {
		return name
	}
	suffix := parts[len(parts)-1]
	keep := 63 - len(suffix) - 1
	if keep < 1 {
		return name[:63]
	}
	return name[:keep] + "_" + suffix
}

// ── Errors ───────────────────────────────────────────────────────────────────

// UnsupportedError reports metadata the generator cannot express in
// PostgreSQL. It is always returned, never logged and skipped: silently
// omitting a constraint is how a schema comes to claim an enforcement it does
// not have.
type UnsupportedError struct {
	Entity string
	Field  string
	Reason string
}

func (e *UnsupportedError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("dbschema: entity %q field %q: %s", e.Entity, e.Field, e.Reason)
	}
	return fmt.Sprintf("dbschema: entity %q: %s", e.Entity, e.Reason)
}

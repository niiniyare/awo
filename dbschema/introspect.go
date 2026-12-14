package dbschema

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// Querier is the minimal database surface introspection needs. Satisfied by
// *pgxpool.Pool, pgx.Tx and pgx.Conn without this package importing pgx — so
// dbschema stays a pure metadata/SQL package with no driver dependency, and
// can be unit-tested against a fake.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (Rows, error)
}

// Rows is the row-iteration surface introspection needs.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}

// Introspect reads the live schema of one PostgreSQL schema (normally
// "public") into the same [Schema] model [Build] produces.
//
// Only the objects the generator can express are read. Anything else — stored
// procedures, extensions, partitions, publication membership — is deliberately
// invisible to this model, because the differ must not report as drift a thing
// the generator was never responsible for.
//
// Reads come from pg_catalog rather than information_schema: information_schema
// hides objects the current role lacks privileges on, which would silently
// report another role's tables as missing, and it cannot express RLS, FORCE,
// policies, partial indexes or index methods at all.
func Introspect(ctx context.Context, q Querier, schemaName string) (*Schema, error) {
	if schemaName == "" {
		schemaName = "public"
	}
	s := &Schema{}
	byName := map[string]*Table{}

	if err := introspectTables(ctx, q, schemaName, s, byName); err != nil {
		return nil, err
	}
	if err := introspectColumns(ctx, q, schemaName, byName); err != nil {
		return nil, err
	}
	if err := introspectConstraints(ctx, q, schemaName, byName); err != nil {
		return nil, err
	}
	if err := introspectIndexes(ctx, q, schemaName, byName); err != nil {
		return nil, err
	}
	if err := introspectPolicies(ctx, q, schemaName, byName); err != nil {
		return nil, err
	}
	if err := introspectTriggers(ctx, q, schemaName, byName); err != nil {
		return nil, err
	}

	for _, t := range s.Tables {
		normalizeTable(t)
	}
	s.sortTables()
	return s, nil
}

func introspectTables(ctx context.Context, q Querier, schemaName string, s *Schema, byName map[string]*Table) error {
	rows, err := q.Query(ctx, `
SELECT c.relname,
       c.relrowsecurity,
       c.relforcerowsecurity,
       COALESCE(obj_description(c.oid, 'pg_class'), '')
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = $1
   AND c.relkind IN ('r', 'p')
 ORDER BY c.relname`, schemaName)
	if err != nil {
		return fmt.Errorf("dbschema.Introspect: tables: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var name, comment string
		var rls, forced bool
		if err := rows.Scan(&name, &rls, &forced, &comment); err != nil {
			return fmt.Errorf("dbschema.Introspect: scan table: %w", err)
		}
		t := &Table{Name: name, Comment: comment}
		if rls {
			t.RLS = &RLS{Enabled: true, Forced: forced}
		}
		s.Tables = append(s.Tables, t)
		byName[name] = t
	}
	return rows.Err()
}

func introspectColumns(ctx context.Context, q Querier, schemaName string, byName map[string]*Table) error {
	// format_type renders the exact type including modifiers and array
	// suffixes — "character varying(255)", "numeric(20,4)", "uuid[]" — which
	// is why it is used instead of information_schema's split
	// data_type/character_maximum_length/numeric_precision columns, where
	// reassembling the modifier correctly for every type is guesswork.
	rows, err := q.Query(ctx, `
SELECT c.relname,
       a.attname,
       pg_catalog.format_type(a.atttypid, a.atttypmod),
       a.attnotnull,
       COALESCE(pg_get_expr(d.adbin, d.adrelid), ''),
       COALESCE(col_description(c.oid, a.attnum), '')
  FROM pg_attribute a
  JOIN pg_class c ON c.oid = a.attrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
 WHERE n.nspname = $1
   AND c.relkind IN ('r', 'p')
   AND a.attnum > 0
   AND NOT a.attisdropped
 ORDER BY c.relname, a.attnum`, schemaName)
	if err != nil {
		return fmt.Errorf("dbschema.Introspect: columns: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var table, col, typ, def, comment string
		var notNull bool
		if err := rows.Scan(&table, &col, &typ, &notNull, &def, &comment); err != nil {
			return fmt.Errorf("dbschema.Introspect: scan column: %w", err)
		}
		t := byName[table]
		if t == nil {
			continue
		}
		t.Columns = append(t.Columns, Column{
			Name:    col,
			Type:    CanonicalType(typ),
			NotNull: notNull,
			Default: CanonicalDefault(def),
			Comment: comment,
		})
	}
	return rows.Err()
}

func introspectConstraints(ctx context.Context, q Querier, schemaName string, byName map[string]*Table) error {
	rows, err := q.Query(ctx, `
SELECT c.relname,
       con.conname,
       con.contype,
       pg_get_constraintdef(con.oid),
       COALESCE(ref.relname, ''),
       COALESCE(
           (SELECT array_agg(att.attname ORDER BY k.ord)
              FROM unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord)
              JOIN pg_attribute att ON att.attrelid = con.conrelid AND att.attnum = k.attnum),
           ARRAY[]::name[]
       )
  FROM pg_constraint con
  JOIN pg_class c ON c.oid = con.conrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_class ref ON ref.oid = con.confrelid
 WHERE n.nspname = $1
   AND con.contype IN ('p', 'u', 'c', 'f')
 ORDER BY c.relname, con.conname`, schemaName)
	if err != nil {
		return fmt.Errorf("dbschema.Introspect: constraints: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var table, name, refTable, defn string
		var ctype string
		var cols []string
		if err := rows.Scan(&table, &name, &ctype, &defn, &refTable, &cols); err != nil {
			return fmt.Errorf("dbschema.Introspect: scan constraint: %w", err)
		}
		t := byName[table]
		if t == nil {
			continue
		}
		switch ctype {
		case "p":
			t.PrimaryKey = cols
		case "u":
			t.Uniques = append(t.Uniques, Unique{Name: name, Columns: cols})
		case "c":
			t.Checks = append(t.Checks, Check{Name: name, Expr: checkExprOf(defn)})
		case "f":
			t.ForeignKeys = append(t.ForeignKeys, ForeignKey{
				Name:       name,
				Columns:    cols,
				RefTable:   refTable,
				RefColumns: []string{ColID}, // every framework FK targets the PK
				OnDelete:   fkActionOf(defn, "ON DELETE"),
				OnUpdate:   fkActionOf(defn, "ON UPDATE"),
			})
		}
	}
	return rows.Err()
}

// checkExprOf extracts the expression from "CHECK ((expr))".
func checkExprOf(defn string) string {
	s := strings.TrimSpace(defn)
	const prefix = "CHECK "
	if !strings.HasPrefix(s, prefix) {
		return s
	}
	s = strings.TrimSpace(strings.TrimPrefix(s, prefix))
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		s = s[1 : len(s)-1]
	}
	return strings.TrimSpace(s)
}

// fkActionOf extracts a referential action from a foreign-key definition.
// PostgreSQL omits the clause entirely for the NO ACTION default.
func fkActionOf(defn, clause string) string {
	i := strings.Index(defn, clause)
	if i < 0 {
		return ""
	}
	rest := strings.TrimSpace(defn[i+len(clause):])
	for _, action := range []string{"CASCADE", "RESTRICT", "SET NULL", "SET DEFAULT", "NO ACTION"} {
		if strings.HasPrefix(rest, action) {
			return action
		}
	}
	return ""
}

func introspectIndexes(ctx context.Context, q Querier, schemaName string, byName map[string]*Table) error {
	// Indexes backing a constraint are excluded: they are already reported as
	// the constraint, and counting them twice would make every unique
	// constraint look like an extra undeclared index.
	rows, err := q.Query(ctx, `
SELECT c.relname,
       i.relname,
       ix.indisunique,
       am.amname,
       pg_get_indexdef(ix.indexrelid)
  FROM pg_index ix
  JOIN pg_class i ON i.oid = ix.indexrelid
  JOIN pg_class c ON c.oid = ix.indrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_am am ON am.oid = i.relam
 WHERE n.nspname = $1
   AND c.relkind IN ('r', 'p')
   AND NOT EXISTS (
         SELECT 1 FROM pg_constraint con WHERE con.conindid = ix.indexrelid
       )
 ORDER BY c.relname, i.relname`, schemaName)
	if err != nil {
		return fmt.Errorf("dbschema.Introspect: indexes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var table, name, method, defn string
		var unique bool
		if err := rows.Scan(&table, &name, &unique, &method, &defn); err != nil {
			return fmt.Errorf("dbschema.Introspect: scan index: %w", err)
		}
		t := byName[table]
		if t == nil {
			continue
		}
		t.Indexes = append(t.Indexes, Index{
			Name:    name,
			Columns: indexColumnsOf(defn),
			Unique:  unique,
			Method:  method,
			Where:   indexWhereOf(defn),
		})
	}
	return rows.Err()
}

// indexColumnsOf extracts the parenthesised key list from an index definition.
// Expression keys come back as written by PostgreSQL; the differ compares them
// through [CanonicalExpr], so quoting and spacing differences do not matter.
func indexColumnsOf(defn string) []string {
	open := strings.Index(defn, "(")
	if open < 0 {
		return nil
	}
	depth := 0
	end := -1
	for i := open; i < len(defn); i++ {
		switch defn[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return nil
	}
	inner := defn[open+1 : end]
	parts := splitTopLevel(inner)
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// splitTopLevel splits on commas that are not inside parentheses.
func splitTopLevel(s string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func indexWhereOf(defn string) string {
	i := strings.Index(defn, " WHERE ")
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(defn[i+len(" WHERE "):])
}

func introspectPolicies(ctx context.Context, q Querier, schemaName string, byName map[string]*Table) error {
	rows, err := q.Query(ctx, `
SELECT tablename, policyname, permissive, cmd,
       COALESCE(qual, ''), COALESCE(with_check, '')
  FROM pg_policies
 WHERE schemaname = $1
 ORDER BY tablename, policyname`, schemaName)
	if err != nil {
		return fmt.Errorf("dbschema.Introspect: policies: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var table, name, permissive, cmd, qual, withCheck string
		if err := rows.Scan(&table, &name, &permissive, &cmd, &qual, &withCheck); err != nil {
			return fmt.Errorf("dbschema.Introspect: scan policy: %w", err)
		}
		t := byName[table]
		if t == nil {
			continue
		}
		if t.RLS == nil {
			t.RLS = &RLS{}
		}
		t.RLS.Policies = append(t.RLS.Policies, Policy{
			Name:        name,
			Restrictive: strings.EqualFold(permissive, "RESTRICTIVE"),
			Command:     strings.ToUpper(cmd),
			Using:       qual,
			WithCheck:   withCheck,
		})
	}
	return rows.Err()
}

func introspectTriggers(ctx context.Context, q Querier, schemaName string, byName map[string]*Table) error {
	rows, err := q.Query(ctx, `
SELECT c.relname, t.tgname, p.proname
  FROM pg_trigger t
  JOIN pg_class c ON c.oid = t.tgrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_proc p ON p.oid = t.tgfoid
 WHERE n.nspname = $1
   AND NOT t.tgisinternal
 ORDER BY c.relname, t.tgname`, schemaName)
	if err != nil {
		return fmt.Errorf("dbschema.Introspect: triggers: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var table, name, fn string
		if err := rows.Scan(&table, &name, &fn); err != nil {
			return fmt.Errorf("dbschema.Introspect: scan trigger: %w", err)
		}
		t := byName[table]
		if t == nil {
			continue
		}
		// Timing and events are not read back: the framework declares exactly
		// one trigger shape (BEFORE UPDATE FOR EACH ROW), so the name and the
		// function it calls are what identify it. Reading tgtype would mean
		// decoding a bitmask to compare a constant.
		t.Triggers = append(t.Triggers, Trigger{Name: name, Function: fn})
	}
	return rows.Err()
}

// TableNamesIn returns the sorted table names present in a live schema.
// Used by tooling that needs the raw list without a full introspection.
func TableNamesIn(ctx context.Context, q Querier, schemaName string) ([]string, error) {
	if schemaName == "" {
		schemaName = "public"
	}
	rows, err := q.Query(ctx, `
SELECT c.relname FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = $1 AND c.relkind IN ('r','p')
 ORDER BY c.relname`, schemaName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out, rows.Err()
}

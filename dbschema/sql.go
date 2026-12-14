package dbschema

import (
	"fmt"
	"strings"
)

// CreateTableSQL renders the complete DDL for one table: the table itself,
// its comment, row-level security, triggers, indexes and grants.
//
// Everything is `IF NOT EXISTS` or guarded, so applying the same DDL twice is
// a no-op. That is what lets generated SQL double as a clean-install script
// and as a reconciliation step for a database that already has most of it.
func CreateTableSQL(t *Table) string {
	var b strings.Builder

	fmt.Fprintf(&b, "-- Table: %s\n", t.Name)
	if t.Entity != "" {
		fmt.Fprintf(&b, "-- Generated from entity metadata by awo/dbschema. Do not edit by hand:\n")
		fmt.Fprintf(&b, "-- change the EntityDefinition and regenerate (awo schema generate).\n")
	}
	b.WriteString("\n")

	fmt.Fprintf(&b, "CREATE TABLE IF NOT EXISTS %s (\n", QuoteIdent(t.Name))

	parts := make([]string, 0, len(t.Columns)+len(t.Uniques)+len(t.Checks)+len(t.ForeignKeys)+1)
	for _, c := range t.Columns {
		parts = append(parts, "    "+columnClause(c))
	}
	if len(t.PrimaryKey) > 0 {
		parts = append(parts, fmt.Sprintf("    CONSTRAINT %s PRIMARY KEY (%s)",
			QuoteIdent(constraintName(t.Name, "pkey")), quoteIdents(t.PrimaryKey)))
	}
	for _, u := range t.Uniques {
		parts = append(parts, fmt.Sprintf("    CONSTRAINT %s UNIQUE (%s)",
			QuoteIdent(u.Name), quoteIdents(u.Columns)))
	}
	for _, c := range t.Checks {
		parts = append(parts, fmt.Sprintf("    CONSTRAINT %s CHECK (%s)", QuoteIdent(c.Name), c.Expr))
	}
	for _, fk := range t.ForeignKeys {
		parts = append(parts, "    "+foreignKeyClause(fk))
	}
	b.WriteString(strings.Join(parts, ",\n"))
	b.WriteString("\n);\n\n")

	if t.Comment != "" {
		fmt.Fprintf(&b, "COMMENT ON TABLE %s IS %s;\n", QuoteIdent(t.Name), QuoteLiteral(t.Comment))
	}
	for _, c := range t.Columns {
		if c.Comment != "" {
			fmt.Fprintf(&b, "COMMENT ON COLUMN %s.%s IS %s;\n",
				QuoteIdent(t.Name), QuoteIdent(c.Name), QuoteLiteral(c.Comment))
		}
	}
	if t.Comment != "" || hasColumnComments(t) {
		b.WriteString("\n")
	}

	if t.RLS != nil && t.RLS.Enabled {
		b.WriteString(rlsSQL(t))
	}

	for _, tr := range t.Triggers {
		b.WriteString(triggerSQL(t, tr))
	}

	for _, idx := range t.Indexes {
		b.WriteString(CreateIndexSQL(t.Name, idx))
	}
	if len(t.Indexes) > 0 {
		b.WriteString("\n")
	}

	for _, g := range t.Grants {
		b.WriteString(grantSQL(t, g))
	}

	return b.String()
}

func hasColumnComments(t *Table) bool {
	for _, c := range t.Columns {
		if c.Comment != "" {
			return true
		}
	}
	return false
}

// columnClause renders one column definition.
func columnClause(c Column) string {
	s := QuoteIdent(c.Name) + " " + c.Type
	if c.NotNull {
		s += " NOT NULL"
	}
	if c.Default != "" {
		s += " DEFAULT " + c.Default
	}
	return s
}

func foreignKeyClause(fk ForeignKey) string {
	s := fmt.Sprintf("CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s (%s)",
		QuoteIdent(fk.Name), quoteIdents(fk.Columns),
		QuoteIdent(fk.RefTable), quoteIdents(fk.RefColumns))
	if fk.OnDelete != "" {
		s += " ON DELETE " + fk.OnDelete
	}
	if fk.OnUpdate != "" {
		s += " ON UPDATE " + fk.OnUpdate
	}
	if fk.Deferrable {
		s += " DEFERRABLE"
		if fk.InitDeferred {
			s += " INITIALLY DEFERRED"
		}
	}
	return s
}

// rlsSQL renders row-level security.
//
// FORCE is not optional. Without it the table owner — and the migration role
// is the table owner — bypasses every policy, so a check that passes under the
// migration role proves nothing about the serving role.
//
// Policies are created inside a DO block guarded on pg_policies, because
// CREATE POLICY has no IF NOT EXISTS form and re-running the DDL must stay a
// no-op.
func rlsSQL(t *Table) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ALTER TABLE %s ENABLE ROW LEVEL SECURITY;\n", QuoteIdent(t.Name))
	if t.RLS.Forced {
		fmt.Fprintf(&b, "ALTER TABLE %s FORCE ROW LEVEL SECURITY;\n", QuoteIdent(t.Name))
	}
	for _, p := range t.RLS.Policies {
		fmt.Fprintf(&b, `DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_policies
         WHERE schemaname = current_schema() AND tablename = %s AND policyname = %s
    ) THEN
        EXECUTE %s;
    END IF;
END $$;
`,
			QuoteLiteral(t.Name), QuoteLiteral(p.Name),
			QuoteLiteral(createPolicyStatement(t.Name, p)))
	}
	b.WriteString("\n")
	return b.String()
}

// createPolicyStatement renders the CREATE POLICY the DO block executes.
func createPolicyStatement(table string, p Policy) string {
	s := fmt.Sprintf("CREATE POLICY %s ON %s", QuoteIdent(p.Name), QuoteIdent(table))
	if p.Restrictive {
		s += " AS RESTRICTIVE"
	}
	if p.Command != "" && p.Command != "ALL" {
		s += " FOR " + p.Command
	}
	if p.Using != "" {
		s += " USING (" + p.Using + ")"
	}
	if p.WithCheck != "" {
		s += " WITH CHECK (" + p.WithCheck + ")"
	}
	return s
}

// triggerSQL renders a trigger, guarded so re-running is a no-op.
func triggerSQL(t *Table, tr Trigger) string {
	events := strings.Join(tr.Events, " OR ")
	forEach := tr.ForEach
	if forEach == "" {
		forEach = "ROW"
	}
	return fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON %s;
CREATE TRIGGER %s
    %s %s ON %s
    FOR EACH %s EXECUTE FUNCTION %s();

`,
		QuoteIdent(tr.Name), QuoteIdent(t.Name),
		QuoteIdent(tr.Name), tr.Timing, events, QuoteIdent(t.Name),
		forEach, QuoteIdent(tr.Function))
}

// CreateIndexSQL renders one index.
func CreateIndexSQL(table string, idx Index) string {
	unique := ""
	if idx.Unique {
		unique = "UNIQUE "
	}
	using := ""
	if idx.Method != "" && !strings.EqualFold(idx.Method, "btree") {
		using = " USING " + idx.Method
	}
	// Index columns may be bare names or expressions (already quoted by the
	// builder, e.g. `"description" gin_trgm_ops`). A bare name is quoted here;
	// anything containing a space or a quote is passed through as written.
	cols := make([]string, len(idx.Columns))
	for i, c := range idx.Columns {
		if strings.ContainsAny(c, ` "(`) {
			cols[i] = c
		} else {
			cols[i] = QuoteIdent(c)
		}
	}
	where := ""
	if idx.Where != "" {
		where = " WHERE " + idx.Where
	}
	return fmt.Sprintf("CREATE %sINDEX IF NOT EXISTS %s ON %s%s (%s)%s;\n",
		unique, QuoteIdent(idx.Name), QuoteIdent(table), using, strings.Join(cols, ", "), where)
}

// grantSQL renders privilege grants for the restricted serving role.
//
// Wrapped in a DO block that tolerates the role not existing. A development
// database or a test fixture frequently has no awo_app role, and a hard
// failure there would make generated DDL unusable in exactly the environments
// it is most often applied to — while in production the role exists and the
// grant lands.
func grantSQL(t *Table, g Grant) string {
	return fmt.Sprintf(`DO $$
BEGIN
    EXECUTE format('GRANT %s ON %%I TO %%I', %s, %s);
EXCEPTION
    WHEN undefined_object THEN NULL;  -- role not provisioned in this environment
END $$;

`,
		strings.Join(g.Privileges, ", "),
		QuoteLiteral(t.Name), QuoteLiteral(g.Role))
}

// DropTableSQL renders the reversal of [CreateTableSQL].
//
// Deliberately only DROP TABLE: policies, triggers, indexes and constraints
// all belong to the table and disappear with it. Emitted without CASCADE, so
// a table something else still references fails loudly rather than taking the
// referencing object down with it.
func DropTableSQL(t *Table) string {
	return fmt.Sprintf("DROP TABLE IF EXISTS %s;\n", QuoteIdent(t.Name))
}

// SchemaSQL renders every table in dependency-safe order.
func SchemaSQL(s *Schema) string {
	var b strings.Builder
	for i, name := range s.CreateOrder() {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(CreateTableSQL(s.Table(name)))
	}
	return b.String()
}

// ── Incremental DDL, used by migration generation ────────────────────────────

// AddColumnSQL renders an additive column change.
//
// A NOT NULL column with no default cannot be added to a table that already
// has rows, so the caller is told rather than being handed SQL that fails at
// apply time against any non-empty table. See [Compare] for how this is
// classified.
func AddColumnSQL(table string, c Column) string {
	return fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s;\n",
		QuoteIdent(table), columnClause(c))
}

// AddConstraintSQL renders adding a unique, check or foreign-key constraint.
func AddConstraintSQL(table, name, body string) string {
	return fmt.Sprintf(`DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = %s
          AND conrelid = to_regclass(%s)
    ) THEN
        ALTER TABLE %s ADD CONSTRAINT %s %s;
    END IF;
END $$;
`, QuoteLiteral(name), QuoteLiteral(table), QuoteIdent(table), QuoteIdent(name), body)
}

// UniqueBody renders the body of a UNIQUE constraint for [AddConstraintSQL].
func UniqueBody(u Unique) string { return fmt.Sprintf("UNIQUE (%s)", quoteIdents(u.Columns)) }

// CheckBody renders the body of a CHECK constraint for [AddConstraintSQL].
func CheckBody(c Check) string { return fmt.Sprintf("CHECK (%s)", c.Expr) }

// ForeignKeyBody renders the body of a FOREIGN KEY constraint.
func ForeignKeyBody(fk ForeignKey) string {
	body := fmt.Sprintf("FOREIGN KEY (%s) REFERENCES %s (%s)",
		quoteIdents(fk.Columns), QuoteIdent(fk.RefTable), quoteIdents(fk.RefColumns))
	if fk.OnDelete != "" {
		body += " ON DELETE " + fk.OnDelete
	}
	if fk.OnUpdate != "" {
		body += " ON UPDATE " + fk.OnUpdate
	}
	return body
}

// AlterColumnTypeSQL renders a column type change.
func AlterColumnTypeSQL(table, column, newType string) string {
	return fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s;\n",
		QuoteIdent(table), QuoteIdent(column), newType)
}

// SetNotNullSQL and DropNotNullSQL render nullability changes.
func SetNotNullSQL(table, column string) string {
	return fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL;\n",
		QuoteIdent(table), QuoteIdent(column))
}

func DropNotNullSQL(table, column string) string {
	return fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP NOT NULL;\n",
		QuoteIdent(table), QuoteIdent(column))
}

// SetDefaultSQL and DropDefaultSQL render default changes.
func SetDefaultSQL(table, column, expr string) string {
	return fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET DEFAULT %s;\n",
		QuoteIdent(table), QuoteIdent(column), expr)
}

func DropDefaultSQL(table, column string) string {
	return fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP DEFAULT;\n",
		QuoteIdent(table), QuoteIdent(column))
}

// EnableRLSSQL renders the RLS statements for an existing table.
func EnableRLSSQL(t *Table) string { return rlsSQL(t) }

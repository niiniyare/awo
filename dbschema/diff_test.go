package dbschema

import (
	"strings"
	"testing"
)

// ── canonicalisation ─────────────────────────────────────────────────────────
//
// Everything here exists to answer one question correctly: are these two
// schemas the same? PostgreSQL re-renders what it stores, so the comparison is
// between what metadata wrote and what the catalog reports — two spellings of
// the same thing. Normalisation that is too weak reports every table as
// drifted; too strong, and it reports a real defect as a match.

func TestCanonicalType(t *testing.T) {
	cases := []struct{ in, want string }{
		{"character varying(255)", "varchar(255)"},
		{"varchar(255)", "varchar(255)"},
		{"timestamp with time zone", "timestamptz"},
		{"timestamp without time zone", "timestamp"},
		{"time without time zone", "time"},
		{"numeric(20, 4)", "numeric(20,4)"},
		{"numeric(20,4)", "numeric(20,4)"},
		{"bool", "boolean"},
		{"boolean", "boolean"},
		{"int8", "bigint"},
		{"bigint", "bigint"},
		{"float8", "double precision"},
		{"uuid[]", "uuid[]"},
		{"character varying(10)[]", "varchar(10)[]"},
		{"JSONB", "jsonb"},
		{"  text  ", "text"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := CanonicalType(tc.in); got != tc.want {
			t.Errorf("CanonicalType(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Width and precision are semantic, not cosmetic: varchar(20) and varchar(100)
// are different columns and must not compare equal.
func TestCanonicalType_PreservesModifiers(t *testing.T) {
	if CanonicalType("character varying(20)") == CanonicalType("character varying(100)") {
		t.Error("different widths must not normalise to the same type")
	}
	if CanonicalType("numeric(20,4)") == CanonicalType("numeric(20,2)") {
		t.Error("different scales must not normalise to the same type")
	}
}

func TestCanonicalDefault(t *testing.T) {
	cases := []struct{ in, want string }{
		{"'draft'::character varying", "'draft'"},
		{"'draft'::character varying(20)", "'draft'"},
		{"'draft'", "'draft'"},
		{"'{}'::jsonb", "'{}'"},
		{"NOW()", "now()"},
		{"now()", "now()"},
		{"CURRENT_TIMESTAMP", "now()"},
		{"gen_random_uuid()", "gen_random_uuid()"},
		{"false", "false"},
		{"0", "0"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := CanonicalDefault(tc.in); got != tc.want {
			t.Errorf("CanonicalDefault(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The dominant real case: a declared `col IN (...)` and the
// `= ANY (ARRAY[...])` form PostgreSQL stores it as must compare equal, or
// every Select option set in the repository reads as drifted.
func TestCanonicalExpr_SelectOptionSets(t *testing.T) {
	declared := `"category" IN ('travel', 'meals', 'supplies', 'other')`
	stored := `((category)::text = ANY ((ARRAY['travel'::character varying, ` +
		`'meals'::character varying, 'supplies'::character varying, ` +
		`'other'::character varying])::text[]))`
	if CanonicalExpr(declared) != CanonicalExpr(stored) {
		t.Errorf("a declared IN list and its stored ANY(ARRAY) form must compare equal:\n  %q\n  %q",
			CanonicalExpr(declared), CanonicalExpr(stored))
	}
}

func TestCanonicalExpr_ParenthesisationAndQuoting(t *testing.T) {
	declared := `(user_id IS NOT NULL AND service_account_id IS NULL) OR ` +
		`(user_id IS NULL AND service_account_id IS NOT NULL)`
	stored := `(((user_id IS NOT NULL) AND (service_account_id IS NULL)) OR ` +
		`((user_id IS NULL) AND (service_account_id IS NOT NULL)))`
	if CanonicalExpr(declared) != CanonicalExpr(stored) {
		t.Errorf("redundant parentheses must not count as drift:\n  %q\n  %q",
			CanonicalExpr(declared), CanonicalExpr(stored))
	}
	if CanonicalExpr(`"depth" >= 0`) != CanonicalExpr(`(depth >= 0)`) {
		t.Error("identifier quoting must not count as drift")
	}
}

// The one error this comparison must never make: reporting two genuinely
// different expressions as the same. Parenthesisation that CHANGES grouping is
// preserved.
func TestCanonicalExpr_DoesNotCollapseMeaningfulGrouping(t *testing.T) {
	if CanonicalExpr("a AND (b OR c)") == CanonicalExpr("(a AND b) OR c") {
		t.Error("grouping that changes meaning must not normalise away — " +
			"a false match here is a missed schema defect")
	}
	if CanonicalExpr("x IN ('a','b')") == CanonicalExpr("x IN ('a','c')") {
		t.Error("different option sets must not compare equal")
	}
	if CanonicalExpr("depth >= 0") == CanonicalExpr("depth > 0") {
		t.Error("different operators must not compare equal")
	}
}

// ── diff classification ──────────────────────────────────────────────────────

func tbl(name string, cols ...Column) *Table {
	return &Table{Name: name, Columns: cols, PrimaryKey: []string{ColID}}
}

func col(name, typ string) Column { return Column{Name: name, Type: CanonicalType(typ)} }

func kindsOf(d *Diff) map[ChangeKind]Severity {
	out := map[ChangeKind]Severity{}
	for _, c := range d.Changes {
		out[c.Kind] = c.Severity
	}
	return out
}

func TestCompare_IdenticalSchemasAgree(t *testing.T) {
	a := &Schema{Tables: []*Table{tbl("t", col("id", "uuid"), col("name", "character varying(50)"))}}
	b := &Schema{Tables: []*Table{tbl("t", col("id", "uuid"), col("name", "varchar(50)"))}}
	if d := Compare(a, b, DiffOptions{}); !d.Empty() {
		t.Errorf("spelling differences must not be drift: %s", d.Summary())
	}
}

func TestCompare_MissingTableIsAdditive(t *testing.T) {
	desired := &Schema{Tables: []*Table{tbl("t", col("id", "uuid"))}}
	d := Compare(desired, &Schema{}, DiffOptions{})
	if len(d.Changes) != 1 || d.Changes[0].Kind != ChangeCreateTable {
		t.Fatalf("expected one create_table change, got %s", d.Summary())
	}
	if d.Changes[0].Severity != SeverityAdditive {
		t.Error("creating a table that does not exist destroys nothing")
	}
	if d.Changes[0].SQL == "" {
		t.Error("an additive change must carry the SQL that applies it")
	}
}

func TestCompare_ExtraTableIsDestructiveAndCarriesNoSQL(t *testing.T) {
	current := &Schema{Tables: []*Table{tbl("orphan", col("id", "uuid"))}}
	d := Compare(&Schema{}, current, DiffOptions{})
	if len(d.Changes) != 1 || d.Changes[0].Kind != ChangeDropTable {
		t.Fatalf("expected one drop_table change, got %s", d.Summary())
	}
	if d.Changes[0].Severity != SeverityDestructive {
		t.Error("dropping a table destroys its data")
	}
	if d.Changes[0].SQL != "" {
		t.Error("a destructive change must never carry generated SQL")
	}
}

func TestCompare_IgnoreTables(t *testing.T) {
	current := &Schema{Tables: []*Table{tbl("schema_migrations", col("version", "bigint"))}}
	d := Compare(&Schema{}, current, DiffOptions{
		IgnoreTables: map[string]bool{"schema_migrations": true},
	})
	if !d.Empty() {
		t.Errorf("infrastructure with no entity behind it must not be reported: %s", d.Summary())
	}
}

func TestCompare_ColumnDifferences(t *testing.T) {
	desired := &Schema{Tables: []*Table{{
		Name:       "t",
		PrimaryKey: []string{ColID},
		Columns: []Column{
			col("id", "uuid"),
			{Name: "added", Type: "text"},
			{Name: "narrowed", Type: "varchar(20)"},
			{Name: "required", Type: "text", NotNull: true, Default: "'x'"},
		},
	}}}
	current := &Schema{Tables: []*Table{{
		Name:       "t",
		PrimaryKey: []string{ColID},
		Columns: []Column{
			col("id", "uuid"),
			{Name: "narrowed", Type: "varchar(100)"},
			{Name: "required", Type: "text"},
			{Name: "removed", Type: "text"},
		},
	}}}

	d := Compare(desired, current, DiffOptions{})
	got := kindsOf(d)

	if got[ChangeAddColumn] != SeverityAdditive {
		t.Error("adding a nullable column is additive")
	}
	if got[ChangeAlterColumnType] != SeverityDestructive {
		t.Error("a type change rewrites the column and can truncate")
	}
	if got[ChangeDropColumn] != SeverityDestructive {
		t.Error("dropping a column destroys its data")
	}
	if got[ChangeSetNotNull] != SeverityWarning {
		t.Error("SET NOT NULL fails if any existing row is NULL — it needs review, not automation")
	}
}

// Adding a NOT NULL column with no default cannot succeed against a table that
// already has rows. Saying so is the difference between a migration that fails
// in review and one that fails in production.
func TestCompare_NotNullColumnWithoutDefaultNeedsReview(t *testing.T) {
	desired := &Schema{Tables: []*Table{{
		Name: "t", PrimaryKey: []string{ColID},
		Columns: []Column{col("id", "uuid"), {Name: "mandatory", Type: "text", NotNull: true}},
	}}}
	current := &Schema{Tables: []*Table{tbl("t", col("id", "uuid"))}}

	d := Compare(desired, current, DiffOptions{})
	var found bool
	for _, c := range d.Changes {
		if c.Kind == ChangeAddColumn && c.Object == "mandatory" {
			found = true
			if c.Severity != SeverityWarning {
				t.Errorf("expected a review-level change, got %s", c.Severity)
			}
			if c.SQL != "" {
				t.Error("no SQL may be emitted for a statement that fails on a populated table")
			}
			if !strings.Contains(c.Detail, "rows") {
				t.Errorf("the detail must explain why, got %q", c.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("expected the column to be reported: %s", d.Summary())
	}
}

func TestCompare_ConstraintDifferences(t *testing.T) {
	desired := &Schema{Tables: []*Table{{
		Name: "t", PrimaryKey: []string{ColID},
		Columns: []Column{col("id", "uuid"), col("code", "text"), col("tenant_id", "uuid")},
		Uniques: []Unique{{Name: "uq_t_code", Columns: []string{"tenant_id", "code"}}},
		Checks:  []Check{{Name: "ck_t_code", Expr: "code <> ''"}},
	}}}
	current := &Schema{Tables: []*Table{{
		Name: "t", PrimaryKey: []string{ColID},
		Columns: []Column{col("id", "uuid"), col("code", "text"), col("tenant_id", "uuid")},
		Uniques: []Unique{{Name: "uq_t_legacy", Columns: []string{"code"}}},
	}}}

	d := Compare(desired, current, DiffOptions{})
	got := kindsOf(d)

	// Adding a unique or check constraint can fail against existing rows.
	if got[ChangeAddUnique] != SeverityWarning {
		t.Error("adding a unique constraint fails if existing rows already collide")
	}
	if got[ChangeAddCheck] != SeverityWarning {
		t.Error("adding a check constraint fails if existing rows violate it")
	}
	// Dropping one removes a guarantee the application may rely on.
	if got[ChangeDropUnique] != SeverityDestructive {
		t.Error("dropping a unique constraint removes a guarantee")
	}
}

// A unique constraint over DIFFERENT columns under the same name cannot be
// altered in place; it has to be dropped and recreated.
func TestCompare_UniqueOverDifferentColumnsIsDestructive(t *testing.T) {
	mk := func(cols ...string) *Schema {
		return &Schema{Tables: []*Table{{
			Name: "t", PrimaryKey: []string{ColID},
			Columns: []Column{col("id", "uuid"), col("a", "text"), col("b", "text")},
			Uniques: []Unique{{Name: "uq_t", Columns: cols}},
		}}}
	}
	d := Compare(mk("a", "b"), mk("a"), DiffOptions{})
	if !d.HasDestructive() {
		t.Errorf("changing a unique constraint's columns is destructive: %s", d.Summary())
	}
}

func TestCompare_RLSFindings(t *testing.T) {
	desired := &Schema{Tables: []*Table{{
		Name: "t", PrimaryKey: []string{ColID},
		Columns: []Column{col("id", "uuid"), col("tenant_id", "uuid")},
		RLS: &RLS{Enabled: true, Forced: true, Policies: []Policy{{
			Name: PolicyTenantIsolation, Command: "ALL",
			Using: "tenant_id = current_tenant_id()",
		}}},
	}}}

	t.Run("RLS absent entirely", func(t *testing.T) {
		current := &Schema{Tables: []*Table{tbl("t", col("id", "uuid"), col("tenant_id", "uuid"))}}
		d := Compare(desired, current, DiffOptions{})
		var found bool
		for _, c := range d.Changes {
			if c.Kind == ChangeEnableRLS {
				found = true
				if !strings.Contains(c.Detail, "across tenants") {
					t.Errorf("the finding must say what is at stake, got %q", c.Detail)
				}
				if c.SQL == "" {
					t.Error("enabling RLS is additive and must carry its SQL")
				}
			}
		}
		if !found {
			t.Fatalf("a tenant-scoped table with no RLS must be reported: %s", d.Summary())
		}
	})

	t.Run("RLS enabled but not forced", func(t *testing.T) {
		current := &Schema{Tables: []*Table{{
			Name: "t", PrimaryKey: []string{ColID},
			Columns: []Column{col("id", "uuid"), col("tenant_id", "uuid")},
			RLS: &RLS{Enabled: true, Forced: false, Policies: []Policy{{
				Name: PolicyTenantIsolation, Command: "ALL",
				Using: "tenant_id = current_tenant_id()",
			}}},
		}}}
		d := Compare(desired, current, DiffOptions{})
		if kindsOf(d)[ChangeForceRLS] == "" {
			t.Errorf("RLS without FORCE lets the table owner bypass every policy: %s", d.Summary())
		}
	})

	t.Run("policy missing", func(t *testing.T) {
		current := &Schema{Tables: []*Table{{
			Name: "t", PrimaryKey: []string{ColID},
			Columns: []Column{col("id", "uuid"), col("tenant_id", "uuid")},
			RLS:     &RLS{Enabled: true, Forced: true},
		}}}
		d := Compare(desired, current, DiffOptions{})
		if kindsOf(d)[ChangeAddPolicy] != SeverityAdditive {
			t.Errorf("a missing policy must be reported: %s", d.Summary())
		}
	})
}

// An operator adding an index to fix a slow query breaks nothing. Reporting it
// as drift would train everyone to ignore the drift report.
func TestCompare_ExtraDatabaseIndexIsNotReported(t *testing.T) {
	desired := &Schema{Tables: []*Table{tbl("t", col("id", "uuid"))}}
	current := &Schema{Tables: []*Table{{
		Name: "t", PrimaryKey: []string{ColID},
		Columns: []Column{col("id", "uuid")},
		Indexes: []Index{{Name: "idx_operator_added", Columns: []string{"id"}}},
	}}}
	if d := Compare(desired, current, DiffOptions{}); !d.Empty() {
		t.Errorf("an index the operator added must not be reported as drift: %s", d.Summary())
	}
}

func TestCompare_GrantsAreNotCompared(t *testing.T) {
	desired := &Schema{Tables: []*Table{{
		Name: "t", PrimaryKey: []string{ColID},
		Columns: []Column{col("id", "uuid")},
		Grants:  []Grant{{Role: DefaultServingRole, Privileges: []string{"SELECT"}}},
	}}}
	current := &Schema{Tables: []*Table{tbl("t", col("id", "uuid"))}}
	if d := Compare(desired, current, DiffOptions{}); !d.Empty() {
		t.Errorf("grants are provisioned outside the migration set and are advisory here: %s",
			d.Summary())
	}
}

// ── migration generation ─────────────────────────────────────────────────────

func TestBuildMigration_EmitsAdditiveAndRefusesDestructive(t *testing.T) {
	d := &Diff{Changes: []Change{
		{Kind: ChangeAddIndex, Severity: SeverityAdditive, Table: "t", Object: "idx_t_a",
			Detail: "missing", SQL: "CREATE INDEX idx_t_a ON t (a);\n"},
		{Kind: ChangeAddUnique, Severity: SeverityWarning, Table: "t", Object: "uq_t_a",
			Detail: "may collide", SQL: "ALTER TABLE t ADD CONSTRAINT uq_t_a UNIQUE (a);\n"},
		{Kind: ChangeDropColumn, Severity: SeverityDestructive, Table: "t", Object: "gone",
			Detail: "no field declares it"},
	}}
	p := BuildMigration(d, "test_change")

	if len(p.Applied) != 1 || len(p.Review) != 1 || len(p.Refused) != 1 {
		t.Fatalf("expected one of each class, got applied=%d review=%d refused=%d",
			len(p.Applied), len(p.Review), len(p.Refused))
	}

	// The additive statement is live.
	if !strings.Contains(p.Up, "CREATE INDEX idx_t_a ON t (a);") {
		t.Error("an additive change must be emitted as executable SQL")
	}
	// The review statement is present but commented.
	if !strings.Contains(p.Up, "-- ALTER TABLE t ADD CONSTRAINT uq_t_a UNIQUE (a);") {
		t.Error("a review change must be emitted commented out, so the operator can uncomment it")
	}
	// The destructive one has no statement at all, only a note.
	if strings.Contains(p.Up, "DROP COLUMN") {
		t.Error("no destructive statement may appear, commented or otherwise")
	}
	if !strings.Contains(p.Up, "gone") {
		t.Error("a refused change must still be named so it is not forgotten")
	}
}

func TestBuildMigration_DownReversesOnlyWhatUpApplied(t *testing.T) {
	d := &Diff{Changes: []Change{
		{Kind: ChangeAddColumn, Severity: SeverityAdditive, Table: "t", Object: "added",
			SQL: "ALTER TABLE t ADD COLUMN added text;\n"},
		{Kind: ChangeAddIndex, Severity: SeverityAdditive, Table: "t", Object: "idx_t",
			SQL: "CREATE INDEX idx_t ON t (added);\n"},
		{Kind: ChangeDropColumn, Severity: SeverityDestructive, Table: "t", Object: "gone"},
	}}
	p := BuildMigration(d, "test_change")

	if !strings.Contains(p.Down, `DROP COLUMN IF EXISTS "added"`) {
		t.Error("a column Up added must be dropped by Down")
	}
	if !strings.Contains(p.Down, `DROP INDEX IF EXISTS "idx_t"`) {
		t.Error("an index Up created must be dropped by Down")
	}
	// Up never removed "gone", so Down must not restore it.
	if strings.Contains(p.Down, "gone") {
		t.Error("Down must not touch something Up never changed")
	}
	// The index is dropped before the column it covers.
	if strings.Index(p.Down, "DROP INDEX") > strings.Index(p.Down, "DROP COLUMN") {
		t.Error("Down must reverse in reverse order: the index before the column it indexes")
	}
}

func TestBuildMigration_EmptyDiffProducesAnEmptyPlan(t *testing.T) {
	if p := BuildMigration(&Diff{}, "nothing"); !p.Empty() {
		t.Error("no difference means nothing to generate")
	}
}

// A migration's identity is its version, and an applied version's meaning must
// never change. A new migration therefore takes the next free number rather
// than reusing a gap.
func TestNextLocalStep(t *testing.T) {
	cases := []struct {
		have []int
		want int
	}{
		{nil, 1},
		{[]int{1}, 2},
		{[]int{1, 2, 3}, 4},
		{[]int{1, 3}, 4}, // the gap at 2 is NOT reused
		{[]int{11, 2}, 12},
	}
	for _, tc := range cases {
		if got := NextLocalStep(tc.have); got != tc.want {
			t.Errorf("NextLocalStep(%v) = %d, want %d", tc.have, got, tc.want)
		}
	}
}

// ── rendering ────────────────────────────────────────────────────────────────

// Re-applying generated DDL must be a no-op, which is what lets it serve both
// as a clean-install script and as a reconciliation step.
func TestCreateTableSQL_IsIdempotentByConstruction(t *testing.T) {
	tb := &Table{
		Name: "t", PrimaryKey: []string{ColID},
		Columns:  []Column{col("id", "uuid"), col("tenant_id", "uuid")},
		Indexes:  []Index{{Name: "idx_t_tenant", Columns: []string{"tenant_id"}}},
		Triggers: []Trigger{{Name: TriggerSetUpdatedAt, Timing: "BEFORE", Events: []string{"UPDATE"}, Function: FuncSetUpdatedAt}},
		RLS: &RLS{Enabled: true, Forced: true, Policies: []Policy{{
			Name: PolicyTenantIsolation, Command: "ALL", Using: "tenant_id = current_tenant_id()",
		}}},
		Grants: []Grant{{Role: DefaultServingRole, Privileges: []string{"SELECT"}}},
	}
	sql := CreateTableSQL(tb)

	if !strings.Contains(sql, "CREATE TABLE IF NOT EXISTS") {
		t.Error("the table must be created conditionally")
	}
	if !strings.Contains(sql, "CREATE INDEX IF NOT EXISTS") {
		t.Error("indexes must be created conditionally")
	}
	// CREATE POLICY has no IF NOT EXISTS form, so it is guarded by a lookup.
	if !strings.Contains(sql, "pg_policies") {
		t.Error("a policy must be guarded against already existing")
	}
	if !strings.Contains(sql, "DROP TRIGGER IF EXISTS") {
		t.Error("a trigger must be replaced rather than duplicated")
	}
	// A grant must not fail where the serving role is not provisioned.
	if !strings.Contains(sql, "undefined_object") {
		t.Error("the grant must tolerate the role not existing in this environment")
	}
}

func TestQuoteIdent_EscapesEmbeddedQuotes(t *testing.T) {
	if got := QuoteIdent(`we"ird`); got != `"we""ird"` {
		t.Errorf("an embedded quote must be doubled, got %s", got)
	}
}

func TestQuoteLiteral_EscapesEmbeddedQuotes(t *testing.T) {
	if got := QuoteLiteral("O'Brien"); got != "'O''Brien'" {
		t.Errorf("an embedded apostrophe must be doubled, got %s", got)
	}
}

// A Select option containing an apostrophe must survive into a valid CHECK.
func TestCreateTableSQL_OptionValuesAreEscaped(t *testing.T) {
	tb := &Table{
		Name: "t", PrimaryKey: []string{ColID},
		Columns: []Column{col("id", "uuid"), col("label", "text")},
		Checks:  []Check{{Name: "ck_t_label", Expr: `"label" IN (` + QuoteLiteral("O'Brien") + `)`}},
	}
	if !strings.Contains(CreateTableSQL(tb), "'O''Brien'") {
		t.Error("a literal with an apostrophe must be escaped in the emitted DDL")
	}
}

// ── type-change risk ─────────────────────────────────────────────────────────
//
// Every type change stays DESTRUCTIVE: each one takes an ACCESS EXCLUSIVE lock
// and rewrites the table, which is not something a generator should do on
// anyone's behalf. What the operator needs to know is whether applying it can
// *lose* anything, and that differs by direction.

func typeChangeDetail(t *testing.T, from, to string) string {
	t.Helper()
	mk := func(typ string) *Schema {
		return &Schema{Tables: []*Table{{
			Name: "t", PrimaryKey: []string{ColID},
			Columns: []Column{col("id", "uuid"), {Name: "n", Type: CanonicalType(typ)}},
		}}}
	}
	d := Compare(mk(to), mk(from), DiffOptions{})
	for _, c := range d.Changes {
		if c.Kind == ChangeAlterColumnType {
			if c.Severity != SeverityDestructive {
				t.Errorf("a type change must stay destructive, got %s", c.Severity)
			}
			if c.SQL != "" {
				t.Error("a destructive change must carry no generated SQL")
			}
			return c.Detail
		}
	}
	t.Fatalf("expected a type change from %s to %s", from, to)
	return ""
}

func TestCompare_WideningIsReportedAsSafeForData(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{"integer", "bigint"},
		{"smallint", "integer"},
		{"character varying(20)", "character varying(100)"},
	} {
		detail := typeChangeDetail(t, tc.from, tc.to)
		if !strings.Contains(detail, "widening") {
			t.Errorf("%s → %s is a widening; the detail must say so, got %q", tc.from, tc.to, detail)
		}
		if strings.Contains(detail, "NARROWING") {
			t.Errorf("%s → %s is not a narrowing, got %q", tc.from, tc.to, detail)
		}
	}
}

// The case the brief calls out: "avoid silently narrowing existing columns".
// The generator cannot refuse to *report* a narrowing — metadata may genuinely
// have changed — but it must never present one as routine.
func TestCompare_NarrowingIsReportedAsDataRisk(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{"bigint", "integer"},
		{"integer", "smallint"},
		{"character varying(100)", "character varying(20)"},
	} {
		detail := typeChangeDetail(t, tc.from, tc.to)
		if !strings.Contains(detail, "NARROWING") {
			t.Errorf("%s → %s is a narrowing and must be named as one, got %q", tc.from, tc.to, detail)
		}
		if !strings.Contains(detail, "Check the data") {
			t.Errorf("a narrowing must tell the operator to check the data first, got %q", detail)
		}
	}
}

func TestCompare_UnrelatedTypeChangeStaysGeneric(t *testing.T) {
	detail := typeChangeDetail(t, "text", "uuid")
	if strings.Contains(detail, "widening") || strings.Contains(detail, "NARROWING") {
		t.Errorf("text → uuid is neither; the detail must not claim either, got %q", detail)
	}
}

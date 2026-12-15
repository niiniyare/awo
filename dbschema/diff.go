package dbschema

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Severity classifies what applying a change would do.
type Severity string

const (
	// SeverityAdditive changes only add: a new table, column, index or
	// constraint. Safe to apply to a populated database, with the one
	// exception the differ reports separately (a NOT NULL column with no
	// default cannot be added to a table that has rows).
	SeverityAdditive Severity = "additive"

	// SeverityDestructive changes drop or rewrite something that holds data.
	// Never applied automatically, never written into a migration without the
	// operator asking for it explicitly.
	SeverityDestructive Severity = "destructive"

	// SeverityWarning is a difference the differ cannot decide about —
	// typically an expression it normalised but cannot prove equivalent. It
	// is reported for a human to read and never turned into SQL.
	SeverityWarning Severity = "warning"
)

// ChangeKind names the shape of a single difference.
type ChangeKind string

const (
	ChangeCreateTable     ChangeKind = "create_table"
	ChangeDropTable       ChangeKind = "drop_table"
	ChangeAddColumn       ChangeKind = "add_column"
	ChangeDropColumn      ChangeKind = "drop_column"
	ChangeAlterColumnType ChangeKind = "alter_column_type"
	ChangeSetNotNull      ChangeKind = "set_not_null"
	ChangeDropNotNull     ChangeKind = "drop_not_null"
	ChangeSetDefault      ChangeKind = "set_default"
	ChangeDropDefault     ChangeKind = "drop_default"
	ChangeAddUnique       ChangeKind = "add_unique"
	ChangeDropUnique      ChangeKind = "drop_unique"
	ChangeAddCheck        ChangeKind = "add_check"
	ChangeDropCheck       ChangeKind = "drop_check"
	ChangeAddForeignKey   ChangeKind = "add_foreign_key"
	ChangeDropForeignKey  ChangeKind = "drop_foreign_key"
	ChangeAddIndex        ChangeKind = "add_index"
	ChangeDropIndex       ChangeKind = "drop_index"
	ChangeEnableRLS       ChangeKind = "enable_rls"
	ChangeForceRLS        ChangeKind = "force_rls"
	ChangeAddPolicy       ChangeKind = "add_policy"
	ChangeAddTrigger      ChangeKind = "add_trigger"
	ChangeExprMismatch    ChangeKind = "expression_mismatch"
)

// Change is one difference between the desired and the current schema.
type Change struct {
	Kind     ChangeKind
	Severity Severity
	Table    string
	Object   string // column / constraint / index / policy name, when applicable

	// Detail is a human-readable statement of what differs.
	Detail string

	// SQL is the statement that would apply this change. Empty for
	// destructive changes (never emitted automatically) and for warnings.
	SQL string
}

// Diff is the complete comparison of a desired schema against a current one.
type Diff struct {
	Changes []Change
}

// Empty reports whether the two schemas agree.
func (d *Diff) Empty() bool { return len(d.Changes) == 0 }

// HasDestructive reports whether any change would drop or rewrite data.
func (d *Diff) HasDestructive() bool {
	for _, c := range d.Changes {
		if c.Severity == SeverityDestructive {
			return true
		}
	}
	return false
}

// Additive returns only the safe-to-apply changes, in application order.
func (d *Diff) Additive() []Change {
	var out []Change
	for _, c := range d.Changes {
		if c.Severity == SeverityAdditive {
			out = append(out, c)
		}
	}
	return out
}

// Filter returns the changes of one severity.
func (d *Diff) Filter(s Severity) []Change {
	var out []Change
	for _, c := range d.Changes {
		if c.Severity == s {
			out = append(out, c)
		}
	}
	return out
}

// DiffOptions tunes what [Compare] compares.
type DiffOptions struct {
	// IgnoreTables are tables present in the database that the generator is
	// not responsible for — infrastructure owned by bootstrap migrations
	// rather than derived from an EntityDefinition. Without this list every
	// such table is reported as "extra", which would bury real findings.
	IgnoreTables map[string]bool

	// IgnoreExtraTables suppresses reporting of database tables with no
	// corresponding entity entirely. Drift detection for generated entities
	// does not depend on the database having nothing else in it.
	IgnoreExtraTables bool

	// CompareComments includes table and column comments. Off by default:
	// a comment difference is documentation drift, not schema drift, and
	// mixing the two makes the destructive-change report harder to read.
	CompareComments bool
}

// Compare computes the difference between the desired schema (from metadata)
// and the current one (from introspection), classifying every change.
//
// # What is and is not compared
//
// Columns are compared by name, not position — PostgreSQL column order is
// cosmetic and reordering is impossible without rewriting the table.
// Constraint and index names are compared as identities, because a renamed
// constraint is genuinely a different object to PostgreSQL and to any
// migration that references it.
//
// Expressions (CHECK bodies, policy predicates, partial-index predicates) are
// compared through [CanonicalExpr], which strips the formatting PostgreSQL
// applies when it re-renders a stored expression. Because that normalisation
// is heuristic, an expression mismatch is reported as [SeverityWarning] rather
// than turned into SQL: a false positive costs a human one read, where a false
// negative costs a missed schema defect.
//
// Grants are NOT compared. The restricted serving role's privileges are
// provisioned by the operator, outside the migration set (no entity migration
// in this repository grants anything), so every existing table would report
// drift against a generated grant. Generated DDL still emits grants so a clean
// install is correct; the differ stays quiet about them. This is a documented
// gap, not an oversight — see docs/audit/MVP_SPRINT3_SCHEMA_REPORT.md.
func Compare(desired, current *Schema, opts DiffOptions) *Diff {
	d := &Diff{}

	for _, want := range desired.Tables {
		if opts.IgnoreTables[want.Name] {
			continue
		}
		have := current.Table(want.Name)
		if have == nil {
			d.Changes = append(d.Changes, Change{
				Kind:     ChangeCreateTable,
				Severity: SeverityAdditive,
				Table:    want.Name,
				Detail:   fmt.Sprintf("table %q does not exist", want.Name),
				SQL:      CreateTableSQL(want),
			})
			continue
		}
		diffTable(d, want, have, opts)
	}

	if !opts.IgnoreExtraTables {
		desiredNames := map[string]bool{}
		for _, t := range desired.Tables {
			desiredNames[t.Name] = true
		}
		for _, have := range current.Tables {
			if desiredNames[have.Name] || opts.IgnoreTables[have.Name] {
				continue
			}
			d.Changes = append(d.Changes, Change{
				Kind:     ChangeDropTable,
				Severity: SeverityDestructive,
				Table:    have.Name,
				Detail: fmt.Sprintf("table %q exists in the database but no entity describes it; "+
					"it is either infrastructure (add it to the ignore list) or an orphan", have.Name),
			})
		}
	}

	sortChanges(d)
	return d
}

func diffTable(d *Diff, want, have *Table, opts DiffOptions) {
	diffColumns(d, want, have, opts)
	diffUniques(d, want, have)
	diffChecks(d, want, have)
	diffForeignKeys(d, want, have)
	diffIndexes(d, want, have)
	diffRLS(d, want, have)
	diffTriggers(d, want, have)

	if opts.CompareComments && want.Comment != have.Comment {
		d.Changes = append(d.Changes, Change{
			Kind: ChangeExprMismatch, Severity: SeverityWarning, Table: want.Name,
			Detail: fmt.Sprintf("table comment differs: metadata %q, database %q", want.Comment, have.Comment),
		})
	}
}

func diffColumns(d *Diff, want, have *Table, opts DiffOptions) {
	haveCols := map[string]Column{}
	for _, c := range have.Columns {
		haveCols[c.Name] = c
	}

	for _, wc := range want.Columns {
		hc, ok := haveCols[wc.Name]
		if !ok {
			ch := Change{
				Kind:     ChangeAddColumn,
				Severity: SeverityAdditive,
				Table:    want.Name,
				Object:   wc.Name,
				Detail:   fmt.Sprintf("column %q is missing (%s)", wc.Name, wc.Type),
				SQL:      AddColumnSQL(want.Name, wc),
			}
			// A NOT NULL column with no default cannot be added to a table
			// that already has rows; PostgreSQL rejects the statement. Saying
			// so here is the difference between a migration that fails in
			// review and one that fails in production.
			if wc.NotNull && wc.Default == "" {
				ch.Severity = SeverityWarning
				ch.Detail += " — NOT NULL with no default: this ALTER fails on any table that already has rows. " +
					"Add a DefaultSQL, or split into add-nullable → backfill → SET NOT NULL."
				ch.SQL = ""
			}
			d.Changes = append(d.Changes, ch)
			continue
		}

		if wc.Type != hc.Type {
			d.Changes = append(d.Changes, Change{
				Kind:     ChangeAlterColumnType,
				Severity: SeverityDestructive,
				Table:    want.Name,
				Object:   wc.Name,
				Detail: fmt.Sprintf("column %q type differs: metadata %s, database %s — %s",
					wc.Name, wc.Type, hc.Type, typeChangeRisk(hc.Type, wc.Type)),
			})
		}
		if wc.NotNull && !hc.NotNull {
			d.Changes = append(d.Changes, Change{
				Kind:     ChangeSetNotNull,
				Severity: SeverityWarning,
				Table:    want.Name,
				Object:   wc.Name,
				Detail: fmt.Sprintf("column %q is Required in metadata but nullable in the database; "+
					"SET NOT NULL fails if any existing row is NULL", wc.Name),
			})
		}
		if !wc.NotNull && hc.NotNull {
			d.Changes = append(d.Changes, Change{
				Kind:     ChangeDropNotNull,
				Severity: SeverityAdditive,
				Table:    want.Name,
				Object:   wc.Name,
				Detail:   fmt.Sprintf("column %q is optional in metadata but NOT NULL in the database", wc.Name),
				SQL:      DropNotNullSQL(want.Name, wc.Name),
			})
		}
		if wc.Default != hc.Default {
			switch {
			case wc.Default == "":
				d.Changes = append(d.Changes, Change{
					Kind: ChangeDropDefault, Severity: SeverityWarning,
					Table: want.Name, Object: wc.Name,
					Detail: fmt.Sprintf("column %q has database default %q that metadata does not declare "+
						"(set DefaultSQL to adopt it, or drop it deliberately)", wc.Name, hc.Default),
				})
			default:
				d.Changes = append(d.Changes, Change{
					Kind: ChangeSetDefault, Severity: SeverityAdditive,
					Table: want.Name, Object: wc.Name,
					Detail: fmt.Sprintf("column %q default differs: metadata %q, database %q",
						wc.Name, wc.Default, hc.Default),
					SQL: SetDefaultSQL(want.Name, wc.Name, wc.Default),
				})
			}
		}
		if opts.CompareComments && wc.Comment != hc.Comment {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeExprMismatch, Severity: SeverityWarning, Table: want.Name, Object: wc.Name,
				Detail: fmt.Sprintf("column %q comment differs", wc.Name),
			})
		}
	}

	wantCols := map[string]bool{}
	for _, c := range want.Columns {
		wantCols[c.Name] = true
	}
	for _, hc := range have.Columns {
		if !wantCols[hc.Name] {
			d.Changes = append(d.Changes, Change{
				Kind:     ChangeDropColumn,
				Severity: SeverityDestructive,
				Table:    want.Name,
				Object:   hc.Name,
				Detail: fmt.Sprintf("column %q exists in the database but no field declares it — "+
					"dropping it destroys its data", hc.Name),
			})
		}
	}
}

func diffUniques(d *Diff, want, have *Table) {
	haveByName := map[string]Unique{}
	for _, u := range have.Uniques {
		haveByName[u.Name] = u
	}
	for _, wu := range want.Uniques {
		hu, ok := haveByName[wu.Name]
		if !ok {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddUnique, Severity: SeverityWarning,
				Table: want.Name, Object: wu.Name,
				Detail: fmt.Sprintf("unique constraint %q (%s) is missing; adding it fails if "+
					"existing rows already violate it", wu.Name, strings.Join(wu.Columns, ", ")),
				SQL: AddConstraintSQL(want.Name, wu.Name, UniqueBody(wu)),
			})
			continue
		}
		if !equalStrings(wu.Columns, hu.Columns) {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddUnique, Severity: SeverityDestructive,
				Table: want.Name, Object: wu.Name,
				Detail: fmt.Sprintf("unique constraint %q covers different columns: metadata (%s), database (%s) — "+
					"changing it means dropping and recreating the constraint",
					wu.Name, strings.Join(wu.Columns, ", "), strings.Join(hu.Columns, ", ")),
			})
		}
	}
	wantNames := map[string]bool{}
	for _, u := range want.Uniques {
		wantNames[u.Name] = true
	}
	for _, hu := range have.Uniques {
		if !wantNames[hu.Name] {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeDropUnique, Severity: SeverityDestructive,
				Table: want.Name, Object: hu.Name,
				Detail: fmt.Sprintf("unique constraint %q (%s) exists in the database but metadata does not "+
					"declare it — dropping it removes a guarantee the application may rely on",
					hu.Name, strings.Join(hu.Columns, ", ")),
			})
		}
	}
}

func diffChecks(d *Diff, want, have *Table) {
	haveByName := map[string]Check{}
	for _, c := range have.Checks {
		haveByName[c.Name] = c
	}
	for _, wc := range want.Checks {
		hc, ok := haveByName[wc.Name]
		if !ok {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddCheck, Severity: SeverityWarning,
				Table: want.Name, Object: wc.Name,
				Detail: fmt.Sprintf("check constraint %q is missing; adding it fails if existing rows violate it", wc.Name),
				SQL:    AddConstraintSQL(want.Name, wc.Name, CheckBody(wc)),
			})
			continue
		}
		if CanonicalExpr(wc.Expr) != CanonicalExpr(hc.Expr) {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeExprMismatch, Severity: SeverityWarning,
				Table: want.Name, Object: wc.Name,
				Detail: fmt.Sprintf("check constraint %q expression may differ:\n    metadata: %s\n    database: %s",
					wc.Name, wc.Expr, hc.Expr),
			})
		}
	}
	wantNames := map[string]bool{}
	for _, c := range want.Checks {
		wantNames[c.Name] = true
	}
	for _, hc := range have.Checks {
		if !wantNames[hc.Name] {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeDropCheck, Severity: SeverityDestructive,
				Table: want.Name, Object: hc.Name,
				Detail: fmt.Sprintf("check constraint %q exists in the database but metadata does not declare it: %s",
					hc.Name, hc.Expr),
			})
		}
	}
}

func diffForeignKeys(d *Diff, want, have *Table) {
	haveByName := map[string]ForeignKey{}
	for _, fk := range have.ForeignKeys {
		haveByName[fk.Name] = fk
	}
	for _, wfk := range want.ForeignKeys {
		hfk, ok := haveByName[wfk.Name]
		if !ok {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddForeignKey, Severity: SeverityWarning,
				Table: want.Name, Object: wfk.Name,
				Detail: fmt.Sprintf("foreign key %q (%s → %s) is missing; adding it fails if any existing "+
					"row references a row that does not exist",
					wfk.Name, strings.Join(wfk.Columns, ", "), wfk.RefTable),
				SQL: AddConstraintSQL(want.Name, wfk.Name, ForeignKeyBody(wfk)),
			})
			continue
		}
		if hfk.RefTable != wfk.RefTable || !equalStrings(hfk.Columns, wfk.Columns) {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddForeignKey, Severity: SeverityDestructive,
				Table: want.Name, Object: wfk.Name,
				Detail: fmt.Sprintf("foreign key %q differs: metadata (%s → %s), database (%s → %s)",
					wfk.Name, strings.Join(wfk.Columns, ", "), wfk.RefTable,
					strings.Join(hfk.Columns, ", "), hfk.RefTable),
			})
		}
	}
	wantNames := map[string]bool{}
	for _, fk := range want.ForeignKeys {
		wantNames[fk.Name] = true
	}
	for _, hfk := range have.ForeignKeys {
		if !wantNames[hfk.Name] {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeDropForeignKey, Severity: SeverityDestructive,
				Table: want.Name, Object: hfk.Name,
				Detail: fmt.Sprintf("foreign key %q (%s → %s) exists in the database but metadata does not declare it",
					hfk.Name, strings.Join(hfk.Columns, ", "), hfk.RefTable),
			})
		}
	}
}

func diffIndexes(d *Diff, want, have *Table) {
	haveByName := map[string]Index{}
	for _, idx := range have.Indexes {
		haveByName[idx.Name] = idx
	}
	for _, widx := range want.Indexes {
		hidx, ok := haveByName[widx.Name]
		if !ok {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddIndex, Severity: SeverityAdditive,
				Table: want.Name, Object: widx.Name,
				Detail: fmt.Sprintf("index %q (%s) is missing", widx.Name, strings.Join(widx.Columns, ", ")),
				SQL:    CreateIndexSQL(want.Name, widx),
			})
			continue
		}
		if widx.Unique != hidx.Unique {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddIndex, Severity: SeverityDestructive,
				Table: want.Name, Object: widx.Name,
				Detail: fmt.Sprintf("index %q uniqueness differs: metadata unique=%v, database unique=%v",
					widx.Name, widx.Unique, hidx.Unique),
			})
		}
		if !equalExprs(widx.Columns, hidx.Columns) {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeExprMismatch, Severity: SeverityWarning,
				Table: want.Name, Object: widx.Name,
				Detail: fmt.Sprintf("index %q keys may differ:\n    metadata: %s\n    database: %s",
					widx.Name, strings.Join(widx.Columns, ", "), strings.Join(hidx.Columns, ", ")),
			})
		}
		if CanonicalExpr(widx.Where) != CanonicalExpr(hidx.Where) {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeExprMismatch, Severity: SeverityWarning,
				Table: want.Name, Object: widx.Name,
				Detail: fmt.Sprintf("index %q predicate may differ: metadata %q, database %q",
					widx.Name, widx.Where, hidx.Where),
			})
		}
	}
	// Extra indexes are NOT reported. An operator adding an index to address a
	// slow query is normal practice and breaks nothing; treating it as drift
	// would train everyone to ignore the drift report.
}

func diffRLS(d *Diff, want, have *Table) {
	wantRLS := want.RLS != nil && want.RLS.Enabled
	haveRLS := have.RLS != nil && have.RLS.Enabled

	if wantRLS && !haveRLS {
		d.Changes = append(d.Changes, Change{
			Kind: ChangeEnableRLS, Severity: SeverityAdditive, Table: want.Name,
			Detail: fmt.Sprintf("table %q is tenant-scoped but row-level security is not enabled — "+
				"every row is readable across tenants by the serving role", want.Name),
			SQL: EnableRLSSQL(want),
		})
		return
	}
	if !wantRLS {
		if haveRLS {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeEnableRLS, Severity: SeverityWarning, Table: want.Name,
				Detail: fmt.Sprintf("table %q has row-level security enabled but its entity is not "+
					"tenant-scoped", want.Name),
			})
		}
		return
	}

	if want.RLS.Forced && !have.RLS.Forced {
		d.Changes = append(d.Changes, Change{
			Kind: ChangeForceRLS, Severity: SeverityAdditive, Table: want.Name,
			Detail: fmt.Sprintf("table %q has row-level security enabled but not FORCEd — the table owner "+
				"bypasses every policy", want.Name),
			SQL: fmt.Sprintf("ALTER TABLE %s FORCE ROW LEVEL SECURITY;\n", QuoteIdent(want.Name)),
		})
	}

	havePolicies := map[string]Policy{}
	for _, p := range have.RLS.Policies {
		havePolicies[p.Name] = p
	}
	for _, wp := range want.RLS.Policies {
		hp, ok := havePolicies[wp.Name]
		if !ok {
			// A tenant-scoped table with RLS on and no policy denies every
			// row, so this is not merely a missing nicety.
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddPolicy, Severity: SeverityAdditive,
				Table: want.Name, Object: wp.Name,
				Detail: fmt.Sprintf("RLS policy %q is missing", wp.Name),
				SQL:    createPolicyStatement(want.Name, wp) + ";\n",
			})
			continue
		}
		if CanonicalExpr(wp.Using) != CanonicalExpr(hp.Using) {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeExprMismatch, Severity: SeverityWarning,
				Table: want.Name, Object: wp.Name,
				Detail: fmt.Sprintf("RLS policy %q predicate may differ:\n    metadata: %s\n    database: %s",
					wp.Name, wp.Using, hp.Using),
			})
		}
		if wp.Restrictive != hp.Restrictive {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddPolicy, Severity: SeverityDestructive,
				Table: want.Name, Object: wp.Name,
				Detail: fmt.Sprintf("RLS policy %q permissiveness differs: metadata restrictive=%v, "+
					"database restrictive=%v — a restrictive policy narrows access, a permissive one widens it",
					wp.Name, wp.Restrictive, hp.Restrictive),
			})
		}
	}
	// Policies present only in the database are left alone: an operator may
	// legitimately have added a narrowing policy, and dropping one is never
	// something a generator should propose.
}

func diffTriggers(d *Diff, want, have *Table) {
	haveByName := map[string]Trigger{}
	for _, tr := range have.Triggers {
		haveByName[tr.Name] = tr
	}
	for _, wt := range want.Triggers {
		ht, ok := haveByName[wt.Name]
		if !ok {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddTrigger, Severity: SeverityAdditive,
				Table: want.Name, Object: wt.Name,
				Detail: fmt.Sprintf("trigger %q is missing — %s is not maintained on update",
					wt.Name, ColUpdatedAt),
				SQL: triggerSQL(want, wt),
			})
			continue
		}
		if ht.Function != wt.Function {
			d.Changes = append(d.Changes, Change{
				Kind: ChangeAddTrigger, Severity: SeverityWarning,
				Table: want.Name, Object: wt.Name,
				Detail: fmt.Sprintf("trigger %q calls %s() in the database, %s() in metadata",
					wt.Name, ht.Function, wt.Function),
			})
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// equalExprs compares index key lists through expression normalisation, so
// `"description" gin_trgm_ops` and `description gin_trgm_ops` match.
func equalExprs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if CanonicalExpr(a[i]) != CanonicalExpr(b[i]) {
			return false
		}
	}
	return true
}

// sortChanges orders changes so the output is deterministic and so that
// emitted SQL applies in a valid order: tables before their columns, columns
// before the constraints and indexes over them.
func sortChanges(d *Diff) {
	rank := map[ChangeKind]int{
		ChangeCreateTable: 0,
		ChangeAddColumn:   1, ChangeAlterColumnType: 2,
		ChangeDropNotNull: 3, ChangeSetNotNull: 3,
		ChangeSetDefault: 4, ChangeDropDefault: 4,
		ChangeEnableRLS: 5, ChangeForceRLS: 6, ChangeAddPolicy: 7,
		ChangeAddTrigger: 8,
		ChangeAddUnique:  9, ChangeAddCheck: 9, ChangeAddForeignKey: 9,
		ChangeAddIndex:     10,
		ChangeExprMismatch: 20,
		ChangeDropIndex:    30, ChangeDropUnique: 31, ChangeDropCheck: 31,
		ChangeDropForeignKey: 31, ChangeDropColumn: 32, ChangeDropTable: 33,
	}
	sort.SliceStable(d.Changes, func(i, j int) bool {
		a, b := d.Changes[i], d.Changes[j]
		if a.Table != b.Table {
			return a.Table < b.Table
		}
		ra, rb := rank[a.Kind], rank[b.Kind]
		if ra != rb {
			return ra < rb
		}
		return a.Object < b.Object
	})
}

// Summary renders a human-readable report of a diff.
func (d *Diff) Summary() string {
	if d.Empty() {
		return "schema matches entity metadata: no differences\n"
	}
	var b strings.Builder
	counts := map[Severity]int{}
	for _, c := range d.Changes {
		counts[c.Severity]++
	}
	fmt.Fprintf(&b, "%d difference(s): %d additive, %d needing review, %d destructive\n\n",
		len(d.Changes), counts[SeverityAdditive], counts[SeverityWarning], counts[SeverityDestructive])

	for _, sev := range []Severity{SeverityDestructive, SeverityWarning, SeverityAdditive} {
		items := d.Filter(sev)
		if len(items) == 0 {
			continue
		}
		switch sev {
		case SeverityDestructive:
			b.WriteString("DESTRUCTIVE — never applied automatically; each needs an explicit decision:\n")
		case SeverityWarning:
			b.WriteString("NEEDS REVIEW — safe to apply only once you know the existing data allows it:\n")
		case SeverityAdditive:
			b.WriteString("ADDITIVE — safe to apply:\n")
		}
		for _, c := range items {
			target := c.Table
			if c.Object != "" {
				target += "." + c.Object
			}
			fmt.Fprintf(&b, "  [%s] %s\n      %s\n", c.Kind, target, c.Detail)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// numericWidenings lists the type changes that cannot lose a value: every
// existing value of the first type is representable in the second.
var numericWidenings = map[string]map[string]bool{
	"smallint": {"integer": true, "bigint": true, "numeric": true},
	"integer":  {"bigint": true, "numeric": true},
	"real":     {"double precision": true},
}

// typeChangeRisk describes what applying a type change would actually do,
// because "rewrites the column and can fail or truncate" is true of some type
// changes and false of others, and an operator reading a destructive-change
// list needs to know which one this is.
//
// Both directions stay DESTRUCTIVE in the diff — every one of them takes an
// ACCESS EXCLUSIVE lock and rewrites the table, which is not something a
// generator should do on anyone's behalf. What changes is the warning.
func typeChangeRisk(from, to string) string {
	fromBase, toBase := typeBase(from), typeBase(to)

	if numericWidenings[fromBase][toBase] {
		return "a widening: no existing value can be lost, but the change rewrites the " +
			"table under an ACCESS EXCLUSIVE lock"
	}
	if numericWidenings[toBase][fromBase] {
		return "a NARROWING: any existing value outside the smaller type's range makes the " +
			"change fail, and the whole table is rewritten under an ACCESS EXCLUSIVE lock. " +
			"Check the data before deciding"
	}

	// varchar(n): compare the declared lengths.
	if fromBase == "varchar" && toBase == "varchar" {
		fromLen, fromOK := typeLength(from)
		toLen, toOK := typeLength(to)
		switch {
		case fromOK && toOK && toLen > fromLen:
			return fmt.Sprintf("a widening from %d to %d characters: no existing value can be "+
				"lost, but the change rewrites the table", fromLen, toLen)
		case fromOK && toOK && toLen < fromLen:
			return fmt.Sprintf("a NARROWING from %d to %d characters: any existing value longer "+
				"than %d characters makes the change fail. Check the data before deciding",
				fromLen, toLen, toLen)
		}
	}

	return "a type change: it rewrites the column and can fail or truncate"
}

// typeBase strips a type modifier: "varchar(20)" → "varchar".
func typeBase(t string) string {
	if i := strings.IndexByte(t, '('); i > 0 {
		return t[:i]
	}
	return t
}

// typeLength extracts the first modifier of a type: "varchar(20)" → 20.
func typeLength(t string) (int, bool) {
	open := strings.IndexByte(t, '(')
	if open < 0 || !strings.HasSuffix(t, ")") {
		return 0, false
	}
	inner := t[open+1 : len(t)-1]
	if i := strings.IndexByte(inner, ','); i >= 0 {
		inner = inner[:i]
	}
	n, err := strconv.Atoi(strings.TrimSpace(inner))
	if err != nil {
		return 0, false
	}
	return n, true
}

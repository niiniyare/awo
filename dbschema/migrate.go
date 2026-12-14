package dbschema

import (
	"fmt"
	"sort"
	"strings"
)

// MigrationPlan is a reviewable migration derived from a schema difference.
//
// It is deliberately not "the SQL to make the database match". Up carries only
// the changes that are safe to apply to a populated database; everything else
// is listed in Review and Refused, as comments, for a human to decide about.
// A generator that silently emits `DROP COLUMN` because metadata no longer
// mentions a field is a data-loss mechanism, not a migration tool.
type MigrationPlan struct {
	// Up is the forward migration: additive changes only.
	Up string

	// Down is the reversal of Up, best-effort — see [MigrationPlan.Down]'s
	// own documentation on the limits of that.
	Down string

	// Applied are the changes Up actually performs.
	Applied []Change

	// Review are changes with a known statement that may still fail against
	// existing data (adding a NOT NULL column, a unique constraint, a check
	// constraint, a foreign key). They are emitted into Up as commented-out
	// SQL so the operator can uncomment after checking the data.
	Review []Change

	// Refused are destructive changes. No SQL is emitted for them at all,
	// only a comment naming each one.
	Refused []Change
}

// Empty reports whether the plan would change nothing.
func (p *MigrationPlan) Empty() bool {
	return len(p.Applied) == 0 && len(p.Review) == 0 && len(p.Refused) == 0
}

// BuildMigration turns a schema difference into a reviewable migration.
//
// description becomes the migration's header comment and should say what the
// migration is for in the terms the operator thinks in ("add the session
// metadata column"), not in the terms the differ used.
func BuildMigration(d *Diff, description string) *MigrationPlan {
	p := &MigrationPlan{}
	for _, c := range d.Changes {
		switch c.Severity {
		case SeverityAdditive:
			p.Applied = append(p.Applied, c)
		case SeverityWarning:
			p.Review = append(p.Review, c)
		case SeverityDestructive:
			p.Refused = append(p.Refused, c)
		}
	}

	p.Up = renderUp(p, description)
	p.Down = renderDown(p, description)
	return p
}

func renderUp(p *MigrationPlan, description string) string {
	var b strings.Builder
	writeHeader(&b, description, "forward")

	if len(p.Applied) == 0 {
		b.WriteString("-- No additive change is required.\n")
	}
	for _, c := range p.Applied {
		fmt.Fprintf(&b, "\n-- [%s] %s: %s\n", c.Kind, target(c), c.Detail)
		b.WriteString(c.SQL)
	}

	if len(p.Review) > 0 {
		b.WriteString(`
-- ─────────────────────────────────────────────────────────────────────────────
-- NEEDS REVIEW — commented out deliberately.
--
-- Each statement below is correct for an empty table and may fail on a
-- populated one: adding NOT NULL to a column that has NULLs, a UNIQUE
-- constraint to rows that already collide, a CHECK to rows that already
-- violate it, or a FOREIGN KEY to rows that reference nothing. Check the data
-- first, then uncomment the statement.
-- ─────────────────────────────────────────────────────────────────────────────
`)
		for _, c := range p.Review {
			fmt.Fprintf(&b, "\n-- [%s] %s\n--   %s\n", c.Kind, target(c),
				strings.ReplaceAll(c.Detail, "\n", "\n--   "))
			if c.SQL != "" {
				for _, line := range strings.Split(strings.TrimRight(c.SQL, "\n"), "\n") {
					fmt.Fprintf(&b, "-- %s\n", line)
				}
			} else {
				b.WriteString("--   (no statement generated: resolve in metadata or by hand)\n")
			}
		}
	}

	if len(p.Refused) > 0 {
		b.WriteString(`
-- ─────────────────────────────────────────────────────────────────────────────
-- DESTRUCTIVE — no SQL generated.
--
-- Each item below would drop or rewrite something that holds data. The
-- generator does not write these statements, on purpose: a migration that
-- drops a column because metadata stopped mentioning a field is a data-loss
-- mechanism. Decide each one explicitly and write it by hand if you mean it.
-- ─────────────────────────────────────────────────────────────────────────────
`)
		for _, c := range p.Refused {
			fmt.Fprintf(&b, "\n-- [%s] %s\n--   %s\n", c.Kind, target(c),
				strings.ReplaceAll(c.Detail, "\n", "\n--   "))
		}
	}
	return b.String()
}

// renderDown reverses what Up applied.
//
// The reversal is honest about its limits. Dropping a column that Up added is
// exact. Dropping a table Up created is exact. But Up never rewrites or
// removes data, so there is nothing a Down could fail to restore — which is
// the property that makes this safe, not the completeness of the reversal.
func renderDown(p *MigrationPlan, description string) string {
	var b strings.Builder
	writeHeader(&b, description, "reversal")

	if len(p.Applied) == 0 {
		b.WriteString("-- Nothing to reverse.\n")
		return b.String()
	}

	// Reverse order: constraints and indexes before the columns they cover,
	// columns before the tables that hold them.
	for i := len(p.Applied) - 1; i >= 0; i-- {
		c := p.Applied[i]
		stmt := reverseOf(c)
		if stmt == "" {
			fmt.Fprintf(&b, "\n-- [%s] %s: no reversal (nothing was removed)\n", c.Kind, target(c))
			continue
		}
		fmt.Fprintf(&b, "\n-- reverse [%s] %s\n", c.Kind, target(c))
		b.WriteString(stmt)
	}
	return b.String()
}

func reverseOf(c Change) string {
	switch c.Kind {
	case ChangeCreateTable:
		return fmt.Sprintf("DROP TABLE IF EXISTS %s;\n", QuoteIdent(c.Table))
	case ChangeAddColumn:
		return fmt.Sprintf("ALTER TABLE %s DROP COLUMN IF EXISTS %s;\n",
			QuoteIdent(c.Table), QuoteIdent(c.Object))
	case ChangeAddIndex:
		return fmt.Sprintf("DROP INDEX IF EXISTS %s;\n", QuoteIdent(c.Object))
	case ChangeAddUnique, ChangeAddCheck, ChangeAddForeignKey:
		return fmt.Sprintf("ALTER TABLE %s DROP CONSTRAINT IF EXISTS %s;\n",
			QuoteIdent(c.Table), QuoteIdent(c.Object))
	case ChangeAddPolicy:
		return fmt.Sprintf("DROP POLICY IF EXISTS %s ON %s;\n",
			QuoteIdent(c.Object), QuoteIdent(c.Table))
	case ChangeAddTrigger:
		return fmt.Sprintf("DROP TRIGGER IF EXISTS %s ON %s;\n",
			QuoteIdent(c.Object), QuoteIdent(c.Table))
	case ChangeEnableRLS:
		return fmt.Sprintf("ALTER TABLE %s DISABLE ROW LEVEL SECURITY;\n", QuoteIdent(c.Table))
	case ChangeForceRLS:
		return fmt.Sprintf("ALTER TABLE %s NO FORCE ROW LEVEL SECURITY;\n", QuoteIdent(c.Table))
	case ChangeSetDefault:
		return DropDefaultSQL(c.Table, c.Object)
	case ChangeDropNotNull:
		return SetNotNullSQL(c.Table, c.Object)
	default:
		return ""
	}
}

func writeHeader(b *strings.Builder, description, direction string) {
	fmt.Fprintf(b, `-- %s (%s)
--
-- Generated by "awo migrate generate" from the difference between entity
-- metadata and the current database schema. Review before applying.
--
-- Regenerating will not reproduce this file once it has been applied: the
-- difference it was derived from no longer exists. Treat it as an ordinary
-- hand-maintained migration from here on — edit it, do not re-run the
-- generator over it.

`, description, direction)
}

func target(c Change) string {
	if c.Object == "" {
		return c.Table
	}
	return c.Table + "." + c.Object
}

// NextLocalStep returns the next unused 3-digit local step number for a
// module migration directory, given the step numbers already present.
//
// Migration identity is the version number, and an applied version's meaning
// must never change (migration/migration.go's package contract), so a new
// migration always takes the next free number rather than reusing a gap.
func NextLocalStep(existing []int) int {
	if len(existing) == 0 {
		return 1
	}
	sorted := append([]int(nil), existing...)
	sort.Ints(sorted)
	return sorted[len(sorted)-1] + 1
}

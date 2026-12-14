package main

// Schema commands that reason about PostgreSQL rather than about compiled
// metadata alone:
//
//	awo schema sql     — render the DDL metadata describes (no database needed)
//	awo schema diff    — compare metadata against a live database
//	awo schema check   — same comparison, as a pass/fail gate for CI
//	awo migrate generate — write a reviewable migration from the difference
//
// The split is deliberate and mirrors the one safety property that matters:
// generating desired schema, comparing it with reality, and changing the
// database are three separate acts, and only the operator performs the third.
// Nothing here applies anything.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/compiler"
	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/dbschema"
)

// infrastructureTables lists the tables that exist by design with no
// EntityDefinition behind them, so the diff does not report every one of them
// as an orphan. The reason for each is recorded in
// docs/audit/MVP_SPRINT3_SCHEMA_REPORT.md's exception register; keeping the
// list here (rather than suppressing unknown tables wholesale) is what makes a
// NEW undeclared table visible.
var infrastructureTables = []string{
	"schema_migrations",
	"awo_naming_series",
	"events_outbox",
	"casbin_rule",
	"custom_entity_records",
	"platform_audit_log",
	"platform_audit_checkpoint",
	"platform_audit_config",
	"platform_audit_migration_log",
	"audit_sensitive_fields",
	"iam_roles",
	"iam_permissions",
	"iam_role_permissions",
	"platform_branch",
	"platform_org_unit",
	"platform_notification",
	"platform_setting_definition",
	"platform_tenant_setting",
}

// ── dispatch ─────────────────────────────────────────────────────────────────

// runSchemaSQL renders the DDL entity metadata describes.
//
// Needs no database: this is what metadata says the schema should be, which
// is exactly the thing worth being able to read without a server running.
func runSchemaSQL(gf globalFlags, args []string) error {
	outDir := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "--output" && i+1 < len(args) {
			outDir = args[i+1]
			i++
		}
	}

	cs, err := compileRegisteredSchema()
	if err != nil {
		return err
	}
	desired, err := dbschema.Build(cs, dbschema.Options{})
	if err != nil {
		return fmt.Errorf("schema sql: %w", err)
	}

	if outDir == "" {
		fmt.Print(dbschema.SchemaSQL(desired))
		if !gf.Quiet {
			fmt.Fprintf(os.Stderr, "\n-- %d table(s) from %d compiled entities\n",
				len(desired.Tables), len(cs.Entities))
		}
		return nil
	}

	if gf.DryRun {
		fmt.Printf("would write %d file(s) to %s\n", len(desired.Tables), outDir)
		return nil
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	for _, name := range desired.CreateOrder() {
		path := filepath.Join(outDir, name+".sql")
		if err := os.WriteFile(path, []byte(dbschema.CreateTableSQL(desired.Table(name))), 0o644); err != nil {
			return err
		}
		if !gf.Quiet {
			fmt.Printf("  wrote %s\n", path)
		}
	}
	return nil
}

// runSchemaDiff compares metadata against a live database and prints the
// difference. Exit status is always 0 — use `schema check` for a gate.
func runSchemaDiff(gf globalFlags, args []string) error {
	diff, cs, err := computeDiff(args)
	if err != nil {
		return err
	}
	if gf.JSON {
		return printDiffJSON(diff)
	}
	fmt.Printf("entities inspected: %d\n", len(cs.Entities))
	fmt.Print(diff.Summary())
	return nil
}

// runSchemaCheck is `schema diff` as a CI gate: it fails when the database
// does not match metadata.
//
// --allow-additive passes when the only differences are additive — the useful
// setting for a deploy pipeline that applies migrations in a later step, where
// "the migration has not run yet" is expected rather than a failure.
func runSchemaCheck(gf globalFlags, args []string) error {
	allowAdditive := false
	accepted := ""
	var rest []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--allow-additive":
			allowAdditive = true
		case "--accept":
			if i+1 < len(args) {
				accepted = args[i+1]
				i++
			}
		default:
			rest = append(rest, args[i])
		}
	}

	diff, cs, err := computeDiff(rest)
	if err != nil {
		return err
	}
	// --accept carries the project's register of differences that have been
	// looked at and deliberately left: the schema generator is framework code
	// and must not ship any project's exceptions, but a CI gate still needs to
	// pass once they are accounted for. Keeping the list on the command line
	// (or in the pipeline definition) makes it reviewable in the same change
	// that adds it.
	if accepted != "" {
		diff = filterDiffAccepted(diff, accepted)
	}
	if !gf.Quiet {
		fmt.Printf("entities inspected: %d\n", len(cs.Entities))
		fmt.Print(diff.Summary())
	}

	if diff.Empty() {
		return nil
	}
	if allowAdditive && len(diff.Filter(dbschema.SeverityWarning)) == 0 && !diff.HasDestructive() {
		if !gf.Quiet {
			fmt.Println("only additive differences; --allow-additive accepts them")
		}
		return nil
	}
	return fmt.Errorf("schema check failed: %d difference(s) between entity metadata and the database",
		len(diff.Changes))
}

// runMigrateGenerate writes a reviewable migration derived from the difference.
func runMigrateGenerate(gf globalFlags, args []string) error {
	var dir, name, tables string
	var rest []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dir":
			if i+1 < len(args) {
				dir = args[i+1]
				i++
			}
		case "--name":
			if i+1 < len(args) {
				name = args[i+1]
				i++
			}
		case "--tables":
			if i+1 < len(args) {
				tables = args[i+1]
				i++
			}
		default:
			rest = append(rest, args[i])
		}
	}
	if dir == "" {
		return fmt.Errorf("migrate generate: --dir <module migrations directory> is required " +
			"(migrations belong to the module that owns the entity, e.g. platform/iam/migrations)")
	}
	if name == "" {
		return fmt.Errorf("migrate generate: --name <snake_case_description> is required — " +
			"it becomes the migration's permanent identity")
	}
	if !migrationNameRe.MatchString(name) {
		return fmt.Errorf("migrate generate: --name %q must be lowercase snake_case "+
			"(migration/migration.go's filename contract)", name)
	}

	diff, _, err := computeDiff(rest)
	if err != nil {
		return err
	}

	// A migration belongs to the module that owns the entity: migration
	// versions are Priority*1000+step (migration/migration.go), so a change to
	// an iam table filed under the expense module's directory would be ordered
	// by expense's priority and could run after the iam migrations it depends
	// on. --tables is how the operator states which tables this file covers.
	if tables != "" {
		diff = filterDiffTables(diff, tables)
	}

	plan := dbschema.BuildMigration(diff, name)
	if plan.Empty() {
		fmt.Println("no difference between entity metadata and the database: nothing to generate")
		return nil
	}

	steps, err := existingLocalSteps(dir)
	if err != nil {
		return err
	}
	step := dbschema.NextLocalStep(steps)
	upPath := filepath.Join(dir, fmt.Sprintf("%03d_%s.up.sql", step, name))
	downPath := filepath.Join(dir, fmt.Sprintf("%03d_%s.down.sql", step, name))

	fmt.Printf("entities inspected, %d difference(s): %d additive, %d needing review, %d destructive\n",
		len(diff.Changes), len(plan.Applied), len(plan.Review), len(plan.Refused))

	if gf.DryRun {
		fmt.Printf("\nwould write %s\nwould write %s\n\n", upPath, downPath)
		fmt.Println(plan.Up)
		return nil
	}

	if err := os.WriteFile(upPath, []byte(plan.Up), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(downPath, []byte(plan.Down), 0o644); err != nil {
		return err
	}
	fmt.Printf("  wrote %s\n  wrote %s\n", upPath, downPath)
	if len(plan.Review) > 0 {
		fmt.Printf("\n%d change(s) are commented out pending review — see the file.\n", len(plan.Review))
	}
	if len(plan.Refused) > 0 {
		fmt.Printf("%d destructive change(s) were NOT generated; each is listed as a comment.\n",
			len(plan.Refused))
	}
	return nil
}

var migrationNameRe = regexp.MustCompile(`^[a-z0-9_]+$`)

// ── helpers ──────────────────────────────────────────────────────────────────

// computeDiff compiles the registry, connects to the database and compares.
func computeDiff(args []string) (*dbschema.Diff, *compiler.CompiledSchema, error) {
	dbURL := os.Getenv("DATABASE_URL")
	schemaName := "public"
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--db":
			if i+1 < len(args) {
				dbURL = args[i+1]
				i++
			}
		case "--schema":
			if i+1 < len(args) {
				schemaName = args[i+1]
				i++
			}
		}
	}
	if dbURL == "" {
		return nil, nil, fmt.Errorf("--db or DATABASE_URL is required")
	}

	cs, err := compileRegisteredSchema()
	if err != nil {
		return nil, nil, err
	}
	desired, err := dbschema.Build(cs, dbschema.Options{})
	if err != nil {
		return nil, nil, fmt.Errorf("build desired schema: %w", err)
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return nil, nil, fmt.Errorf("connect: %w", err)
	}
	defer pool.Close()

	current, err := dbschema.Introspect(ctx, contribpgx.NewSchemaQuerier(pool), schemaName)
	if err != nil {
		return nil, nil, fmt.Errorf("introspect: %w", err)
	}

	ignore := make(map[string]bool, len(infrastructureTables))
	for _, n := range infrastructureTables {
		ignore[n] = true
	}
	// Entities whose table is hand-maintained have an entity but no generated
	// table; without this they would be reported as orphans.
	for _, n := range dbschema.ExternalTables(cs) {
		ignore[n] = true
	}
	// Audit-log partitions are created per month; they cannot be listed.
	for _, t := range current.Tables {
		if strings.HasPrefix(t.Name, "platform_audit_log_") {
			ignore[t.Name] = true
		}
	}

	return dbschema.Compare(desired, current, dbschema.DiffOptions{IgnoreTables: ignore}), cs, nil
}

// existingLocalSteps reads the 3-digit step numbers already present in a
// module migration directory.
func existingLocalSteps(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("migrate generate: directory %s does not exist", dir)
		}
		return nil, err
	}
	var steps []int
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".up.sql") {
			continue
		}
		idx := strings.IndexByte(e.Name(), '_')
		if idx < 1 {
			continue
		}
		n, convErr := strconv.Atoi(e.Name()[:idx])
		if convErr != nil || n < 1 || n > 999 {
			continue
		}
		steps = append(steps, n)
	}
	sort.Ints(steps)
	return steps, nil
}

func printDiffJSON(d *dbschema.Diff) error {
	type item struct {
		Kind     string `json:"kind"`
		Severity string `json:"severity"`
		Table    string `json:"table"`
		Object   string `json:"object,omitempty"`
		Detail   string `json:"detail"`
	}
	out := struct {
		Differences int    `json:"differences"`
		Destructive bool   `json:"destructive"`
		Changes     []item `json:"changes"`
	}{Differences: len(d.Changes), Destructive: d.HasDestructive()}
	for _, c := range d.Changes {
		out.Changes = append(out.Changes, item{
			Kind: string(c.Kind), Severity: string(c.Severity),
			Table: c.Table, Object: c.Object, Detail: c.Detail,
		})
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// filterDiffTables narrows a diff to a comma-separated set of table names.
func filterDiffTables(d *dbschema.Diff, csv string) *dbschema.Diff {
	want := map[string]bool{}
	for _, t := range strings.Split(csv, ",") {
		if t = strings.TrimSpace(t); t != "" {
			want[t] = true
		}
	}
	out := &dbschema.Diff{}
	for _, c := range d.Changes {
		if want[c.Table] {
			out.Changes = append(out.Changes, c)
		}
	}
	return out
}

// filterDiffAccepted drops changes whose "<table>.<object>" or "<table>" key
// appears in a comma-separated accept list.
func filterDiffAccepted(d *dbschema.Diff, csv string) *dbschema.Diff {
	accept := map[string]bool{}
	for _, k := range strings.Split(csv, ",") {
		if k = strings.TrimSpace(k); k != "" {
			accept[k] = true
		}
	}
	out := &dbschema.Diff{}
	for _, c := range d.Changes {
		if accept[c.Table+"."+c.Object] || accept[c.Table] {
			continue
		}
		out.Changes = append(out.Changes, c)
	}
	return out
}

package backfill

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// backfillSources lists the module migrations this backfill re-applies, in the
// order they must execute. The order is dependency order, which here is also
// priority order: settings (21), flags (22), metadata (23), registry (24),
// organization (26), with each module's own steps in ascending step order so a
// 002 trigger step always follows the 001 that creates its table.
var backfillSources = []string{
	"platform/settings/migrations/001_platform_setting.up.sql",
	"platform/flags/migrations/001_platform_feature_flag.up.sql",
	"platform/flags/migrations/002_add_updated_at_trigger.up.sql",
	"platform/metadata/migrations/001_platform_custom_field.up.sql",
	"platform/metadata/migrations/002_add_updated_at_trigger.up.sql",
	"platform/registry/migrations/001_platform_module.up.sql",
	"platform/registry/migrations/002_add_updated_at_trigger.up.sql",
	"platform/organization/migrations/001_platform_organization.up.sql",
	"platform/organization/migrations/002_add_updated_at_triggers_and_name_index.up.sql",
}

const backfillUpFile = "001_backfill_platform_schemas.up.sql"

func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("repoRoot: runtime.Caller failed")
	}
	// <root>/migration/backfill/backfill_test.go
	return filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
}

// TestBackfill_IsVerbatimConcatenationOfSources is the drift guard that makes
// copying the five modules' SQL into one backfill file safe to maintain.
//
// The backfill necessarily duplicates DDL that already lives in each module's
// own migration. Duplicated DDL rots: someone fixes a column, a policy or an
// index in the module and the copy keeps shipping the old shape, so a repaired
// database silently ends up with a different schema from a fresh one. This
// test removes that failure mode by recomputing the concatenation from the
// current source files and requiring the committed backfill to match byte for
// byte — so the copy cannot diverge without a test failure that names the
// offending file.
func TestBackfill_IsVerbatimConcatenationOfSources(t *testing.T) {
	root := repoRoot(t)

	got, err := sqlFS.ReadFile(backfillUpFile)
	if err != nil {
		t.Fatalf("read embedded %s: %v", backfillUpFile, err)
	}

	// Everything up to the first source banner is the hand-written header.
	const banner = "\n\n-- ===== source: "
	idx := strings.Index(string(got), banner)
	if idx < 0 {
		t.Fatalf("%s contains no %q banner — it is not in the generated shape this test can verify",
			backfillUpFile, strings.TrimSpace(banner))
	}
	header := string(got)[:idx]

	var want strings.Builder
	want.WriteString(header)
	for _, rel := range backfillSources {
		body, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read source %s: %v", rel, err)
		}
		want.WriteString("\n\n-- ===== source: " + rel + " =====\n\n")
		want.Write(body)
	}

	if string(got) == want.String() {
		return
	}

	// Pinpoint which source drifted rather than dumping 28KB of diff.
	for _, rel := range backfillSources {
		body, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		if !strings.Contains(string(got), string(body)) {
			t.Errorf("%s no longer contains the current contents of %s verbatim.\n"+
				"The module migration was edited without regenerating the backfill, so a "+
				"repaired database would get a different schema from a fresh one. "+
				"Regenerate the backfill from the current sources.", backfillUpFile, rel)
		}
	}
	t.Errorf("%s is not the verbatim concatenation of its %d sources "+
		"(got %d bytes, recomputed %d bytes)",
		backfillUpFile, len(backfillSources), len(got), want.Len())
}

// TestBackfill_EveryStatementIsIdempotent audits the backfill's SQL for any
// statement that would fail or change state on a second run.
//
// This is the property the whole design rests on: the backfill runs on every
// `migrate up`, including on fresh installs where all of this SQL has already
// executed moments earlier at versions 21001-26002. A single unguarded
// CREATE POLICY or ALTER TABLE ADD COLUMN would turn every fresh install into
// a hard migration failure, so the guarantee is asserted rather than reasoned
// about in a comment.
func TestBackfill_EveryStatementIsIdempotent(t *testing.T) {
	raw, err := sqlFS.ReadFile(backfillUpFile)
	if err != nil {
		t.Fatalf("read embedded %s: %v", backfillUpFile, err)
	}

	// Strip comments so banners and prose cannot satisfy or trip the checks.
	var stmts []string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		stmts = append(stmts, trimmed)
	}
	body := strings.Join(stmts, "\n")

	// Go's regexp is RE2 and has no negative lookahead, so match the CREATE
	// forms that require the guard and then check each one for it.
	createRe := regexp.MustCompile(`(?mi)^CREATE\s+(?:UNIQUE\s+)?(?:TABLE|INDEX|EXTENSION)\b.*$`)
	for _, stmt := range createRe.FindAllString(body, -1) {
		if !strings.Contains(strings.ToUpper(stmt), "IF NOT EXISTS") {
			t.Errorf("backfill contains a CREATE without IF NOT EXISTS, so re-running would fail: %q", stmt)
		}
	}

	// Policies and triggers have no IF NOT EXISTS form, so each must be
	// preceded by a DROP ... IF EXISTS for the same object.
	for _, kind := range []string{"POLICY", "TRIGGER"} {
		creates := regexp.MustCompile(`(?mi)^CREATE `+kind+` `).FindAllStringIndex(body, -1)
		drops := len(regexp.MustCompile(`(?mi)^DROP `+kind+` IF EXISTS `).FindAllString(body, -1))
		if len(creates) != drops {
			t.Errorf("backfill has %d CREATE %s but %d DROP %s IF EXISTS — "+
				"each CREATE %s must be preceded by its DROP to be re-runnable",
				len(creates), kind, drops, kind, kind)
		}
	}

	// ALTER TABLE is only permitted for the RLS toggles, which are no-ops when
	// already set. ADD COLUMN / ADD CONSTRAINT / DROP anything is not.
	for _, line := range stmts {
		upper := strings.ToUpper(line)
		if !strings.HasPrefix(upper, "ALTER TABLE") {
			continue
		}
		if strings.Contains(upper, "ROW LEVEL SECURITY") {
			continue
		}
		t.Errorf("backfill contains a non-idempotent ALTER TABLE: %q", line)
	}

	// No data manipulation: the backfill repairs schema only.
	for _, line := range stmts {
		switch strings.ToUpper(strings.Fields(line)[0]) {
		case "INSERT", "UPDATE", "DELETE", "TRUNCATE":
			t.Errorf("backfill contains a data-manipulation statement: %q", line)
		}
	}
}

// TestBackfill_PriorityIsHighestRegistered pins the one ordering property the
// repair depends on. The backfill can only fix a database whose watermark is
// below its own version; a source registered at a higher priority would be
// applied first and so could never be repaired by it.
func TestBackfill_PriorityIsHighestRegistered(t *testing.T) {
	// Imported for their init() side effects via this package's own imports,
	// plus the rest of the registry through the test binary.
	for _, s := range allRegisteredForTest() {
		if s.Module == "backfill" {
			continue
		}
		if s.Priority >= Priority {
			t.Errorf("module %q has priority %d, at or above the backfill's %d — "+
				"it would be applied before the backfill and could not be repaired by it. "+
				"Either lower that module's priority or raise the backfill's.",
				s.Module, s.Priority, Priority)
		}
	}
}

package generator_test

// The generator is now a file-layout adapter over awo/dbschema, so these tests
// cover exactly that: which files are produced, in what order, and that the
// package no longer carries a second copy of the metadata→PostgreSQL mapping.
//
// What each field type means in SQL, how constraints and indexes are derived,
// and whether generation is deterministic are tested where that mapping lives,
// in dbschema/build_test.go. Asserting them again here by string-matching the
// rendered output is what let the previous version of this package drift: it
// had forty passing tests over DDL that could not be used — it omitted the
// custom_fields column every read of every system entity selects, and emitted
// a global UNIQUE where the real schema has a tenant-scoped one.

import (
	"strings"
	"testing"

	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/generator"
	"awo.so/awo/registry"
)

func compileDefs(t *testing.T, defs ...def.EntityDefinition) *compiler.CompiledSchema {
	t.Helper()
	reg, err := registry.BuildFrom(defs)
	if err != nil {
		t.Fatalf("registry.BuildFrom: %v", err)
	}
	cs, err := compiler.Compile(reg)
	if err != nil {
		t.Fatalf("compiler.Compile: %v", err)
	}
	return cs
}

func thing(name string, fields ...def.FieldDef) *def.SystemDefinition {
	return &def.SystemDefinition{
		Name: name, Module: "business",
		Label: name, LabelPlural: name + "s",
		Fields: fields,
	}
}

func generate(t *testing.T, defs ...def.EntityDefinition) *generator.Plan {
	t.Helper()
	plan, err := generator.Generate(compileDefs(t, defs...), generator.Options{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return plan
}

func TestGenerate_FirstFileIsPrerequisitesAndCreatesNothing(t *testing.T) {
	plan := generate(t, thing("alpha", def.FieldDef{Name: "code", Type: def.FieldTypeData}))
	if len(plan.Files) < 2 {
		t.Fatalf("expected a prerequisites file plus one per entity, got %d", len(plan.Files))
	}

	first := plan.Files[0]
	if !strings.Contains(first.Name, "awo_prerequisites") {
		t.Errorf("the first file must be the prerequisites note, got %q", first.Name)
	}

	// The whole point: it documents the dependency instead of satisfying it a
	// second time. A duplicate definition of set_tenant_context() or the
	// updated_at trigger function is a second source of truth, and the two
	// drift — which is exactly what happened before.
	for _, forbidden := range []string{
		"CREATE FUNCTION", "CREATE OR REPLACE FUNCTION", "CREATE TABLE", "CREATE EXTENSION",
	} {
		if strings.Contains(first.SQL, forbidden) {
			t.Errorf("the prerequisites file must create nothing, found %q", forbidden)
		}
	}
	// It must still name what has to be applied first, or it is useless.
	for _, want := range []string{"set_tenant_context", "set_updated_at", "pg_trgm", "platform_tenant"} {
		if !strings.Contains(first.SQL, want) {
			t.Errorf("the prerequisites file must name %q as a dependency", want)
		}
	}
}

func TestGenerate_OneFilePerSystemEntity(t *testing.T) {
	plan := generate(t,
		thing("alpha", def.FieldDef{Name: "code", Type: def.FieldTypeData}),
		thing("beta", def.FieldDef{Name: "code", Type: def.FieldTypeData}),
	)
	if len(plan.Files) != 3 {
		t.Fatalf("expected prerequisites + 2 entity files, got %d", len(plan.Files))
	}
	var names []string
	for _, f := range plan.Files {
		names = append(names, f.Name)
	}
	joined := strings.Join(names, " ")
	for _, want := range []string{"business_alpha", "business_beta"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected a file for %s, got %v", want, names)
		}
	}
}

func TestGenerate_SequenceNumbering(t *testing.T) {
	plan, err := generator.Generate(
		compileDefs(t, thing("alpha", def.FieldDef{Name: "code", Type: def.FieldTypeData})),
		generator.Options{StartSeq: 42},
	)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !strings.HasPrefix(plan.Files[0].Name, "000042_") {
		t.Errorf("StartSeq must set the first sequence number, got %q", plan.Files[0].Name)
	}
	if !strings.HasPrefix(plan.Files[1].Name, "000043_") {
		t.Errorf("sequence numbers must increment, got %q", plan.Files[1].Name)
	}
}

// A referenced table has to be created before the table whose foreign key
// points at it, or the files cannot be applied in the order they are numbered.
func TestGenerate_DependencyOrder(t *testing.T) {
	target := thing("owner", def.FieldDef{Name: "name", Type: def.FieldTypeData})
	child := thing("item", def.FieldDef{
		Name: "owner_ref", Type: def.FieldTypeLink, LinkTarget: "business_owner",
	})

	plan := generate(t, child, target)
	ownerAt, itemAt := -1, -1
	for i, f := range plan.Files {
		switch {
		case strings.HasSuffix(f.Name, "business_owner"):
			ownerAt = i
		case strings.HasSuffix(f.Name, "business_item"):
			itemAt = i
		}
	}
	if ownerAt < 0 || itemAt < 0 {
		t.Fatalf("both entities must be generated, got owner=%d item=%d", ownerAt, itemAt)
	}
	if ownerAt > itemAt {
		t.Error("business_owner is referenced by business_item and must come first")
	}
}

func TestGenerate_SkipsEntitiesWithNoGeneratedTable(t *testing.T) {
	system := thing("alpha", def.FieldDef{Name: "code", Type: def.FieldTypeData})
	external := &def.SystemDefinition{
		Name: "handmade", Module: "business", ExternalSchema: true,
		Fields: []def.FieldDef{{Name: "code", Type: def.FieldTypeData}},
	}
	custom := &def.CustomDefinition{
		Name: "flexible", Module: "business",
		Fields: []def.FieldDef{{Name: "code", Type: def.FieldTypeData}},
	}

	plan := generate(t, system, external, custom)
	joined := ""
	for _, f := range plan.Files {
		joined += f.Name + " "
	}
	if !strings.Contains(joined, "business_alpha") {
		t.Error("an ordinary system entity must be generated")
	}
	if strings.Contains(joined, "business_handmade") {
		t.Error("an ExternalSchema entity's table is hand-maintained and must not be generated")
	}
	if strings.Contains(joined, "business_flexible") {
		t.Error("a custom entity shares custom_entity_records and must not be generated")
	}
}

// The column contract contrib/pgx reads, visible in the emitted SQL. This is
// the one output assertion worth keeping here, because its absence is what made
// the previous generator's output unusable rather than merely different.
func TestGenerate_EmittedTableCarriesTheFrameworkColumnContract(t *testing.T) {
	plan := generate(t, thing("alpha", def.FieldDef{Name: "code", Type: def.FieldTypeData}))
	var sql string
	for _, f := range plan.Files {
		if strings.HasSuffix(f.Name, "business_alpha") {
			sql = f.SQL
		}
	}
	if sql == "" {
		t.Fatal("no file generated for business_alpha")
	}
	for _, want := range []string{
		`"id" uuid NOT NULL DEFAULT gen_random_uuid()`,
		`"tenant_id" uuid NOT NULL`,
		`"created_at" timestamptz NOT NULL DEFAULT now()`,
		`"updated_at" timestamptz NOT NULL DEFAULT now()`,
		`"custom_fields" jsonb NOT NULL`,
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("generated DDL is missing the framework column %q:\n%s", want, sql)
		}
	}
	// And no audit trigger: ADR-019 replaced the trigger path with the Go
	// TransactionalWriter, but the old generator kept attaching one to a stub
	// function whose body was a TODO.
	if strings.Contains(sql, "awo_audit_log") {
		t.Error("the audit-trigger stub was removed by ADR-019 and must not be emitted")
	}
}

func TestGenerate_UnsupportedMetadataStopsGeneration(t *testing.T) {
	d := thing("alpha", def.FieldDef{Name: "code", Type: def.FieldTypeData})
	d.Scope = def.ScopeOrganization // no schema mapping exists for this scope
	_, err := generator.Generate(compileDefs(t, d), generator.Options{})
	if err == nil {
		t.Fatal("metadata the generator cannot express must stop generation, not be silently omitted")
	}
	if !strings.Contains(err.Error(), "organization") {
		t.Errorf("the error must name what it could not express, got %v", err)
	}
}

// testutil/db and the organisation security tests install these verbatim so
// they exercise the production functions rather than a hand-maintained copy.
func TestInfrastructureSQLHelpersAreStillExported(t *testing.T) {
	for name, sql := range map[string]string{
		"TenantContextSQL": generator.TenantContextSQL(),
		"OrgContextSQL":    generator.OrgContextSQL(),
		"OrgPathSQL":       generator.OrgPathSQL(),
	} {
		if strings.TrimSpace(sql) == "" {
			t.Errorf("%s must still return the production SQL test fixtures install", name)
		}
	}
	if !strings.Contains(generator.TenantContextSQL(), "set_tenant_context") {
		t.Error("TenantContextSQL must define the real tenant-context function")
	}
}

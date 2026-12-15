package dbschema

import (
	"strings"
	"testing"

	"awo.so/awo/compiler"
	"awo.so/awo/def"
	"awo.so/awo/registry"
)

// compile builds a real CompiledSchema from definitions, so these tests
// exercise the same path production does rather than a hand-built EntitySchema
// that could drift from what the compiler actually produces.
func compile(t *testing.T, defs ...def.EntityDefinition) *compiler.CompiledSchema {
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

// tableFor compiles one definition and returns its generated table.
func tableFor(t *testing.T, d *def.SystemDefinition, extra ...def.EntityDefinition) *Table {
	t.Helper()
	defs := append([]def.EntityDefinition{d}, extra...)
	cs := compile(t, defs...)
	es := cs.ByName[d.Module+"_"+d.Name]
	if es == nil {
		t.Fatalf("entity %s_%s did not compile", d.Module, d.Name)
	}
	tbl, err := BuildTable(es, Options{})
	if err != nil {
		t.Fatalf("BuildTable: %v", err)
	}
	return tbl
}

// entity is a minimal tenant-scoped definition with the given fields.
func entity(fields ...def.FieldDef) *def.SystemDefinition {
	return &def.SystemDefinition{
		Name: "thing", Module: "business",
		Label: "Thing", LabelPlural: "Things",
		Fields: fields,
	}
}

func column(t *testing.T, tbl *Table, name string) Column {
	t.Helper()
	c, ok := tbl.Column(name)
	if !ok {
		var have []string
		for _, x := range tbl.Columns {
			have = append(have, x.Name)
		}
		t.Fatalf("column %q missing; table has %v", name, have)
	}
	return c
}

// ── the framework column contract ────────────────────────────────────────────

// The framework columns are not a convention this package chose: they are the
// contract contrib/pgx.Repository.systemColumnsAndScanner builds its SELECT
// list from. A table missing any of them fails every read of the entity, which
// is exactly what the previous generator produced by omitting custom_fields.
func TestBuildTable_FrameworkColumnContract(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{Name: "title", Type: def.FieldTypeData}))

	id := column(t, tbl, ColID)
	if id.Type != "uuid" || !id.NotNull || id.Default != "gen_random_uuid()" {
		t.Errorf("id must be a non-null uuid defaulting to gen_random_uuid(), got %+v", id)
	}
	if got := tbl.PrimaryKey; len(got) != 1 || got[0] != ColID {
		t.Errorf("primary key must be (id), got %v", got)
	}

	tid := column(t, tbl, ColTenantID)
	if tid.Type != "uuid" || !tid.NotNull {
		t.Errorf("tenant_id must be a non-null uuid, got %+v", tid)
	}

	for _, name := range []string{ColCreatedAt, ColUpdatedAt} {
		c := column(t, tbl, name)
		if c.Type != "timestamptz" || !c.NotNull || c.Default != "now()" {
			t.Errorf("%s must be a non-null timestamptz defaulting to now(), got %+v", name, c)
		}
	}

	cf := column(t, tbl, ColCustomFields)
	if cf.Type != "jsonb" || !cf.NotNull {
		t.Errorf("custom_fields must be a non-null jsonb, got %+v", cf)
	}
}

func TestBuildTable_OmitsConditionalFrameworkColumnsWhenDeclared(t *testing.T) {
	d := entity(def.FieldDef{Name: "title", Type: def.FieldTypeData})
	d.NoUpdatedAt = true
	d.NoCustomFields = true
	tbl := tableFor(t, d)

	if _, ok := tbl.Column(ColUpdatedAt); ok {
		t.Error("NoUpdatedAt must omit the updated_at column")
	}
	if _, ok := tbl.Column(ColCustomFields); ok {
		t.Error("NoCustomFields must omit the custom_fields column")
	}
	// ...and with no updated_at there is nothing for the trigger to maintain.
	if len(tbl.Triggers) != 0 {
		t.Errorf("no updated_at column means no updated_at trigger, got %+v", tbl.Triggers)
	}
}

func TestBuildTable_ScopeSystemHasNoTenantColumnOrRLS(t *testing.T) {
	d := entity(def.FieldDef{Name: "title", Type: def.FieldTypeData})
	d.Scope = def.ScopeSystem
	tbl := tableFor(t, d)

	if _, ok := tbl.Column(ColTenantID); ok {
		t.Error("a system-scoped entity must have no tenant_id column")
	}
	if tbl.RLS != nil {
		t.Error("a system-scoped entity must have no row-level security")
	}
	for _, fk := range tbl.ForeignKeys {
		if fk.RefTable == TenantTable {
			t.Error("a system-scoped entity must not reference platform_tenant")
		}
	}
}

// ── field types ──────────────────────────────────────────────────────────────

func TestBuildTable_FieldTypeMapping(t *testing.T) {
	cases := []struct {
		name  string
		field def.FieldDef
		want  string
	}{
		{"data default width", def.FieldDef{Name: "f", Type: def.FieldTypeData}, "varchar(255)"},
		{"data explicit width", def.FieldDef{Name: "f", Type: def.FieldTypeData, MaxLen: 40}, "varchar(40)"},
		{"small text", def.FieldDef{Name: "f", Type: def.FieldTypeSmallText}, "varchar(1024)"},
		{"long text", def.FieldDef{Name: "f", Type: def.FieldTypeLongText}, "text"},
		{"int", def.FieldDef{Name: "f", Type: def.FieldTypeInt}, "bigint"},
		{"float", def.FieldDef{Name: "f", Type: def.FieldTypeFloat}, "double precision"},
		{"currency", def.FieldDef{Name: "f", Type: def.FieldTypeCurrency}, "numeric(20,4)"},
		{"bool", def.FieldDef{Name: "f", Type: def.FieldTypeBool}, "boolean"},
		{"date", def.FieldDef{Name: "f", Type: def.FieldTypeDate}, "date"},
		{"datetime", def.FieldDef{Name: "f", Type: def.FieldTypeDateTime}, "timestamptz"},
		{"time", def.FieldDef{Name: "f", Type: def.FieldTypeTime}, "time"},
		{"select", def.FieldDef{Name: "f", Type: def.FieldTypeSelect, Options: []string{"a"}}, "varchar(100)"},
		{"select explicit width", def.FieldDef{Name: "f", Type: def.FieldTypeSelect, Options: []string{"a"}, MaxLen: 20}, "varchar(20)"},
		{"multi select", def.FieldDef{Name: "f", Type: def.FieldTypeMultiSelect, Options: []string{"a"}}, "text[]"},
		{"naming series", def.FieldDef{Name: "f", Type: def.FieldTypeNamingSeries, Series: "X-{SEQ:5}"}, "varchar(100)"},
		{"json", def.FieldDef{Name: "f", Type: def.FieldTypeJSON}, "jsonb"},
		{"link list", def.FieldDef{Name: "f", Type: def.FieldTypeLinkList, LinkTarget: "business_thing"}, "uuid[]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tbl := tableFor(t, entity(tc.field))
			if got := column(t, tbl, "f").Type; got != tc.want {
				t.Errorf("expected %s, got %s", tc.want, got)
			}
		})
	}
}

func TestBuildTable_LinkFieldIsAUUIDForeignKeyWithAnIndex(t *testing.T) {
	target := &def.SystemDefinition{Name: "owner", Module: "business", Fields: []def.FieldDef{
		{Name: "name", Type: def.FieldTypeData},
	}}
	tbl := tableFor(t, entity(def.FieldDef{
		Name: "owner_ref", Type: def.FieldTypeLink, LinkTarget: "business_owner",
	}), target)

	if got := column(t, tbl, "owner_ref").Type; got != "uuid" {
		t.Errorf("a Link column must be a uuid, got %s", got)
	}
	var fk *ForeignKey
	for i := range tbl.ForeignKeys {
		if tbl.ForeignKeys[i].Columns[0] == "owner_ref" {
			fk = &tbl.ForeignKeys[i]
		}
	}
	if fk == nil {
		t.Fatal("a Link field must produce a foreign key")
	}
	if fk.RefTable != "business_owner" {
		t.Errorf("expected a reference to business_owner, got %s", fk.RefTable)
	}
	// PostgreSQL's own default naming, so a hand-written inline REFERENCES
	// and this generator produce the same constraint name.
	if fk.Name != "business_thing_owner_ref_fkey" {
		t.Errorf("expected PostgreSQL's default FK name, got %q", fk.Name)
	}
	// An unindexed FK makes every delete of a referenced row scan this table.
	if !hasIndexOn(tbl, "owner_ref") {
		t.Error("a Link field must be indexed")
	}
}

func TestBuildTable_UnknownFieldTypeIsAnError(t *testing.T) {
	// Compiled through a hand-built schema: registry.BuildFrom rejects an
	// unknown type before it reaches here, which is the first line of defence.
	// This pins the second: the generator must stop, not guess.
	es := &compiler.EntitySchema{
		QualifiedName: "business_thing", IsSystem: true, Scope: def.ScopeTenant,
		Fields:       []def.FieldDef{{Name: "f", Type: def.FieldType("teleporter")}},
		FieldsByName: map[string]def.FieldDef{},
		LinkTargets:  map[string]*compiler.EntitySchema{},
	}
	_, err := BuildTable(es, Options{})
	if err == nil {
		t.Fatal("an unmappable field type must stop generation, not be silently omitted")
	}
	if !strings.Contains(err.Error(), "teleporter") {
		t.Errorf("the error must name the offending type, got %v", err)
	}
}

// ── constraints ──────────────────────────────────────────────────────────────

// The single most consequential mapping decision in this package: on a
// tenant-scoped entity, Unique means (tenant_id, field). A global unique would
// both break multi-tenancy (iam_user's own migration says the same email may
// register in several tenants) and leak across the boundary — a constraint
// violation tells tenant A that some other tenant holds the value.
func TestBuildTable_UniqueIsTenantScoped(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{Name: "code", Type: def.FieldTypeData, Unique: true}))
	if len(tbl.Uniques) != 1 {
		t.Fatalf("expected one unique constraint, got %+v", tbl.Uniques)
	}
	u := tbl.Uniques[0]
	if len(u.Columns) != 2 || u.Columns[0] != ColTenantID || u.Columns[1] != "code" {
		t.Errorf("expected UNIQUE (tenant_id, code), got %v", u.Columns)
	}
}

func TestBuildTable_UniqueIsGlobalOnASystemScopedEntity(t *testing.T) {
	d := entity(def.FieldDef{Name: "slug", Type: def.FieldTypeData, Unique: true})
	d.Scope = def.ScopeSystem
	tbl := tableFor(t, d)
	if len(tbl.Uniques) != 1 || len(tbl.Uniques[0].Columns) != 1 || tbl.Uniques[0].Columns[0] != "slug" {
		t.Errorf("a system-scoped entity has no tenant_id to scope by; expected UNIQUE (slug), got %+v",
			tbl.Uniques)
	}
}

func TestBuildTable_UniqueNameOverride(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{
		Name: "code", Type: def.FieldTypeData, Unique: true, UniqueName: "uq_legacy_name",
	}))
	if tbl.Uniques[0].Name != "uq_legacy_name" {
		t.Errorf("UniqueName must be honoured so a deployed constraint is not renamed, got %q",
			tbl.Uniques[0].Name)
	}
}

func TestBuildTable_SelectOptionsBecomeACheckConstraint(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{
		Name: "status", Type: def.FieldTypeSelect, Options: []string{"draft", "sent"},
	}))
	if len(tbl.Checks) != 1 {
		t.Fatalf("expected one check constraint, got %+v", tbl.Checks)
	}
	c := tbl.Checks[0]
	if c.Name != "business_thing_status_check" {
		t.Errorf("expected PostgreSQL's default check name, got %q", c.Name)
	}
	for _, opt := range []string{"'draft'", "'sent'"} {
		if !strings.Contains(c.Expr, opt) {
			t.Errorf("check must list option %s, got %s", opt, c.Expr)
		}
	}
}

func TestBuildTable_NumericBoundsBecomeACheckConstraint(t *testing.T) {
	lo, hi := 0.0, 100.0
	tbl := tableFor(t, entity(def.FieldDef{
		Name: "pct", Type: def.FieldTypeInt, Min: &lo, Max: &hi,
	}))
	if len(tbl.Checks) != 1 {
		t.Fatalf("expected one check constraint, got %+v", tbl.Checks)
	}
	expr := tbl.Checks[0].Expr
	// Whole numbers render without a ".0", so the generated constraint reads
	// the same as the hand-written one it has to match.
	if !strings.Contains(expr, ">= 0") || !strings.Contains(expr, "<= 100") {
		t.Errorf("expected integral bounds, got %s", expr)
	}
}

func TestBuildTable_CheckNameOverride(t *testing.T) {
	lo := 0.0
	tbl := tableFor(t, entity(def.FieldDef{
		Name: "depth", Type: def.FieldTypeInt, Min: &lo, CheckName: "legacy_depth_nonneg",
	}))
	if tbl.Checks[0].Name != "legacy_depth_nonneg" {
		t.Errorf("CheckName must be honoured, got %q", tbl.Checks[0].Name)
	}
}

func TestBuildTable_TableLevelChecks(t *testing.T) {
	d := entity(
		def.FieldDef{Name: "a", Type: def.FieldTypeData},
		def.FieldDef{Name: "b", Type: def.FieldTypeData},
	)
	d.Checks = []def.CheckDef{{Name: "ck_one_of", Expr: "a IS NOT NULL OR b IS NOT NULL"}}
	tbl := tableFor(t, d)

	var found bool
	for _, c := range tbl.Checks {
		if c.Name == "ck_one_of" && c.Expr == "a IS NOT NULL OR b IS NOT NULL" {
			found = true
		}
	}
	if !found {
		t.Errorf("a cross-column invariant must reach the table, got %+v", tbl.Checks)
	}
}

func TestBuildTable_RequiredBecomesNotNull(t *testing.T) {
	tbl := tableFor(t, entity(
		def.FieldDef{Name: "needed", Type: def.FieldTypeData, Required: true},
		def.FieldDef{Name: "optional", Type: def.FieldTypeData},
	))
	if !column(t, tbl, "needed").NotNull {
		t.Error("a Required field must be NOT NULL")
	}
	if column(t, tbl, "optional").NotNull {
		t.Error("an optional field must be nullable")
	}
}

func TestBuildTable_DefaultSQLBecomesAColumnDefault(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{
		Name: "status", Type: def.FieldTypeSelect, Options: []string{"draft"},
		DefaultSQL: "'draft'",
	}))
	if got := column(t, tbl, "status").Default; got != "'draft'" {
		t.Errorf("expected the declared database default, got %q", got)
	}
}

// A Go Default is a closure the generator cannot serialise, so it must NOT
// become a database default. Treating it as one would put a value in the DDL
// that the function might not even return.
func TestBuildTable_GoDefaultDoesNotBecomeADatabaseDefault(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{
		Name: "status", Type: def.FieldTypeSelect, Options: []string{"draft"},
		Default: func() any { return "draft" },
	}))
	if got := column(t, tbl, "status").Default; got != "" {
		t.Errorf("a Go Default must not produce a database default, got %q", got)
	}
}

// ── indexes ──────────────────────────────────────────────────────────────────

func hasIndexOn(tbl *Table, col string) bool {
	for _, idx := range tbl.Indexes {
		for _, c := range idx.Columns {
			if indexKeyColumn(c) == col {
				return true
			}
		}
	}
	return false
}

func indexNamed(tbl *Table, name string) *Index {
	for i := range tbl.Indexes {
		if tbl.Indexes[i].Name == name {
			return &tbl.Indexes[i]
		}
	}
	return nil
}

func TestBuildTable_SearchableTextGetsATrigramIndex(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{
		Name: "title", Type: def.FieldTypeData, Searchable: true,
	}))
	idx := indexNamed(tbl, "idx_business_thing_title_trgm")
	if idx == nil {
		t.Fatalf("a Searchable text field needs a trigram index for ?q= to use; got %+v", tbl.Indexes)
	}
	if !strings.EqualFold(idx.Method, "gin") {
		t.Errorf("a trigram index must use GIN, got %q", idx.Method)
	}
	if !strings.Contains(idx.Columns[0], "gin_trgm_ops") {
		t.Errorf("expected the trigram operator class, got %v", idx.Columns)
	}
}

func TestBuildTable_DeclaredIndexes(t *testing.T) {
	d := entity(
		def.FieldDef{Name: "status", Type: def.FieldTypeSelect, Options: []string{"a"}},
		def.FieldDef{Name: "code", Type: def.FieldTypeData},
	)
	d.Indexes = []def.IndexDef{
		{Name: "idx_thing_tenant_status", Columns: []string{"tenant_id", "status"}},
		{Name: "uq_thing_code", Columns: []string{"tenant_id", "code"}, Unique: true},
		{Name: "uq_thing_one_active", Columns: []string{"tenant_id"}, Unique: true, Where: "status = 'a'"},
	}
	tbl := tableFor(t, d)

	if indexNamed(tbl, "idx_thing_tenant_status") == nil {
		t.Error("a declared index must reach the table")
	}
	// A unique declaration with no predicate is a table constraint, which is
	// what pg_constraint reports and what a constraint diff can compare.
	var asConstraint bool
	for _, u := range tbl.Uniques {
		if u.Name == "uq_thing_code" {
			asConstraint = true
		}
	}
	if !asConstraint {
		t.Errorf("an unconditional unique must become a table constraint, got uniques %+v", tbl.Uniques)
	}
	// With a predicate it can only be an index: PostgreSQL has no partial
	// table constraint.
	partial := indexNamed(tbl, "uq_thing_one_active")
	if partial == nil || !partial.Unique || partial.Where == "" {
		t.Errorf("a partial unique must stay an index, got %+v", partial)
	}
}

func TestBuildTable_DeclaredIndexOnAnUnknownColumnIsAnError(t *testing.T) {
	d := entity(def.FieldDef{Name: "code", Type: def.FieldTypeData})
	d.Indexes = []def.IndexDef{{Name: "idx_bad", Columns: []string{"nosuchcolumn"}}}
	cs := compile(t, d)
	_, err := BuildTable(cs.ByName["business_thing"], Options{})
	if err == nil {
		t.Fatal("an index over a column that does not exist must stop generation")
	}
	if !strings.Contains(err.Error(), "nosuchcolumn") {
		t.Errorf("the error must name the column, got %v", err)
	}
}

// A B-tree index on (tenant_id, col) answers every lookup on col that can run
// against a tenant-scoped table, because RLS adds tenant_id to all of them. The
// derived single-column index would be redundant write cost.
func TestBuildTable_DerivedIndexSuppressedByACoveringDeclaredIndex(t *testing.T) {
	target := &def.SystemDefinition{Name: "owner", Module: "business",
		Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}}}
	d := entity(def.FieldDef{Name: "owner_ref", Type: def.FieldTypeLink, LinkTarget: "business_owner"})
	d.Indexes = []def.IndexDef{
		{Name: "idx_thing_tenant_owner", Columns: []string{"tenant_id", "owner_ref"}},
	}
	tbl := tableFor(t, d, target)

	if indexNamed(tbl, "idx_business_thing_owner_ref") != nil {
		t.Error("a declared (tenant_id, owner_ref) index already serves owner_ref lookups; " +
			"the derived single-column index is redundant")
	}
	if indexNamed(tbl, "idx_business_thing_tenant_id") != nil {
		t.Error("a declared index leading with tenant_id already serves tenant_id lookups")
	}
}

func TestBuildTable_TenantScopedTableGetsATenantIndexByDefault(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{Name: "code", Type: def.FieldTypeData}))
	if indexNamed(tbl, "idx_business_thing_tenant_id") == nil {
		t.Error("RLS appends tenant_id to every query, so it is the one predicate always present")
	}
}

// ── row-level security ───────────────────────────────────────────────────────

func TestBuildTable_TenantScopedRLS(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{Name: "code", Type: def.FieldTypeData}))
	if tbl.RLS == nil || !tbl.RLS.Enabled {
		t.Fatal("a tenant-scoped table must have row-level security enabled")
	}
	if !tbl.RLS.Forced {
		t.Error("RLS must be FORCEd; without it the table owner bypasses every policy")
	}
	if len(tbl.RLS.Policies) != 1 {
		t.Fatalf("expected one policy, got %+v", tbl.RLS.Policies)
	}
	p := tbl.RLS.Policies[0]
	if p.Name != PolicyTenantIsolation {
		t.Errorf("expected the policy name already deployed in the field, got %q", p.Name)
	}
	if !strings.Contains(p.Using, FuncCurrentTenantID) {
		t.Errorf("the policy must compare against %s(), got %q", FuncCurrentTenantID, p.Using)
	}
}

// Organisation scopes have no schema mapping. The previous generator emitted a
// policy referencing an `org_id` column it never created, while def/scope.go
// documents the column as `organization_id` — DDL that fails at apply time
// with a message about SQL instead of about metadata.
func TestBuildTable_UnsupportedScopeIsRefused(t *testing.T) {
	for _, scope := range []def.Scope{def.ScopeOrganization, def.ScopeOrganizationTree, def.ScopeUser} {
		t.Run(string(scope), func(t *testing.T) {
			d := entity(def.FieldDef{Name: "code", Type: def.FieldTypeData})
			d.Scope = scope
			cs := compile(t, d)
			_, err := BuildTable(cs.ByName["business_thing"], Options{})
			if err == nil {
				t.Fatalf("scope %q has no schema mapping and must be refused, not approximated", scope)
			}
			if !strings.Contains(err.Error(), string(scope)) {
				t.Errorf("the error must name the scope, got %v", err)
			}
		})
	}
}

// ── determinism ──────────────────────────────────────────────────────────────

// Identical metadata must produce byte-identical output. Without this a diff
// cannot distinguish a real change from a reordering, and a generated
// migration is not reviewable.
func TestBuild_IsDeterministic(t *testing.T) {
	lo := 0.0
	d := entity(
		def.FieldDef{Name: "zebra", Type: def.FieldTypeData, Unique: true, Searchable: true},
		def.FieldDef{Name: "alpha", Type: def.FieldTypeSelect, Options: []string{"x", "y"}},
		def.FieldDef{Name: "middle", Type: def.FieldTypeInt, Min: &lo},
	)
	d.Indexes = []def.IndexDef{
		{Name: "idx_z", Columns: []string{"zebra"}},
		{Name: "idx_a", Columns: []string{"alpha"}},
	}

	first := ""
	for i := 0; i < 25; i++ {
		cs := compile(t, d)
		s, err := Build(cs, Options{})
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		got := SchemaSQL(s)
		if i == 0 {
			first = got
			continue
		}
		if got != first {
			t.Fatalf("iteration %d produced different SQL from iteration 0 — generation must not "+
				"depend on map iteration order", i)
		}
	}
	if first == "" {
		t.Fatal("no SQL generated")
	}
}

func TestBuild_SkipsCustomAndExternalSchemaEntities(t *testing.T) {
	system := entity(def.FieldDef{Name: "code", Type: def.FieldTypeData})
	external := &def.SystemDefinition{
		Name: "handmade", Module: "business", ExternalSchema: true,
		Fields: []def.FieldDef{{Name: "code", Type: def.FieldTypeData}},
	}
	custom := &def.CustomDefinition{
		Name: "flexible", Module: "business",
		Fields: []def.FieldDef{{Name: "code", Type: def.FieldTypeData}},
	}

	cs := compile(t, system, external, custom)
	s, err := Build(cs, Options{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if s.Table("business_thing") == nil {
		t.Error("an ordinary system entity must produce a table")
	}
	if s.Table("business_handmade") != nil {
		t.Error("an ExternalSchema entity's table is hand-maintained and must not be generated")
	}
	if s.Table("business_flexible") != nil || s.Table("custom_entity_records") != nil {
		t.Error("a custom entity shares custom_entity_records and must not produce a table")
	}

	ext := ExternalTables(cs)
	if len(ext) != 1 || ext[0] != "business_handmade" {
		t.Errorf("ExternalTables must report the hand-maintained table so callers do not "+
			"report it as an orphan, got %v", ext)
	}
}

// CreateOrder must put a referenced table before the table referencing it, or
// the generated DDL cannot be applied in order.
func TestSchema_CreateOrderRespectsForeignKeys(t *testing.T) {
	target := &def.SystemDefinition{Name: "owner", Module: "business",
		Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}}}
	child := entity(def.FieldDef{Name: "owner_ref", Type: def.FieldTypeLink, LinkTarget: "business_owner"})

	cs := compile(t, child, target)
	s, err := Build(cs, Options{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	order := s.CreateOrder()
	pos := map[string]int{}
	for i, n := range order {
		pos[n] = i
	}
	if pos["business_owner"] > pos["business_thing"] {
		t.Errorf("business_owner is referenced by business_thing and must be created first, got %v", order)
	}
}

// ── grants ───────────────────────────────────────────────────────────────────

func TestBuildTable_ServingRoleGrants(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{Name: "code", Type: def.FieldTypeData}))
	if len(tbl.Grants) != 1 || tbl.Grants[0].Role != DefaultServingRole {
		t.Fatalf("expected a grant to %s, got %+v", DefaultServingRole, tbl.Grants)
	}
	want := map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": true}
	for _, p := range tbl.Grants[0].Privileges {
		delete(want, p)
	}
	if len(want) != 0 {
		t.Errorf("the serving role needs full DML; missing %v", want)
	}
}

func TestBuildTable_GrantsCanBeDisabled(t *testing.T) {
	cs := compile(t, entity(def.FieldDef{Name: "code", Type: def.FieldTypeData}))
	tbl, err := BuildTable(cs.ByName["business_thing"], Options{ServingRole: "-"})
	if err != nil {
		t.Fatalf("BuildTable: %v", err)
	}
	if len(tbl.Grants) != 0 {
		t.Errorf(`ServingRole "-" must emit no grants, got %+v`, tbl.Grants)
	}
}

// ── polymorphic references ───────────────────────────────────────────────────

// A dynamic link stores two columns, and the pair is what makes a stored id
// mean anything. Everything below is the schema half of "do not create a
// partial implementation that stores an identifier without reliably
// identifying its target".
func TestBuildTable_DynamicLinkStoresTheTargetTypeAlongsideTheID(t *testing.T) {
	a := &def.SystemDefinition{Name: "alpha", Module: "business",
		Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}}}
	b := &def.SystemDefinition{Name: "beta", Module: "business",
		Fields: []def.FieldDef{{Name: "name", Type: def.FieldTypeData}}}

	tbl := tableFor(t, entity(def.FieldDef{
		Name: "attached_to", Type: def.FieldTypeDynamicLink,
		LinkTargets: []string{"business_beta", "business_alpha"},
	}), a, b)

	if got := column(t, tbl, "attached_to").Type; got != "uuid" {
		t.Errorf("the value column must be a uuid, got %s", got)
	}
	typeCol := column(t, tbl, DynamicLinkTypeColumn("attached_to"))
	if typeCol.Type != "text" {
		t.Errorf("the companion type column must be text, got %s", typeCol.Type)
	}

	// No foreign key is possible — a column cannot reference several tables —
	// so the permitted set is enforced by a CHECK instead.
	for _, fk := range tbl.ForeignKeys {
		if fk.Columns[0] == "attached_to" {
			t.Error("a polymorphic reference cannot have a foreign key")
		}
	}

	var typeCheck, pairCheck *Check
	for i := range tbl.Checks {
		switch tbl.Checks[i].Name {
		case "business_thing_attached_to_type_check":
			typeCheck = &tbl.Checks[i]
		case "business_thing_attached_to_pair_check":
			pairCheck = &tbl.Checks[i]
		}
	}
	if typeCheck == nil {
		t.Fatalf("the permitted target set must be enforced by the database, got %+v", tbl.Checks)
	}
	// Sorted, so identical metadata produces an identical constraint whatever
	// order the targets were declared in.
	if !strings.Contains(typeCheck.Expr, "'business_alpha', 'business_beta'") {
		t.Errorf("target names must be listed in sorted order, got %s", typeCheck.Expr)
	}
	if pairCheck == nil {
		t.Fatal("the id and its type must be constrained to be set together: an id with no " +
			"type is an identifier that identifies nothing")
	}
	if !strings.Contains(pairCheck.Expr, "IS NULL) = (") {
		t.Errorf("expected a both-or-neither predicate, got %s", pairCheck.Expr)
	}

	// (type, id) is what makes "find the rows pointing at this record"
	// answerable at all, since there is no FK to follow.
	if indexNamed(tbl, "idx_business_thing_attached_to_target") == nil {
		t.Errorf("expected an index on (type, id), got %+v", tbl.Indexes)
	}
}

func TestBuildTable_DynamicLinkWithoutTargetsIsAnError(t *testing.T) {
	// registry.BuildFrom rejects this first; this pins the generator's own
	// refusal, so a hand-built schema cannot produce a column with no
	// permitted target set behind it.
	es := &compiler.EntitySchema{
		QualifiedName: "business_thing", IsSystem: true, Scope: def.ScopeTenant,
		Fields:       []def.FieldDef{{Name: "attached_to", Type: def.FieldTypeDynamicLink}},
		FieldsByName: map[string]def.FieldDef{},
		LinkTargets:  map[string]*compiler.EntitySchema{},
	}
	_, err := BuildTable(es, Options{})
	if err == nil {
		t.Fatal("a polymorphic reference with no declared targets must stop generation")
	}
	if !strings.Contains(err.Error(), "LinkTargets") {
		t.Errorf("the error must say what is missing, got %v", err)
	}
}

// ── integer width ────────────────────────────────────────────────────────────
//
// FieldTypeInt mapped unconditionally to bigint until Sprint 3.1, which left
// three deployed INTEGER columns as unexplained differences between metadata
// and the applied schema. These pin the mapping in both directions and the
// default that must not change.

func TestBuildTable_IntWidth(t *testing.T) {
	cases := []struct {
		name  string
		width int
		want  string
	}{
		{"default is 64-bit", 0, "bigint"},
		{"explicit 64", 64, "bigint"},
		{"explicit 32", 32, "integer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tbl := tableFor(t, entity(def.FieldDef{
				Name: "n", Type: def.FieldTypeInt, IntWidth: tc.width,
			}))
			if got := column(t, tbl, "n").Type; got != tc.want {
				t.Errorf("IntWidth %d must emit %s, got %s", tc.width, tc.want, got)
			}
		})
	}
}

// The default is load-bearing: bigint is right for anything counting money,
// rows or sequence positions, and flipping it would turn every undeclared
// integer field into a silent narrowing migration.
func TestBuildTable_IntWidthDefaultIsBigint(t *testing.T) {
	tbl := tableFor(t, entity(def.FieldDef{Name: "n", Type: def.FieldTypeInt}))
	if got := column(t, tbl, "n").Type; got != "bigint" {
		t.Fatalf("an undeclared integer width must stay bigint, got %s — changing this "+
			"default silently narrows every existing integer column", got)
	}
}

// integer and bigint must not normalise to the same type, or the comparison
// that found the three original differences would have reported nothing.
func TestCanonicalType_IntegerAndBigintAreDistinct(t *testing.T) {
	if CanonicalType("integer") == CanonicalType("bigint") {
		t.Fatal("integer and bigint must compare as different types")
	}
	if CanonicalType("int4") != CanonicalType("integer") {
		t.Error("int4 is integer")
	}
	if CanonicalType("int8") != CanonicalType("bigint") {
		t.Error("int8 is bigint")
	}
}

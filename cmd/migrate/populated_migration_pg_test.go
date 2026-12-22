package main

// Sprint 3.1 §2 — migration generation and application against a POPULATED
// database.
//
// Sprint 3's own report names this as its largest schema risk: every migration
// it generated was produced against an empty reference database and applied to
// empty databases. The review/destructive classification was unit-tested, but
// no migration had ever met a row.
//
// That distinction is not academic. Half of what a migration generator can get
// wrong only exists when there is data:
//
//   - `ADD COLUMN … NOT NULL` with no default is accepted by PostgreSQL on an
//     empty table and rejected on a populated one.
//   - `ADD CONSTRAINT … UNIQUE` succeeds until two rows already collide.
//   - `ALTER COLUMN … TYPE` is a metadata-only change for some type pairs and
//     a full table rewrite that can fail for others.
//   - `SET NOT NULL` succeeds until one row holds NULL.
//
// So each case below seeds a real table with real rows — non-null values,
// duplicates where the case needs them, two tenants, link references and
// polymorphic references — then generates against it, inspects what was
// generated, applies it, and asserts the rows are still there and still
// correct.
//
// Every test runs against its own isolated database, under the real migration
// set, with RLS enforced for the restricted serving role. Synthetic data only.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	pgxlib "github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"awo.so/awo/compiler"
	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/dbschema"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	"awo.so/awo/platform/iam"
	platformtenant "awo.so/awo/platform/tenant"
	"awo.so/awo/registry"
	"awo.so/awo/runtime/tenant"
)

// ── the populated fixture ────────────────────────────────────────────────────

// popFixture is a migrated database carrying a real, populated table whose
// entity definition the test then changes, so a diff has something to find.
type popFixture struct {
	pool    *pgxpool.Pool
	ctx     context.Context
	tenantA uuid.UUID
	tenantB uuid.UUID
	userA   uuid.UUID
	userB   uuid.UUID
	rows    []uuid.UUID
}

// popEntityTable is the table every case in this file mutates. It is created
// by hand rather than generated, because the whole point is to start from a
// table that already exists and already holds data — which is what an existing
// installation is.
//
// It deliberately carries every shape the brief lists: non-null values, a
// tenant-scoped unique constraint, an index, a Link to iam_user, and a
// polymorphic reference with its companion type column.
const popEntityDDL = `
CREATE TABLE IF NOT EXISTS business_popcheck (
    id            uuid          PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid          NOT NULL REFERENCES platform_tenant(id),
    created_at    timestamptz   NOT NULL DEFAULT NOW(),
    updated_at    timestamptz   NOT NULL DEFAULT NOW(),
    code          varchar(20)   NOT NULL,
    label         varchar(100)  NOT NULL,
    quantity      bigint        NOT NULL DEFAULT 0,
    owner         uuid          REFERENCES iam_user(id),
    attached_to      uuid,
    attached_to_type text,
    custom_fields jsonb         NOT NULL DEFAULT '{}',
    CONSTRAINT uq_business_popcheck_code UNIQUE (tenant_id, code),
    CONSTRAINT business_popcheck_attached_to_type_check
        CHECK (attached_to_type IN ('iam_user','platform_tenant')),
    CONSTRAINT business_popcheck_attached_to_pair_check
        CHECK ((attached_to IS NULL) = (attached_to_type IS NULL)),
    row_version bigint NOT NULL DEFAULT 1
);
ALTER TABLE business_popcheck ENABLE ROW LEVEL SECURITY;
ALTER TABLE business_popcheck FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON business_popcheck
    USING (tenant_id = current_tenant_id());
-- updated_at carries a trigger, not just a DEFAULT. A DEFAULT only fires on
-- INSERT; without this trigger the column silently stops tracking updates.
-- dbschema.BuildTable emits this trigger for every entity with updated_at
-- (dbschema/build.go), def.EntityDefinition.NoUpdatedAt documents the column
-- and the trigger as a single unit, and all 11 updated_at-bearing tables the
-- real migration set produces carry it. Omitting it here made this fixture an
-- unfaithful model of "an existing installation" and made every diff in this
-- file carry a spurious add_trigger. Its repair path is covered explicitly by
-- TestPopulatedMigration_RestoresMissingUpdatedAtTrigger_PG below.
DROP TRIGGER IF EXISTS trg_set_updated_at ON business_popcheck;
CREATE TRIGGER trg_set_updated_at
    BEFORE UPDATE ON business_popcheck
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE INDEX IF NOT EXISTS idx_business_popcheck_tenant_id ON business_popcheck (tenant_id);
CREATE INDEX IF NOT EXISTS idx_business_popcheck_owner ON business_popcheck (owner);
CREATE INDEX IF NOT EXISTS idx_business_popcheck_attached_to_target
    ON business_popcheck (attached_to_type, attached_to);
GRANT SELECT, INSERT, UPDATE, DELETE ON business_popcheck TO awo_app;
`

// popDef is the entity definition matching popEntityDDL exactly. Each test
// mutates a copy of it — that mutation IS the change whose migration is under
// test.
func popDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name: "popcheck", Module: "business",
		Label: "Pop Check", LabelPlural: "Pop Checks",
		Fields: []def.FieldDef{
			{Name: "code", Type: def.FieldTypeData, Label: "Code", Required: true,
				MaxLen: 20, Unique: true, UniqueName: "uq_business_popcheck_code"},
			{Name: "label", Type: def.FieldTypeData, Label: "Label", Required: true, MaxLen: 100},
			{Name: "quantity", Type: def.FieldTypeInt, Label: "Quantity",
				Required: true, DefaultSQL: "0"},
			{Name: "owner", Type: def.FieldTypeLink, Label: "Owner", LinkTarget: "iam_user"},
			{Name: "attached_to", Type: def.FieldTypeDynamicLink, Label: "Attached To",
				LinkTargets: []string{"iam_user", "platform_tenant"}},
		},
		Indexes: []def.IndexDef{
			{Name: "idx_business_popcheck_owner", Columns: []string{"owner"}},
		},
		Permissions: def.PermissionSet{
			Create: []string{"business.popcheck.create"},
			Read:   []string{"business.popcheck.read"},
			Write:  []string{"business.popcheck.update"},
			Delete: []string{"business.popcheck.delete"},
		},
	}
}

// setupPopulated migrates a fresh database, creates the table by hand, and
// fills it with rows across two tenants.
func setupPopulated(t *testing.T) *popFixture {
	t.Helper()
	ctx := context.Background()
	pool := migrateFresh(t, ctx)

	if _, err := pool.Exec(ctx, popEntityDDL); err != nil {
		t.Fatalf("create the pre-existing table: %v", err)
	}

	tenantA, tenantB := uuid.New(), uuid.New()
	userA, userB := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `
INSERT INTO platform_tenant (id, slug, name, status, contact_email) VALUES
  ($1,'pop-a','Pop Tenant A','ACTIVE','a@example.test'),
  ($2,'pop-b','Pop Tenant B','ACTIVE','b@example.test')`, tenantA, tenantB); err != nil {
		t.Fatalf("seed tenants: %v", err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO iam_user (id, tenant_id, email, full_name, status, email_verified) VALUES
  ($1,$2,'a@example.test','Alice Pop','active',true),
  ($3,$4,'b@example.test','Bob Pop','active',true)`,
		userA, tenantA, userB, tenantB); err != nil {
		t.Fatalf("seed users: %v", err)
	}

	// Rows with real values in every column, including both halves of the
	// polymorphic reference, across both tenants.
	var rows []uuid.UUID
	seed := []struct {
		tenant uuid.UUID
		owner  uuid.UUID
		code   string
		qty    int64
	}{
		{tenantA, userA, "A-001", 10},
		{tenantA, userA, "A-002", 20},
		{tenantA, userA, "A-003", 30},
		{tenantB, userB, "B-001", 40},
	}
	for _, r := range seed {
		id := uuid.New()
		rows = append(rows, id)
		if _, err := pool.Exec(ctx, `
INSERT INTO business_popcheck (id, tenant_id, code, label, quantity, owner, attached_to, attached_to_type)
VALUES ($1,$2,$3,$4,$5,$6,$7,'iam_user')`,
			id, r.tenant, r.code, "Label for "+r.code, r.qty, r.owner, r.owner); err != nil {
			t.Fatalf("seed row %s: %v", r.code, err)
		}
	}

	return &popFixture{
		pool: pool, ctx: ctx,
		tenantA: tenantA, tenantB: tenantB,
		userA: userA, userB: userB,
		rows: rows,
	}
}

// diffAgainst compiles a (possibly mutated) definition against the live
// database and returns the difference for this one table.
func (f *popFixture) diffAgainst(t *testing.T, d *def.SystemDefinition) *dbschema.Diff {
	t.Helper()
	reg, err := registry.BuildFrom([]def.EntityDefinition{d, &iamUserDef, &platformTenantDef})
	if err != nil {
		t.Fatalf("registry.BuildFrom: %v", err)
	}
	cs, err := compiler.Compile(reg)
	if err != nil {
		t.Fatalf("compiler.Compile: %v", err)
	}
	es := cs.ByName["business_popcheck"]
	if es == nil {
		t.Fatal("business_popcheck did not compile")
	}
	want, err := dbschema.BuildTable(es, dbschema.Options{})
	if err != nil {
		t.Fatalf("BuildTable: %v", err)
	}
	current, err := dbschema.Introspect(f.ctx, contribpgx.NewSchemaQuerier(f.pool), "public")
	if err != nil {
		t.Fatalf("Introspect: %v", err)
	}
	return dbschema.Compare(
		&dbschema.Schema{Tables: []*dbschema.Table{want}},
		&dbschema.Schema{Tables: []*dbschema.Table{current.Table("business_popcheck")}},
		dbschema.DiffOptions{IgnoreExtraTables: true},
	)
}

// apply runs the generated Up migration against the populated database.
func (f *popFixture) apply(t *testing.T, plan *dbschema.MigrationPlan) error {
	t.Helper()
	if strings.TrimSpace(plan.Up) == "" {
		t.Fatal("empty migration")
	}
	_, err := f.pool.Exec(f.ctx, plan.Up)
	return err
}

// rowCount counts rows as the table owner — ground truth, RLS bypassed.
func (f *popFixture) rowCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM business_popcheck`).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return n
}

// colText reads one column of one row as text, as the table owner.
func (f *popFixture) colText(t *testing.T, column string, id uuid.UUID) (string, bool) {
	t.Helper()
	var v *string
	err := f.pool.QueryRow(f.ctx,
		fmt.Sprintf(`SELECT %s::text FROM business_popcheck WHERE id = $1`, column), id).Scan(&v)
	if err != nil || v == nil {
		return "", false
	}
	return *v, true
}

// planOp is one expected (kind, object) pair in a migration plan.
type planOp struct {
	Kind   dbschema.ChangeKind
	Object string
}

// assertPlanIs asserts the plan's three buckets contain exactly the expected
// operations, in any order, and renders the full actual plan on mismatch.
//
// Asserting the complete plan rather than "contains at least" or "has length
// N" is the point: a migration planner's dangerous failure mode is emitting
// an operation nobody asked about, and a length check reports that as a
// number rather than naming what appeared.
func assertPlanIs(t *testing.T, plan *dbschema.MigrationPlan, applied, review, refused []planOp) {
	t.Helper()
	check := func(bucket string, got []dbschema.Change, want []planOp) {
		t.Helper()
		gotOps := make([]planOp, 0, len(got))
		for _, c := range got {
			gotOps = append(gotOps, planOp{c.Kind, c.Object})
		}
		if len(gotOps) != len(want) {
			t.Errorf("%s: expected %d operation(s) %v, got %d: %v",
				bucket, len(want), want, len(gotOps), gotOps)
			return
		}
		remaining := append([]planOp(nil), gotOps...)
		for _, w := range want {
			found := -1
			for i, g := range remaining {
				if g == w {
					found = i
					break
				}
			}
			if found < 0 {
				t.Errorf("%s: expected operation %v, not present; got %v", bucket, w, gotOps)
				return
			}
			remaining = append(remaining[:found], remaining[found+1:]...)
		}
	}
	check("applied", plan.Applied, applied)
	check("review", plan.Review, review)
	check("refused", plan.Refused, refused)
	if t.Failed() {
		t.Logf("full plan:\napplied=%+v\nreview=%+v\nrefused=%+v",
			plan.Applied, plan.Review, plan.Refused)
	}
}

// restrictedPool opens a second pool against the same isolated database as the
// fixture's owner pool, with every connection switched to the restricted
// AppRole on establishment.
//
// This exists because the fixture's own pool connects as TEST_DATABASE_URL's
// role, which is both a PostgreSQL superuser and the owner of every table the
// migration set creates. RLS does not apply to either, so a repository built
// on that pool sees every tenant's rows no matter what tenant context is set —
// which is how a "tenant-scoped" assertion came to observe four rows where
// three were seeded. Any test making a claim about tenant isolation must go
// through a role RLS actually applies to.
//
// AfterConnect (not a one-off SET ROLE) is required: the repository's read and
// write paths each open their own transaction and may acquire any connection
// in the pool, so the role must be established per physical connection.
func (f *popFixture) restrictedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	// The role is cluster-wide; create it if this cluster has never run the
	// test suite before. NOINHERIT so it can never passively acquire the
	// owner's rights.
	if _, err := f.pool.Exec(f.ctx, `
DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'awo_app') THEN
    CREATE ROLE awo_app NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT;
  END IF;
END $$;`); err != nil {
		t.Fatalf("restrictedPool: ensure role awo_app: %v", err)
	}

	// Exactly the privileges the application path needs in this database:
	// DML on its own table, read access to the tables set_tenant_context and
	// link validation touch (set_tenant_context is SECURITY INVOKER, so it
	// needs SELECT on platform_tenant in the caller's own right), and EXECUTE
	// on the two tenant-context functions. Deliberately no DDL and no ownership.
	//
	// The link target tables are granted UPDATE as well as SELECT, and that is
	// a privilege requirement rather than a convenience: PostgreSQL refuses any
	// row lock on a table the role holds only SELECT on ("permission denied",
	// SQLSTATE 42501 — DELETE and TRUNCATE do not substitute, verified on 18.7),
	// and reference validation locks its probe rows FOR KEY SHARE so the lock
	// survives to the write's commit (contrib/pgx/link_references.go visibleIDs).
	// Granting it does not weaken what this pool exists to prove: RLS applies to
	// an UPDATE exactly as it does to a SELECT, and the assertion below still
	// requires the role to be a non-superuser, non-BYPASSRLS, non-owner. The
	// real schema grants the serving role SELECT/INSERT/UPDATE/DELETE on every
	// entity table anyway (dbschema.Options.grants, and README's least-privilege
	// setup), so this brings the fixture closer to production, not further from it.
	if _, err := f.pool.Exec(f.ctx, `
GRANT USAGE ON SCHEMA public TO awo_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON business_popcheck TO awo_app;
GRANT SELECT, UPDATE ON platform_tenant TO awo_app;
GRANT SELECT, UPDATE ON iam_user TO awo_app;
GRANT EXECUTE ON FUNCTION set_tenant_context(uuid) TO awo_app;
GRANT EXECUTE ON FUNCTION current_tenant_id() TO awo_app;`); err != nil {
		t.Fatalf("restrictedPool: grant privileges: %v", err)
	}

	cfg, err := pgxpool.ParseConfig(f.pool.Config().ConnString())
	if err != nil {
		t.Fatalf("restrictedPool: parse config: %v", err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgxlib.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE awo_app")
		return err
	}
	rp, err := pgxpool.NewWithConfig(f.ctx, cfg)
	if err != nil {
		t.Fatalf("restrictedPool: open: %v", err)
	}
	t.Cleanup(rp.Close)

	// Prove the premise rather than trusting it: this pool must not be a
	// superuser, must not have BYPASSRLS, and must not own the table.
	var user string
	var super, bypass, ownsTable bool
	if err := rp.QueryRow(f.ctx, `
SELECT current_user, r.rolsuper, r.rolbypassrls,
       pg_get_userbyid(c.relowner) = current_user
FROM pg_roles r, pg_class c
WHERE r.rolname = current_user AND c.oid = 'business_popcheck'::regclass`).
		Scan(&user, &super, &bypass, &ownsTable); err != nil {
		t.Fatalf("restrictedPool: verify role: %v", err)
	}
	if super || bypass || ownsTable {
		t.Fatalf("restrictedPool: %q is not RLS-constrained (super=%v bypassrls=%v owns_table=%v) — "+
			"any tenant-isolation assertion made through it would be meaningless",
			user, super, bypass, ownsTable)
	}
	t.Logf("restricted pool connected as %q (superuser=%v bypassrls=%v owns_table=%v)",
		user, super, bypass, ownsTable)
	return rp
}

// iamUserDef and platformTenantDef are the real link targets, needed so the
// compiler resolves them. Declared as vars so each test shares one instance.
var (
	iamUserDef        = iamUserDefinitionForPop()
	platformTenantDef = platformTenantDefinitionForPop()
)

// ── 1. Adding a nullable field ───────────────────────────────────────────────

func TestPopulatedMigration_AddNullableField_PG(t *testing.T) {
	f := setupPopulated(t)
	before := f.rowCount(t)

	d := popDef()
	d.Fields = append(d.Fields, def.FieldDef{
		Name: "notes", Type: def.FieldTypeLongText, Label: "Notes",
	})

	diff := f.diffAgainst(t, d)
	plan := dbschema.BuildMigration(diff, "add_notes")

	// Assert the COMPLETE plan, not merely that it contains one operation.
	// The earlier form (len(plan.Applied) != 1) could not distinguish "the
	// planner did exactly the right thing" from "the planner did the right
	// thing plus something nobody noticed" — and when the fixture was missing
	// its updated_at trigger, that second case is precisely what happened.
	assertPlanIs(t, plan,
		[]planOp{{dbschema.ChangeAddColumn, "notes"}}, // applied
		nil, // review
		nil, // refused
	)

	if err := f.apply(t, plan); err != nil {
		t.Fatalf("a nullable column must apply cleanly to a populated table: %v\n\n%s", err, plan.Up)
	}

	if got := f.rowCount(t); got != before {
		t.Errorf("row count changed from %d to %d", before, got)
	}
	if got, ok := f.colText(t, "label", f.rows[0]); !ok || got != "Label for A-001" {
		t.Errorf("existing data must be untouched, got %q", got)
	}
	// The schema now matches the changed metadata.
	if after := f.diffAgainst(t, d); !after.Empty() {
		t.Errorf("after applying, metadata and schema must agree:\n%s", after.Summary())
	}
}

// ── 2. Adding a required field with a safe default ───────────────────────────

func TestPopulatedMigration_AddRequiredFieldWithDefault_PG(t *testing.T) {
	f := setupPopulated(t)
	before := f.rowCount(t)

	d := popDef()
	d.Fields = append(d.Fields, def.FieldDef{
		Name: "status", Type: def.FieldTypeSelect, Label: "Status",
		Options: []string{"draft", "active"}, MaxLen: 20,
		Required: true, DefaultSQL: "'draft'",
	})

	diff := f.diffAgainst(t, d)
	plan := dbschema.BuildMigration(diff, "add_status")

	// A NOT NULL column WITH a default is safe on a populated table: every
	// existing row gets the default.
	var addCol *dbschema.Change
	for i := range plan.Applied {
		if plan.Applied[i].Kind == dbschema.ChangeAddColumn {
			addCol = &plan.Applied[i]
		}
	}
	if addCol == nil {
		t.Fatalf("a NOT NULL column with a default is safe and must be emitted as additive; "+
			"got applied=%+v review=%+v", plan.Applied, plan.Review)
	}

	if err := f.apply(t, plan); err != nil {
		t.Fatalf("apply: %v\n\n%s", err, plan.Up)
	}

	if got := f.rowCount(t); got != before {
		t.Errorf("row count changed from %d to %d", before, got)
	}
	// Every pre-existing row must now carry the default, not NULL.
	var nulls int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM business_popcheck WHERE status IS NULL`).Scan(&nulls); err != nil {
		t.Fatalf("count nulls: %v", err)
	}
	if nulls != 0 {
		t.Errorf("%d pre-existing row(s) have a NULL status; the default must backfill them", nulls)
	}
	if got, _ := f.colText(t, "status", f.rows[0]); got != "draft" {
		t.Errorf("expected the declared default, got %q", got)
	}
}

// ── 3. Adding a required field with NO default — must not be emitted ─────────

// The case PostgreSQL accepts on an empty table and rejects on a populated
// one. The generator must refuse to emit it rather than hand over a statement
// that works in staging and fails in production.
func TestPopulatedMigration_AddRequiredFieldWithoutDefault_IsNotEmitted_PG(t *testing.T) {
	f := setupPopulated(t)

	d := popDef()
	d.Fields = append(d.Fields, def.FieldDef{
		Name: "mandatory", Type: def.FieldTypeData, Label: "Mandatory",
		MaxLen: 50, Required: true,
	})

	diff := f.diffAgainst(t, d)
	plan := dbschema.BuildMigration(diff, "add_mandatory")

	for _, c := range plan.Applied {
		if c.Kind == dbschema.ChangeAddColumn && c.Object == "mandatory" {
			t.Fatal("a NOT NULL column with no default fails on any populated table; " +
				"it must never be emitted as a live statement")
		}
	}

	var found bool
	for _, c := range plan.Review {
		if c.Object == "mandatory" {
			found = true
			if c.SQL != "" {
				t.Error("no executable SQL may be attached to a statement that cannot succeed")
			}
			if !strings.Contains(c.Detail, "rows") {
				t.Errorf("the warning must say why, got %q", c.Detail)
			}
			if !strings.Contains(c.Detail, "DefaultSQL") && !strings.Contains(c.Detail, "backfill") {
				t.Errorf("the warning must say what to do instead, got %q", c.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("the column must still be reported, got review=%+v", plan.Review)
	}

	// And the proof: the statement really would have failed.
	_, err := f.pool.Exec(f.ctx,
		`ALTER TABLE business_popcheck ADD COLUMN mandatory varchar(50) NOT NULL`)
	if err == nil {
		t.Fatal("expected PostgreSQL to reject a NOT NULL column with no default on a " +
			"populated table — if this ever succeeds, the warning above is wrong")
	}
	t.Logf("confirmed against PostgreSQL: %v", err)
}

// ── 4. Increasing a field's maximum length ───────────────────────────────────

func TestPopulatedMigration_WidenVarchar_PG(t *testing.T) {
	f := setupPopulated(t)

	d := popDef()
	for i := range d.Fields {
		if d.Fields[i].Name == "label" {
			d.Fields[i].MaxLen = 255 // was 100
		}
	}

	diff := f.diffAgainst(t, d)
	var change *dbschema.Change
	for i := range diff.Changes {
		if diff.Changes[i].Kind == dbschema.ChangeAlterColumnType {
			change = &diff.Changes[i]
		}
	}
	if change == nil {
		t.Fatalf("widening a varchar is a type change and must be reported:\n%s", diff.Summary())
	}
	// Still destructive — it rewrites the table — but named as a widening, so
	// the operator knows no value can be lost.
	if change.Severity != dbschema.SeverityDestructive {
		t.Errorf("a type change rewrites the table and stays destructive, got %s", change.Severity)
	}
	if !strings.Contains(change.Detail, "widening") {
		t.Errorf("the operator must be told this cannot lose data, got %q", change.Detail)
	}
	if change.SQL != "" {
		t.Error("no SQL may be generated for a destructive change")
	}

	// Applied by hand — which is the documented path — it succeeds and
	// preserves every value.
	before := f.rowCount(t)
	if _, err := f.pool.Exec(f.ctx,
		`ALTER TABLE business_popcheck ALTER COLUMN label TYPE varchar(255)`); err != nil {
		t.Fatalf("widening must succeed against existing data: %v", err)
	}
	if got := f.rowCount(t); got != before {
		t.Errorf("row count changed from %d to %d", before, got)
	}
	if got, _ := f.colText(t, "label", f.rows[0]); got != "Label for A-001" {
		t.Errorf("widening must preserve every value, got %q", got)
	}
	if after := f.diffAgainst(t, d); !after.Empty() {
		t.Errorf("after widening, metadata and schema must agree:\n%s", after.Summary())
	}
}

// ── 5. Narrowing a field's maximum length ────────────────────────────────────

// The mirror image, and the one the brief specifically asks about: a narrowing
// must be named as a data risk, not reported in the same words as a widening.
func TestPopulatedMigration_NarrowVarchar_IsReportedAsDataRisk_PG(t *testing.T) {
	f := setupPopulated(t)

	d := popDef()
	for i := range d.Fields {
		if d.Fields[i].Name == "label" {
			d.Fields[i].MaxLen = 5 // every seeded label is longer than this
		}
	}

	diff := f.diffAgainst(t, d)
	var change *dbschema.Change
	for i := range diff.Changes {
		if diff.Changes[i].Kind == dbschema.ChangeAlterColumnType {
			change = &diff.Changes[i]
		}
	}
	if change == nil {
		t.Fatalf("narrowing a varchar must be reported:\n%s", diff.Summary())
	}
	if !strings.Contains(change.Detail, "NARROWING") {
		t.Errorf("a narrowing must be named as one, got %q", change.Detail)
	}
	if !strings.Contains(change.Detail, "Check the data") {
		t.Errorf("the operator must be told to check the data first, got %q", change.Detail)
	}

	plan := dbschema.BuildMigration(diff, "narrow_label")
	if strings.Contains(plan.Up, "ALTER COLUMN \"label\" TYPE") {
		t.Error("no narrowing statement may be emitted, even commented")
	}

	// Proof that the warning is right.
	_, err := f.pool.Exec(f.ctx,
		`ALTER TABLE business_popcheck ALTER COLUMN label TYPE varchar(5)`)
	if err == nil {
		t.Fatal("expected PostgreSQL to reject narrowing below existing value lengths")
	}
	t.Logf("confirmed against PostgreSQL: %v", err)
}

// ── 6. Changing integer width ────────────────────────────────────────────────

func TestPopulatedMigration_IntegerWidth_PG(t *testing.T) {
	f := setupPopulated(t)

	t.Run("narrowing bigint to integer is a data risk", func(t *testing.T) {
		d := popDef()
		for i := range d.Fields {
			if d.Fields[i].Name == "quantity" {
				d.Fields[i].IntWidth = 32
			}
		}
		diff := f.diffAgainst(t, d)
		var change *dbschema.Change
		for i := range diff.Changes {
			if diff.Changes[i].Kind == dbschema.ChangeAlterColumnType {
				change = &diff.Changes[i]
			}
		}
		if change == nil {
			t.Fatalf("bigint → integer must be reported:\n%s", diff.Summary())
		}
		if !strings.Contains(change.Detail, "NARROWING") {
			t.Errorf("bigint → integer can overflow and must be named a narrowing, got %q",
				change.Detail)
		}
	})

	t.Run("a value beyond int32 really does block the narrowing", func(t *testing.T) {
		// This is the overflow case the brief asks for, proven rather than
		// asserted: a value no integer column can hold.
		id := uuid.New()
		if _, err := f.pool.Exec(f.ctx, `
INSERT INTO business_popcheck (id, tenant_id, code, label, quantity)
VALUES ($1,$2,'A-BIG','Big quantity',5000000000)`, id, f.tenantA); err != nil {
			t.Fatalf("seed an out-of-int32-range value: %v", err)
		}
		_, err := f.pool.Exec(f.ctx,
			`ALTER TABLE business_popcheck ALTER COLUMN quantity TYPE integer`)
		if err == nil {
			t.Fatal("5000000000 does not fit in an integer column; the narrowing must fail")
		}
		t.Logf("confirmed against PostgreSQL: %v", err)
	})
}

// ── 7. Adding a unique constraint to a table with duplicates ─────────────────

func TestPopulatedMigration_AddUniqueWithExistingDuplicates_PG(t *testing.T) {
	f := setupPopulated(t)

	// Two rows in the same tenant now share a label.
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE business_popcheck SET label = 'Duplicated' WHERE code IN ('A-001','A-002')`); err != nil {
		t.Fatalf("seed duplicates: %v", err)
	}

	d := popDef()
	for i := range d.Fields {
		if d.Fields[i].Name == "label" {
			d.Fields[i].Unique = true
		}
	}

	diff := f.diffAgainst(t, d)
	plan := dbschema.BuildMigration(diff, "add_label_unique")

	// It must be classified as needing review, not emitted live.
	for _, c := range plan.Applied {
		if c.Kind == dbschema.ChangeAddUnique {
			t.Fatal("a unique constraint can fail against existing rows and must never be " +
				"emitted as a live statement")
		}
	}
	var found bool
	for _, c := range plan.Review {
		if c.Kind == dbschema.ChangeAddUnique {
			found = true
			if !strings.Contains(c.Detail, "collide") && !strings.Contains(c.Detail, "violate") {
				t.Errorf("the warning must say what can go wrong, got %q", c.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("the constraint must be reported for review, got review=%+v", plan.Review)
	}
	// Commented out, so applying the file is a no-op for this change.
	if err := f.apply(t, plan); err != nil {
		t.Fatalf("the generated file must apply cleanly even when it contains review items: %v", err)
	}

	// And the duplicates are still there — nothing was silently deleted to
	// make the constraint fit.
	var dupes int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM business_popcheck WHERE label = 'Duplicated'`).Scan(&dupes); err != nil {
		t.Fatalf("count duplicates: %v", err)
	}
	if dupes != 2 {
		t.Errorf("expected both duplicate rows to survive, found %d", dupes)
	}

	// Proof the warning is right.
	_, err := f.pool.Exec(f.ctx,
		`ALTER TABLE business_popcheck ADD CONSTRAINT uq_test UNIQUE (tenant_id, label)`)
	if err == nil {
		t.Fatal("expected PostgreSQL to reject a unique constraint over duplicate rows")
	}
	t.Logf("confirmed against PostgreSQL: %v", err)
}

// ── 8. Adding an index to a populated table ──────────────────────────────────

func TestPopulatedMigration_AddIndex_PG(t *testing.T) {
	f := setupPopulated(t)
	before := f.rowCount(t)

	d := popDef()
	d.Indexes = append(d.Indexes, def.IndexDef{
		Name: "idx_business_popcheck_label", Columns: []string{"tenant_id", "label"},
	})

	diff := f.diffAgainst(t, d)
	plan := dbschema.BuildMigration(diff, "add_label_index")

	var found bool
	for _, c := range plan.Applied {
		if c.Kind == dbschema.ChangeAddIndex && c.Object == "idx_business_popcheck_label" {
			found = true
		}
	}
	if !found {
		t.Fatalf("a non-unique index cannot fail against existing rows and must be additive; "+
			"got applied=%+v review=%+v", plan.Applied, plan.Review)
	}

	if err := f.apply(t, plan); err != nil {
		t.Fatalf("apply: %v\n\n%s", err, plan.Up)
	}
	if got := f.rowCount(t); got != before {
		t.Errorf("row count changed from %d to %d", before, got)
	}

	var exists bool
	if err := f.pool.QueryRow(f.ctx, `
SELECT EXISTS (SELECT 1 FROM pg_indexes
  WHERE schemaname='public' AND tablename='business_popcheck'
    AND indexname='idx_business_popcheck_label')`).Scan(&exists); err != nil {
		t.Fatalf("check index: %v", err)
	}
	if !exists {
		t.Error("the index must exist after applying")
	}
	if after := f.diffAgainst(t, d); !after.Empty() {
		t.Errorf("after applying, metadata and schema must agree:\n%s", after.Summary())
	}
}

// ── 9. Removing a field ──────────────────────────────────────────────────────

func TestPopulatedMigration_RemoveField_IsRefused_PG(t *testing.T) {
	f := setupPopulated(t)
	before := f.rowCount(t)

	d := popDef()
	kept := d.Fields[:0]
	for _, fd := range d.Fields {
		if fd.Name != "label" {
			kept = append(kept, fd)
		}
	}
	d.Fields = kept

	diff := f.diffAgainst(t, d)
	plan := dbschema.BuildMigration(diff, "remove_label")

	if len(plan.Refused) == 0 {
		t.Fatalf("dropping a column destroys its data and must be refused, got %+v", plan)
	}
	var found bool
	for _, c := range plan.Refused {
		if c.Kind == dbschema.ChangeDropColumn && c.Object == "label" {
			found = true
			if c.SQL != "" {
				t.Error("no DROP COLUMN statement may be generated")
			}
		}
	}
	if !found {
		t.Errorf("the dropped column must be named in the refusals, got %+v", plan.Refused)
	}
	if strings.Contains(plan.Up, "DROP COLUMN") {
		t.Error("no DROP COLUMN may appear in the migration, commented or otherwise")
	}

	// Applying the file changes nothing about the column.
	if err := f.apply(t, plan); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := f.rowCount(t); got != before {
		t.Errorf("row count changed from %d to %d", before, got)
	}
	if got, ok := f.colText(t, "label", f.rows[0]); !ok || got != "Label for A-001" {
		t.Errorf("the column and its data must survive, got %q (present=%v)", got, ok)
	}
}

// ── 10. Changing a field type ────────────────────────────────────────────────

func TestPopulatedMigration_ChangeFieldType_IsRefused_PG(t *testing.T) {
	f := setupPopulated(t)
	before := f.rowCount(t)

	d := popDef()
	for i := range d.Fields {
		if d.Fields[i].Name == "quantity" {
			d.Fields[i].Type = def.FieldTypeData // bigint → varchar
			d.Fields[i].MaxLen = 50
			d.Fields[i].DefaultSQL = ""
		}
	}

	diff := f.diffAgainst(t, d)
	plan := dbschema.BuildMigration(diff, "retype_quantity")

	if len(plan.Refused) == 0 {
		t.Fatalf("an unrelated type change must be refused, got %+v", plan)
	}
	if strings.Contains(plan.Up, "TYPE varchar") {
		t.Error("no type-change statement may be emitted")
	}
	if err := f.apply(t, plan); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := f.rowCount(t); got != before {
		t.Errorf("row count changed from %d to %d", before, got)
	}
	if got, _ := f.colText(t, "quantity", f.rows[0]); got != "10" {
		t.Errorf("the value must be untouched, got %q", got)
	}
}

// ── 11. Removing a Link target ───────────────────────────────────────────────

func TestPopulatedMigration_RemoveLinkField_IsRefused_PG(t *testing.T) {
	f := setupPopulated(t)

	d := popDef()
	kept := d.Fields[:0]
	for _, fd := range d.Fields {
		if fd.Name != "owner" {
			kept = append(kept, fd)
		}
	}
	d.Fields = kept
	d.Indexes = nil // the owner index goes with it

	diff := f.diffAgainst(t, d)
	plan := dbschema.BuildMigration(diff, "remove_owner")

	// The column drop AND the foreign key drop are both destructive.
	var droppedCol, droppedFK bool
	for _, c := range plan.Refused {
		switch c.Kind {
		case dbschema.ChangeDropColumn:
			droppedCol = droppedCol || c.Object == "owner"
		case dbschema.ChangeDropForeignKey:
			droppedFK = true
		}
	}
	if !droppedCol {
		t.Errorf("dropping a Link column destroys its references, got %+v", plan.Refused)
	}
	if !droppedFK {
		t.Errorf("dropping the foreign key removes referential integrity and must be "+
			"refused too, got %+v", plan.Refused)
	}

	if err := f.apply(t, plan); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got, ok := f.colText(t, "owner", f.rows[0]); !ok || got != f.userA.String() {
		t.Errorf("the link value must survive, got %q (present=%v)", got, ok)
	}
}

// ── 12. Changing Dynamic Link permitted targets ──────────────────────────────

func TestPopulatedMigration_ChangeDynamicLinkTargets_PG(t *testing.T) {
	f := setupPopulated(t)

	t.Run("widening the permitted set", func(t *testing.T) {
		d := popDef()
		for i := range d.Fields {
			if d.Fields[i].Name == "attached_to" {
				d.Fields[i].LinkTargets = []string{"iam_user", "platform_tenant", "business_popcheck"}
			}
		}
		diff := f.diffAgainst(t, d)

		// The permitted-set CHECK changes, which means dropping and recreating
		// a constraint — destructive by the differ's definition, because the
		// window between drop and create accepts anything.
		var found bool
		for _, c := range diff.Changes {
			if strings.Contains(c.Object, "attached_to_type") {
				found = true
			}
		}
		if !found {
			t.Fatalf("a changed target set changes the CHECK and must be reported:\n%s",
				diff.Summary())
		}
	})

	t.Run("narrowing below what rows already reference", func(t *testing.T) {
		// Every seeded row references an iam_user. Removing iam_user from the
		// permitted set makes the existing data violate the new constraint —
		// the polymorphic equivalent of a narrowing.
		d := popDef()
		for i := range d.Fields {
			if d.Fields[i].Name == "attached_to" {
				d.Fields[i].LinkTargets = []string{"platform_tenant"}
			}
		}
		diff := f.diffAgainst(t, d)
		plan := dbschema.BuildMigration(diff, "narrow_targets")

		// Whatever the classification, no live statement may silently drop the
		// old CHECK and install a narrower one.
		for _, c := range plan.Applied {
			if strings.Contains(c.Object, "attached_to_type") {
				t.Errorf("narrowing a polymorphic target set invalidates existing rows and "+
					"must not be applied automatically, got %+v", c)
			}
		}

		// Proof: the narrower constraint cannot be installed over this data.
		_, err := f.pool.Exec(f.ctx, `
ALTER TABLE business_popcheck ADD CONSTRAINT ck_narrow
  CHECK (attached_to_type IN ('platform_tenant'))`)
		if err == nil {
			t.Fatal("every seeded row references an iam_user; a constraint excluding it " +
				"must be rejected")
		}
		t.Logf("confirmed against PostgreSQL: %v", err)
	})
}

// ── 13. The whole thing, end to end: parity, RLS and CRUD afterwards ─────────

// After a generated migration has been applied to a populated database, the
// database must still be a working application database — not merely a
// structurally correct one.
func TestPopulatedMigration_SchemaParityAndCRUDAfterApply_PG(t *testing.T) {
	f := setupPopulated(t)
	before := f.rowCount(t)

	d := popDef()
	d.Fields = append(d.Fields,
		def.FieldDef{Name: "notes", Type: def.FieldTypeLongText, Label: "Notes"},
		def.FieldDef{Name: "priority", Type: def.FieldTypeInt, Label: "Priority",
			IntWidth: 32, Required: true, DefaultSQL: "0"},
	)
	d.Indexes = append(d.Indexes, def.IndexDef{
		Name: "idx_business_popcheck_priority", Columns: []string{"tenant_id", "priority"},
	})

	plan := dbschema.BuildMigration(f.diffAgainst(t, d), "add_notes_and_priority")
	if err := f.apply(t, plan); err != nil {
		t.Fatalf("apply: %v\n\n%s", err, plan.Up)
	}

	t.Run("existing records are preserved", func(t *testing.T) {
		if got := f.rowCount(t); got != before {
			t.Errorf("row count changed from %d to %d", before, got)
		}
		for i, id := range f.rows {
			if _, ok := f.colText(t, "label", id); !ok {
				t.Errorf("row %d (%s) is gone", i, id)
			}
		}
	})

	t.Run("schema parity holds", func(t *testing.T) {
		if after := f.diffAgainst(t, d); !after.Empty() {
			t.Errorf("after applying, metadata and schema must agree:\n%s", after.Summary())
		}
	})

	t.Run("constraints and indexes remain correct", func(t *testing.T) {
		for _, name := range []string{
			"uq_business_popcheck_code",
			"business_popcheck_attached_to_type_check",
			"business_popcheck_attached_to_pair_check",
		} {
			var exists bool
			if err := f.pool.QueryRow(f.ctx,
				`SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = $1
				   AND conrelid = 'business_popcheck'::regclass)`, name).Scan(&exists); err != nil {
				t.Fatalf("check constraint %s: %v", name, err)
			}
			if !exists {
				t.Errorf("pre-existing constraint %q must survive the migration", name)
			}
		}
		// The unique constraint still bites.
		_, err := f.pool.Exec(f.ctx, `
INSERT INTO business_popcheck (tenant_id, code, label, quantity)
VALUES ($1,'A-001','Duplicate code',1)`, f.tenantA)
		if err == nil {
			t.Error("the tenant-scoped unique constraint must still reject a duplicate code")
		}
	})

	t.Run("RLS is still enabled, forced and policied", func(t *testing.T) {
		var enabled, forced bool
		if err := f.pool.QueryRow(f.ctx, `
SELECT c.relrowsecurity, c.relforcerowsecurity FROM pg_class c
  WHERE c.oid = 'business_popcheck'::regclass`).Scan(&enabled, &forced); err != nil {
			t.Fatalf("read RLS state: %v", err)
		}
		if !enabled || !forced {
			t.Errorf("RLS must remain enabled and FORCEd, got enabled=%v forced=%v", enabled, forced)
		}
		var policies int
		if err := f.pool.QueryRow(f.ctx,
			`SELECT count(*) FROM pg_policies WHERE tablename = 'business_popcheck'`).
			Scan(&policies); err != nil {
			t.Fatalf("count policies: %v", err)
		}
		if policies == 0 {
			t.Error("the tenant isolation policy must survive the migration")
		}
	})

	t.Run("normal API CRUD still works, tenant-scoped", func(t *testing.T) {
		// Through the real repository, under the restricted serving role, with
		// the request's own tenant context — the path the application uses.
		reg, err := registry.BuildFrom([]def.EntityDefinition{d, &iamUserDef, &platformTenantDef})
		if err != nil {
			t.Fatalf("BuildFrom: %v", err)
		}
		cs, err := compiler.Compile(reg)
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		// Through a pool whose role RLS actually applies to. The fixture's own
		// pool is TEST_DATABASE_URL's role — superuser AND owner of every
		// table — so RLS never engages on it and a repository built on it
		// returns all four seeded rows under any tenant context. That is what
		// this subtest previously measured.
		restricted := f.restrictedPool(t)
		repo := contribpgx.NewRepository(restricted, cs.ByName["business_popcheck"])
		tctxA := tenant.WithContext(context.Background(),
			tenant.TenantContext{TenantID: f.tenantA})
		tctxB := tenant.WithContext(context.Background(),
			tenant.TenantContext{TenantID: f.tenantB})

		// READ: only tenant A's rows.
		records, _, err := repo.Query(tctxA, nil)
		if err != nil {
			t.Fatalf("query after migration: %v", err)
		}
		if len(records) != 3 {
			codes := make([]string, 0, len(records))
			for _, r := range records {
				codes = append(codes, fmt.Sprint(r.Data["code"]))
			}
			t.Errorf("tenant A seeded 3 rows and must see exactly those, got %d: %v", len(records), codes)
		}

		// And tenant B sees only its own one row through the same pool — the
		// read above is scoped, not merely small.
		recordsB, _, err := repo.Query(tctxB, nil)
		if err != nil {
			t.Fatalf("query as tenant B: %v", err)
		}
		if len(recordsB) != 1 {
			t.Errorf("tenant B seeded 1 row and must see exactly that, got %d", len(recordsB))
		}

		// CREATE, including the new columns.
		var created *def.EntityRecord
		err = repo.WithTx(tctxA, func(txCtx context.Context) error {
			var e error
			created, e = repo.Create(txCtx, driver.CreateInput{Data: map[string]any{
				"code": "A-NEW", "label": "Created after migration",
				"quantity": int64(99), "notes": "a note", "priority": 5,
				"owner": f.userA.String(),
			}})
			return e
		})
		if err != nil {
			t.Fatalf("create after migration: %v", err)
		}

		// UPDATE.
		err = repo.WithTx(tctxA, func(txCtx context.Context) error {
			_, e := repo.Update(txCtx, created.ID, driver.UpdateInput{
				Data: map[string]any{"label": "Updated after migration"},
			})
			return e
		})
		if err != nil {
			t.Fatalf("update after migration: %v", err)
		}
		if got, _ := f.colText(t, "label", created.ID); got != "Updated after migration" {
			t.Errorf("update did not land, got %q", got)
		}

		// DELETE.
		err = repo.WithTx(tctxA, func(txCtx context.Context) error {
			return repo.Delete(txCtx, created.ID, nil)
		})
		if err != nil {
			t.Fatalf("delete after migration: %v", err)
		}
		if _, ok := f.colText(t, "label", created.ID); ok {
			t.Error("the row must be gone")
		}

		// Tenant B's row was never visible to any of it.
		if got := f.rowCount(t); got != before {
			t.Errorf("row count must be back to %d, got %d", before, got)
		}
	})
}

// iamUserDefinitionForPop and platformTenantDefinitionForPop are the real
// definitions, so the compiler resolves this fixture's Link and DynamicLink
// targets against the same entities production uses.
func iamUserDefinitionForPop() def.SystemDefinition        { return iam.UserDefinition }
func platformTenantDefinitionForPop() def.SystemDefinition { return platformtenant.Definition }

// ── 14. The updated_at trigger is part of the schema contract ────────────────

// TestPopulatedMigration_RestoresMissingUpdatedAtTrigger_PG covers the drift
// case the original fixture reproduced by accident: a populated table that has
// an updated_at column but has lost (or never had) the trigger that maintains
// it.
//
// This is a real and quiet defect. The column's DEFAULT now() fires only on
// INSERT, so the table keeps accepting updates and keeps reporting an
// updated_at — one frozen at creation time. Nothing errors. The contract is
// explicit that the column and the trigger travel together: dbschema.BuildTable
// emits the trigger for every entity with updated_at, and
// def.EntityDefinition.NoUpdatedAt documents opting out of the column as also
// omitting "its trg_set_updated_at trigger".
//
// So the planner must detect it, must classify the repair as additive, and the
// repair must actually work — which is asserted here behaviourally, by issuing
// a real UPDATE and watching the timestamp move, not by re-reading the catalog.
func TestPopulatedMigration_RestoresMissingUpdatedAtTrigger_PG(t *testing.T) {
	f := setupPopulated(t)
	d := popDef()

	// Baseline: the fixture is faithful, so there is nothing to repair.
	if diff := f.diffAgainst(t, d); !diff.Empty() {
		t.Fatalf("fixture must start in parity with its definition:\n%s", diff.Summary())
	}

	// Simulate the drift.
	if _, err := f.pool.Exec(f.ctx,
		`DROP TRIGGER trg_set_updated_at ON business_popcheck`); err != nil {
		t.Fatalf("drop the trigger: %v", err)
	}
	if triggerExists(t, f) {
		t.Fatal("the trigger must really be gone before the repair is tested")
	}

	// The planner sees exactly the missing trigger and nothing else.
	plan := dbschema.BuildMigration(f.diffAgainst(t, d), "restore_updated_at_trigger")
	assertPlanIs(t, plan,
		[]planOp{{dbschema.ChangeAddTrigger, dbschema.TriggerSetUpdatedAt}},
		nil, nil,
	)

	// Prove the column is genuinely unmaintained first, so the post-repair
	// assertion is measuring the repair and not a pre-existing behaviour.
	id := f.rows[0]
	beforeBroken, ok := f.colText(t, "updated_at", id)
	if !ok {
		t.Fatal("read updated_at")
	}
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE business_popcheck SET label = 'drifted' WHERE id = $1`, id); err != nil {
		t.Fatalf("update with no trigger: %v", err)
	}
	afterBroken, _ := f.colText(t, "updated_at", id)
	if afterBroken != beforeBroken {
		t.Errorf("without the trigger updated_at must stay frozen, moved %q → %q",
			beforeBroken, afterBroken)
	}

	// Apply the repair.
	if err := f.apply(t, plan); err != nil {
		t.Fatalf("the trigger repair must apply to a populated table: %v\n\n%s", err, plan.Up)
	}
	if !triggerExists(t, f) {
		t.Error("the repair must create the trigger")
	}
	if after := f.diffAgainst(t, d); !after.Empty() {
		t.Errorf("after the repair, metadata and schema must agree:\n%s", after.Summary())
	}

	// The real proof: an UPDATE now moves updated_at.
	beforeFixed, _ := f.colText(t, "updated_at", id)
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE business_popcheck SET label = 'repaired' WHERE id = $1`, id); err != nil {
		t.Fatalf("update after repair: %v", err)
	}
	afterFixed, _ := f.colText(t, "updated_at", id)
	if afterFixed == beforeFixed {
		t.Errorf("after the repair an UPDATE must advance updated_at, it stayed %q", afterFixed)
	} else {
		t.Logf("updated_at advanced %q → %q", beforeFixed, afterFixed)
	}

	// The repair touched nothing else.
	var newer bool
	if err := f.pool.QueryRow(f.ctx,
		`SELECT updated_at > created_at FROM business_popcheck WHERE id = $1`, id).Scan(&newer); err != nil {
		t.Fatalf("compare timestamps: %v", err)
	}
	if !newer {
		t.Error("updated_at must now be later than created_at for an updated row")
	}
}

// triggerExists reports whether business_popcheck carries the updated_at
// trigger, read from the catalog as the table owner.
func triggerExists(t *testing.T, f *popFixture) bool {
	t.Helper()
	var exists bool
	if err := f.pool.QueryRow(f.ctx, `
SELECT EXISTS (
  SELECT 1 FROM pg_trigger
  WHERE tgrelid = 'business_popcheck'::regclass
    AND tgname = $1 AND NOT tgisinternal
)`, dbschema.TriggerSetUpdatedAt).Scan(&exists); err != nil {
		t.Fatalf("check trigger: %v", err)
	}
	return exists
}

// ── 15. Tenant isolation through the real repository ─────────────────────────

// TestPopulatedMigration_TenantIsolationThroughRepository_PG pins the
// behaviour whose absence produced the original "tenant A sees 4 rows"
// failure: that a repository running under a role RLS applies to cannot read,
// update or delete another tenant's rows, and that a create is stamped with
// the authenticated tenant rather than whatever the caller asked for.
//
// The earlier failure was not a tenant leak — it was a test connected as the
// superuser/table-owner, for whom RLS never engages. That makes this test's
// own premise the thing most worth guarding, so restrictedPool asserts the
// role is non-superuser, non-BYPASSRLS and not the table owner before any
// isolation claim is made through it.
func TestPopulatedMigration_TenantIsolationThroughRepository_PG(t *testing.T) {
	f := setupPopulated(t)
	d := popDef()

	reg, err := registry.BuildFrom([]def.EntityDefinition{d, &iamUserDef, &platformTenantDef})
	if err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}
	cs, err := compiler.Compile(reg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	repo := contribpgx.NewRepository(f.restrictedPool(t), cs.ByName["business_popcheck"])

	tctxA := tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: f.tenantA})
	tctxB := tenant.WithContext(context.Background(), tenant.TenantContext{TenantID: f.tenantB})

	// Identify tenant B's row from ground truth (owner connection), so the
	// test targets a row it knows exists rather than one it discovered through
	// the very path under test.
	var bRowID uuid.UUID
	if err := f.pool.QueryRow(f.ctx,
		`SELECT id FROM business_popcheck WHERE tenant_id = $1`, f.tenantB).Scan(&bRowID); err != nil {
		t.Fatalf("locate tenant B's row: %v", err)
	}

	t.Run("each tenant sees only its own rows", func(t *testing.T) {
		a, _, err := repo.Query(tctxA, nil)
		if err != nil {
			t.Fatalf("query as A: %v", err)
		}
		if len(a) != 3 {
			t.Errorf("tenant A must see its 3 rows, got %d", len(a))
		}
		for _, r := range a {
			if id := fmt.Sprint(r.Data["id"]); id == bRowID.String() {
				t.Errorf("tenant A must not see tenant B's row %s", bRowID)
			}
		}
		b, _, err := repo.Query(tctxB, nil)
		if err != nil {
			t.Fatalf("query as B: %v", err)
		}
		if len(b) != 1 {
			t.Errorf("tenant B must see its 1 row, got %d", len(b))
		}
	})

	t.Run("tenant A cannot read tenant B's row by id", func(t *testing.T) {
		rec, err := repo.Get(tctxA, bRowID)
		if err == nil && rec != nil {
			t.Errorf("tenant A retrieved tenant B's row %s", bRowID)
		}
	})

	t.Run("tenant A cannot update tenant B's row", func(t *testing.T) {
		_ = repo.WithTx(tctxA, func(txCtx context.Context) error {
			_, uerr := repo.Update(txCtx, bRowID, driver.UpdateInput{
				Data: map[string]any{"label": "cross-tenant write"},
			})
			return uerr
		})
		// Whether it errors or reports zero rows affected, the stored value
		// must be unchanged — asserted from the owner connection.
		var label string
		if err := f.pool.QueryRow(f.ctx,
			`SELECT label FROM business_popcheck WHERE id = $1`, bRowID).Scan(&label); err != nil {
			t.Fatalf("re-read tenant B's row: %v", err)
		}
		if label == "cross-tenant write" {
			t.Errorf("tenant A modified tenant B's row: label is now %q", label)
		}
	})

	t.Run("tenant A cannot delete tenant B's row", func(t *testing.T) {
		_ = repo.WithTx(tctxA, func(txCtx context.Context) error {
			return repo.Delete(txCtx, bRowID, nil)
		})
		var stillThere bool
		if err := f.pool.QueryRow(f.ctx,
			`SELECT EXISTS (SELECT 1 FROM business_popcheck WHERE id = $1)`, bRowID).Scan(&stillThere); err != nil {
			t.Fatalf("re-check tenant B's row: %v", err)
		}
		if !stillThere {
			t.Error("tenant A deleted tenant B's row")
		}
	})

	t.Run("create is stamped with the authenticated tenant, not the supplied one", func(t *testing.T) {
		var created *def.EntityRecord
		err := repo.WithTx(tctxA, func(txCtx context.Context) error {
			var e error
			created, e = repo.Create(txCtx, driver.CreateInput{Data: map[string]any{
				"code": "A-STAMP", "label": "tenant stamping", "quantity": int64(1),
				// A hostile client asking to plant a row in tenant B.
				"tenant_id": f.tenantB.String(),
			}})
			return e
		})
		if err != nil {
			// Refusing the write outright is an equally correct answer; what
			// must never happen is accepting it as tenant B's.
			t.Logf("create with a client-supplied tenant_id was refused: %v", err)
			return
		}
		var storedTenant uuid.UUID
		if qerr := f.pool.QueryRow(f.ctx,
			`SELECT tenant_id FROM business_popcheck WHERE id = $1`, created.ID).Scan(&storedTenant); qerr != nil {
			t.Fatalf("read back the created row: %v", qerr)
		}
		if storedTenant != f.tenantA {
			t.Errorf("create must stamp the authenticated tenant %s, stored %s",
				f.tenantA, storedTenant)
		}
	})
}

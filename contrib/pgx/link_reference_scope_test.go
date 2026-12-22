package pgx_test

// Tenant-scoped validation of Link and LinkList values on write.
//
// The hole: a Link column is a uuid with a foreign key, and PostgreSQL
// evaluates an FK check with row-level security BYPASSED — necessarily, since
// an FK must see the whole referenced table to be sound. In a shared-schema
// multi-tenant database that makes the FK no tenant check at all. A tenant-A
// caller could POST `{"owner": "<a tenant-B user id>"}` and the row was
// accepted, because the only thing standing between the request and the
// foreign table was a constraint that deliberately ignores RLS.
//
// These tests drive the repository directly, under the real non-superuser
// awo_app role, because that is the layer that now closes it — not a handler,
// not an optionally-wired resolver. A check that only runs when some
// component was passed in is a check you cannot rely on.

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"awo.so/awo/compiler"
	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/def"
	"awo.so/awo/driver"
	"awo.so/awo/platform/iam"
	"awo.so/awo/registry"
	"awo.so/awo/runtime"
	testdb "awo.so/awo/testutil/db"
)

// linkScopeDef references iam_user both singly (Link) and as a list
// (LinkList), so one setup covers both reference shapes.
func linkScopeDef() *def.SystemDefinition {
	return &def.SystemDefinition{
		Name:        "linkscope",
		Module:      "business",
		Label:       "Link Scope",
		LabelPlural: "Link Scopes",
		Fields: []def.FieldDef{
			{Name: "title", Type: def.FieldTypeData, Label: "Title", Required: true, MaxLen: 100},
			{Name: "owner", Type: def.FieldTypeLink, Label: "Owner", LinkTarget: "iam_user"},
			{Name: "watchers", Type: def.FieldTypeLinkList, Label: "Watchers", LinkTarget: "iam_user"},
		},
	}
}

const linkScopeDDL = `
CREATE TABLE IF NOT EXISTS business_linkscope (
    id            uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid         NOT NULL,
    created_at    timestamptz  NOT NULL DEFAULT NOW(),
    updated_at    timestamptz  NOT NULL DEFAULT NOW(),
    title         varchar(100) NOT NULL,
    owner         uuid         REFERENCES iam_user(id),
    watchers      uuid[],
    custom_fields jsonb        NOT NULL DEFAULT '{}',
    row_version bigint NOT NULL DEFAULT 1
);
ALTER TABLE business_linkscope ENABLE ROW LEVEL SECURITY;
ALTER TABLE business_linkscope FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON business_linkscope
    USING (tenant_id = current_tenant_id());
GRANT SELECT, INSERT, UPDATE, DELETE ON business_linkscope TO awo_app;
`

type linkScopeFixture struct {
	repo    *contribpgx.Repository
	ctx     context.Context
	userA   uuid.UUID
	userA2  uuid.UUID
	userB   uuid.UUID
	tenantA uuid.UUID
}

func setupLinkScope(t *testing.T) *linkScopeFixture {
	t.Helper()

	pool := testdb.SetupTestDB(t)
	testdb.InstallTenantLifecycle(t, pool)

	userSQL, err := os.ReadFile(filepath.Join("..", "..", "platform", "iam", "migrations", "001_iam_user.up.sql"))
	require.NoError(t, err)
	testdb.ApplySQL(t, pool, string(userSQL))
	testdb.ApplySQL(t, pool, `GRANT SELECT, UPDATE ON iam_user TO `+testdb.AppRole+`;`)
	testdb.ApplySQL(t, pool, linkScopeDDL)

	tenantA := testdb.CreateTenant(t, pool, "ACTIVE")
	tenantB := testdb.CreateTenant(t, pool, "ACTIVE")

	userA, userA2, userB := uuid.New(), uuid.New(), uuid.New()
	for _, u := range []struct {
		id     uuid.UUID
		tenant uuid.UUID
		email  string
	}{
		{userA, tenantA, "a@test.local"},
		{userA2, tenantA, "a2@test.local"},
		{userB, tenantB, "b@test.local"},
	} {
		testdb.ApplySQL(t, pool, `INSERT INTO iam_user (id, tenant_id, email, full_name) VALUES ('`+
			u.id.String()+`', '`+u.tenant.String()+`', '`+u.email+`', 'User');`)
	}

	reg, err := registry.BuildFrom([]def.EntityDefinition{linkScopeDef(), &iam.UserDefinition})
	require.NoError(t, err)
	schema, err := compiler.Compile(reg)
	require.NoError(t, err)
	es := schema.ByName["business_linkscope"]
	require.NotNil(t, es)

	testdb.ActivateTenant(t, pool, tenantA)

	return &linkScopeFixture{
		repo:    contribpgx.NewRepository(pool, es),
		ctx:     testdb.WithTenant(context.Background(), tenantA),
		userA:   userA,
		userA2:  userA2,
		userB:   userB,
		tenantA: tenantA,
	}
}

// create runs a repository Create inside the repository's own transaction,
// the way EntityService does in production.
//
// The transaction is required, not stylistic: this fixture installs the
// PRODUCTION set_tenant_context (InstallTenantLifecycle), which sets the
// tenant GUC transaction-locally. An autocommit INSERT therefore carries no
// tenant context at all and RLS fails closed — which would make every
// "accepted" assertion below pass for the wrong reason, or fail for one.
func (f *linkScopeFixture) create(data map[string]any) (*def.EntityRecord, error) {
	var rec *def.EntityRecord
	err := f.repo.WithTx(f.ctx, func(txCtx context.Context) error {
		var txErr error
		rec, txErr = f.repo.Create(txCtx, driver.CreateInput{Data: data})
		return txErr
	})
	return rec, err
}

// update runs a repository Update inside a transaction, for the same reason.
func (f *linkScopeFixture) update(id uuid.UUID, data map[string]any) error {
	return f.repo.WithTx(f.ctx, func(txCtx context.Context) error {
		_, txErr := f.repo.Update(txCtx, id, driver.UpdateInput{Data: data})
		return txErr
	})
}

func TestLinkReferences_PG_SameTenantReferenceIsAccepted(t *testing.T) {
	f := setupLinkScope(t)

	rec, err := f.create(map[string]any{
		"title": "ok",
		"owner": f.userA.String(),
	})
	require.NoError(t, err, "a reference to a record in the caller's own tenant must be accepted — "+
		"a check that fails closed for everyone hides the bug as 'no leak' while breaking the feature")
	require.NotNil(t, rec)
}

func TestLinkReferences_PG_CrossTenantReferenceIsRefused(t *testing.T) {
	f := setupLinkScope(t)

	_, err := f.create(map[string]any{
		"title": "cross tenant",
		"owner": f.userB.String(), // exists, and its id is known — but not in this tenant
	})
	require.Error(t, err, "a Link value naming another tenant's record must be refused; "+
		"the foreign key cannot refuse it, because PostgreSQL evaluates FK checks with RLS bypassed")

	var ve *runtime.ValidationError
	require.ErrorAs(t, err, &ve, "the refusal must be a field-level validation error (HTTP 422), "+
		"not a foreign-key or RLS error surfacing as a 500")
	assert.Contains(t, ve.Fields, "owner", "the error must name the offending field: %v", ve.Fields)

	// And nothing was written.
	n, err := f.repo.Count(f.ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n, "a refused create must leave no row behind")
}

func TestLinkReferences_PG_CrossTenantReferenceIsRefusedOnUpdate(t *testing.T) {
	f := setupLinkScope(t)

	rec, err := f.create(map[string]any{"title": "ok", "owner": f.userA.String()})
	require.NoError(t, err)

	err = f.update(rec.ID, map[string]any{"owner": f.userB.String()})
	require.Error(t, err, "re-pointing a Link at another tenant's record must be refused too")

	var ve *runtime.ValidationError
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Fields, "owner")

	// The stored reference is unchanged.
	after, err := f.repo.Get(f.ctx, rec.ID)
	require.NoError(t, err)
	assert.Equal(t, f.userA.String(), fmtLinkValue(after.Data["owner"]),
		"a refused update must leave the original reference in place")
}

func TestLinkReferences_PG_LinkListIsCheckedElementByElement(t *testing.T) {
	f := setupLinkScope(t)

	t.Run("all in-tenant elements are accepted", func(t *testing.T) {
		_, err := f.create(map[string]any{
			"title":    "watchers ok",
			"watchers": []any{f.userA.String(), f.userA2.String()},
		})
		require.NoError(t, err)
	})

	t.Run("one cross-tenant element fails the whole field", func(t *testing.T) {
		_, err := f.create(map[string]any{
			"title":    "watchers bad",
			"watchers": []any{f.userA.String(), f.userB.String()},
		})
		require.Error(t, err, "a cross-tenant id must not ride along with a legitimate one")

		var ve *runtime.ValidationError
		require.ErrorAs(t, err, &ve)
		assert.Contains(t, ve.Fields, "watchers")
	})
}

func TestLinkReferences_PG_NonexistentReferenceIsRefusedAsValidation(t *testing.T) {
	f := setupLinkScope(t)

	// A uuid that exists nowhere. The foreign key would also reject this, but
	// as a constraint violation rather than a field-level error — the client
	// gets "owner references a record that does not exist", naming the field.
	_, err := f.create(map[string]any{"title": "dangling", "owner": uuid.New().String()})
	require.Error(t, err)
	var ve *runtime.ValidationError
	require.ErrorAs(t, err, &ve)
	assert.Contains(t, ve.Fields, "owner")
}

func TestLinkReferences_PG_MalformedReferenceIsRefusedWithoutReachingSQL(t *testing.T) {
	f := setupLinkScope(t)

	_, err := f.create(map[string]any{"title": "bad id", "owner": "not-a-uuid"})
	require.Error(t, err)
	var ve *runtime.ValidationError
	require.ErrorAs(t, err, &ve, "an unparseable id must be a 422 naming the field, not a database type error")
	assert.Contains(t, ve.Fields, "owner")
}

func TestLinkReferences_PG_NullAndAbsentReferencesArePermitted(t *testing.T) {
	f := setupLinkScope(t)

	t.Run("absent", func(t *testing.T) {
		_, err := f.create(map[string]any{"title": "no owner"})
		require.NoError(t, err, "an optional Link left out entirely must not be judged")
	})
	t.Run("explicit null", func(t *testing.T) {
		_, err := f.create(map[string]any{"title": "null owner", "owner": nil})
		require.NoError(t, err, "clearing an optional Link must remain possible")
	})
}

// fmtLinkValue normalises a scanned Link value for comparison: contrib/pgx
// scans a Link column into a typed uuid destination, but a hand-built record
// may carry a string.
func fmtLinkValue(v any) string {
	switch t := v.(type) {
	case uuid.UUID:
		return t.String()
	case string:
		return t
	default:
		return ""
	}
}

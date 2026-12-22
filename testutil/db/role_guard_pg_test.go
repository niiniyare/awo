package db_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	contribpgx "awo.so/awo/contrib/pgx"
	"awo.so/awo/testutil/db"
)

// A PostgreSQL superuser, and any role holding BYPASSRLS, ignores row-level
// security entirely — FORCE ROW LEVEL SECURITY does not change that. A
// tenant-isolation test running as such a role passes whether or not the
// policy it claims to prove exists. These tests cover the guard that makes
// that condition an error instead of a false pass.

// TestAssertRLSEnforcingRole_RejectsSuperuser proves the guard fires on the
// session SetupTestDB hands back before any SET ROLE: the owner role that
// created the schema is the superuser this whole mechanism exists to avoid.
func TestAssertRLSEnforcingRole_RejectsSuperuser(t *testing.T) {
	pool := db.SetupTestDB(t)

	// No ActivateTenant: the session is still the connecting (owner) role.
	var isSuper bool
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&isSuper))
	if !isSuper {
		t.Skip("connecting role is not a superuser — nothing to assert here")
	}

	err := db.AssertRLSEnforcingRole(context.Background(), pool)
	require.Error(t, err, "guard must reject a superuser session")
	assert.Contains(t, err.Error(), "superuser")
}

// TestAssertRLSEnforcingRole_RejectsBypassRLS covers the other half, which a
// NOSUPERUSER role can still hold. The role is created and dropped here so the
// check runs against a genuinely privileged role rather than a stub.
func TestAssertRLSEnforcingRole_RejectsBypassRLS(t *testing.T) {
	pool := db.SetupTestDB(t)
	ctx := context.Background()
	q := contribpgx.NewPoolQuerier(pool)

	const role = "awo_test_bypassrls_guard"
	_, err := q.ExecSQL(ctx, fmt.Sprintf(
		`DO $$ BEGIN
		   IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%s') THEN
		     CREATE ROLE %s NOLOGIN NOSUPERUSER BYPASSRLS;
		   END IF;
		 END $$;`, role, role))
	if err != nil {
		t.Skipf("cannot create a BYPASSRLS role as this user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = q.ExecSQL(ctx, "RESET ROLE")
		_, _ = q.ExecSQL(ctx, fmt.Sprintf("DROP ROLE IF EXISTS %s", role))
	})

	_, err = q.ExecSQL(ctx, fmt.Sprintf("GRANT %s TO CURRENT_USER", role))
	require.NoError(t, err)
	_, err = q.ExecSQL(ctx, fmt.Sprintf("SET ROLE %s", role))
	require.NoError(t, err)

	err = db.AssertRLSEnforcingRole(ctx, pool)
	require.Error(t, err, "guard must reject a BYPASSRLS session")
	assert.Contains(t, err.Error(), "BYPASSRLS")
}

// TestActivateTenant_LeavesRLSEnforcingRole is the positive case: the role the
// harness actually switches to must satisfy the guard, so every PostgreSQL
// test that calls ActivateTenant is genuinely subject to RLS.
func TestActivateTenant_LeavesRLSEnforcingRole(t *testing.T) {
	pool := db.SetupTestDB(t)
	db.InstallTenantLifecycle(t, pool)
	tenantID := db.CreateTenant(t, pool, "ACTIVE")

	db.ActivateTenant(t, pool, tenantID)

	require.NoError(t,
		db.AssertRLSEnforcingRole(context.Background(), pool),
		"the role ActivateTenant switches to must be subject to RLS")
}

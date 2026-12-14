// Package generator derives SQL migration files from a [compiler.CompiledSchema].
//
// # Relationship to dbschema
//
// This package no longer decides what entity metadata means in PostgreSQL. It
// is a thin file-layout adapter over [awo.so/awo/dbschema], which owns the
// single mapping from compiled metadata to schema objects and renders the DDL.
//
// That split is not cosmetic. Until Sprint 3 this package carried its own,
// divergent copy of the mapping, and the two disagreed with the applied schema
// in ways that made its output unusable: it omitted the `custom_fields` column
// every read of every system entity selects, emitted a global `UNIQUE (col)`
// where the real schema has `UNIQUE (tenant_id, col)` (both wrong for a
// multi-tenant database and a cross-tenant existence oracle), attached an
// AFTER-INSERT audit trigger to a stub function that ADR-019 had already
// removed in favour of the Go TransactionalWriter, and redefined
// `current_tenant_id()`, `set_tenant_context()` and the updated_at trigger
// function under names nothing else used. Having one mapping is what makes
// "metadata is authoritative for the schema" a statement about the system
// rather than about one package.
//
// What stays here: the file naming and ordering a migration set needs, and the
// exported infrastructure-SQL helpers that test fixtures install verbatim so
// they exercise the production tenant/org context functions rather than a
// hand-maintained re-implementation.
//
// Usage:
//
//	plan, err := generator.Generate(schema, generator.Options{})
//	if err != nil { ... }
//	for _, f := range plan.Files {
//	    os.WriteFile(filepath.Join(dir, f.Name+".sql"), []byte(f.SQL), 0o644)
//	}
package generator

import (
	"fmt"
	"strings"

	"awo.so/awo/compiler"
	"awo.so/awo/dbschema"
)

// Plan is the ordered list of migration files to be written.
// Files are ordered so that a referenced table is created before the table
// whose foreign key points at it.
type Plan struct {
	Files []MigrationFile
}

// MigrationFile is a single named SQL migration file.
type MigrationFile struct {
	// Name is the filename without extension (e.g. "000002_finance_invoice").
	Name string
	// SQL is the full DDL content to write.
	SQL string
}

// Options configures the generator.
type Options struct {
	// MigrationDir is where .sql files will be written (default: "db/migrations").
	MigrationDir string
	// StartSeq is the starting sequence number for file naming (default: 1).
	StartSeq int
	// ServingRole is the restricted role granted DML on each generated table.
	// Empty uses dbschema.DefaultServingRole; "-" emits no grants.
	ServingRole string
}

// Generate derives a migration Plan from a CompiledSchema.
//
// The first file documents the bootstrap prerequisites; one file per system
// entity table follows, in dependency-safe order. Entities are skipped when
// they have no generated table of their own: custom (JSONB) entities share
// `custom_entity_records`, and entities marked
// [def.SystemDefinition.ExternalSchema] have a hand-maintained table.
func Generate(schema *compiler.CompiledSchema, opts Options) (*Plan, error) {
	if opts.StartSeq <= 0 {
		opts.StartSeq = 1
	}

	desired, err := dbschema.Build(schema, dbschema.Options{ServingRole: opts.ServingRole})
	if err != nil {
		return nil, fmt.Errorf("generator: %w", err)
	}

	plan := &Plan{}
	seq := opts.StartSeq

	plan.Files = append(plan.Files, MigrationFile{
		Name: fmt.Sprintf("%06d_awo_prerequisites", seq),
		SQL:  prerequisitesSQL(),
	})
	seq++

	for _, name := range desired.CreateOrder() {
		plan.Files = append(plan.Files, MigrationFile{
			Name: fmt.Sprintf("%06d_%s", seq, name),
			SQL:  dbschema.CreateTableSQL(desired.Table(name)),
		})
		seq++
	}
	return plan, nil
}

// prerequisitesSQL documents — and does not redefine — what generated entity
// DDL depends on.
//
// Every generated table references objects this file deliberately does not
// create: the extensions, `current_tenant_id()` (called by the tenant
// isolation policy), `set_updated_at()` (called by the updated_at trigger) and
// `platform_tenant` (the target of every tenant_id foreign key). They belong
// to migration/bootstrap and platform/tenant, which run first.
//
// The previous version of this file created its own copies of all of them,
// under different names, so a database built from generated migrations had two
// sets of tenant-context functions and an audit trigger pointing at a stub.
// Naming the dependency is correct; satisfying it twice is not.
func prerequisitesSQL() string {
	return strings.TrimSpace(`
-- AWO Framework: prerequisites for the generated entity DDL that follows.
--
-- This file creates nothing. The objects below are owned by the framework's
-- own migrations and must already be applied:
--
--   migration/bootstrap/001_extensions      uuid-ossp, pgcrypto, btree_gist
--   migration/bootstrap/002_utilities       set_tenant_context(), current_tenant_id(),
--                                           set_updated_at(), awo_naming_series
--   migration/bootstrap/003_trigram_extension  pg_trgm (every generated
--                                           trigram index needs gin_trgm_ops)
--   platform/tenant/001_platform_tenant     the table every tenant_id column
--                                           references
--
-- Apply them with "awo migrate up" before applying anything generated here.
-- Generated DDL references these objects on purpose rather than redefining
-- them: a second definition is a second source of truth, and the two drift.

SELECT 1;
`) + "\n"
}

// TenantContextSQL returns the DDL for current_tenant_id() and
// set_tenant_context() — the two functions that together form the single RLS
// tenant-enforcement point (docs/04-multitenancy/RLS_SPEC.md,
// docs/04-multitenancy/TENANT_LIFECYCLE.md §5). It is exported so that any
// caller needing the *real* production tenant-context functions — not a
// hand-maintained re-implementation that could silently drift from this one
// and enforce something weaker — can install them verbatim. testutil/db uses
// this for tests that exercise tenant-lifecycle enforcement (see
// testutil/db.InstallTenantLifecycle).
func TenantContextSQL() string {
	return strings.TrimSpace(`
-- current_tenant_id() reads the connection-level tenant context set by set_tenant_context().
CREATE OR REPLACE FUNCTION current_tenant_id() RETURNS uuid AS $$
BEGIN
    RETURN current_setting('awo.tenant_id', true)::uuid;
EXCEPTION WHEN OTHERS THEN
    RETURN NULL;
END;
$$ LANGUAGE plpgsql STABLE;

-- set_tenant_context(tenant_id) is the single RLS enforcement point. It MUST
-- be called before any tenant-scoped query. It validates the tenant exists
-- and is ACTIVE (raising P0001/P0002 otherwise) before setting the
-- connection-level tenant context for RLS. Never call set_config('awo.tenant_id', ...)
-- directly — that bypasses tenant existence/status validation.
--
-- DROP the text-typed overload first: some callers (older migrations, test
-- harnesses) may have installed a simplified set_tenant_context(text) that
-- performs no validation. Leaving both overloads in place would make
-- function resolution for an unknown-type parameter ambiguous or, worse,
-- silently prefer the unvalidated one.
DROP FUNCTION IF EXISTS set_tenant_context(text);

CREATE OR REPLACE FUNCTION set_tenant_context(p_tenant_id uuid) RETURNS void AS $$
DECLARE
    v_status text;
BEGIN
    SELECT status INTO v_status FROM platform_tenant WHERE id = p_tenant_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'tenant_not_found: %', p_tenant_id
            USING ERRCODE = 'P0001';
    END IF;

    IF v_status != 'ACTIVE' THEN
        RAISE EXCEPTION 'tenant_not_active: % (status=%)', p_tenant_id, v_status
            USING ERRCODE = 'P0002';
    END IF;

    PERFORM set_config('awo.tenant_id', p_tenant_id::text, true);
END;
$$ LANGUAGE plpgsql;
`)
}

// OrgContextSQL returns the DDL for set_org_context() and current_org_id() —
// the organisation-scope counterpart to TenantContextSQL. Exported for the
// same reason: callers that need to exercise real ScopeOrganization RLS
// policies (e.g. tests) should install the actual production functions,
// not a hand-copied restatement of them.
func OrgContextSQL() string {
	return strings.TrimSpace(`
-- set_org_context(org_id) sets the connection-level organization context for RLS.
-- Call after set_tenant_context when org-scoped entities are accessed.
CREATE OR REPLACE FUNCTION set_org_context(p_org_id uuid) RETURNS void AS $$
BEGIN
    PERFORM set_config('awo.org_id', p_org_id::text, true);
END;
$$ LANGUAGE plpgsql;

-- current_org_id() reads the connection-level org context set by set_org_context().
CREATE OR REPLACE FUNCTION current_org_id() RETURNS uuid AS $$
BEGIN
    RETURN current_setting('awo.org_id', true)::uuid;
EXCEPTION WHEN OTHERS THEN
    RETURN NULL;
END;
$$ LANGUAGE plpgsql STABLE;
`)
}

// OrgPathSQL returns the DDL for current_org_path() — the materialized-path
// lookup used by ScopeOrganizationTree RLS policies. Exported for the same
// reason as OrgContextSQL: callers exercising real ScopeOrganizationTree RLS
// (e.g. tests) should install the actual production function.
func OrgPathSQL() string {
	return strings.TrimSpace(`
-- current_org_path() returns the materialized path of the current organization context.
-- Used by ScopeOrganizationTree RLS policies. Path format: "/parent-id/self-id/".
CREATE OR REPLACE FUNCTION current_org_path() RETURNS text LANGUAGE sql STABLE AS $$
    SELECT path FROM platform_organization
    WHERE id = current_org_id()
$$;
`)
}

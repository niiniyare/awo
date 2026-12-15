-- Backfill: platform schemas for databases migrated before those modules were registered.
--
-- WHY THIS EXISTS
--
-- golang-migrate tracks a single integer watermark in schema_migrations, not a
-- ledger of applied migrations. It applies only versions STRICTLY GREATER than
-- the stored version. The settings, flags, metadata, registry and organization
-- modules were registered during Phase 0 at priorities 21-26, so they produce
-- versions 21001-26002 — all BELOW the 40002 watermark a database migrated
-- before Phase 0 already carries. On such a database `migrate up` reports
-- "up complete", exits 0, and creates none of their tables. Verified against a
-- live PostgreSQL 18.7 database forced to 40002: all five tables stayed absent.
--
-- This migration is registered at priority 50, so its version (50001) is above
-- every pre-existing watermark and `migrate up` therefore always reaches it.
--
-- WHAT IT DOES
--
-- It re-applies the five modules' own forward SQL. On a database that already
-- has those schemas (any fresh install, where versions 21001-26002 ran in the
-- normal order) every statement is a no-op. On a database that skipped them,
-- it creates them.
--
-- WHY RE-APPLYING IS SAFE
--
-- Not merely because tables use CREATE TABLE IF NOT EXISTS. Every statement
-- class in the copied SQL is individually idempotent:
--
--   CREATE EXTENSION   IF NOT EXISTS
--   CREATE TABLE       IF NOT EXISTS (carries its own constraints inline, so
--                      constraints cannot drift apart from their table)
--   CREATE INDEX       IF NOT EXISTS
--   CREATE POLICY      preceded by DROP POLICY IF EXISTS, so the policy is
--                      re-declared to exactly the definition below rather than
--                      erroring on conflict or silently keeping an older one
--   CREATE TRIGGER     preceded by DROP TRIGGER IF EXISTS, same reasoning
--   ALTER TABLE ...    ENABLE / FORCE ROW LEVEL SECURITY are no-ops when the
--                      setting already holds
--
-- There are no ALTER TABLE ADD COLUMN, no destructive statements, and no
-- data manipulation anywhere below.
--
-- Because golang-migrate executes a migration body as a single implicit
-- transaction, a failure part-way through rolls the whole step back rather
-- than leaving a half-built schema (the version is then marked dirty, which
-- blocks further migration until an operator resolves it).
--
-- HOW THIS FILE IS MAINTAINED
--
-- It is a verbatim concatenation of the nine source files listed in the
-- "source:" banners below, in dependency order. Do NOT hand-edit it: edit the
-- module's own migration and regenerate. TestBackfill_IsVerbatimConcatenationOfSources
-- (migration/backfill/backfill_test.go) recomputes this concatenation and fails
-- on any drift, so the copy cannot silently diverge from the originals.


-- ===== source: platform/settings/migrations/001_platform_setting.up.sql =====

-- platform_setting: hierarchical key-value configuration.
-- RLS enabled — tenant-scoped. System-scope records have scope_ref empty
-- and are visible to all tenants (read-only via seeded data).
--
-- Requires pg_trgm for the trigram index below; created here (not in
-- migration/bootstrap/001_extensions.up.sql, which is already-applied in
-- every existing environment and must not be retroactively changed) since
-- this is a brand-new, never-applied migration.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE IF NOT EXISTS platform_setting (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    namespace   varchar(100) NOT NULL,     -- e.g. "finance.naming_series"
    key         varchar(100) NOT NULL,
    scope       varchar(20)  NOT NULL DEFAULT 'tenant'
                    CHECK (scope IN ('system','tenant','branch')),
    scope_ref   varchar(36)  NOT NULL DEFAULT '',
    value       jsonb,
    value_type  varchar(20)  NOT NULL DEFAULT 'string'
                    CHECK (value_type IN ('string','number','boolean','json')),
    description varchar(1024),
    created_at  timestamptz  NOT NULL DEFAULT now(),
    updated_at  timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT platform_setting_unique UNIQUE (namespace, key, scope, scope_ref)
);

ALTER TABLE platform_setting ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_setting FORCE ROW LEVEL SECURITY;

-- Read visibility and write authority are deliberately two separate policies.
--
-- The original single policy here was
--     USING (scope = 'system' OR scope_ref = current_tenant_id()::text OR scope_ref = '')
-- which, because a permissive policy's USING expression is also used as its
-- WITH CHECK expression when no WITH CHECK is given, granted every tenant
-- *write* access to every system-scope row and to any row with a blank
-- scope_ref. Empirically confirmed against PostgreSQL 18 with a restricted
-- NOBYPASSRLS role during Phase 0 verification: a tenant could UPDATE the
-- shared system-scope row, and INSERT new rows with scope='system' or
-- scope_ref='' that every other tenant then reads. Since platform_setting
-- drives things like naming-series prefixes and tax rates, that is a
-- cross-tenant write path, not merely over-broad visibility.
--
-- The table's own documentation above always said system-scope settings are
-- "read-only via seeded data" — these two policies implement that intent.
-- System-scope rows are seeded by migrations, which run as the privileged
-- migration role; a serving role (NOSUPERUSER NOBYPASSRLS, enforced by
-- bootstrap.validateServingRole) can read them but never write them.

-- Read: the tenant's own rows, plus shared system-scope rows.
DROP POLICY IF EXISTS tenant_read ON platform_setting;
CREATE POLICY tenant_read ON platform_setting
    FOR SELECT
    USING (scope = 'system' OR scope_ref = current_tenant_id()::text);

-- Write: the tenant's own rows only. Never system scope, and never a blank
-- scope_ref (which would make the row visible to every tenant).
DROP POLICY IF EXISTS tenant_write ON platform_setting;
CREATE POLICY tenant_write ON platform_setting
    FOR ALL
    USING (scope <> 'system' AND scope_ref = current_tenant_id()::text)
    WITH CHECK (scope <> 'system' AND scope_ref = current_tenant_id()::text);

CREATE INDEX IF NOT EXISTS platform_setting_ns_key_idx  ON platform_setting (namespace, key);
CREATE INDEX IF NOT EXISTS platform_setting_scope_idx   ON platform_setting (scope, scope_ref);
CREATE INDEX IF NOT EXISTS platform_setting_key_trgm    ON platform_setting USING GIN (key gin_trgm_ops);


-- ===== source: platform/flags/migrations/001_platform_feature_flag.up.sql =====

-- platform_feature_flag: system-wide flag definitions.
-- No RLS — global table (platform_admin scope).
CREATE TABLE IF NOT EXISTS platform_feature_flag (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    key                 varchar(100) NOT NULL UNIQUE,
    label               varchar(255),
    description         varchar(1024),
    default_enabled     boolean NOT NULL DEFAULT false,
    enabled             boolean NOT NULL DEFAULT false,
    rollout_percentage  integer NOT NULL DEFAULT 0
                            CHECK (rollout_percentage BETWEEN 0 AND 100),
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now()
);

-- platform_flag_tenant_override: per-tenant flag overrides.
-- RLS enabled — tenant-scoped.
--
-- This table used to have NO tenant_id column and a RLS policy of
-- "USING (true)" — i.e. RLS was nominally "enabled" but enforced nothing at
-- all; every tenant could read and write every other tenant's feature-flag
-- overrides. TenantOverrideDefinition (platform/flags/definition.go) has no
-- explicit Scope, so it defaults to ScopeTenant (ADR-022) and the generator
-- (generator/generator.go generateEntitySQL) would emit a real tenant_id
-- column + "tenant_id = current_tenant_id()" policy for it — this
-- hand-written migration had drifted out of sync with that contract.
CREATE TABLE IF NOT EXISTS platform_flag_tenant_override (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL REFERENCES platform_tenant (id),
    flag_id     uuid NOT NULL REFERENCES platform_feature_flag (id),
    enabled     boolean NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT platform_flag_tenant_override_uniq UNIQUE (tenant_id, flag_id)
);

ALTER TABLE platform_flag_tenant_override ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_flag_tenant_override FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON platform_flag_tenant_override;
CREATE POLICY tenant_isolation ON platform_flag_tenant_override
    USING (tenant_id = current_tenant_id());

CREATE INDEX IF NOT EXISTS platform_feature_flag_key_idx     ON platform_feature_flag (key);
CREATE INDEX IF NOT EXISTS platform_flag_override_tenant_idx ON platform_flag_tenant_override (tenant_id);
CREATE INDEX IF NOT EXISTS platform_flag_override_flag_idx   ON platform_flag_tenant_override (flag_id);


-- ===== source: platform/flags/migrations/002_add_updated_at_trigger.up.sql =====

-- add_updated_at_trigger (forward)
--
-- Generated by "awo migrate generate" from the difference between entity
-- metadata and the current database schema. Review before applying.
--
-- Regenerating will not reproduce this file once it has been applied: the
-- difference it was derived from no longer exists. Treat it as an ordinary
-- hand-maintained migration from here on — edit it, do not re-run the
-- generator over it.


-- [add_trigger] platform_flag_tenant_override.trg_set_updated_at: trigger "trg_set_updated_at" is missing — updated_at is not maintained on update
DROP TRIGGER IF EXISTS "trg_set_updated_at" ON "platform_flag_tenant_override";
CREATE TRIGGER "trg_set_updated_at"
    BEFORE UPDATE ON "platform_flag_tenant_override"
    FOR EACH ROW EXECUTE FUNCTION "set_updated_at"();



-- ===== source: platform/metadata/migrations/001_platform_custom_field.up.sql =====

-- platform_custom_field: tenant-defined extension fields on any entity.
-- Custom field values are stored in the custom_fields JSONB column on each
-- system entity table — no schema changes are needed when fields are added.
--
-- Requires pg_trgm for the trigram index below; created here (not in
-- migration/bootstrap/001_extensions.up.sql, which is already-applied in
-- every existing environment and must not be retroactively changed) since
-- this is a brand-new, never-applied migration.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE IF NOT EXISTS platform_custom_field (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- NOT NULL to match the framework's own ScopeTenant contract: this
    -- entity (platform/metadata/definition.go) declares no Scope, so it
    -- defaults to ScopeTenant (def/scope.go), for which the schema
    -- generator emits "tenant_id UUID NOT NULL REFERENCES platform_tenant(id)"
    -- (generator/generator.go). This hand-written migration had drifted from
    -- that contract by leaving the column nullable.
    tenant_id       uuid NOT NULL REFERENCES platform_tenant (id),
    entity_name     varchar(100) NOT NULL,
    field_name      varchar(100) NOT NULL,  -- must start with cf_
    label           varchar(255),
    field_type      varchar(20)  NOT NULL
                        CHECK (field_type IN (
                            'data','small_text','long_text',
                            'int','float','currency',
                            'bool','date','datetime','time',
                            'select','json'
                        )),
    options         jsonb,          -- non-null when field_type = 'select'
    required        boolean  NOT NULL DEFAULT false,
    default_value   jsonb,
    active          boolean  NOT NULL DEFAULT true,
    sort_order      integer  NOT NULL DEFAULT 0,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    -- Tenant-scoped, like every sibling module's uniqueness constraint
    -- (platform_organization_code_tenant_unique, platform_tenant_module_unique,
    -- platform_org_type_name_tenant_unique, platform_flag_tenant_override_uniq).
    -- Without tenant_id in the key, the first tenant to define a custom field
    -- name on an entity blocks every other tenant from using that name —
    -- empirically confirmed during Phase 0 verification, where Tenant B's
    -- INSERT of cf_x on "expense" failed with a unique violation purely
    -- because Tenant A had already defined it. That both breaks the core
    -- tenant-extensibility feature and leaks the existence of another
    -- tenant's field definitions through the constraint-violation error.
    CONSTRAINT platform_custom_field_unique UNIQUE (tenant_id, entity_name, field_name)
);

ALTER TABLE platform_custom_field ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_custom_field FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON platform_custom_field;
CREATE POLICY tenant_isolation ON platform_custom_field
    USING (tenant_id = current_tenant_id());

CREATE INDEX IF NOT EXISTS platform_custom_field_entity_idx ON platform_custom_field (entity_name);
CREATE INDEX IF NOT EXISTS platform_custom_field_name_trgm  ON platform_custom_field USING GIN (field_name gin_trgm_ops);


-- ===== source: platform/metadata/migrations/002_add_updated_at_trigger.up.sql =====

-- add_updated_at_trigger (forward)
--
-- Generated by "awo migrate generate" from the difference between entity
-- metadata and the current database schema. Review before applying.
--
-- Regenerating will not reproduce this file once it has been applied: the
-- difference it was derived from no longer exists. Treat it as an ordinary
-- hand-maintained migration from here on — edit it, do not re-run the
-- generator over it.


-- [add_trigger] platform_custom_field.trg_set_updated_at: trigger "trg_set_updated_at" is missing — updated_at is not maintained on update
DROP TRIGGER IF EXISTS "trg_set_updated_at" ON "platform_custom_field";
CREATE TRIGGER "trg_set_updated_at"
    BEFORE UPDATE ON "platform_custom_field"
    FOR EACH ROW EXECUTE FUNCTION "set_updated_at"();


-- ─────────────────────────────────────────────────────────────────────────────
-- DESTRUCTIVE — no SQL generated.
--
-- Each item below would drop or rewrite something that holds data. The
-- generator does not write these statements, on purpose: a migration that
-- drops a column because metadata stopped mentioning a field is a data-loss
-- mechanism. Decide each one explicitly and write it by hand if you mean it.
-- ─────────────────────────────────────────────────────────────────────────────

-- [alter_column_type] platform_custom_field.sort_order
--   column "sort_order" type differs: metadata bigint, database integer — a type change rewrites the column and can fail or truncate


-- ===== source: platform/registry/migrations/001_platform_module.up.sql =====

-- platform_module: installed modules available on the platform.
-- Global table (no RLS) — one record per module key system-wide.
CREATE TABLE IF NOT EXISTS platform_module (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    key          varchar(50)  NOT NULL UNIQUE,
    label        varchar(255),
    description  varchar(1024),
    version      varchar(20)  NOT NULL DEFAULT '1.0.0',
    active       boolean      NOT NULL DEFAULT true,
    dependencies jsonb,
    created_at   timestamptz  NOT NULL DEFAULT now(),
    updated_at   timestamptz  NOT NULL DEFAULT now()
);

-- platform_tenant_module: per-tenant module activation state.
-- RLS enabled — tenant-scoped.
CREATE TABLE IF NOT EXISTS platform_tenant_module (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    uuid NOT NULL REFERENCES platform_tenant (id),
    module_key   varchar(50)  NOT NULL,
    status       varchar(20)  NOT NULL DEFAULT 'installing'
                     CHECK (status IN ('installing','active','suspended','uninstalling')),
    installed_at timestamptz,
    config       jsonb,
    created_at   timestamptz  NOT NULL DEFAULT now(),
    updated_at   timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT platform_tenant_module_unique UNIQUE (tenant_id, module_key)
);

ALTER TABLE platform_tenant_module ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_tenant_module FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON platform_tenant_module;
CREATE POLICY tenant_isolation ON platform_tenant_module
    USING (tenant_id = current_tenant_id());

CREATE INDEX IF NOT EXISTS platform_module_key_idx          ON platform_module (key);
CREATE INDEX IF NOT EXISTS platform_tenant_module_tenant_idx ON platform_tenant_module (tenant_id);
CREATE INDEX IF NOT EXISTS platform_tenant_module_status_idx ON platform_tenant_module (status);


-- ===== source: platform/registry/migrations/002_add_updated_at_trigger.up.sql =====

-- add_updated_at_trigger (forward)
--
-- Generated by "awo migrate generate" from the difference between entity
-- metadata and the current database schema. Review before applying.
--
-- Regenerating will not reproduce this file once it has been applied: the
-- difference it was derived from no longer exists. Treat it as an ordinary
-- hand-maintained migration from here on — edit it, do not re-run the
-- generator over it.


-- [add_trigger] platform_tenant_module.trg_set_updated_at: trigger "trg_set_updated_at" is missing — updated_at is not maintained on update
DROP TRIGGER IF EXISTS "trg_set_updated_at" ON "platform_tenant_module";
CREATE TRIGGER "trg_set_updated_at"
    BEFORE UPDATE ON "platform_tenant_module"
    FOR EACH ROW EXECUTE FUNCTION "set_updated_at"();



-- ===== source: platform/organization/migrations/001_platform_organization.up.sql =====

-- platform_organization: arbitrary-depth org tree node.
--
-- TWO-STAGE ISOLATION MODEL
-- =========================
--
-- Stage 1 — Tenant isolation (database layer)
--   Every org table carries tenant_id and has standard tenant RLS.
--   This guarantees cross-tenant data never leaks, identical to all
--   other business entity tables. RLS fires: tenant_id = current_tenant_id().
--
-- Stage 2 — Organization visibility (application layer)
--   Which org nodes a user may see within their tenant is determined
--   entirely by OrganizationService.ResolveScope(). The result is a
--   []uuid.UUID passed as an explicit IN predicate by the application
--   service. RLS has no knowledge of organizational hierarchy.
--
-- These two stages are orthogonal. RLS handles tenant boundaries.
-- The application handles org visibility. Never conflate them.
--
-- Materialized path (path column): "/root-id/parent-id/self-id/"
-- depth: redundant with path; stored for cheap depth-limit enforcement.
-- code: immutable after creation — embedded in workflow IDs and audit records.
-- type: free-form VARCHAR, not a CHECK constraint — metadata-driven.

CREATE TABLE IF NOT EXISTS platform_organization (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   UUID NOT NULL REFERENCES platform_tenant(id),
    parent_id   UUID REFERENCES platform_organization(id),
    name        VARCHAR(255) NOT NULL,
    code        VARCHAR(50)  NOT NULL,
    type        VARCHAR(50),
    path        VARCHAR(4096) NOT NULL DEFAULT '/',
    depth       INTEGER NOT NULL DEFAULT 0,
    description VARCHAR(1024),
    active      BOOLEAN NOT NULL DEFAULT TRUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    custom_fields JSONB NOT NULL DEFAULT '{}',

    CONSTRAINT platform_organization_code_tenant_unique UNIQUE (tenant_id, code),
    CONSTRAINT platform_organization_depth_nonneg CHECK (depth >= 0)
);

-- Tenant-scoped code lookups.
CREATE INDEX IF NOT EXISTS idx_platform_organization_tenant_code
    ON platform_organization (tenant_id, code);

-- Path-prefix queries: "WHERE path LIKE '/root-id/%'".
CREATE INDEX IF NOT EXISTS idx_platform_organization_path
    ON platform_organization USING btree (path text_pattern_ops);

-- Parent traversal.
CREATE INDEX IF NOT EXISTS idx_platform_organization_parent
    ON platform_organization (parent_id)
    WHERE parent_id IS NOT NULL;

-- Active filter.
CREATE INDEX IF NOT EXISTS idx_platform_organization_tenant_active
    ON platform_organization (tenant_id, active);

-- GIN index for custom_fields JSONB queries.
CREATE INDEX IF NOT EXISTS idx_platform_organization_custom_fields
    ON platform_organization USING GIN (custom_fields);

-- Stage 1: standard tenant RLS — same as every other business table.
-- Stage 2: org visibility is NOT enforced here. Application layer only.
ALTER TABLE platform_organization ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_organization FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON platform_organization;
CREATE POLICY tenant_isolation ON platform_organization
    USING (tenant_id = current_tenant_id());

-- ─────────────────────────────────────────────────────────────────────────────
-- platform_org_type: tenant-defined organization type registry.
-- Types are metadata-driven — tenant admins register valid types.
-- The framework never assumes predefined type values.
CREATE TABLE IF NOT EXISTS platform_org_type (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   UUID NOT NULL REFERENCES platform_tenant(id),
    name        VARCHAR(50) NOT NULL,
    label       VARCHAR(255) NOT NULL,
    description VARCHAR(1024),
    sort_order  INTEGER NOT NULL DEFAULT 0,
    active      BOOLEAN NOT NULL DEFAULT TRUE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT platform_org_type_name_tenant_unique UNIQUE (tenant_id, name)
);

CREATE INDEX IF NOT EXISTS idx_platform_org_type_tenant
    ON platform_org_type (tenant_id, active, sort_order);

ALTER TABLE platform_org_type ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_org_type FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON platform_org_type;
CREATE POLICY tenant_isolation ON platform_org_type
    USING (tenant_id = current_tenant_id());

-- ─────────────────────────────────────────────────────────────────────────────
-- platform_org_assignment: user ↔ organization membership.
-- Users may belong to multiple organizations with different roles in each.
-- is_primary: home organization (at most one per user per tenant).
CREATE TABLE IF NOT EXISTS platform_org_assignment (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       UUID NOT NULL REFERENCES platform_tenant(id),
    user_id         UUID NOT NULL REFERENCES iam_user(id) ON DELETE CASCADE,
    organization_id UUID NOT NULL REFERENCES platform_organization(id) ON DELETE CASCADE,
    role            VARCHAR(50) NOT NULL DEFAULT 'member',
    is_primary      BOOLEAN NOT NULL DEFAULT FALSE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT platform_org_assignment_unique UNIQUE (tenant_id, user_id, organization_id)
);

CREATE INDEX IF NOT EXISTS idx_platform_org_assignment_user
    ON platform_org_assignment (tenant_id, user_id);

CREATE INDEX IF NOT EXISTS idx_platform_org_assignment_org
    ON platform_org_assignment (tenant_id, organization_id);

-- Enforce at most one primary org per user per tenant.
CREATE UNIQUE INDEX IF NOT EXISTS idx_platform_org_assignment_primary
    ON platform_org_assignment (tenant_id, user_id)
    WHERE is_primary = TRUE;

ALTER TABLE platform_org_assignment ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_org_assignment FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation ON platform_org_assignment;
CREATE POLICY tenant_isolation ON platform_org_assignment
    USING (tenant_id = current_tenant_id());

-- ─────────────────────────────────────────────────────────────────────────────
-- Migration compatibility:
-- platform_org_unit → platform_organization (type preserved)
-- platform_branch   → platform_organization (type = 'branch')
-- Data migration is out-of-band; a separate script transforms existing rows.


-- ===== source: platform/organization/migrations/002_add_updated_at_triggers_and_name_index.up.sql =====

-- add_updated_at_triggers_and_name_index (forward)
--
-- Generated by "awo migrate generate" from the difference between entity
-- metadata and the current database schema. Review before applying.
--
-- Regenerating will not reproduce this file once it has been applied: the
-- difference it was derived from no longer exists. Treat it as an ordinary
-- hand-maintained migration from here on — edit it, do not re-run the
-- generator over it.


-- [add_trigger] platform_org_assignment.trg_set_updated_at: trigger "trg_set_updated_at" is missing — updated_at is not maintained on update
DROP TRIGGER IF EXISTS "trg_set_updated_at" ON "platform_org_assignment";
CREATE TRIGGER "trg_set_updated_at"
    BEFORE UPDATE ON "platform_org_assignment"
    FOR EACH ROW EXECUTE FUNCTION "set_updated_at"();


-- [add_trigger] platform_org_type.trg_set_updated_at: trigger "trg_set_updated_at" is missing — updated_at is not maintained on update
DROP TRIGGER IF EXISTS "trg_set_updated_at" ON "platform_org_type";
CREATE TRIGGER "trg_set_updated_at"
    BEFORE UPDATE ON "platform_org_type"
    FOR EACH ROW EXECUTE FUNCTION "set_updated_at"();


-- [add_trigger] platform_organization.trg_set_updated_at: trigger "trg_set_updated_at" is missing — updated_at is not maintained on update
DROP TRIGGER IF EXISTS "trg_set_updated_at" ON "platform_organization";
CREATE TRIGGER "trg_set_updated_at"
    BEFORE UPDATE ON "platform_organization"
    FOR EACH ROW EXECUTE FUNCTION "set_updated_at"();


-- [add_index] platform_organization.idx_platform_organization_name_trgm: index "idx_platform_organization_name_trgm" ("name" gin_trgm_ops) is missing
CREATE INDEX IF NOT EXISTS "idx_platform_organization_name_trgm" ON "platform_organization" USING gin ("name" gin_trgm_ops);

-- ─────────────────────────────────────────────────────────────────────────────
-- DESTRUCTIVE — no SQL generated.
--
-- Each item below would drop or rewrite something that holds data. The
-- generator does not write these statements, on purpose: a migration that
-- drops a column because metadata stopped mentioning a field is a data-loss
-- mechanism. Decide each one explicitly and write it by hand if you mean it.
-- ─────────────────────────────────────────────────────────────────────────────

-- [alter_column_type] platform_org_type.sort_order
--   column "sort_order" type differs: metadata bigint, database integer — a type change rewrites the column and can fail or truncate

-- [alter_column_type] platform_organization.depth
--   column "depth" type differs: metadata bigint, database integer — a type change rewrites the column and can fail or truncate

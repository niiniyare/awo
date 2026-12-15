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

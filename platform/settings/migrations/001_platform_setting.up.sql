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

-- row_version: the framework-managed optimistic-concurrency token.
--
-- Added to every entity table in one migration rather than module by module,
-- because the column belongs to no module: it is a property of being an
-- entity table at all, and the repository that reads and increments it is
-- shared by every module. Splitting it across the module migrations would
-- have made each module's priority govern part of a single cross-cutting
-- change, and would have left the column's presence dependent on which
-- modules a deployment happens to register.
--
-- Every statement is idempotent (ADD COLUMN IF NOT EXISTS), so this is a
-- no-op on a database that already has the column and a repair on one that
-- does not — the same property migration/backfill relies on.
--
-- DEFAULT 1 rather than 0: no persisted row may carry a version below 1, so
-- that a zero value in Go unambiguously means "not loaded from a row".
-- Backfilled rows therefore start at 1 exactly as freshly inserted ones do,
-- which is correct: nothing has concurrently modified them yet.
--
-- The three entities whose tables are hand-written (ExternalSchema: true —
-- platform_feature_flag, platform_module, platform_setting) are included.
-- They are excluded from schema *generation*, not from the repository that
-- writes them, so they need the column just as much.

ALTER TABLE business_expense              ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE iam_api_token                 ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE iam_login_audit               ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE iam_service_account           ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE iam_session                   ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE iam_user                      ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE iam_user_role                 ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_custom_field         ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_feature_flag         ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_flag_tenant_override ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_module               ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_org_assignment       ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_org_type             ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_organization         ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_setting              ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_tenant               ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE platform_tenant_module        ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;

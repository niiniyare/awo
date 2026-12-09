-- Enable the unified audit system by default.
--
-- WHY THIS MIGRATION EXISTS
--
-- 002_audit_support_tables.up.sql seeds
-- 'feature.unified_audit.enabled' = 'false', with the rationale: "When false,
-- TransactionalWriter.Write() is a no-op and the legacy audit path remains
-- active. Set to 'true' after validating Phase 2 deployment."
--
-- That was correct during the ADR-019 migration, when two audit systems
-- existed side by side. It is no longer correct: ADR-019 completed, and the
-- legacy path it defers to — the iam_audit_log Go entity and the audit_log SQL
-- trigger table — has been removed. iam_audit_log has no table on a migrated
-- database at all.
--
-- So the flag's "off" position no longer means "use the legacy system". It
-- means NO audit is recorded anywhere. An independent security review
-- confirmed this empirically: a full cross-tenant create/update/delete
-- sequence against a freshly migrated database produced zero rows in
-- platform_audit_log. A framework that silently records nothing is worse than
-- one with no audit feature, because the absence is invisible.
--
-- This migration completes ADR-019 Phase 3: it flips the switch the earlier
-- migration deliberately left off, so audit recording is on by default for
-- every environment — existing databases (where 002 has already applied and
-- left 'false' behind) and fresh ones (where 002 seeds 'false' moments before
-- this runs).
--
-- Operators who genuinely want audit off must now disable it explicitly:
--   UPDATE platform_audit_config
--      SET value = 'false'
--    WHERE key = 'feature.unified_audit.enabled';
-- That choice is logged at startup by audit.TransactionalWriter, so a
-- deliberately-disabled deployment is observable rather than silent.

UPDATE platform_audit_config
   SET value       = 'true',
       description = 'Master switch for the unified audit system (platform_audit_log). '
                     'Enabled by default since ADR-019 Phase 3 (migration 003): the legacy '
                     'audit path this flag used to defer to no longer exists, so ''false'' '
                     'now means no audit records are written at all. Disabling it is a '
                     'deliberate, logged operational choice.'
 WHERE key = 'feature.unified_audit.enabled';

-- Idempotent safety net: if 002's seed was skipped for any reason, the flag
-- must still exist and be enabled rather than be absent (an absent row reads
-- as disabled through the production FlagLoader, which returns false on a
-- query error).
INSERT INTO platform_audit_config (key, value, description)
VALUES (
    'feature.unified_audit.enabled',
    'true',
    'Master switch for the unified audit system (platform_audit_log). Enabled by default '
    'since ADR-019 Phase 3 (migration 003).'
)
ON CONFLICT (key) DO NOTHING;

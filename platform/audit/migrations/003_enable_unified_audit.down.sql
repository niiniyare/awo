-- Revert to the ADR-019 Phase 2 position: unified audit disabled.
--
-- Rolling this back means NO audit records are written, because the legacy
-- path the "false" position originally deferred to no longer exists. Roll
-- back only to reproduce a pre-Phase-3 state, never as a way to quieten
-- audit-related errors.
UPDATE platform_audit_config
   SET value = 'false'
 WHERE key = 'feature.unified_audit.enabled';

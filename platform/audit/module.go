// Package audit implements the Awo platform Audit Log module.
//
// The audit log is append-only and tamper-evident. Every data mutation in the
// system produces an audit entry inside the same database transaction that
// caused the change — no mutation escapes the trail.
//
// The iam_audit_log entity is a system entity stored in the global schema with
// no RLS, so compliance and investigation queries can span tenants without
// context switching. Access requires the "iam.audit_log.read" permission.
//
// Retention: entries are never deleted by the application. Archival to cold
// storage is an ops concern, not a framework concern.
package audit

// LogDefinition (iam_audit_log) is deliberately NOT registered.
//
// ADR-019 "Dual Audit Elimination" (Frozen) retired this entity in favour
// of the unified platform_audit_log, and states the consequence
// explicitly: "The Go audit.LogDefinition entity registration is
// removed." That removal had never been carried out, so the entity stayed
// in the compiled schema and generated a full set of CRUD routes against
// a table no migration creates — every one of them returning 500
// "relation iam_audit_log does not exist" on first use. Its own migration
// (20260101000020_create_iam_audit_log.*) is a dormant 14-digit file the
// loader never reads.
//
// The definition itself is kept as the documented historical shape of the
// retired entity; reads of audit data go through platform_audit_log via
// audit.Queryer. Do not re-register it.
//
// See docs/audit/TECHNICAL_DEBT.md P0-2.

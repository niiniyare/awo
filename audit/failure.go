package audit

import (
	"context"
)

// Apply writes record through w and returns any error unmodified.
//
// # Why there is no policy here any more
//
// ADR-017 made this decision category-driven: ADMIN and SECURITY propagated
// a write failure, everything else was logged and swallowed. Entity CRUD
// defaults to CategoryData, so for every ordinary business entity a failed
// audit write left the mutation committed and unrecorded — audit was
// mandatory in the code path and optional in the outcome.
//
// ADR-027 removes the distinction: every audit failure rolls back the
// mutation. Apply remains as the single call site every framework
// integration point uses, so that there is one place to look for audit
// failure semantics, but it no longer has a decision to make.
//
// Note that in-transaction audit writes already behaved this way by
// accident: PostgreSQL aborts a transaction on any statement error, so the
// suppressed error was followed by a failing outbox write or COMMIT. The
// suppression was genuinely reachable only for writes taking the pool-backed
// fallback path (standalone auth and security events), and the policy's real
// effect was to make the guarantee unreadable from the code.
func Apply(ctx context.Context, w AuditWriter, record AuditRecord) error {
	return w.Write(ctx, Redact(record))
}

// defaultSanitizer backs [Redact]. Sanitizer is stateless apart from the
// registries it reads (the def entity registry and EntityAuditConfig), both
// of which are process-global and sealed before serving, so one instance is
// correct and avoids rebuilding it per record.
var defaultSanitizer = NewSanitizer()

// Redact strips every sensitive field from a record's snapshots and
// recomputes ChangedFields from the redacted values.
//
// # Why this is here and not only in a writer
//
// Redaction used to live in TransactionalWriter.Write alone, while
// PostgresWriter documented that "sensitive fields must already be stripped
// by the caller" — and the caller, runtime.Pipeline.RunAuditRecord, stripped
// nothing: it attached AuditRecord.SensitiveFields and left the stripping to
// the writer. So whether a credential reached platform_audit_log depended on
// which AuditWriter a deployment happened to wire. Production wires
// TransactionalWriter and was safe; anything passing PostgresWriter through
// router.RegisterOptions.AuditWriter was not, and the audit table is
// append-only (ADR-018), so a value that lands there cannot be withdrawn.
//
// Applying it in Apply — the single call site every framework integration
// point already uses — makes redaction a property of writing an audit record
// rather than of the writer chosen. TransactionalWriter still redacts;
// running twice is harmless because an already-redacted value redacts to
// itself.
func Redact(record AuditRecord) AuditRecord {
	record.BeforeData = defaultSanitizer.StripWith(record.EntityName, record.SensitiveFields, record.BeforeData)
	record.AfterData = defaultSanitizer.StripWith(record.EntityName, record.SensitiveFields, record.AfterData)
	record.ChangedFields = ComputeChangedFields(record.BeforeData, record.AfterData)
	return record
}

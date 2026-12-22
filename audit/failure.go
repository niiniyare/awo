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
	return w.Write(ctx, record)
}

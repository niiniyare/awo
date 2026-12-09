package handler

import (
	"log/slog"
	"strconv"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"

	"awo.so/awo/api/response"
	"awo.so/awo/audit"
	"awo.so/awo/auth"
	"awo.so/awo/compiler"
	"awo.so/awo/runtime"
	"awo.so/awo/runtime/tenant"
)

const (
	historyDefaultLimit = 100
	historyMaxLimit     = 500
)

// HistoryHandler serves GET /api/v1/{module}/{resource}/:id/history for
// entities whose EntitySchema.AllowAudit is true.
//
// The route is registered per-entity by the router when AllowAudit: true.
// Entities with AllowAudit: false never have this route registered; an attempt
// to construct a HistoryHandler for such an entity should use the
// AllowAudit field guard in the router before calling NewHistoryHandler.
type HistoryHandler struct {
	schema  *compiler.EntitySchema
	queryer audit.Queryer
}

// NewHistoryHandler creates a HistoryHandler for schema using queryer.
// If queryer is nil, audit.NoopQueryer is used (returns empty history).
func NewHistoryHandler(schema *compiler.EntitySchema, queryer audit.Queryer) *HistoryHandler {
	if queryer == nil {
		queryer = audit.NoopQueryer{}
	}
	return &HistoryHandler{schema: schema, queryer: queryer}
}

// Handle processes GET /api/v1/{module}/{resource}/:id/history.
//
// Path parameter :id must be a valid UUID.
// Optional query parameter ?limit=N (default 100, max 500).
//
// Returns 200 with a JSON array of HistoryEntry values ordered
// chronologically (oldest first).
//
// Returns 404 when the entity does not support audit history
// (AllowAudit: false). In normal operation the router will never register
// this route for such entities, but the guard is present for safety.
//
// Returns 400 for an invalid :id or an out-of-range ?limit.
func (h *HistoryHandler) Handle(c *fiber.Ctx) error {
	// Guard: entity must have audit enabled.
	if !h.schema.AllowAudit {
		return c.Status(fiber.StatusNotFound).JSON(response.Wrap(&runtime.BusinessError{
			Code:    "history.not_available",
			Message: "Audit history is not available for " + h.schema.QualifiedName,
			Status:  fiber.StatusNotFound,
		}))
	}

	// Parse :id.
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
			Fields: map[string]string{"id": "must be a valid UUID"},
		}))
	}

	// Resolve the tenant this history read is scoped to. This is the only
	// thing standing between a caller and another tenant's audit trail:
	// platform_audit_log is RLS-free by design (ADR-018), so there is no
	// database backstop if this is wrong or missing.
	tenantID, herr := historyTenantID(c)
	if herr != nil {
		return c.Status(herr.Status).JSON(response.Wrap(herr))
	}

	// Parse optional ?limit query parameter.
	limit := historyDefaultLimit
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return c.Status(fiber.StatusBadRequest).JSON(response.Wrap(&runtime.ValidationError{
				Fields: map[string]string{"limit": "must be a non-negative integer"},
			}))
		}
		if n > historyMaxLimit {
			n = historyMaxLimit
		}
		limit = n
	}

	entries, err := h.queryer.History(c.UserContext(), tenantID, h.schema.QualifiedName, id, limit)
	if err != nil {
		slog.Error("history query failed",
			"entity", h.schema.QualifiedName,
			"record_id", id,
			"tenant_id", tenantID,
			"err", err,
		)
		return c.Status(fiber.StatusInternalServerError).JSON(response.Wrap(&runtime.BusinessError{
			Code:    "history.query_failed",
			Message: "Failed to retrieve history",
			Status:  fiber.StatusInternalServerError,
		}))
	}

	// Return empty array (not null) when no entries found.
	if entries == nil {
		entries = []audit.HistoryEntry{}
	}
	return c.JSON(response.Success{Data: entries})
}

// historyTenantID resolves the tenant whose audit trail this request may read.
//
// # Why the session, not the X-Tenant-ID header
//
// Two tenant identities reach a handler and they are not equally trustworthy:
//
//   - auth.ViewerContext.TenantID() comes from the server-side session that
//     RequireAuth validated. A caller cannot choose it.
//   - tenant.TenantContext.TenantID comes from TenantResolver, which reads the
//     client-supplied X-Tenant-ID header (api/middleware/tenant.go). It is
//     verified to exist and be ACTIVE, but NOT verified to be the tenant the
//     caller actually authenticated to — nothing in the request pipeline
//     reconciles the two.
//
// Scoping an RLS-free audit read by the header would therefore hand the caller
// the choice of whose audit log to read, re-opening the hole from the other
// side. So the session is authoritative here.
//
// When both identities are present they must agree. A mismatch is not treated
// as a routine 404: it is either a genuine attempt to read across tenants or a
// pipeline bug, and both deserve to fail loudly and be logged. The response
// itself stays non-disclosing.
//
// Fail-closed: if no authenticated viewer is present (auth middleware absent
// or unauthenticated request) this returns 401 rather than falling back to the
// header or to an unscoped read. An unauthenticated caller must never reach a
// tenant's audit trail — see also the fail-closed startup checks in
// cmd/awo/serve_impl.go, which prevent serving without auth at all.
func historyTenantID(c *fiber.Ctx) (uuid.UUID, *runtime.BusinessError) {
	viewer, ok := auth.TryViewerFromContext(c.UserContext())
	if !ok || viewer == nil || viewer.TenantID() == uuid.Nil {
		return uuid.Nil, &runtime.BusinessError{
			Code:    "history.unauthenticated",
			Message: "Authentication is required to read audit history.",
			Status:  fiber.StatusUnauthorized,
		}
	}
	sessionTenant := viewer.TenantID()

	if tc, ok := tenant.TryFromContext(c.UserContext()); ok && tc.TenantID != sessionTenant {
		slog.Warn("history: refused — resolved tenant does not match the authenticated session's tenant",
			"session_tenant_id", sessionTenant,
			"requested_tenant_id", tc.TenantID,
			"ip", c.IP(),
		)
		return uuid.Nil, &runtime.BusinessError{
			Code:    "history.forbidden",
			Message: "Audit history is not available for this record.",
			Status:  fiber.StatusForbidden,
		}
	}

	return sessionTenant, nil
}
